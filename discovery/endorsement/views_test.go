/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package endorsement

import (
	"fmt"
	"runtime"
	"testing"

	gossipprotos "github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	gossipsupport "github.com/hyperledger/fabric/discovery/support/gossip"
	"github.com/hyperledger/fabric/gossip/api"
	"github.com/hyperledger/fabric/gossip/common"
	gossipdiscovery "github.com/hyperledger/fabric/gossip/discovery"
	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/stretchr/testify/require"
)

// copyingGossip builds each view anew, one peer after another, as gossip does.
type copyingGossip struct {
	members []gossipdiscovery.NetworkMember
	ids     api.PeerIdentitySet
	self    *protoext.SignedGossipMessage
}

func (g *copyingGossip) IdentityInfo() api.PeerIdentitySet {
	var ids api.PeerIdentitySet
	for _, id := range g.ids {
		ids = append(ids, api.PeerIdentityInfo{PKIId: id.PKIId, Identity: id.Identity, Organization: id.Organization})
	}
	return ids
}

func (g *copyingGossip) Peers() []gossipdiscovery.NetworkMember {
	var members []gossipdiscovery.NetworkMember
	for _, member := range g.members {
		members = append(members, gossipdiscovery.NetworkMember{PKIid: member.PKIid, Endpoint: member.Endpoint, Properties: member.Properties, Envelope: member.Envelope})
	}
	return members
}

func (g *copyingGossip) PeersOfChannel(common.ChannelID) []gossipdiscovery.NetworkMember {
	return g.Peers()
}

func (g *copyingGossip) SelfChannelInfo(common.ChannelID) *protoext.SignedGossipMessage {
	return g.self
}

func (g *copyingGossip) SelfMembershipInfo() gossipdiscovery.NetworkMember { return g.members[0] }

// The views of gossip, through the discovery support of gossip, allocate at most an eighth of the units
// they are charged.
func TestViewsChargeWhatGossipAllocates(t *testing.T) {
	measure := MeasuresAllocations(t)
	g := &copyingGossip{}
	for i := range 2000 {
		pkiID := common.PKIidType(fmt.Sprintf("pkiid-%026d", i))
		g.members = append(g.members, gossipdiscovery.NetworkMember{
			PKIid: pkiID, Endpoint: "peer0.org1.example.com:7051", Properties: &gossipprotos.Properties{},
			Envelope: &gossipprotos.Envelope{Payload: make([]byte, 200), Signature: make([]byte, 72), SecretEnvelope: &gossipprotos.SecretEnvelope{}},
		})
		g.ids = append(g.ids, api.PeerIdentityInfo{PKIId: pkiID, Identity: make([]byte, 900), Organization: api.OrgIdentityType("Org1MSP")})
	}
	g.self = &protoext.SignedGossipMessage{Envelope: &gossipprotos.Envelope{}, GossipMessage: &gossipprotos.GossipMessage{
		Content: &gossipprotos.GossipMessage_StateInfo{StateInfo: &gossipprotos.StateInfo{PkiId: g.members[0].PKIid}},
	}}
	support := gossipsupport.NewDiscoverySupport(g)
	for name, fetch := range map[string]func(*Work) error{
		"alive": func(w *Work) error { _, err := w.Alive(support.Peers); return err },
		"identities": func(w *Work) error {
			_, _, err := w.Identities(support.IdentityInfo)
			return err
		},
		"peers of a channel": func(w *Work) error {
			_, err := w.PeersOfChannel(common.ChannelID("mychannel"), support.PeersOfChannel)
			return err
		},
	} {
		work := NewWork(RequestWorkLimit)
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		require.NoError(t, fetch(work))
		runtime.ReadMemStats(&after)
		if allocated := after.TotalAlloc - before.TotalAlloc; measure {
			t.Logf("%s: %d bytes a peer", name, allocated/uint64(len(g.members)))
			require.LessOrEqual(t, allocated*8, work.budget.Spent(), "%s: allocated %d bytes, spent %d units", name, allocated, work.budget.Spent())
		}
	}
}
