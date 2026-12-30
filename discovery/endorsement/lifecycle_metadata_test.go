/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package endorsement_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	cb "github.com/hyperledger/fabric-protos-go-apiv2/common"
	discprotos "github.com/hyperledger/fabric-protos-go-apiv2/discovery"
	gossipprotos "github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	lb "github.com/hyperledger/fabric-protos-go-apiv2/peer/lifecycle"
	"github.com/hyperledger/fabric/common/cauthdsl"
	"github.com/hyperledger/fabric/common/chaincode"
	"github.com/hyperledger/fabric/common/policies"
	"github.com/hyperledger/fabric/common/policydsl"
	"github.com/hyperledger/fabric/core/cclifecycle"
	"github.com/hyperledger/fabric/core/chaincode/lifecycle"
	"github.com/hyperledger/fabric/core/common/ccprovider"
	"github.com/hyperledger/fabric/core/common/privdata"
	"github.com/hyperledger/fabric/discovery/endorsement"
	ccsupport "github.com/hyperledger/fabric/discovery/support/chaincode"
	"github.com/hyperledger/fabric/gossip/api"
	"github.com/hyperledger/fabric/gossip/common"
	gdisc "github.com/hyperledger/fabric/gossip/discovery"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

type chaincodeInfo struct{ info *lifecycle.LocalChaincodeInfo }

func (c chaincodeInfo) ChaincodeInfo(_, _ string) (*lifecycle.LocalChaincodeInfo, error) {
	return c.info, nil
}

// recordingMetadata records the collection names that the lifecycle metadata provider is asked for.
type recordingMetadata struct {
	*lifecycle.MetadataProvider
	mutex       sync.Mutex
	collections [][]string
}

func (r *recordingMetadata) MetadataWithin(done <-chan struct{}, charge func(int, int) error, channel string, cc string, collections ...string) (*chaincode.Metadata, error) {
	r.mutex.Lock()
	r.collections = append(r.collections, collections)
	r.mutex.Unlock()
	return r.MetadataProvider.MetadataWithin(done, charge, channel, cc, collections...)
}

type members struct {
	peers gdisc.Members
	ids   api.PeerIdentitySet
}

func (m *members) IdentityInfo() api.PeerIdentitySet             { return m.ids }
func (m *members) PeersOfChannel(common.ChannelID) gdisc.Members { return m.peers }
func (m *members) Peers() gdisc.Members                          { return m.peers }

// mspEvaluator accepts an identity for a role principal of its own MSP.
type mspEvaluator struct{}

func (mspEvaluator) SatisfiesPrincipal(_ string, identity []byte, principal *msp.MSPPrincipal) error {
	id := &msp.SerializedIdentity{}
	role := &msp.MSPRole{}
	if err := proto.Unmarshal(identity, id); err != nil {
		return err
	}
	if err := proto.Unmarshal(principal.GetPrincipal(), role); err != nil {
		return err
	}
	if id.GetMspid() != role.GetMspIdentifier() {
		return errors.New("other MSP")
	}
	return nil
}

func TestRepeatedImplicitCollectionsWithLifecycleMetadata(t *testing.T) {
	policy := protoutil.MarshalOrPanic(&peer.ApplicationPolicy{Type: &peer.ApplicationPolicy_SignaturePolicy{
		SignaturePolicy: policydsl.SignedByAnyMember([]string{"Org1MSP", "Org2MSP"}),
	}})
	provider := &recordingMetadata{MetadataProvider: lifecycle.NewMetadataProvider(chaincodeInfo{info: &lifecycle.LocalChaincodeInfo{
		Definition: &lifecycle.ChaincodeDefinition{Sequence: 1, ValidationInfo: &lb.ChaincodeValidationInfo{ValidationParameter: policy}},
	}}, nil, nil)}

	gossip := &members{}
	for _, mspID := range []string{"Org1MSP", "Org2MSP"} {
		pkiID := common.PKIidType(mspID)
		gossip.peers = append(gossip.peers, gdisc.NetworkMember{PKIid: pkiID, Endpoint: mspID, Properties: &gossipprotos.Properties{
			Chaincodes: []*gossipprotos.Chaincode{{Name: "cc", Version: "1"}},
		}})
		gossip.ids = append(gossip.ids, api.PeerIdentityInfo{
			PKIId: pkiID, Organization: api.OrgIdentityType(mspID),
			Identity: protoutil.MarshalOrPanic(&msp.SerializedIdentity{Mspid: mspID, IdBytes: pkiID}),
		})
	}
	analyzer := endorsement.NewEndorsementAnalyzer(gossip, ccsupport.NewDiscoverySupport(), mspEvaluator{}, provider)

	// The lifecycle provider builds a collection config for every implicit name it is given and
	// compares every name with every config, so it must see each name once.
	interest := &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{
		Name:            "cc",
		CollectionNames: slices.Repeat([]string{"_implicit_org_Org1MSP"}, 1000),
	}}}

	desc, err := analyzer.PeersForEndorsement(common.ChannelID("mychannel"), interest)
	require.NoError(t, err)
	require.Len(t, desc.GetLayouts(), 1)
	peers, err := analyzer.PeersAuthorizedByCriteria(common.ChannelID("mychannel"), interest)
	require.NoError(t, err)
	require.Len(t, peers, 1)

	require.NotEmpty(t, provider.collections)
	for _, names := range provider.collections {
		require.Equal(t, []string{"_implicit_org_Org1MSP"}, names)
	}
}

// majorityOf is the MAJORITY of the peers of n organizations, in the form the channel's implicit
// MAJORITY Endorsement policy takes when converted to a signature policy.
func majorityOf(n int) *cb.SignaturePolicyEnvelope {
	env := &cb.SignaturePolicyEnvelope{}
	var rules []*cb.SignaturePolicy
	for i := range n {
		env.Identities = append(env.Identities, &msp.MSPPrincipal{
			PrincipalClassification: msp.MSPPrincipal_ROLE,
			Principal:               protoutil.MarshalOrPanic(&msp.MSPRole{MspIdentifier: fmt.Sprintf("Org%dMSP", i+1), Role: msp.MSPRole_PEER}),
		})
		rules = append(rules, policydsl.NOutOf(1, []*cb.SignaturePolicy{policydsl.SignedBy(int32(i))}))
	}
	env.Rule = policydsl.NOutOf(int32(n/2+1), rules)
	return env
}

// newLifecycleAnalyzer returns an analyzer over the real lifecycle metadata provider for n organizations with
// one peer each, and chaincodes cc and cc2 with their MAJORITY policy and a collection col without its own.
func newLifecycleAnalyzer(n int) (lifecycleAnalyzer, *cb.SignaturePolicyEnvelope) {
	return newLifecycleAnalyzerOf(n, "cc", "cc2")
}

type lifecycleAnalyzer interface {
	PeersForEndorsement(common.ChannelID, *peer.ChaincodeInterest) (*discprotos.EndorsementDescriptor, error)
	PeersForEndorsementWithin(*endorsement.Work, common.ChannelID, *peer.ChaincodeInterest) (*discprotos.EndorsementDescriptor, error)
	PeersAuthorizedByCriteriaWithin(*endorsement.Work, common.ChannelID, *peer.ChaincodeInterest) (gdisc.Members, error)
}

// newLifecycleAnalyzerOf is newLifecycleAnalyzer for the given chaincodes, which all peers advertise.
func newLifecycleAnalyzerOf(n int, chaincodes ...string) (lifecycleAnalyzer, *cb.SignaturePolicyEnvelope) {
	majority := majorityOf(n)
	policy := protoutil.MarshalOrPanic(&peer.ApplicationPolicy{Type: &peer.ApplicationPolicy_SignaturePolicy{SignaturePolicy: majority}})
	provider := lifecycle.NewMetadataProvider(chaincodeInfo{info: &lifecycle.LocalChaincodeInfo{
		Definition: &lifecycle.ChaincodeDefinition{
			Sequence:       1,
			ValidationInfo: &lb.ChaincodeValidationInfo{ValidationParameter: policy},
			Collections: &peer.CollectionConfigPackage{Config: []*peer.CollectionConfig{{
				Payload: &peer.CollectionConfig_StaticCollectionConfig{StaticCollectionConfig: &peer.StaticCollectionConfig{
					Name:             "col",
					MemberOrgsPolicy: &peer.CollectionPolicyConfig{Payload: &peer.CollectionPolicyConfig_SignaturePolicy{SignaturePolicy: policydsl.SignedByAnyMember([]string{"Org1MSP"})}},
				}},
			}}},
		},
	}}, nil, nil)
	return endorsement.NewEndorsementAnalyzer(newMembers(n, chaincodes...), ccsupport.NewDiscoverySupport(), mspEvaluator{}, provider), majority
}

