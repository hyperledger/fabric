/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package endorsement

import (
	"errors"
	"fmt"
	"runtime"
	"testing"

	"github.com/hyperledger/fabric-protos-go-apiv2/discovery"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/common/chaincode"
	"github.com/hyperledger/fabric/common/graph"
	"github.com/hyperledger/fabric/common/policies"
	"github.com/hyperledger/fabric/common/policies/inquire"
	"github.com/hyperledger/fabric/common/policydsl"
	"github.com/hyperledger/fabric/gossip/common"
	gossipdiscovery "github.com/hyperledger/fabric/gossip/discovery"
	"github.com/stretchr/testify/require"
)

// A visit of a call allocates at most an eighth of the units it charges, like the rest of the work.
func TestCallChargesWhatItAllocates(t *testing.T) {
	measure := MeasuresAllocations(t)
	names := make([]string, 2000000)
	for i := range names {
		names[i] = fmt.Sprintf("c%d", i)
	}
	for _, tc := range []struct {
		name  string
		names []string
	}{
		{name: "distinct names", names: names},
		{name: "repeated name", names: make([]string, 2000000)},
		{name: "no names"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := NewWork(RequestWorkLimit)
			call := &peer.ChaincodeCall{Name: "cc", CollectionNames: tc.names}
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			first, err := work.call("mychannel", call)
			require.NoError(t, err)
			again, err := work.call("mychannel", call)
			require.NoError(t, err)
			runtime.ReadMemStats(&after)
			require.Same(t, first, again)
			if allocated := after.TotalAlloc - before.TotalAlloc; measure {
				require.LessOrEqual(t, allocated*8, work.budget.Spent(), "allocated %d bytes, spent %d units", allocated, work.budget.Spent())
			}
		})
	}
}

// The graph of which peers satisfy which groups is charged for each edge before the edge is added, so a
// budget that runs out stops it at that edge.
func TestGraphChargesEachEdgeBeforeAddingIt(t *testing.T) {
	groups := principalGroupMapper{}
	for i := range 5 {
		groups[principalKey{principal: fmt.Sprintf("org%d", i)}] = fmt.Sprintf("G%d", i)
	}
	var members gossipdiscovery.Members
	for i := range 100 {
		members = append(members, gossipdiscovery.NetworkMember{PKIid: common.PKIidType(fmt.Sprintf("p%d", i))})
	}
	// Each peer satisfies one group, as a peer of one organization does.
	var checks int
	evaluator := func(member gossipdiscovery.NetworkMember, principal *msp.MSPPrincipal) (bool, error) {
		checks++
		var peer int
		_, _ = fmt.Sscanf(string(member.PKIid), "p%d", &peer)
		return string(principal.GetPrincipal()) == fmt.Sprintf("org%d", peer%5), nil
	}

	work := NewWork(RequestWorkLimit)
	graph, err := principalsToPeersGraph(work, principalAndPeerData{members: members, pGrps: groups}, evaluator)
	require.NoError(t, err)
	require.Len(t, graph.peerVertices, 100)
	require.Equal(t, uint64(100*groupWork), work.budget.Spent(), "100 edges, not 500 pairs")

	checks = 0
	work = NewWork(10*groupWork + groupWork/2)
	_, err = principalsToPeersGraph(work, principalAndPeerData{members: members, pGrps: groups}, evaluator)
	require.EqualError(t, err, fmt.Sprintf("work exceeds the limit of %d units", 10*groupWork+groupWork/2))
	require.Equal(t, uint64(10*groupWork), work.budget.Spent())
	require.Less(t, checks, 500, "the graph stops at the edge it cannot pay for")
}

// The graph stops at the first check that fails, rather than take the pair for one that is not an edge.
func TestGraphStopsAtAFailedCheck(t *testing.T) {
	groups := principalGroupMapper{}
	for i := range 2000 {
		groups[principalKey{principal: fmt.Sprintf("org%d", i)}] = fmt.Sprintf("G%d", i)
	}
	members := make(gossipdiscovery.Members, 1000)
	for i := range members {
		members[i].PKIid = common.PKIidType(fmt.Sprintf("p%d", i))
	}
	for failAt := range 3 {
		var checks int
		_, err := principalsToPeersGraph(NewWork(RequestWorkLimit), principalAndPeerData{members: members, pGrps: groups}, func(gossipdiscovery.NetworkMember, *msp.MSPPrincipal) (bool, error) {
			checks++
			if checks > failAt {
				return false, errors.New("cannot check")
			}
			return false, nil
		})
		require.EqualError(t, err, "cannot check")
		require.Equal(t, failAt+1, checks)
	}
}

