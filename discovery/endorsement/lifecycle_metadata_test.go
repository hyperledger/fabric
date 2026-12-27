/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package endorsement_test

import (
	"errors"
	"slices"
	"sync"
	"testing"

	gossipprotos "github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	lb "github.com/hyperledger/fabric-protos-go-apiv2/peer/lifecycle"
	"github.com/hyperledger/fabric/common/chaincode"
	"github.com/hyperledger/fabric/common/policydsl"
	"github.com/hyperledger/fabric/core/chaincode/lifecycle"
	"github.com/hyperledger/fabric/discovery/endorsement"
	ccsupport "github.com/hyperledger/fabric/discovery/support/chaincode"
	"github.com/hyperledger/fabric/gossip/api"
	"github.com/hyperledger/fabric/gossip/common"
	gdisc "github.com/hyperledger/fabric/gossip/discovery"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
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

func (r *recordingMetadata) Metadata(channel string, cc string, collections ...string) *chaincode.Metadata {
	r.mutex.Lock()
	r.collections = append(r.collections, collections)
	r.mutex.Unlock()
	return r.MetadataProvider.Metadata(channel, cc, collections...)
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
	analyzer := endorsement.NewEndorsementAnalyzer(gossip, ccsupport.NewDiscoverySupport(provider), mspEvaluator{}, provider)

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