// newMembers returns one peer of each of n organizations, which advertise the given chaincodes.
func newMembers(n int, chaincodes ...string) *members {
	var advertised []*gossipprotos.Chaincode
	for _, name := range chaincodes {
		advertised = append(advertised, &gossipprotos.Chaincode{Name: name, Version: "1"})
	}
	gossip := &members{}
	for i := range n {
		mspID := fmt.Sprintf("Org%dMSP", i+1)
		pkiID := common.PKIidType(mspID)
		gossip.peers = append(gossip.peers, gdisc.NetworkMember{PKIid: pkiID, Endpoint: mspID, Properties: &gossipprotos.Properties{
			Chaincodes: advertised,
		}})
		gossip.ids = append(gossip.ids, api.PeerIdentityInfo{
			PKIId: pkiID, Organization: api.OrgIdentityType(mspID),
			Identity: protoutil.MarshalOrPanic(&msp.SerializedIdentity{Mspid: mspID, IdBytes: pkiID}),
		})
	}
	return gossip
}

// Above 15 organizations policy inquiry prunes the combinations of a MAJORITY policy at random, so
// an interest that names the policy twice is only answered if the policy is inquired once.
func TestRepeatedPolicyOfManyOrganizations(t *testing.T) {
	for _, n := range []int{16, 17, 20} {
		analyzer, majority := newLifecycleAnalyzer(n)

		for _, tc := range []struct {
			name  string
			calls []*peer.ChaincodeCall
		}{
			// The gateway's interest for a transaction writing a public key and a key of a collection
			// without an endorsement policy of its own.
			{name: "public and private writes", calls: []*peer.ChaincodeCall{{Name: "cc"}, {Name: "cc", CollectionNames: []string{"col"}, NoPrivateReads: true}}},
			{name: "chaincode to chaincode", calls: []*peer.ChaincodeCall{{Name: "cc"}, {Name: "cc2"}}},
			{name: "key-level policy", calls: []*peer.ChaincodeCall{{Name: "cc", KeyPolicies: []*cb.SignaturePolicyEnvelope{majority}}}},
		} {
			t.Run(fmt.Sprintf("%s of %d organizations", tc.name, n), func(t *testing.T) {
				for range 2 {
					desc, err := analyzer.PeersForEndorsement(common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: tc.calls})
					require.NoError(t, err)
					require.NotEmpty(t, desc.GetLayouts())
				}
			})
		}
	}
}

// A key-level policy of n-1 out of n signatures of one principal has n principal sets of n-1 principals
// each, which policy inquiry builds as n copies of a tree of n+1 vertices.
func TestKeyPolicyInquiryIsBounded(t *testing.T) {
	measure := endorsement.MeasuresAllocations(t)
	analyzer, _ := newLifecycleAnalyzer(16)
	rules := make([]*cb.SignaturePolicy, 4000)
	for i := range rules {
		rules[i] = policydsl.SignedBy(0)
	}
	keyPolicy := &cb.SignaturePolicyEnvelope{Rule: policydsl.NOutOf(int32(len(rules)-1), rules), Identities: majorityOf(1).GetIdentities()}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := analyzer.PeersForEndorsementWithin(endorsement.NewWork(testLimit), common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{
		Name: "cc", KeyPolicies: []*cb.SignaturePolicyEnvelope{keyPolicy},
	}}})
	runtime.ReadMemStats(&after)
	require.ErrorContains(t, err, "work exceeds the limit")
	// A budget allocates at most an eighth of its units in bytes.
	if measure {
		require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(testLimit/8))
	}
}

// testLimit is a work limit for tests whose requests exceed the limit, so that they do not spend all of RequestWorkLimit.
const testLimit = endorsement.RequestWorkLimit / 4

// Each distinct implicit collection name of a call is a collection config and a policy of its own.
func TestDistinctImplicitCollectionsAreBounded(t *testing.T) {
	analyzer, _ := newLifecycleAnalyzer(4)
	names := make([]string, 4000)
	for i := range names {
		names[i] = fmt.Sprintf("_implicit_org_Org%dMSP", i)
	}
	_, err := analyzer.PeersForEndorsementWithin(endorsement.NewWork(testLimit), common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{
		Name: "cc", CollectionNames: names, NoPrivateReads: true,
	}}})
	require.ErrorContains(t, err, "work exceeds the limit")
}

type referencedPolicy struct{ policy policies.Policy }

func (r referencedPolicy) NewPolicy(_, _ string) (policies.Policy, error) { return r.policy, nil }

// newReferenceAnalyzer returns an analyzer over the real lifecycle metadata provider for n organizations with
// one peer each, and chaincode cc with the channel's implicit ANY Endorsement policy, which is as long as the
// MAJORITY policy to convert, and quick to inquire.
func newReferenceAnalyzer(n int) (lifecycleAnalyzer, *recordingMetadata) {
	var subPolicies []policies.Policy
	for i := range n {
		policy, _ := (&cauthdsl.EnvelopeBasedPolicyProvider{}).NewPolicy(policydsl.SignedByMspPeer(fmt.Sprintf("Org%dMSP", i+1)))
		subPolicies = append(subPolicies, policy)
	}
	provider := lifecycle.NewMetadataProvider(chaincodeInfo{info: &lifecycle.LocalChaincodeInfo{Definition: &lifecycle.ChaincodeDefinition{
		Sequence: 1,
		ValidationInfo: &lb.ChaincodeValidationInfo{ValidationParameter: protoutil.MarshalOrPanic(&peer.ApplicationPolicy{
			Type: &peer.ApplicationPolicy_ChannelConfigPolicyReference{ChannelConfigPolicyReference: "/Channel/Application/Endorsement"},
		})},
	}}}, nil, nil)
	provider.ChannelPolicyReferenceProvider = referencedPolicy{&policies.ImplicitMetaPolicy{Threshold: 1, SubPolicies: subPolicies}}
	recording := &recordingMetadata{MetadataProvider: provider}
	return endorsement.NewEndorsementAnalyzer(newMembers(n, "cc"), ccsupport.NewDiscoverySupport(), mspEvaluator{}, recording), recording
}

// A request looks up each chaincode with each set of collection names once, however often its calls repeat them.
func TestRepeatedChaincodeCallsAreLookedUpOnce(t *testing.T) {
	calls := make([]*peer.ChaincodeCall, 120000)
	for i := range calls {
		calls[i] = &peer.ChaincodeCall{Name: "cc"}
	}
	interest := &peer.ChaincodeInterest{Chaincodes: calls}
	for _, n := range []int{15, 50, 100} {
		t.Run(fmt.Sprintf("%d organizations", n), func(t *testing.T) {
			analyzer, provider := newReferenceAnalyzer(n)
			_, err := analyzer.PeersForEndorsementWithin(endorsement.NewWork(testLimit), common.ChannelID("mychannel"), interest)
			require.NoError(t, err)
			_, err = analyzer.PeersAuthorizedByCriteriaWithin(endorsement.NewWork(testLimit), common.ChannelID("mychannel"), interest)
			require.NoError(t, err)
			// Each query looks the chaincode up once; the policies are those of the metadata.
			require.Len(t, provider.collections, 2)
		})
	}
}

// A lookup of a chaincode is charged by the bytes of the policy it returns, so lookups of a policy of 100
// organizations reach the limit sooner than those of a policy of 4.
func TestDistinctChaincodeCallsAreBounded(t *testing.T) {
	calls := make([]*peer.ChaincodeCall, 40000)
	for i := range calls {
		calls[i] = &peer.ChaincodeCall{Name: "cc", CollectionNames: []string{fmt.Sprintf("_implicit_org_Org%dMSP", i)}, NoPrivateReads: true}
	}
	interest := &peer.ChaincodeInterest{Chaincodes: calls}
	lookups := func(n int) int {
		analyzer, provider := newReferenceAnalyzer(n)
		_, err := analyzer.PeersForEndorsementWithin(endorsement.NewWork(testLimit), common.ChannelID("mychannel"), interest)
		require.ErrorContains(t, err, "work exceeds the limit")
		_, err = analyzer.PeersAuthorizedByCriteriaWithin(endorsement.NewWork(testLimit), common.ChannelID("mychannel"), interest)
		require.ErrorContains(t, err, "work exceeds the limit")
		return len(provider.collections)
	}
	require.Greater(t, lookups(4), lookups(100))
}

