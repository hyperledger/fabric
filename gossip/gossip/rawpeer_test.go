/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package gossip

import (
	"context"
	"crypto/tls"
	"testing"
	"time"

	"github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	cutil "github.com/hyperledger/fabric/common/util"
	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/hyperledger/fabric/gossip/util"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// rawPeer completes the real gossip handshake with its own TLS client
// certificate and identity, and then writes arbitrary envelopes to the stream.
type rawPeer struct {
	cc     *grpc.ClientConn
	stream grpc.BidiStreamingClient[gossip.Envelope, gossip.Envelope]
	id     []byte
	in     chan *gossip.GossipMessage
}

func copySigner(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil }

func dialRawPeer(t *testing.T, endpoint string, id string) *rawPeer {
	_, _, certs, _, dialOpts := util.CreateGRPCLayer()
	dialOpts = append(dialOpts, grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(100<<20)))
	cc, err := grpc.NewClient(endpoint, dialOpts...)
	require.NoError(t, err)
	t.Cleanup(func() { cc.Close() })
	stream, err := gossip.NewGossipClient(cc).GossipStream(context.Background())
	require.NoError(t, err)

	cert := certs.TLSClientCert.Load().(*tls.Certificate)
	connMsg := &protoext.SignedGossipMessage{GossipMessage: &gossip.GossipMessage{
		Tag: gossip.GossipMessage_EMPTY,
		Content: &gossip.GossipMessage_Conn{Conn: &gossip.ConnEstablish{
			PkiId:       []byte(id),
			Identity:    []byte(id),
			TlsCertHash: cutil.ComputeSHA256(cert.Certificate[0]),
		}},
	}}
	_, err = connMsg.Sign(copySigner)
	require.NoError(t, err)
	require.NoError(t, stream.Send(connMsg.Envelope))
	_, err = stream.Recv() // the remote ConnEstablish
	require.NoError(t, err)

	p := &rawPeer{cc: cc, stream: stream, id: []byte(id), in: make(chan *gossip.GossipMessage, 1024)}
	go func() {
		for {
			env, err := stream.Recv()
			if err != nil {
				return
			}
			m := &gossip.GossipMessage{}
			if proto.Unmarshal(env.GetPayload(), m) != nil {
				continue
			}
			select {
			case p.in <- m:
			default:
			}
		}
	}()
	return p
}

func (p *rawPeer) send(t *testing.T, m *gossip.GossipMessage) {
	sm, err := protoext.NoopSign(m)
	require.NoError(t, err)
	require.NoError(t, p.stream.Send(sm.Envelope))
}

func (p *rawPeer) signedAlive(t *testing.T) *protoext.SignedGossipMessage {
	sm := &protoext.SignedGossipMessage{GossipMessage: &gossip.GossipMessage{
		Tag: gossip.GossipMessage_EMPTY,
		Content: &gossip.GossipMessage_AliveMsg{AliveMsg: &gossip.AliveMessage{
			Membership: &gossip.Member{Endpoint: "127.0.0.1:1", PkiId: p.id},
			Timestamp:  &gossip.PeerTime{IncNum: uint64(time.Now().UnixNano()), SeqNum: 1},
		}},
	}}
	_, err := sm.Sign(copySigner)
	require.NoError(t, err)
	return sm
}

// announce makes the remote node learn this peer as an alive member.
func (p *rawPeer) announce(t *testing.T, node *Node) {
	require.NoError(t, p.stream.Send(p.signedAlive(t).Envelope))
	require.Eventually(t, func() bool { return isMemberOf(node, p.id) }, 30*time.Second, 10*time.Millisecond)
}

func isMemberOf(node *Node, pkiID []byte) bool {
	for _, m := range node.Peers() {
		if string(m.PKIid) == string(pkiID) {
			return true
		}
	}
	return false
}