// The steps that are paid for at once ask the budget between their parts whether to go on.
func TestPaidStepsStopWithTheBudget(t *testing.T) {
	graphOfOneGroup := &principalPeerGraph{principalVertices: map[string]*graph.Vertex{"G0": graph.NewVertex("G0", nil)}}
	layout := []*discovery.Layout{{}}
	// None of the inputs has anything to charge for.
	for name, step := range map[string]func(*Work) error{
		"filterMembers": func(w *Work) error {
			_, err := filterMembers(w.budget, make(gossipdiscovery.Members, 1), noopMemberFilter)
			return err
		},
		"distinct": func(w *Work) error {
			_, err := distinct([]string{"a", "b"}, w.budget)
			return err
		},
		"principalsFromCollectionConfig": func(w *Work) error {
			_, err := principalsFromCollectionConfig(buildCollectionConfig(map[string][]*msp.MSPPrincipal{"col": nil}), w.budget)
			return err
		},
		"toIdentityFilter": func(w *Work) error {
			_, _, err := principalSetsByCollectionName{"col": nil}.toIdentityFilter("mychannel", nil, "cc", []string{"col"}, w.budget)
			return err
		},
		"collectionPoliciesWork": func(w *Work) error {
			_, err := w.collectionPoliciesWork(map[string][]byte{"col": nil})
			return err
		},
		"toPrincipalSets": func(w *Work) error {
			_, err := toPrincipalSets(make(inquire.ComparablePrincipalSets, 1), w.budget)
			return err
		},
		"mapPrincipalsToGroups": func(w *Work) error {
			_, _, err := mapPrincipalsToGroups(w, make([]policies.PrincipalSet, 1))
			return err
		},
		"countEndorsers": func(w *Work) error {
			_, err := countEndorsers(w, graphOfOneGroup, nil)
			return err
		},
		"computeLayouts": func(w *Work) error {
			_, err := computeLayouts(w, make([]policies.PrincipalSet, 1), nil, nil)
			return err
		},
		"filterOutUnsatisfiedLayouts": func(w *Work) error {
			_, err := filterOutUnsatisfiedLayouts(w, nil, layout)
			return err
		},
		"descriptorSize": func(w *Work) error {
			_, _, err := descriptorSize(w, "cc", layout, nil)
			return err
		},
		"endorsersByGroup": func(w *Work) error {
			_, err := endorsersByGroup(w, graphOfOneGroup, nil, map[string]struct{}{"G0": {}})
			return err
		},
		"peers of a channel fetched before": func(w *Work) error {
			_, err := w.PeersOfChannel(common.ChannelID("mychannel"), nil)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			work := NewWork(RequestWorkLimit)
			done := make(chan struct{})
			work.StopOn(done)
			_, err := work.PeersOfChannel(common.ChannelID("mychannel"), func(common.ChannelID) gossipdiscovery.Members { return nil })
			require.NoError(t, err)
			require.NoError(t, step(work))
			close(done)
			require.EqualError(t, step(work), "work stopped: the request was cancelled")
		})
	}
}