// Sets of a policy share the principals of the policy, which groups read once, however large they are.
func TestLargePrincipalIsReadOnce(t *testing.T) {
	measure := endorsement.MeasuresAllocations(t)
	analyzer, _ := newLifecycleAnalyzer(4)
	rules := make([]*cb.SignaturePolicy, 2500)
	for i := range rules {
		rules[i] = policydsl.SignedBy(0)
	}
	allocated := func(size int) uint64 {
		keyPolicy := &cb.SignaturePolicyEnvelope{Rule: policydsl.NOutOf(1, rules), Identities: []*msp.MSPPrincipal{{
			PrincipalClassification: msp.MSPPrincipal_IDENTITY,
			Principal:               protoutil.MarshalOrPanic(&msp.SerializedIdentity{Mspid: "Org1MSP", IdBytes: make([]byte, size)}),
		}}}
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		desc, err := analyzer.PeersForEndorsement(common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{
			Name: "cc", DisregardNamespacePolicy: true, KeyPolicies: []*cb.SignaturePolicyEnvelope{keyPolicy},
		}}})
		runtime.ReadMemStats(&after)
		require.NoError(t, err)
		require.NotEmpty(t, desc.GetLayouts())
		return after.TotalAlloc - before.TotalAlloc
	}
	// A copy of the principal per set would be 2500 copies.
	const size = 4 << 20
	if growth := allocated(size) - allocated(1); measure {
		require.Less(t, growth, uint64(32*size))
	}
}

// A peer listed in a group is sent with its identity and its envelopes, and the descriptors of a request
// must stay below the 100 MiB that gRPC sends.
func TestResponseStaysBelowSendLimit(t *testing.T) {
	gossip := &members{}
	for i := range 100 {
		mspID := fmt.Sprintf("Org%dMSP", 2+i%3)
		if i < 25 {
			mspID = "Org1MSP"
		}
		pkiID := common.PKIidType(fmt.Sprintf("peer%d", i))
		gossip.peers = append(gossip.peers, gdisc.NetworkMember{
			PKIid: pkiID, Endpoint: string(pkiID), Envelope: &gossipprotos.Envelope{Payload: make([]byte, 600), Signature: make([]byte, 72)},
			Properties: &gossipprotos.Properties{Chaincodes: []*gossipprotos.Chaincode{{Name: "cc", Version: "1"}}},
		})
		gossip.ids = append(gossip.ids, api.PeerIdentityInfo{
			PKIId: pkiID, Organization: api.OrgIdentityType(mspID),
			Identity: protoutil.MarshalOrPanic(&msp.SerializedIdentity{Mspid: mspID, IdBytes: make([]byte, 700)}),
		})
	}
	provider := lifecycle.NewMetadataProvider(chaincodeInfo{info: &lifecycle.LocalChaincodeInfo{Definition: &lifecycle.ChaincodeDefinition{
		Sequence: 1,
		ValidationInfo: &lb.ChaincodeValidationInfo{ValidationParameter: protoutil.MarshalOrPanic(&peer.ApplicationPolicy{
			Type: &peer.ApplicationPolicy_SignaturePolicy{SignaturePolicy: majorityOf(4)},
		})},
	}}}, nil, nil)
	analyzer := endorsement.NewEndorsementAnalyzer(gossip, ccsupport.NewDiscoverySupport(), mspEvaluator{}, provider)

	// Each encoding of Org1MSP.member, told apart by an unknown field, is a group of all peers of Org1MSP.
	keyPolicy := &cb.SignaturePolicyEnvelope{}
	var rules []*cb.SignaturePolicy
	for i := range 1000 {
		principal := protoutil.MarshalOrPanic(&msp.MSPRole{MspIdentifier: "Org1MSP", Role: msp.MSPRole_MEMBER})
		principal = protowire.AppendVarint(protowire.AppendTag(principal, 99, protowire.VarintType), uint64(i))
		keyPolicy.Identities = append(keyPolicy.Identities, &msp.MSPPrincipal{PrincipalClassification: msp.MSPPrincipal_ROLE, Principal: principal})
		rules = append(rules, policydsl.SignedBy(int32(i)))
	}
	keyPolicy.Rule = policydsl.NOutOf(1, rules)
	interest := &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc", DisregardNamespacePolicy: true, KeyPolicies: []*cb.SignaturePolicyEnvelope{keyPolicy}}}}

	work := endorsement.NewWork(endorsement.RequestWorkLimit)
	var size int
	var err error
	for range 18 {
		var desc *discprotos.EndorsementDescriptor
		if desc, err = analyzer.PeersForEndorsementWithin(work, common.ChannelID("mychannel"), interest); err != nil {
			break
		}
		size += proto.Size(desc)
	}
	require.ErrorContains(t, err, "the response exceeds the limit")
	require.Less(t, size, 100<<20)
}

// Every set of the MAJORITY of 15 organizations contains many sets of a 2-of-15 or 3-of-15 policy of the
// same organizations, and is merged with them once.
func TestMajorityWithKeyPolicyOfAFewOrganizations(t *testing.T) {
	analyzer, majority := newLifecycleAnalyzer(15)
	for _, k := range []int32{2, 3} {
		keyPolicy := &cb.SignaturePolicyEnvelope{Identities: majority.GetIdentities()}
		var rules []*cb.SignaturePolicy
		for i := range majority.GetIdentities() {
			rules = append(rules, policydsl.SignedBy(int32(i)))
		}
		keyPolicy.Rule = policydsl.NOutOf(k, rules)
		desc, err := analyzer.PeersForEndorsement(common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{
			Name: "cc", KeyPolicies: []*cb.SignaturePolicyEnvelope{keyPolicy},
		}}})
		require.NoError(t, err)
		require.Len(t, desc.GetLayouts(), 6435)
	}
}

// A descriptor lists only the peers that have its chaincode, and its size counts only those.
func TestResponseCountsListedPeers(t *testing.T) {
	const chaincodes = 300
	gossip := &members{}
	for i := range 200 {
		mspID := fmt.Sprintf("Org%dMSP", 1+i%4)
		pkiID := common.PKIidType(fmt.Sprintf("peer%d", i))
		// Each chaincode is installed on one peer in five.
		var installed []*gossipprotos.Chaincode
		for cc := i % 5; cc < chaincodes; cc += 5 {
			installed = append(installed, &gossipprotos.Chaincode{Name: fmt.Sprintf("cc%d", cc), Version: "1"})
		}
		gossip.peers = append(gossip.peers, gdisc.NetworkMember{
			PKIid: pkiID, Endpoint: string(pkiID), Envelope: &gossipprotos.Envelope{Payload: make([]byte, 1200), Signature: make([]byte, 72)},
			Properties: &gossipprotos.Properties{Chaincodes: installed},
		})
		gossip.ids = append(gossip.ids, api.PeerIdentityInfo{
			PKIId: pkiID, Organization: api.OrgIdentityType(mspID),
			Identity: protoutil.MarshalOrPanic(&msp.SerializedIdentity{Mspid: mspID, IdBytes: make([]byte, 900)}),
		})
	}
	provider := lifecycle.NewMetadataProvider(chaincodeInfo{info: &lifecycle.LocalChaincodeInfo{Definition: &lifecycle.ChaincodeDefinition{
		Sequence: 1,
		ValidationInfo: &lb.ChaincodeValidationInfo{ValidationParameter: protoutil.MarshalOrPanic(&peer.ApplicationPolicy{
			Type: &peer.ApplicationPolicy_SignaturePolicy{SignaturePolicy: majorityOf(4)},
		})},
	}}}, nil, nil)
	analyzer := endorsement.NewEndorsementAnalyzer(gossip, ccsupport.NewDiscoverySupport(), mspEvaluator{}, provider)

	// The Java SDK asks for every chaincode of the channel in one request.
	work := endorsement.NewWork(endorsement.RequestWorkLimit)
	var size int
	for cc := range chaincodes {
		desc, err := analyzer.PeersForEndorsementWithin(work, common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: fmt.Sprintf("cc%d", cc)}}})
		require.NoError(t, err, "chaincode %d", cc)
		size += proto.Size(desc)
	}
	require.Less(t, size, 64<<20)
}

// Work that is stopped fails at one of its next charges, inside the inquiry of a single interest.
func TestStoppedWorkEndsAnInterest(t *testing.T) {
	analyzer, _ := newLifecycleAnalyzer(16)
	rules := make([]*cb.SignaturePolicy, 4000)
	for i := range rules {
		rules[i] = policydsl.SignedBy(0)
	}
	keyPolicy := &cb.SignaturePolicyEnvelope{Rule: policydsl.NOutOf(int32(len(rules)-1), rules), Identities: majorityOf(1).GetIdentities()}
	done := make(chan struct{})
	close(done)
	work := endorsement.NewWork(endorsement.RequestWorkLimit)
	work.StopOn(done)
	_, err := analyzer.PeersForEndorsementWithin(work, common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{
		Name: "cc", KeyPolicies: []*cb.SignaturePolicyEnvelope{keyPolicy},
	}}})
	require.ErrorContains(t, err, "work stopped: the request was cancelled")
}

