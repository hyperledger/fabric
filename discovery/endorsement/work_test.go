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

	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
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

// A chaincode that is not found has no policies.
func TestNoPoliciesWithoutMetadata(t *testing.T) {
	fetcher := &metadataFetcher{}
	fetcher.On("Metadata").Return(nil)
	ea := &endorsementAnalyzer{chaincodeMetadataFetcher: fetcher}
	_, err := ea.computePrincipalSets(NewWork(RequestWorkLimit), common.ChannelID("mychannel"), &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc"}}})
	require.EqualError(t, err, "policy not found")
}

// Collections with one policy of the channel are charged for decoding it once, and each for hashing it.
func TestSharedCollectionPolicyIsChargedOnce(t *testing.T) {
	const size = 1000
	shared := make([]byte, size)
	require.Equal(t, uint64(policyByteWork*size+3*size), collectionPoliciesWork(map[string][]byte{"a": shared, "b": shared, "c": shared, "d": nil}))
	require.Equal(t, uint64(2*policyByteWork*size+2*size), collectionPoliciesWork(map[string][]byte{"a": shared, "b": make([]byte, size)}))
}