// A chaincode that is not found has no policies.
func TestNoPoliciesWithoutMetadata(t *testing.T) {
	fetcher := &metadataFetcher{}
	fetcher.On("Metadata").Return(nil)
	ea := &endorsementAnalyzer{chaincodeMetadataFetcher: fetcher}
	_, err := ea.computePrincipalSets(NewWork(RequestWorkLimit), common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc"}}})
	require.EqualError(t, err, "policy not found")
}

// A lookup that finds the definition of lscc read by another still pays for its policy and its collection configs.
func TestKeptDefinitionIsCharged(t *testing.T) {
	const policySize, configs = 1000, 7
	fetcher := &metadataFetcher{}
	fetcher.On("Metadata").Return(&chaincode.Metadata{Name: "cc", Policy: make([]byte, policySize), CollectionsConfig: &peer.CollectionConfigPackage{
		Config: make([]*peer.CollectionConfig, configs),
	}}).Once()
	work := NewWork(RequestWorkLimit)
	for _, name := range []string{"a", "b"} {
		l, err := work.call("mychannel", &peer.ChaincodeCall{Name: "cc", CollectionNames: []string{name}})
		require.NoError(t, err)
		before, units := work.budget.Spent(), l.units
		_, err = work.metadata(l, fetcher, "mychannel", "cc")
		require.NoError(t, err)
		require.Equal(t, units+policyByteWork*policySize+configWork*configs, work.budget.Spent()-before)
	}
}

type policyFetcherFunc func(proceed func() error) ([]policies.InquireablePolicy, error)

func (f policyFetcherFunc) PoliciesByChaincode(proceed func() error, _ *chaincode.Metadata, _ ...string) ([]policies.InquireablePolicy, error) {
	return f(proceed)
}

// The policies of a lookup are charged before they are decoded and their keys after, and the work may stop between.
func TestPoliciesAreChargedBeforeTheyAreDecoded(t *testing.T) {
	policy := inquire.NewInquireableSignaturePolicy(policydsl.SignedByAnyMember([]string{"Org1MSP"}))
	newLookup := func() (*Work, *lookup, *metadataFetcher) {
		fetcher := &metadataFetcher{}
		fetcher.On("Metadata").Return(&chaincode.Metadata{Name: "cc", Policy: make([]byte, 1000)})
		work := NewWork(RequestWorkLimit)
		l, err := work.call("mychannel", &peer.ChaincodeCall{Name: "cc"})
		require.NoError(t, err)
		_, err = work.metadata(l, fetcher, "mychannel", "cc")
		require.NoError(t, err)
		return work, l, fetcher
	}

	work, l, fetcher := newLookup()
	before := work.budget.Spent()
	var beforeDecoding uint64
	decoded, err := work.policies(l, fetcher, policyFetcherFunc(func(func() error) ([]policies.InquireablePolicy, error) {
		beforeDecoding = work.budget.Spent()
		return []policies.InquireablePolicy{policy}, nil
	}), "mychannel", "cc")
	require.NoError(t, err)
	require.Len(t, decoded, 1)
	require.Equal(t, l.units, beforeDecoding-before)
	require.Equal(t, uint64(policyByteWork*len(decoded[0].key)), work.budget.Spent()-beforeDecoding)

	work, l, fetcher = newLookup()
	done := make(chan struct{})
	work.StopOn(done)
	_, err = work.policies(l, fetcher, policyFetcherFunc(func(proceed func() error) ([]policies.InquireablePolicy, error) {
		close(done)
		return nil, proceed()
	}), "mychannel", "cc")
	require.EqualError(t, err, "work stopped: the request was cancelled")
}

// The filter is charged for the principals of all the collections, and checks a peer against those of the named ones.
func TestCollectionFilterChargesPrincipals(t *testing.T) {
	principal := orgPrincipal("Org1MSP")
	fetcher := &metadataFetcher{}
	fetcher.On("Metadata").Return(&chaincode.Metadata{Name: "cc", CollectionsConfig: buildCollectionConfig(map[string][]*msp.MSPPrincipal{
		"named": {principal, principal, principal}, "other": {principal, principal},
	})})
	load := func(noPrivateReads bool) (principals int, spent uint64) {
		work := NewWork(RequestWorkLimit)
		res, err := loadMetadataAndFilters(metadataAndFilterContext{work: work, chainID: common.ChannelID("mychannel"), fetch: fetcher, interest: &peer.ChaincodeInterest{
			Chaincodes: []*peer.ChaincodeCall{{Name: "cc", CollectionNames: []string{"named"}, NoPrivateReads: noPrivateReads}},
		}})
		require.NoError(t, err)
		return res.principals, work.budget.Spent()
	}
	none, before := load(true)
	require.Zero(t, none)
	principals, spent := load(false)
	require.Equal(t, 3, principals)
	require.Equal(t, uint64(5*groupWork), spent-before)
}

// Collections with one policy of the channel are charged for decoding it once, and each for hashing it.
func TestSharedCollectionPolicyIsChargedOnce(t *testing.T) {
	const size = 1000
	shared := make([]byte, size)
	for units, policyByName := range map[uint64]map[string][]byte{
		policyByteWork*size + 3*size:   {"a": shared, "b": shared, "c": shared, "d": nil},
		2*policyByteWork*size + 2*size: {"a": shared, "b": make([]byte, size)},
	} {
		work, err := NewWork(RequestWorkLimit).collectionPoliciesWork(policyByName)
		require.NoError(t, err)
		require.Equal(t, units, work)
	}
}

// The lookups of a chaincode with different collections are one chaincode to look for among those of a peer.
func TestChaincodeOfManyLookupsIsFilteredOnce(t *testing.T) {
	fetcher := &metadataFetcher{}
	fetcher.On("Metadata").Return(&chaincode.Metadata{Name: "cc", Version: "1", CollectionPolicies: map[string][]byte{}})
	interest := &peer.ChaincodeInterest{}
	for _, name := range []string{"a", "b", "c"} {
		interest.Chaincodes = append(interest.Chaincodes, &peer.ChaincodeCall{Name: "cc", CollectionNames: []string{name}, NoPrivateReads: true})
	}
	res, err := loadMetadataAndFilters(metadataAndFilterContext{work: NewWork(RequestWorkLimit), chainID: common.ChannelID("mychannel"), fetch: fetcher, interest: interest})
	require.NoError(t, err)
	fetcher.AssertNumberOfCalls(t, "Metadata", 3)
	require.Len(t, res.md, 1)
}