// The debug lines of principal checks name a principal by its kind and size, not by its contents.
func TestDebugLinesDoNotFormatPrincipals(t *testing.T) {
	measure := endorsement.MeasuresAllocations(t)
	analyzer, _ := newLifecycleAnalyzer(4)
	keyPolicy := &cb.SignaturePolicyEnvelope{Rule: policydsl.SignedBy(0), Identities: []*msp.MSPPrincipal{{
		PrincipalClassification: msp.MSPPrincipal_IDENTITY,
		Principal:               protoutil.MarshalOrPanic(&msp.SerializedIdentity{Mspid: "Org1MSP", IdBytes: make([]byte, 4<<20)}),
	}}}
	interest := &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc", DisregardNamespacePolicy: true, KeyPolicies: []*cb.SignaturePolicyEnvelope{keyPolicy}}}}
	allocated := func() uint64 {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := analyzer.PeersForEndorsement(common.ChannelID("mychannel"), interest)
		runtime.ReadMemStats(&after)
		require.NoError(t, err)
		return after.TotalAlloc - before.TotalAlloc
	}
	quiet := allocated()
	spec := flogging.Global.Spec()
	flogging.ActivateSpec("discovery.endorsement=debug")
	defer flogging.ActivateSpec(spec)
	defer flogging.SetWriter(flogging.SetWriter(io.Discard))
	// Formatting the principal of 4 MiB for each of the four peers would take more than 16 MiB.
	if debug := allocated(); measure {
		require.Less(t, debug, quiet+1<<20)
	}
}

// A call for one collection of a chaincode with many is charged for checking peers against that collection.
func TestUnrequestedCollectionsAreNotCharged(t *testing.T) {
	var configs []*peer.CollectionConfig
	for i := range 20000 {
		configs = append(configs, &peer.CollectionConfig{Payload: &peer.CollectionConfig_StaticCollectionConfig{StaticCollectionConfig: &peer.StaticCollectionConfig{
			Name: fmt.Sprintf("col%d", i),
			MemberOrgsPolicy: &peer.CollectionPolicyConfig{Payload: &peer.CollectionPolicyConfig_SignaturePolicy{
				SignaturePolicy: policydsl.SignedByAnyMember([]string{"Org1MSP", "Org2MSP", "Org3MSP", "Org4MSP", "Org5MSP"}),
			}},
		}}})
	}
	provider := lifecycle.NewMetadataProvider(chaincodeInfo{info: &lifecycle.LocalChaincodeInfo{Definition: &lifecycle.ChaincodeDefinition{
		Sequence: 1,
		ValidationInfo: &lb.ChaincodeValidationInfo{ValidationParameter: protoutil.MarshalOrPanic(&peer.ApplicationPolicy{
			Type: &peer.ApplicationPolicy_SignaturePolicy{SignaturePolicy: policydsl.SignedByAnyMember([]string{"Org1MSP"})},
		})},
		Collections: &peer.CollectionConfigPackage{Config: configs},
	}}}, nil, nil)
	// 100 peers advertising 200 chaincodes each.
	chaincodes := []string{"cc"}
	for i := range 199 {
		chaincodes = append(chaincodes, fmt.Sprintf("cc%d", i))
	}
	analyzer := endorsement.NewEndorsementAnalyzer(newMembers(100, chaincodes...), ccsupport.NewDiscoverySupport(), mspEvaluator{}, provider)

	desc, err := analyzer.PeersForEndorsement(common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc", CollectionNames: []string{"col0"}}}})
	require.NoError(t, err)
	require.NotEmpty(t, desc.GetLayouts())
}

// countingPolicy counts how often its envelope is read: a conversion reads it to size it, and to convert it.
type countingPolicy struct {
	policies.Policy
	reads  atomic.Int64
	onRead func(read int64)
}

func (c *countingPolicy) Convert() (*cb.SignaturePolicyEnvelope, error) {
	if read := c.reads.Add(1); c.onRead != nil {
		c.onRead(read)
	}
	return c.Policy.(policies.Converter).Convert()
}

// asManaged returns the policy as the policy manager of a channel returns it.
func asManaged(policy policies.Policy) policies.Policy { return &policies.PolicyLogger{Policy: policy} }

// anyOfOrgs returns the policy of a channel that needs a peer of any of n organizations, and the policy of the first.
func anyOfOrgs(n int) (*policies.ImplicitMetaPolicy, *countingPolicy) {
	var first *countingPolicy
	policy := &policies.ImplicitMetaPolicy{Threshold: 1}
	for i := range n {
		ofOrg, _ := (&cauthdsl.EnvelopeBasedPolicyProvider{}).NewPolicy(policydsl.SignedByMspPeer(fmt.Sprintf("Org%dMSP", i+1)))
		if i == 0 {
			first = &countingPolicy{Policy: ofOrg}
			ofOrg = first
		}
		policy.SubPolicies = append(policy.SubPolicies, asManaged(ofOrg))
	}
	return policy, first
}

// newChannelPolicyAnalyzer returns an analyzer with a cold cache, whose chaincode cc refers to the policy of the channel.
func newChannelPolicyAnalyzer(policy policies.Policy) (lifecycleAnalyzer, *lifecycle.MetadataProvider) {
	provider := lifecycle.NewMetadataProvider(chaincodeInfo{info: &lifecycle.LocalChaincodeInfo{Definition: &lifecycle.ChaincodeDefinition{
		Sequence: 1,
		ValidationInfo: &lb.ChaincodeValidationInfo{ValidationParameter: protoutil.MarshalOrPanic(&peer.ApplicationPolicy{
			Type: &peer.ApplicationPolicy_ChannelConfigPolicyReference{ChannelConfigPolicyReference: "/Channel/Application/Endorsement"},
		})},
	}}}, nil, nil)
	provider.ChannelPolicyReferenceProvider = referencedPolicy{asManaged(policy)}
	return endorsement.NewEndorsementAnalyzer(newMembers(100, "cc"), ccsupport.NewDiscoverySupport(), mspEvaluator{}, provider), provider
}

// The first conversion of a policy is charged before it runs, so a request that cannot pay does not convert it, and
// leaves it to the next that can.
func TestConversionIsChargedBeforeItRuns(t *testing.T) {
	measure := endorsement.MeasuresAllocations(t)
	interest := &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc"}}}
	// The first conversion of the process also initializes the message types it uses.
	policy, _ := anyOfOrgs(1)
	_, provider := newChannelPolicyAnalyzer(policy)
	require.NotNil(t, lookup(provider))
	for _, orgs := range []int{1, 5, 15, 50, 100} {
		policy, first := anyOfOrgs(orgs)
		_, provider := newChannelPolicyAnalyzer(policy)

		// The first lookup converts the policy, the second does not.
		lookupCosts := func() (allocated, charged uint64) {
			allocated = allocatedBy(func() {
				_, err := provider.MetadataWithin(nil, func(_, bytes int) error { charged += 256 * uint64(bytes); return nil }, "mychannel", "cc")
				require.NoError(t, err)
			})
			return allocated, charged
		}
		coldAllocated, coldCharged := lookupCosts()
		require.EqualValues(t, 2, first.reads.Load())
		allocated, charged := lookupCosts()
		require.EqualValues(t, 2, first.reads.Load())
		require.Less(t, charged, coldCharged)
		if measure {
			t.Logf("%d organizations: the conversion allocates %d bytes and is charged %d units", orgs, coldAllocated-allocated, coldCharged-charged)
			require.LessOrEqual(t, 8*(coldAllocated-allocated), coldCharged-charged, "%d organizations", orgs)
		}

		// What a request has spent when the policy is sized, as the conversion is charged next.
		var spent uint64
		work := endorsement.NewWork(endorsement.RequestWorkLimit)
		policy, first = anyOfOrgs(orgs)
		first.onRead = func(read int64) {
			if read == 1 {
				spent = endorsement.SpentUnits(work)
			}
		}
		analyzer, _ := newChannelPolicyAnalyzer(policy)
		_, err := analyzer.PeersForEndorsementWithin(work, common.ChannelID("mychannel"), interest)
		require.NoError(t, err)

		policy, first = anyOfOrgs(orgs)
		analyzer, _ = newChannelPolicyAnalyzer(policy)
		_, err = analyzer.PeersForEndorsementWithin(endorsement.NewWork(spent+1), common.ChannelID("mychannel"), interest)
		require.ErrorContains(t, err, "work exceeds the limit")
		require.EqualValues(t, 1, first.reads.Load(), "the policy is sized, not converted")
		_, err = analyzer.PeersForEndorsement(common.ChannelID("mychannel"), interest)
		require.NoError(t, err)
	}
}

// signallingPolicy tells when a lookup resolves a reference.
type signallingPolicy struct {
	referencedPolicy
	resolved chan<- struct{}
}

func (s signallingPolicy) NewPolicy(channel, reference string) (policies.Policy, error) {
	s.resolved <- struct{}{}
	return s.referencedPolicy.NewPolicy(channel, reference)
}

// A collection whose policy is not converted, as the request cannot pay, fails the request for that reason.
func TestCollectionConversionIsCharged(t *testing.T) {
	policy, first := anyOfOrgs(100)
	provider := collectionsProvider([]string{"col"}, nil, true)
	provider.ChannelPolicyReferenceProvider = referencedPolicy{asManaged(policy)}
	analyzer := endorsement.NewEndorsementAnalyzer(newMembers(1, "cc"), ccsupport.NewDiscoverySupport(), mspEvaluator{}, provider)
	interest := &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc", CollectionNames: []string{"col"}, NoPrivateReads: true}}}
	_, err := analyzer.PeersForEndorsementWithin(endorsement.NewWork(10_000_000), common.ChannelID("mychannel"), interest)
	require.ErrorContains(t, err, "work exceeds the limit")
	require.EqualValues(t, 1, first.reads.Load())
	_, err = analyzer.PeersForEndorsement(common.ChannelID("mychannel"), interest)
	require.NoError(t, err)
}

// A request that waits for the conversion of another stops when it is cancelled. The request that converts completes
// the conversion even if it is cancelled, and the others get the result.
func TestCancelledRequestsLeaveAConversion(t *testing.T) {
	policy, first := anyOfOrgs(3)
	converting, release := make(chan struct{}), make(chan struct{})
	first.onRead = func(read int64) {
		if read == 2 {
			close(converting)
			<-release
		}
	}
	analyzer, provider := newChannelPolicyAnalyzer(policy)
	// A lookup resolves the reference after its last charge before it converts the policy or waits.
	resolved := make(chan struct{}, 4)
	provider.ChannelPolicyReferenceProvider = signallingPolicy{referencedPolicy{asManaged(policy)}, resolved}
	request := func(done <-chan struct{}) <-chan error {
		res := make(chan error, 1)
		go func() {
			work := endorsement.NewWork(endorsement.RequestWorkLimit)
			work.StopOn(done)
			_, err := analyzer.PeersForEndorsementWithin(work, common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc"}}})
			res <- err
		}()
		return res
	}
	ownerDone, waiterDone := make(chan struct{}), make(chan struct{})
	owner := request(ownerDone)
	<-resolved
	<-converting
	cancelled, patient := request(waiterDone), request(nil)
	<-resolved
	<-resolved
	close(waiterDone)
	select {
	case err := <-cancelled:
		require.EqualError(t, err, "work stopped: the request was cancelled")
	case <-time.After(time.Minute):
		t.Fatal("a cancelled request waits for the conversion")
	}
	close(ownerDone)
	close(release)
	require.EqualError(t, <-owner, "work stopped: the request was cancelled")
	require.NoError(t, <-patient)
	require.NoError(t, <-request(nil))
	require.EqualValues(t, 1, first.reads.Load()/2, "the policy is converted once")
}

// A channel's policy that chaincodes refer to is converted once, until the channel's config replaces it,
// however many lookups and requests need it.
func TestChannelPolicyIsConvertedOnce(t *testing.T) {
	policy, first := anyOfOrgs(100)
	analyzer, provider := newChannelPolicyAnalyzer(policy)

	// Each call names an implicit collection of its own, so each is a lookup of its own.
	calls := make([]*peer.ChaincodeCall, 100)
	for i := range calls {
		calls[i] = &peer.ChaincodeCall{Name: "cc", CollectionNames: []string{fmt.Sprintf("_implicit_org_Org%dMSP", i+1)}, NoPrivateReads: true}
	}
	for range 2 {
		_, err := analyzer.PeersForEndorsement(common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: calls})
		require.NoError(t, err)
	}
	require.EqualValues(t, 2, first.reads.Load())

	// A config update replaces the policy, which is converted again.
	provider.ChannelPolicyReferenceProvider = referencedPolicy{asManaged(&policies.ImplicitMetaPolicy{Threshold: 1, SubPolicies: policy.SubPolicies})}
	_, err := analyzer.PeersForEndorsement(common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: calls[:1]})
	require.NoError(t, err)
	require.EqualValues(t, 4, first.reads.Load())
}

