/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package gossip

import (
	"testing"

	"github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestMembershipResponseWithNonAliveDeadEntry(t *testing.T) {
	node := newGossipInstanceCreateGRPC(0, 100)
	defer node.Stop()

	remote := dialRawPeer(t, node.conf.InternalEndpoint, "remote-peer")
	notAlive, err := proto.Marshal(&gossip.GossipMessage{
		Tag:     gossip.GossipMessage_EMPTY,
		Content: &gossip.GossipMessage_Empty{Empty: &gossip.Empty{}},
	})
	require.NoError(t, err)
	remote.send(t, &gossip.GossipMessage{
		Tag: gossip.GossipMessage_EMPTY,
		Content: &gossip.GossipMessage_MemRes{MemRes: &gossip.MembershipResponse{
			Dead: []*gossip.Envelope{{Payload: notAlive}},
		}},
	})

	// Discovery handles messages in order, so learning this alive message
	// proves the membership response above was consumed without killing it.
	remote.announce(t, node.Node)
	peers := node.Peers()
	require.Len(t, peers, 1)
	require.Equal(t, []byte("remote-peer"), []byte(peers[0].PKIid))
}
