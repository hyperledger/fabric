/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package gossip

import (
	"fmt"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/common/metrics/disabled"
	"github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric/gossip/api"
	"github.com/hyperledger/fabric/gossip/metrics"
	"github.com/hyperledger/fabric/gossip/util"
	"github.com/stretchr/testify/require"
)

func TestIdentityPullBoundsDigestsPerResponder(t *testing.T) {
	port, gRPCServer, certs, secureDialOpts, _ := util.CreateGRPCLayer()
	conf := newTestGossipConfig(0, port, certs, 100)
	selfID := api.PeerIdentityType(conf.InternalEndpoint)
	// A response may then carry at most 100 identities the size of ours.
	conf.MaxRecvMsgSize = 100 * len(selfID)
	node := New(conf, gRPCServer.Server(), &orgCryptoService{}, &naiveCryptoService{}, selfID,
		secureDialOpts, metrics.NewGossipMetrics(&disabled.Provider{}), nil)
	go gRPCServer.Start()
	defer (&gossipGRPC{Node: node, grpc: gRPCServer}).Stop()

	remote := dialRawPeer(t, conf.InternalEndpoint, "remote-peer")
	remote.announce(t, node)

	var hello *gossip.GossipHello
	deadline := time.After(30 * time.Second)
	for hello == nil {
		select {
		case m := <-remote.in:
			if h := m.GetHello(); h.GetMsgType() == gossip.PullMsgType_IDENTITY_MSG {
				hello = h
			}
		case <-deadline:
			t.Fatal("no identity pull hello received")
		}
	}

	// One hello answered by 50 digest messages, each leading with an identity the node already
	// holds (its own) followed by 100 unknown ones.
	for msg := range 50 {
		digests := [][]byte{selfID}
		for i := range 100 {
			digests = append(digests, fmt.Appendf(nil, "identity-%d-%d", msg, i))
		}
		remote.send(t, &gossip.GossipMessage{
			Tag: gossip.GossipMessage_EMPTY,
			Content: &gossip.GossipMessage_DataDig{DataDig: &gossip.DataDigest{
				Nonce: hello.GetNonce(), MsgType: gossip.PullMsgType_IDENTITY_MSG, Digests: digests,
			}},
		})
	}

	deadline = time.After(30 * time.Second)
	for {
		select {
		case m := <-remote.in:
			if req := m.GetDataReq(); req != nil && req.GetNonce() == hello.GetNonce() {
				require.Len(t, req.GetDigests(), 100)
				require.NotContains(t, req.GetDigests(), []byte(selfID))
				return
			}
		case <-deadline:
			t.Fatal("no identity pull request received")
		}
	}
}