// countingMembers counts what gossip is asked.
type countingMembers struct {
	*members
	identities, channels, alive int
}

func (m *countingMembers) IdentityInfo() api.PeerIdentitySet {
	m.identities++
	return m.members.IdentityInfo()
}

func (m *countingMembers) PeersOfChannel(channel common.ChannelID) gdisc.Members {
	m.channels++
	return m.members.PeersOfChannel(channel)
}

func (m *countingMembers) Peers() gdisc.Members {
	m.alive++
	return m.members.Peers()
}

// The interests and peer queries of a request share what gossip tells it about the peers.
func TestWorkFetchesTheViewsOfGossipOnce(t *testing.T) {
	gossip := &countingMembers{members: newMembers(100, "cc")}
	provider := lifecycle.NewMetadataProvider(chaincodeInfo{info: &lifecycle.LocalChaincodeInfo{Definition: &lifecycle.ChaincodeDefinition{
		Sequence: 1,
		ValidationInfo: &lb.ChaincodeValidationInfo{ValidationParameter: protoutil.MarshalOrPanic(&peer.ApplicationPolicy{
			Type: &peer.ApplicationPolicy_SignaturePolicy{SignaturePolicy: policydsl.SignedByAnyMember([]string{"Org1MSP"})},
		})},
	}}}, nil, nil)
	analyzer := endorsement.NewEndorsementAnalyzer(gossip, ccsupport.NewDiscoverySupport(), mspEvaluator{}, provider)

	work := endorsement.NewWork(endorsement.RequestWorkLimit)
	interest := &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc"}}}
	for range 10 {
		_, err := analyzer.PeersForEndorsementWithin(work, common.ChannelID("mychannel"), interest)
		require.NoError(t, err)
		_, err = analyzer.PeersAuthorizedByCriteriaWithin(work, common.ChannelID("mychannel"), interest)
		require.NoError(t, err)
	}
	require.Equal(t, []int{1, 1, 1}, []int{gossip.alive, gossip.identities, gossip.channels})
}

// An interest whose layouts are all dropped, as no peer has its chaincode, returns no descriptor and takes
// nothing of the response.
func TestDroppedLayoutsTakeNoResponse(t *testing.T) {
	analyzer, _ := newLifecycleAnalyzerOf(15, "cc2")
	interest := func(cc string) *peer.ChaincodeInterest {
		return &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: cc}}}
	}
	desc, err := analyzer.PeersForEndorsement(common.ChannelID("mychannel"), interest("cc2"))
	require.NoError(t, err)
	size := uint64(proto.Size(desc))

	// Room for one descriptor, not for one and the layouts of another.
	work := endorsement.NewWork(endorsement.RequestWorkLimit)
	work.LimitResponse(size + size/2)
	_, err = analyzer.PeersForEndorsementWithin(work, common.ChannelID("mychannel"), interest("cc"))
	require.ErrorContains(t, err, "required chaincodes are not installed on sufficient peers")
	_, err = analyzer.PeersForEndorsementWithin(work, common.ChannelID("mychannel"), interest("cc2"))
	require.NoError(t, err)
}

// hookedEvaluator counts its checks and calls onCheck at each.
type hookedEvaluator struct {
	mspEvaluator
	checks  int
	onCheck func()
}

func (e *hookedEvaluator) SatisfiesPrincipal(channel string, identity []byte, principal *msp.MSPPrincipal) error {
	e.checks++
	if e.onCheck != nil {
		e.onCheck()
	}
	return e.mspEvaluator.SatisfiesPrincipal(channel, identity, principal)
}

// distinctPrincipal returns a member principal of the organization, told apart from others of it by an unknown field.
func distinctPrincipal(mspID string, i int) *msp.MSPPrincipal {
	principal := protoutil.MarshalOrPanic(&msp.MSPRole{MspIdentifier: mspID, Role: msp.MSPRole_MEMBER})
	principal = protowire.AppendVarint(protowire.AppendTag(principal, 99, protowire.VarintType), uint64(i))
	return &msp.MSPPrincipal{PrincipalClassification: msp.MSPPrincipal_ROLE, Principal: principal}
}

// lineCounter counts the lines written to it that contain a text.
type lineCounter struct {
	mutex sync.Mutex
	text  []byte
	lines int
}

func (c *lineCounter) Write(p []byte) (int, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.lines += bytes.Count(p, c.text)
	return len(p), nil
}

