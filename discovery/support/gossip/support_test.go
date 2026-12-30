/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package gossip_test

import (
	"fmt"
	"slices"
	"testing"

	gp "github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric/discovery/support/gossip"
	"github.com/hyperledger/fabric/discovery/support/gossip/mocks"
	"github.com/hyperledger/fabric/gossip/api"
	"github.com/hyperledger/fabric/gossip/common"
	"github.com/hyperledger/fabric/gossip/discovery"
	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func TestChannelExists(t *testing.T) {
	g := &mocks.Gossip{}
	sup := gossip.NewDiscoverySupport(g)
	require.False(t, sup.ChannelExists(""))
}

func TestPeers(t *testing.T) {
	g := &mocks.Gossip{}
	sup := gossip.NewDiscoverySupport(g)
	p1Envelope := &gp.Envelope{
		Payload: []byte{4, 5, 6},
		SecretEnvelope: &gp.SecretEnvelope{
			Payload: []byte{1, 2, 3},
		},
	}
	peers := []discovery.NetworkMember{
		{PKIid: common.PKIidType("p1"), Endpoint: "p1", Envelope: p1Envelope},
		{PKIid: common.PKIidType("p2")},
	}
	g.PeersReturnsOnCall(0, peers)
	g.SelfMembershipInfoReturnsOnCall(0, discovery.NetworkMember{PKIid: common.PKIidType("p0"), Endpoint: "p0"})
	p1ExpectedEnvelope := &gp.Envelope{
		Payload: []byte{4, 5, 6},
	}
	expected := discovery.Members{{PKIid: common.PKIidType("p1"), Endpoint: "p1", Envelope: p1ExpectedEnvelope}, {PKIid: common.PKIidType("p0"), Endpoint: "p0"}}
	actual := sup.Peers()
	require.Equal(t, expected, actual)
}

func TestPeersOfChannel(t *testing.T) {
	stateInfo := &gp.GossipMessage{
		Content: &gp.GossipMessage_StateInfo{
			StateInfo: &gp.StateInfo{
				PkiId: common.PKIidType("px"),
			},
		},
	}
	sMsg, _ := protoext.NoopSign(stateInfo)
	g := &mocks.Gossip{}
	g.SelfChannelInfoReturnsOnCall(0, nil)
	g.SelfChannelInfoReturnsOnCall(1, sMsg)
	g.PeersOfChannelReturnsOnCall(0, []discovery.NetworkMember{{PKIid: common.PKIidType("p1")}, {PKIid: common.PKIidType("p2")}})
	sup := gossip.NewDiscoverySupport(g)
	require.Empty(t, sup.PeersOfChannel(common.ChannelID("")))
	expected := discovery.Members{{PKIid: common.PKIidType("p1")}, {PKIid: common.PKIidType("p2")}, {PKIid: common.PKIidType("px"), Envelope: sMsg.Envelope}}
	require.Equal(t, expected, sup.PeersOfChannel(common.ChannelID("")))
}

// sized returns the envelope of a message with a payload of the given size.
func sized(bytes int) *gp.Envelope {
	return &gp.Envelope{Payload: make([]byte, bytes), Signature: make([]byte, 72)}
}

// signed returns the envelope of a message with a payload and a signature of the given sizes.
func signed(payload, signature int) *gp.Envelope {
	return &gp.Envelope{Payload: make([]byte, payload), Signature: make([]byte, signature)}
}

// Another peer that sends more than 64 KiB is left out, and the peers besides it are not, nor is the peer itself.
func TestOversizedPeersAreOmitted(t *testing.T) {
	const limit = 64 << 10
	// A signature counts as at least 139 bytes.
	const payloadLimit = limit - 139
	withMore := sized(1)
	withMore.SecretEnvelope = &gp.SecretEnvelope{Payload: make([]byte, limit+1)}
	withUnknown := sized(1)
	withUnknown.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 99, protowire.BytesType), make([]byte, limit+1)))
	members := []discovery.NetworkMember{
		{PKIid: common.PKIidType("small"), Endpoint: "small", Envelope: sized(100)},
		{PKIid: common.PKIidType("over"), Endpoint: "over", Envelope: sized(payloadLimit + 1)},
		{PKIid: common.PKIidType("limit"), Endpoint: "limit", Envelope: sized(payloadLimit)},
		{PKIid: common.PKIidType("signature over"), Endpoint: "signature over", Envelope: signed(1, limit)},
		{PKIid: common.PKIidType("signature limit"), Endpoint: "signature limit", Envelope: signed(1, limit-1)},
		{PKIid: common.PKIidType("both over"), Endpoint: "both over", Envelope: signed(limit/2, limit/2+1)},
		{PKIid: common.PKIidType("more"), Endpoint: "more", Envelope: withMore},
		{PKIid: common.PKIidType("unknown"), Endpoint: "unknown", Envelope: withUnknown},
		{PKIid: common.PKIidType("identity"), Endpoint: "identity", Envelope: sized(100)},
	}
	self := &protoext.SignedGossipMessage{Envelope: sized(limit + 1), GossipMessage: &gp.GossipMessage{Content: &gp.GossipMessage_StateInfo{StateInfo: &gp.StateInfo{PkiId: []byte("self")}}}}
	g := &mocks.Gossip{}
	g.SelfChannelInfoReturns(self)
	g.SelfMembershipInfoReturns(discovery.NetworkMember{PKIid: common.PKIidType("self"), Endpoint: "self", Envelope: sized(limit + 1)})
	g.PeersCalls(func() []discovery.NetworkMember { return slices.Clone(members) })
	g.PeersOfChannelCalls(func(common.ChannelID) []discovery.NetworkMember { return slices.Clone(members) })
	identities := api.PeerIdentitySet{
		{PKIId: []byte("limit"), Identity: make([]byte, limit)},
		{PKIId: []byte("identity"), Identity: make([]byte, limit+1)},
		{PKIId: []byte("self"), Identity: make([]byte, limit+1)},
	}
	g.IdentityInfoCalls(func() api.PeerIdentitySet { return slices.Clone(identities) })

	sup := gossip.NewDiscoverySupport(g)
	for _, peers := range []discovery.Members{sup.Peers(), sup.PeersOfChannel(common.ChannelID("mychannel"))} {
		var ids []string
		for _, p := range peers {
			ids = append(ids, string(p.PKIid))
			require.Equal(t, proto.Size(&gp.Envelope{Payload: p.GetPayload(), Signature: p.GetSignature()}), proto.Size(p.Envelope), "only the payload and the signature are returned")
		}
		require.Equal(t, []string{"small", "limit", "signature limit", "more", "unknown", "self"}, ids)
	}
	var ids []string
	for _, info := range sup.IdentityInfo() {
		ids = append(ids, string(info.PKIId))
	}
	require.Equal(t, []string{"limit", "self"}, ids)
}

// The limit is at least twice what the state info of a peer with 1000 chaincodes takes.
func TestStateInfoOfManyChaincodesFits(t *testing.T) {
	properties := &gp.Properties{LedgerHeight: 1 << 40}
	for i := range 1000 {
		properties.Chaincodes = append(properties.Chaincodes, &gp.Chaincode{Name: fmt.Sprintf("a-chaincode-name-%04d", i), Version: "1.0.0"})
	}
	hash := make([]byte, 32)
	msg, err := protoext.NoopSign(&gp.GossipMessage{Content: &gp.GossipMessage_StateInfo{StateInfo: &gp.StateInfo{
		PkiId: hash, Channel_MAC: hash, Timestamp: &gp.PeerTime{IncNum: 1 << 60, SeqNum: 1 << 60}, Properties: properties,
	}}})
	require.NoError(t, err)
	require.LessOrEqual(t, 2*(len(msg.GetPayload())+139), 64<<10)
}
