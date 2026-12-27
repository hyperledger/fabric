/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package gossip

import (
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"math"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/common/metrics/disabled"
	"github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric/gossip/api"
	"github.com/hyperledger/fabric/gossip/common"
	"github.com/hyperledger/fabric/gossip/metrics"
	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/hyperledger/fabric/gossip/util"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/proto"
)

func TestIdentityPullBoundsDigestsPerResponder(t *testing.T) {
	port, gRPCServer, certs, secureDialOpts, _ := util.CreateGRPCLayer()
	conf := newTestGossipConfig(0, port, certs, 100)
	selfID := api.PeerIdentityType(conf.InternalEndpoint)
	// Small enough that the bound is far below the 5000 unknown identities offered.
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
				require.Len(t, req.GetDigests(), node.maxIdentitiesPerResponse())
				require.NotContains(t, req.GetDigests(), []byte(selfID))
				return
			}
		case <-deadline:
			t.Fatal("no identity pull request received")
		}
	}
}

type sha256PKIidCryptoService struct {
	naiveCryptoService
}

func (*sha256PKIidCryptoService) GetPKIidOfCert(identity api.PeerIdentityType) common.PKIidType {
	digest := sha256.Sum256(identity)
	return digest[:]
}

// A response that carries as many identities as we request, each up to twice the size of ours
// and signed with the largest ECDSA signature, fits the message size limit.
func TestIdentityPullResponseFitsMessageSizeLimit(t *testing.T) {
	selfIdentity := make(api.PeerIdentityType, 840)
	for _, limits := range []struct{ recv, send int }{{64 << 10, 100 << 20}, {4 << 20, 100 << 20}, {100 << 20, 64 << 10}} {
		node := &Node{conf: &Config{MaxRecvMsgSize: limits.recv, MaxSendMsgSize: limits.send}, mcs: &sha256PKIidCryptoService{}, selfIdentity: selfIdentity}
		bound := node.maxIdentitiesPerResponse()
		limit := min(limits.recv, limits.send)
		item := &gossip.Envelope{
			Payload: protoutil.MarshalOrPanic(&gossip.GossipMessage{
				Tag: gossip.GossipMessage_EMPTY,
				Content: &gossip.GossipMessage_PeerIdentity{PeerIdentity: &gossip.PeerIdentity{
					Cert: make([]byte, 2*len(selfIdentity)), PkiId: make([]byte, 32),
				}},
			}),
			Signature: make([]byte, maxIdentitySignatureBytes),
		}
		response, err := protoext.NoopSign(&gossip.GossipMessage{
			Tag: gossip.GossipMessage_EMPTY,
			Content: &gossip.GossipMessage_DataUpdate{DataUpdate: &gossip.DataUpdate{
				MsgType: gossip.PullMsgType_IDENTITY_MSG, Nonce: math.MaxUint64, Data: slices.Repeat([]*gossip.Envelope{item}, bound),
			}},
		})
		require.NoError(t, err)
		require.LessOrEqual(t, proto.Size(response.Envelope), limit, "limit %d, bound %d", limit, bound)
		require.Greater(t, proto.Size(response.Envelope), limit/2, "limit %d, bound %d", limit, bound)
	}
}

// A cold join learns more identities than one response may carry: each round requests at
// most the bound, the responses pass the gRPC size limit, and every identity is learned.
func TestIdentityPullColdJoinWithinMessageSizeLimit(t *testing.T) {
	_, unusedServer, certs, secureDialOpts, _ := util.CreateGRPCLayer()
	unusedServer.Stop()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	conf := newTestGossipConfig(0, listener.Addr().(*net.TCPAddr).Port, certs, 100)
	// Short rounds that do not overlap, like the defaults (4s rounds, 1s + 2s waits).
	conf.PullInterval = 500 * time.Millisecond
	conf.DigestWaitTime, conf.RequestWaitTime, conf.ResponseWaitTime = 100*time.Millisecond, 100*time.Millisecond, 200*time.Millisecond
	selfID := api.PeerIdentityType(conf.InternalEndpoint)
	conf.MaxRecvMsgSize = 100 * len(selfID)
	server := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{*certs.TLSServerCert.Load().(*tls.Certificate)}, ClientAuth: tls.RequestClientCert})),
		grpc.MaxRecvMsgSize(conf.MaxRecvMsgSize),
	)
	node := New(conf, server, &orgCryptoService{}, &naiveCryptoService{}, selfID, secureDialOpts,
		metrics.NewGossipMetrics(&disabled.Provider{}), nil)
	go server.Serve(listener)
	defer node.Stop()
	defer server.Stop()

	bound := node.maxIdentitiesPerResponse()
	require.Less(t, bound, 10)
	var identities [][]byte
	for i := range 30 {
		identities = append(identities, fmt.Appendf(nil, "%-*s", len(selfID), fmt.Sprintf("identity-%d", i)))
	}
	remote := dialRawPeer(t, conf.InternalEndpoint, "remote-peer")
	remote.announce(t, node)

	known := func() int {
		n := 0
		for _, id := range identities {
			if _, err := node.idMapper.Get(common.PKIidType(id)); err == nil {
				n++
			}
		}
		return n
	}
	requests := 0
	deadline := time.After(60 * time.Second)
	for known() < len(identities) {
		select {
		case m := <-remote.in:
			if h := m.GetHello(); h.GetMsgType() == gossip.PullMsgType_IDENTITY_MSG {
				remote.send(t, &gossip.GossipMessage{Tag: gossip.GossipMessage_EMPTY, Content: &gossip.GossipMessage_DataDig{DataDig: &gossip.DataDigest{
					Nonce: h.GetNonce(), MsgType: gossip.PullMsgType_IDENTITY_MSG, Digests: identities,
				}}})
			}
			if req := m.GetDataReq(); req.GetMsgType() == gossip.PullMsgType_IDENTITY_MSG {
				requests++
				require.LessOrEqual(t, len(req.GetDigests()), bound)
				var items []*gossip.Envelope
				for _, id := range req.GetDigests() {
					item := &protoext.SignedGossipMessage{GossipMessage: &gossip.GossipMessage{
						Tag:     gossip.GossipMessage_EMPTY,
						Content: &gossip.GossipMessage_PeerIdentity{PeerIdentity: &gossip.PeerIdentity{Cert: id, PkiId: id}},
					}}
					_, err := item.Sign(copySigner)
					require.NoError(t, err)
					items = append(items, item.Envelope)
				}
				remote.send(t, &gossip.GossipMessage{Tag: gossip.GossipMessage_EMPTY, Content: &gossip.GossipMessage_DataUpdate{DataUpdate: &gossip.DataUpdate{
					Nonce: req.GetNonce(), MsgType: gossip.PullMsgType_IDENTITY_MSG, Data: items,
				}}})
			}
		case <-time.After(100 * time.Millisecond):
		case <-deadline:
			t.Fatalf("learned %d of %d identities in %d requests", known(), len(identities), requests)
		}
	}
	require.GreaterOrEqual(t, requests, (len(identities)+bound-1)/bound)
}