// Once a check of a peer against a principal fails for the budget, no other pair of them is visited. At debug
// level the analyzer logs each pair it visits.
func TestFailedCheckEndsTheGraph(t *testing.T) {
	const groups, peers = 200, 50
	keyPolicy := &cb.SignaturePolicyEnvelope{}
	var rules []*cb.SignaturePolicy
	for i := range groups {
		keyPolicy.Identities = append(keyPolicy.Identities, distinctPrincipal("NoSuchMSP", i))
		rules = append(rules, policydsl.SignedBy(int32(i)))
	}
	keyPolicy.Rule = policydsl.NOutOf(groups, rules)
	interest := &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc", DisregardNamespacePolicy: true, KeyPolicies: []*cb.SignaturePolicyEnvelope{keyPolicy}}}}
	provider := lifecycle.NewMetadataProvider(chaincodeInfo{info: &lifecycle.LocalChaincodeInfo{Definition: &lifecycle.ChaincodeDefinition{
		Sequence: 1,
		ValidationInfo: &lb.ChaincodeValidationInfo{ValidationParameter: protoutil.MarshalOrPanic(&peer.ApplicationPolicy{
			Type: &peer.ApplicationPolicy_SignaturePolicy{SignaturePolicy: policydsl.SignedByAnyMember([]string{"Org1MSP"})},
		})},
	}}}, nil, nil)

	spec := flogging.Global.Spec()
	defer flogging.ActivateSpec(spec)
	flogging.ActivateSpec("discovery.endorsement=debug")

	// run returns the pairs that were checked, and those that were visited.
	run := func(t *testing.T, limit uint64, cancelAt int) (int, int) {
		visits := &lineCounter{text: []byte("Peer ")}
		defer flogging.SetWriter(flogging.SetWriter(visits))
		done := make(chan struct{})
		evaluator := &hookedEvaluator{}
		evaluator.onCheck = func() {
			if evaluator.checks == cancelAt {
				close(done)
			}
		}
		analyzer := endorsement.NewEndorsementAnalyzer(newMembers(peers, "cc"), ccsupport.NewDiscoverySupport(), evaluator, provider)
		work := endorsement.NewWork(limit)
		work.StopOn(done)
		_, err := analyzer.PeersForEndorsementWithin(work, common.ChannelID("mychannel"), interest)
		require.ErrorContains(t, err, "work ")
		return evaluator.checks, visits.lines
	}

	t.Run("cancelled at the first check", func(t *testing.T) {
		checks, visits := run(t, endorsement.RequestWorkLimit, 1)
		require.Equal(t, 1, checks)
		require.LessOrEqual(t, visits, 1)
	})
	t.Run("budget exhausted", func(t *testing.T) {
		// A check takes 1<<17 units, so the budget pays for some of the 10,000 pairs.
		checks, visits := run(t, 1<<30, 0)
		require.Positive(t, checks)
		require.Less(t, checks, groups*peers)
		require.LessOrEqual(t, visits, checks)
	})
}

// newSizedAnalyzer returns an analyzer for chaincode cc over the peers, and the number of bytes that the
// response counts for a descriptor.
func newSizedAnalyzer(gossip *members) func(limit uint64, keyPolicy *cb.SignaturePolicyEnvelope) (*discprotos.EndorsementDescriptor, uint64, error) {
	provider := lifecycle.NewMetadataProvider(chaincodeInfo{info: &lifecycle.LocalChaincodeInfo{Definition: &lifecycle.ChaincodeDefinition{
		Sequence: 1,
		ValidationInfo: &lb.ChaincodeValidationInfo{ValidationParameter: protoutil.MarshalOrPanic(&peer.ApplicationPolicy{
			Type: &peer.ApplicationPolicy_SignaturePolicy{SignaturePolicy: policydsl.SignedByAnyMember([]string{"Org1MSP"})},
		})},
	}}}, nil, nil)
	analyzer := endorsement.NewEndorsementAnalyzer(gossip, ccsupport.NewDiscoverySupport(), mspEvaluator{}, provider)
	return func(limit uint64, keyPolicy *cb.SignaturePolicyEnvelope) (*discprotos.EndorsementDescriptor, uint64, error) {
		work := endorsement.NewWork(endorsement.RequestWorkLimit)
		work.LimitResponse(limit)
		desc, err := analyzer.PeersForEndorsementWithin(work, common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{
			Name: "cc", DisregardNamespacePolicy: true, KeyPolicies: []*cb.SignaturePolicyEnvelope{keyPolicy},
		}}})
		return desc, work.ResponseMark(), err
	}
}

func (m *members) add(mspID string, envelope, identity int, chaincodes ...string) {
	pkiID := common.PKIidType(fmt.Sprintf("peer%d", len(m.peers)))
	var installed []*gossipprotos.Chaincode
	for _, cc := range chaincodes {
		installed = append(installed, &gossipprotos.Chaincode{Name: cc, Version: "1"})
	}
	m.peers = append(m.peers, gdisc.NetworkMember{
		PKIid: pkiID, Endpoint: string(pkiID), Envelope: &gossipprotos.Envelope{Payload: make([]byte, envelope)},
		Properties: &gossipprotos.Properties{Chaincodes: installed},
	})
	m.ids = append(m.ids, api.PeerIdentityInfo{
		PKIId: pkiID, Organization: api.OrgIdentityType(mspID),
		Identity: protoutil.MarshalOrPanic(&msp.SerializedIdentity{Mspid: mspID, IdBytes: make([]byte, identity)}),
	})
}

// Alternatives of a policy that no peers can satisfy take nothing of the response, even if some of their
// groups have many peers.
func TestUnsatisfiedAlternativesTakeNoResponse(t *testing.T) {
	gossip := &members{}
	for range 30 {
		gossip.add("Org1MSP", 4096, 100, "cc")
	}
	gossip.add("Org2MSP", 4096, 100, "cc")
	keyPolicy := &cb.SignaturePolicyEnvelope{Identities: []*msp.MSPPrincipal{distinctPrincipal("Org2MSP", 0)}}
	alternatives := []*cb.SignaturePolicy{policydsl.SignedBy(0)}
	for i := range int32(60) {
		keyPolicy.Identities = append(keyPolicy.Identities, distinctPrincipal("Org1MSP", int(i)), distinctPrincipal("NoSuchMSP", int(i)))
		alternatives = append(alternatives, policydsl.NOutOf(2, []*cb.SignaturePolicy{policydsl.SignedBy(2*i + 1), policydsl.SignedBy(2*i + 2)}))
	}
	keyPolicy.Rule = policydsl.NOutOf(1, alternatives)

	desc, _, err := newSizedAnalyzer(gossip)(64<<10, keyPolicy)
	require.NoError(t, err)
	require.Len(t, desc.GetLayouts(), 1)
	require.Len(t, desc.GetEndorsersByGroups(), 1)
}

// The response counts the size of a descriptor exactly, whichever of its groups and peers are listed, and
// nothing for an interest that has none.
func TestResponseCountsTheEncodedDescriptor(t *testing.T) {
	const seed = 1
	random := rand.New(rand.NewPCG(seed, seed))
	var described, failed int
	for round := range 400 {
		gossip := &members{}
		for range 1 + random.IntN(12) {
			var chaincodes []string
			if random.IntN(3) > 0 {
				chaincodes = []string{"cc"}
			}
			// Sizes on both sides of those whose length takes another byte.
			size := []int{0, 1, 120, 130, 16370, 16390, 100000}[random.IntN(7)]
			gossip.add(fmt.Sprintf("Org%dMSP", 1+random.IntN(5)), size, random.IntN(300), chaincodes...)
		}
		keyPolicy := &cb.SignaturePolicyEnvelope{}
		for i := range 1 + random.IntN(20) {
			// Org6MSP has no peers.
			keyPolicy.Identities = append(keyPolicy.Identities, distinctPrincipal(fmt.Sprintf("Org%dMSP", 1+random.IntN(6)), i))
		}
		var alternatives []*cb.SignaturePolicy
		for range 1 + random.IntN(6) {
			var signers []*cb.SignaturePolicy
			for range 1 + random.IntN(3) {
				signers = append(signers, policydsl.SignedBy(int32(random.IntN(len(keyPolicy.GetIdentities())))))
			}
			alternatives = append(alternatives, policydsl.NOutOf(int32(1+random.IntN(len(signers))), signers))
		}
		keyPolicy.Rule = policydsl.NOutOf(1, alternatives)

		describe := newSizedAnalyzer(gossip)
		desc, counted, err := describe(1<<30, keyPolicy)
		if err != nil {
			failed++
			require.Zero(t, counted, "round %d: %v", round, err)
			continue
		}
		described++
		// The descriptor is a field of the result.
		result := &discprotos.ChaincodeQueryResult{Content: []*discprotos.EndorsementDescriptor{desc}}
		require.EqualValues(t, proto.Size(result), counted, "round %d of seed %d", round, seed)

		listed := make(map[string]struct{})
		for _, layout := range desc.GetLayouts() {
			for group := range layout.GetQuantitiesByGroup() {
				listed[group] = struct{}{}
			}
		}
		require.Len(t, desc.GetEndorsersByGroups(), len(listed))
		for group := range listed {
			require.NotEmpty(t, desc.GetEndorsersByGroups()[group].GetPeers())
		}
	}
	require.Greater(t, described, 100)
	require.Greater(t, failed, 20)
}

// fixedConversion is a policy of a channel that converts to the envelope.
type fixedConversion struct {
	policies.Policy
	envelope *cb.SignaturePolicyEnvelope
}

func (f *fixedConversion) Convert() (*cb.SignaturePolicyEnvelope, error) { return f.envelope, nil }

// lookup returns the metadata of chaincode cc, whatever it charges.
func lookup(provider *lifecycle.MetadataProvider, collections ...string) *chaincode.Metadata {
	md, _ := provider.MetadataWithin(nil, func(_, _ int) error { return nil }, "mychannel", "cc", collections...)
	return md
}

// allocatedBy returns the bytes that do allocates, which only the process of a test that measures them may assert.
func allocatedBy(do func()) uint64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	do()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// collectionsProvider returns the lifecycle provider for chaincode cc with a collection of each name, whose
// endorsement policy is the envelope, or the policy of the channel that converts to it.
func collectionsProvider(names []string, envelope *cb.SignaturePolicyEnvelope, ofChannel bool) *lifecycle.MetadataProvider {
	policy := &peer.ApplicationPolicy{Type: &peer.ApplicationPolicy_SignaturePolicy{SignaturePolicy: envelope}}
	if ofChannel {
		policy = &peer.ApplicationPolicy{Type: &peer.ApplicationPolicy_ChannelConfigPolicyReference{ChannelConfigPolicyReference: "/Channel/Application/Endorsement"}}
	}
	var configs []*peer.CollectionConfig
	for _, name := range names {
		configs = append(configs, &peer.CollectionConfig{Payload: &peer.CollectionConfig_StaticCollectionConfig{
			StaticCollectionConfig: &peer.StaticCollectionConfig{Name: name, EndorsementPolicy: policy},
		}})
	}
	provider := lifecycle.NewMetadataProvider(chaincodeInfo{info: &lifecycle.LocalChaincodeInfo{Definition: &lifecycle.ChaincodeDefinition{
		Sequence: 1, Collections: &peer.CollectionConfigPackage{Config: configs},
		ValidationInfo: &lb.ChaincodeValidationInfo{ValidationParameter: protoutil.MarshalOrPanic(&peer.ApplicationPolicy{
			Type: &peer.ApplicationPolicy_SignaturePolicy{SignaturePolicy: policydsl.SignedByAnyMember([]string{"Org1MSP"})},
		})},
	}}}, nil, nil)
	provider.ChannelPolicyReferenceProvider = referencedPolicy{&fixedConversion{envelope: envelope}}
	return provider
}

func largePolicy(size int) *cb.SignaturePolicyEnvelope {
	policy := policydsl.SignedByAnyMember([]string{"Org1MSP"})
	policy.Identities[0].Principal = protowire.AppendBytes(protowire.AppendTag(policy.GetIdentities()[0].GetPrincipal(), 99, protowire.BytesType), make([]byte, size))
	return policy
}

// A lookup allocates no more than it is charged for, whether the budget refuses it or not: collections that refer
// to a policy of the channel share its encoding, and explicit policies are charged before they are encoded.
func TestCollectionPoliciesAreCharged(t *testing.T) {
	measure := endorsement.MeasuresAllocations(t)
	names := make([]string, 2000)
	for i := range names {
		names[i] = fmt.Sprintf("col%d", i)
	}
	for _, test := range []struct {
		name      string
		size      int
		ofChannel bool
		limit     uint64
		refused   bool
	}{
		{"channel policy", 128 << 10, true, endorsement.RequestWorkLimit, false},
		{"explicit policies", 10 << 10, false, endorsement.RequestWorkLimit, false},
		{"explicit policies past the limit", 10 << 10, false, 20_000_000, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := &recordingMetadata{MetadataProvider: collectionsProvider(names, largePolicy(test.size), test.ofChannel)}
			analyzer := endorsement.NewEndorsementAnalyzer(newMembers(1, "cc"), ccsupport.NewDiscoverySupport(), mspEvaluator{}, provider)
			work := endorsement.NewWork(test.limit)
			var err error
			allocated := allocatedBy(func() {
				_, err = analyzer.PeersForEndorsementWithin(work, common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{
					Name: "cc", CollectionNames: names, NoPrivateReads: true,
				}}})
			})
			if test.refused {
				require.ErrorContains(t, err, "work exceeds the limit")
			} else {
				require.NoError(t, err)
			}
			require.Len(t, provider.collections, 1)
			if measure {
				require.LessOrEqual(t, allocated, endorsement.SpentUnits(work)/8)
			}
		})
	}
}

// An explicit collection policy is encoded once, not copied or decoded on the way.
func TestExplicitCollectionPolicyIsEncodedOnce(t *testing.T) {
	measure := endorsement.MeasuresAllocations(t)
	const size = 4 << 20
	provider := collectionsProvider([]string{"col"}, largePolicy(size), false)
	if allocated := allocatedBy(func() { require.NotNil(t, lookup(provider, "col")) }); measure {
		require.Less(t, allocated, uint64(size+size/2))
	}
}

// lsccState is the state of lscc, which counts its reads.
type lsccState struct {
	values map[string][]byte
	reads  int
}

func (s *lsccState) NewQuery() (cclifecycle.Query, error) { return s, nil }
func (*lsccState) Done()                                  {}

func (s *lsccState) GetState(_ string, key string) ([]byte, error) {
	s.reads++
	return s.values[key], nil
}

type noChaincodes struct{}

func (noChaincodes) ChaincodeInfo(_, _ string) (*lifecycle.LocalChaincodeInfo, error) {
	return nil, errors.New("not defined")
}

func (noChaincodes) Enumerate() ([]chaincode.InstalledChaincode, error) { return nil, nil }

// newLsccAnalyzer returns an analyzer over the state of lscc in each channel, and peers of Org1MSP and Org2MSP.
func newLsccAnalyzer(t *testing.T, channels map[string]*lsccState) lifecycleAnalyzer {
	manager, err := cclifecycle.NewMetadataManager(noChaincodes{})
	require.NoError(t, err)
	for channel, state := range channels {
		_, err = manager.NewChannelSubscription(channel, state)
		require.NoError(t, err)
		state.reads = 0
	}
	provider := lifecycle.NewMetadataProvider(noChaincodes{}, manager, nil)
	return endorsement.NewEndorsementAnalyzer(newMembers(2, "cc"), ccsupport.NewDiscoverySupport(), mspEvaluator{}, provider)
}

// newLsccState returns the state of chaincode cc with the policy, and collection col whose members the envelope names.
func newLsccState(policy, members *cb.SignaturePolicyEnvelope) *lsccState {
	return &lsccState{values: map[string][]byte{
		"cc": protoutil.MarshalOrPanic(&ccprovider.ChaincodeData{Name: "cc", Version: "1", Policy: protoutil.MarshalOrPanic(policy)}),
		privdata.BuildCollectionKVSKey("cc"): protoutil.MarshalOrPanic(&peer.CollectionConfigPackage{Config: []*peer.CollectionConfig{{
			Payload: &peer.CollectionConfig_StaticCollectionConfig{StaticCollectionConfig: &peer.StaticCollectionConfig{
				Name: "col", MemberOrgsPolicy: &peer.CollectionPolicyConfig{Payload: &peer.CollectionPolicyConfig_SignaturePolicy{SignaturePolicy: members}},
			}},
		}}}),
	}}
}

// A request reads the definition of a chaincode of lscc once, however many sets of collections its calls name, and
// is charged for the bytes of its collection configs.
func TestLegacyDefinitionIsReadOncePerRequest(t *testing.T) {
	const lookups = 1000
	spent := func(t *testing.T, size int) uint64 {
		state := newLsccState(policydsl.SignedByAnyMember([]string{"Org1MSP"}), largePolicy(size))
		analyzer := newLsccAnalyzer(t, map[string]*lsccState{"mychannel": state})
		calls := make([]*peer.ChaincodeCall, lookups)
		for i := range calls {
			calls[i] = &peer.ChaincodeCall{Name: "cc", CollectionNames: []string{fmt.Sprintf("x%d", i)}, NoPrivateReads: true}
		}

		work := endorsement.NewWork(endorsement.RequestWorkLimit)
		_, err := analyzer.PeersForEndorsementWithin(work, common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: calls})
		require.NoError(t, err)
		require.Equal(t, 2, state.reads, "the definition and its collections")
		res := endorsement.SpentUnits(work)

		// The other queries of the request need no more reads.
		calls[0] = &peer.ChaincodeCall{Name: "cc", CollectionNames: []string{"another"}, NoPrivateReads: true}
		_, err = analyzer.PeersAuthorizedByCriteriaWithin(work, common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: append(calls, &peer.ChaincodeCall{Name: "cc"})})
		require.NoError(t, err)
		require.Equal(t, 2, state.reads)

		// The state of lscc has more than definitions; what a lookup reads in vain is charged as well.
		before := endorsement.SpentUnits(work)
		_, err = analyzer.PeersForEndorsementWithin(work, common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: privdata.BuildCollectionKVSKey("cc")}}})
		require.ErrorContains(t, err, "No metadata was found")
		require.GreaterOrEqual(t, endorsement.SpentUnits(work)-before, uint64(8*size))
		return res
	}
	const size = 1 << 20
	require.GreaterOrEqual(t, spent(t, size)-spent(t, 0), uint64(8*size))
}

// A definition that was read without its collections is read again for a call that names one.
func TestLegacyCollectionsAreReadWhenNamed(t *testing.T) {
	state := newLsccState(policydsl.SignedByAnyMember([]string{"Org1MSP", "Org2MSP"}), policydsl.SignedByAnyMember([]string{"Org2MSP"}))
	analyzer := newLsccAnalyzer(t, map[string]*lsccState{"mychannel": state})
	peers, err := analyzer.PeersAuthorizedByCriteriaWithin(endorsement.NewWork(endorsement.RequestWorkLimit), common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{
		{Name: "cc"}, {Name: "cc", CollectionNames: []string{"col"}},
	}})
	require.NoError(t, err)
	require.Len(t, peers, 1, "only the peer of Org2MSP is a member of the collection")
	require.Equal(t, 3, state.reads, "the definition, and then the definition and its collections")
}

// The channels of a request may have different definitions of one chaincode of lscc.
func TestLegacyDefinitionsOfTwoChannels(t *testing.T) {
	members := policydsl.SignedByAnyMember([]string{"Org1MSP"})
	analyzer := newLsccAnalyzer(t, map[string]*lsccState{
		"any": newLsccState(policydsl.SignedByAnyMember([]string{"Org1MSP", "Org2MSP"}), members),
		"one": newLsccState(policydsl.SignedByAnyMember([]string{"Org1MSP"}), members),
	})
	work := endorsement.NewWork(endorsement.RequestWorkLimit)
	for channel, layouts := range map[string]int{"any": 2, "one": 1} {
		desc, err := analyzer.PeersForEndorsementWithin(work, common.ChannelID(channel), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc"}}})
		require.NoError(t, err)
		require.Len(t, desc.GetLayouts(), layouts, channel)
	}
}

// The charge of a conversion covers what it allocates for policies of policies too, and for those without any.
func TestNestedConversionIsCharged(t *testing.T) {
	measure := endorsement.MeasuresAllocations(t)
	empty := &policies.ImplicitMetaPolicy{Threshold: 1}
	for range 1000 {
		empty.SubPolicies = append(empty.SubPolicies, asManaged(&policies.ImplicitMetaPolicy{}))
	}
	ofOrgs, first := anyOfOrgs(100)
	for name, policy := range map[string]policies.Policy{"nested": &policies.ImplicitMetaPolicy{Threshold: 1, SubPolicies: []policies.Policy{asManaged(ofOrgs)}}, "empty": empty} {
		// The first conversion of the process also initializes the message types it uses.
		warm, _ := anyOfOrgs(1)
		_, provider := newChannelPolicyAnalyzer(warm)
		require.NotNil(t, lookup(provider))
		_, provider = newChannelPolicyAnalyzer(policy)
		var charged uint64
		allocated := allocatedBy(func() {
			_, err := provider.MetadataWithin(nil, func(_, bytes int) error { charged += 256 * uint64(bytes); return nil }, "mychannel", "cc")
			require.NoError(t, err)
		})
		if measure {
			// A lookup is charged 65,536 units besides its bytes.
			require.LessOrEqual(t, 8*allocated, charged+65536, name)
		}
	}
	require.EqualValues(t, 2, first.reads.Load())
}

// Channels keep a conversion each of the policies they give the same name.
func TestConversionsOfTwoChannels(t *testing.T) {
	policy, first := anyOfOrgs(1)
	other, second := anyOfOrgs(2)
	analyzer, provider := newChannelPolicyAnalyzer(policy)
	provider.ChannelPolicyReferenceProvider = policiesOfChannels{"a": asManaged(policy), "b": asManaged(other)}
	for range 3 {
		for channel, layouts := range map[string]int{"a": 1, "b": 2} {
			desc, err := analyzer.PeersForEndorsement(common.ChannelID(channel), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc"}}})
			require.NoError(t, err)
			require.Len(t, desc.GetLayouts(), layouts)
		}
	}
	require.EqualValues(t, 2, first.reads.Load())
	require.EqualValues(t, 2, second.reads.Load())
}

type policiesOfChannels map[string]policies.Policy

func (p policiesOfChannels) NewPolicy(channel, _ string) (policies.Policy, error) {
	return p[channel], nil
}

// Each peer is charged for the principals of the collections it is checked against.
func TestPrincipalsOfCollectionsAreCharged(t *testing.T) {
	const peers = 10
	spent := func(principals int) uint64 {
		// The first principal accepts every peer, so the others are not checked.
		members := policydsl.SignedByAnyMember([]string{"Org1MSP"})
		members.Identities = slices.Repeat(members.GetIdentities(), principals)
		provider := lifecycle.NewMetadataProvider(chaincodeInfo{info: &lifecycle.LocalChaincodeInfo{Definition: &lifecycle.ChaincodeDefinition{
			Sequence: 1,
			ValidationInfo: &lb.ChaincodeValidationInfo{ValidationParameter: protoutil.MarshalOrPanic(&peer.ApplicationPolicy{
				Type: &peer.ApplicationPolicy_SignaturePolicy{SignaturePolicy: policydsl.SignedByAnyMember([]string{"Org1MSP"})},
			})},
			Collections: &peer.CollectionConfigPackage{Config: []*peer.CollectionConfig{{Payload: &peer.CollectionConfig_StaticCollectionConfig{StaticCollectionConfig: &peer.StaticCollectionConfig{
				Name: "col", MemberOrgsPolicy: &peer.CollectionPolicyConfig{Payload: &peer.CollectionPolicyConfig_SignaturePolicy{SignaturePolicy: members}},
			}}}}},
		}}}, nil, nil)
		analyzer := endorsement.NewEndorsementAnalyzer(newMembers(peers, "cc"), ccsupport.NewDiscoverySupport(), acceptingEvaluator{}, provider)
		work := endorsement.NewWork(endorsement.RequestWorkLimit)
		_, err := analyzer.PeersAuthorizedByCriteriaWithin(work, common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc", CollectionNames: []string{"col"}}}})
		require.NoError(t, err)
		return endorsement.SpentUnits(work)
	}
	// 1024 units to collect a principal, and 16 for each peer.
	require.Equal(t, uint64(1000*(1024+16*peers)), spent(1001)-spent(1))
}

// acceptingEvaluator accepts every identity.
type acceptingEvaluator struct{}

func (acceptingEvaluator) SatisfiesPrincipal(string, []byte, *msp.MSPPrincipal) error { return nil }

// A small interest allocates at most an eighth of what it is charged, so a request of many is bounded by its work.
func TestRepeatedInterestsAreCharged(t *testing.T) {
	measure := endorsement.MeasuresAllocations(t)
	provider := collectionsProvider(nil, nil, false)
	analyzer := endorsement.NewEndorsementAnalyzer(newMembers(1, "cc"), ccsupport.NewDiscoverySupport(), mspEvaluator{}, provider)
	for _, cc := range []string{"cc", "missing"} {
		work := endorsement.NewWork(endorsement.RequestWorkLimit)
		interest := &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: cc}}}
		_, first := analyzer.PeersForEndorsementWithin(work, common.ChannelID("mychannel"), interest)
		before := endorsement.SpentUnits(work)
		allocated := allocatedBy(func() {
			for range 1000 {
				_, err := analyzer.PeersForEndorsementWithin(work, common.ChannelID("mychannel"), interest)
				require.Equal(t, first == nil, err == nil)
			}
		})
		if measure {
			require.LessOrEqual(t, 8*allocated, endorsement.SpentUnits(work)-before, "chaincode %s", cc)
		}
	}
}

// The chaincodes that a peer advertises are compared with those of the calls, not with the principals of collections.
func TestAdvertisedChaincodesAreChargedOnce(t *testing.T) {
	names := make([]string, 50)
	for i := range names {
		names[i] = fmt.Sprintf("_implicit_org_Org%dMSP", i+1)
	}
	spent := func(others int) uint64 {
		chaincodes := []string{"cc"}
		for i := range others {
			chaincodes = append(chaincodes, fmt.Sprintf("other%d", i))
		}
		provider := collectionsProvider(nil, nil, false)
		analyzer := endorsement.NewEndorsementAnalyzer(newMembers(10, chaincodes...), ccsupport.NewDiscoverySupport(), mspEvaluator{}, provider)
		work := endorsement.NewWork(endorsement.RequestWorkLimit)
		_, err := analyzer.PeersAuthorizedByCriteriaWithin(work, common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc", CollectionNames: names}}})
		require.NoError(t, err)
		return endorsement.SpentUnits(work)
	}
	require.Equal(t, uint64(10*1000*16), spent(1000)-spent(0))
}
