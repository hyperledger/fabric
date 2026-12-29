/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package gossip

import (
	"bytes"
	"context"
	"crypto/tls"
	"os"
	"os/exec"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	cutil "github.com/hyperledger/fabric/common/util"
	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/hyperledger/fabric/gossip/util"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

func TestNestedMembershipRequestIsCheapToReceive(t *testing.T) {
	measure := measuresAllocations(t)
	node := newGossipInstanceCreateGRPC(0, 100)
	defer node.Stop()
	remote := dialRawPeer(t, node.conf.InternalEndpoint, "remote-peer")

	// Each level wraps the previous request as the self information of the next.
	inner := &gossip.Envelope{}
	var m *gossip.GossipMessage
	for range 4000 {
		m = &gossip.GossipMessage{
			Tag:     gossip.GossipMessage_EMPTY,
			Content: &gossip.GossipMessage_MemReq{MemReq: &gossip.MembershipRequest{SelfInformation: inner}},
		}
		payload, err := proto.Marshal(m)
		require.NoError(t, err)
		inner = &gossip.Envelope{Payload: payload}
	}
	nested, err := protoext.NoopSign(m)
	require.NoError(t, err)
	wireSize := proto.Size(nested.Envelope)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	require.NoError(t, remote.stream.Send(nested.Envelope))
	// Messages are handled in order, so the alive message is learned only
	// after the nested request has been received, logged and rejected.
	remote.announce(t, node.Node)
	runtime.ReadMemStats(&after)

	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("a %d byte nested request cost %d allocated bytes", wireSize, allocated)
	if measure {
		require.Less(t, allocated, uint64(32<<20))
	}
}

// longestLogEntry records the length of the longest log message written.
type longestLogEntry struct{ length atomic.Int64 }

func (o *longestLogEntry) Check(zapcore.Entry, *zapcore.CheckedEntry) {}

func (o *longestLogEntry) WriteEntry(e zapcore.Entry, _ []zapcore.Field) {
	for {
		current := o.length.Load()
		if int64(len(e.Message)) <= current || o.length.CompareAndSwap(current, int64(len(e.Message))) {
			return
		}
	}
}

func TestLargeInvalidAliveMessageIsNotLogged(t *testing.T) {
	measure := measuresAllocations(t)
	node := newGossipInstanceCreateGRPC(0, 100)
	defer node.Stop()
	remote := dialRawPeer(t, node.conf.InternalEndpoint, "remote-peer")

	// An unsigned alive message about another peer, carrying a 3 MiB identity.
	identity, err := proto.Marshal(&msp.SerializedIdentity{Mspid: "Org1", IdBytes: bytes.Repeat([]byte("A"), 3<<20)})
	require.NoError(t, err)
	unsigned, err := protoext.NoopSign(&gossip.GossipMessage{
		Tag: gossip.GossipMessage_EMPTY,
		Content: &gossip.GossipMessage_AliveMsg{AliveMsg: &gossip.AliveMessage{
			Membership: &gossip.Member{Endpoint: "127.0.0.1:2", PkiId: []byte("another-peer")},
			Identity:   identity,
			Timestamp:  &gossip.PeerTime{IncNum: uint64(time.Now().UnixNano()), SeqNum: 1},
		}},
	})
	require.NoError(t, err)
	wireSize := proto.Size(unsigned.Envelope)

	longest := &longestLogEntry{}
	defer flogging.SetObserver(flogging.SetObserver(longest))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	require.NoError(t, remote.stream.Send(unsigned.Envelope))
	remote.announce(t, node.Node)
	runtime.ReadMemStats(&after)

	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("a %d byte invalid alive message cost %d allocated bytes, longest log line %d bytes", wireSize, allocated, longest.length.Load())
	require.Less(t, longest.length.Load(), int64(1024), "the invalid message must not be echoed into the log")
	// Receiving and decoding take a few copies of the message; formatting it as text takes more.
	if measure {
		require.Less(t, allocated, uint64(8*wireSize))
	}
}

// A message with a legal tag but no content is rejected by its type, without printing it.
func TestContentlessMessageIsNotLogged(t *testing.T) {
	measure := measuresAllocations(t)
	node := newGossipInstanceCreateGRPC(0, 100)
	defer node.Stop()
	remote := dialRawPeer(t, node.conf.InternalEndpoint, "remote-peer")

	contentless, err := protoext.NoopSign(&gossip.GossipMessage{
		Tag:     gossip.GossipMessage_EMPTY,
		Channel: bytes.Repeat([]byte{1}, 3<<20),
	})
	require.NoError(t, err)
	wireSize := proto.Size(contentless.Envelope)

	allocated, longest := allocatedWhile(func() {
		require.NoError(t, remote.stream.Send(contentless.Envelope))
		remote.announce(t, node.Node)
	})
	t.Logf("a %d byte contentless message cost %d allocated bytes, longest log line %d bytes", wireSize, allocated, longest)
	require.Less(t, longest, int64(1024), "the message must not be echoed into the log")
	if measure {
		require.Less(t, allocated, uint64(8*wireSize))
	}
}

// allocatedWhile reports the bytes allocated while f runs and the longest log line written.
func allocatedWhile(f func()) (uint64, int64) {
	longest := &longestLogEntry{}
	defer flogging.SetObserver(flogging.SetObserver(longest))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc, longest.length.Load()
}

func TestRejectedHandshakeWithLargeIdentityIsCheap(t *testing.T) {
	measure := measuresAllocations(t)
	node := newGossipInstanceCreateGRPC(0, 100)
	defer node.Stop()

	_, _, certs, _, dialOpts := util.CreateGRPCLayer()
	cc, err := grpc.NewClient(node.conf.InternalEndpoint, dialOpts...)
	require.NoError(t, err)
	defer cc.Close()
	stream, err := gossip.NewGossipClient(cc).GossipStream(context.Background())
	require.NoError(t, err)
	// The PKI-ID does not belong to the 3 MiB identity, so the handshake is rejected.
	connMsg := &protoext.SignedGossipMessage{GossipMessage: &gossip.GossipMessage{
		Tag: gossip.GossipMessage_EMPTY,
		Content: &gossip.GossipMessage_Conn{Conn: &gossip.ConnEstablish{
			PkiId:       []byte("someone-else"),
			Identity:    bytes.Repeat([]byte{1}, 3<<20),
			TlsCertHash: cutil.ComputeSHA256(certs.TLSClientCert.Load().(*tls.Certificate).Certificate[0]),
		}},
	}}
	_, err = connMsg.Sign(copySigner)
	require.NoError(t, err)
	wireSize := proto.Size(connMsg.Envelope)

	allocated, longest := allocatedWhile(func() {
		require.NoError(t, stream.Send(connMsg.Envelope))
		for {
			if _, err := stream.Recv(); err != nil {
				return
			}
		}
	})
	t.Logf("a rejected %d byte handshake cost %d allocated bytes, longest log line %d bytes", wireSize, allocated, longest)
	require.Less(t, longest, int64(1024))
	if measure {
		require.Less(t, allocated, uint64(8*wireSize))
	}
}

func TestSignedAliveMessageOfUnknownPeerIsCheap(t *testing.T) {
	measure := measuresAllocations(t)
	node := newGossipInstanceCreateGRPC(0, 100)
	defer node.Stop()
	remote := dialRawPeer(t, node.conf.InternalEndpoint, "remote-peer")

	// A signed alive message of a peer whose identity the node does not know, with 3 MiB of metadata.
	payload, err := proto.Marshal(&gossip.GossipMessage{
		Tag: gossip.GossipMessage_EMPTY,
		Content: &gossip.GossipMessage_AliveMsg{AliveMsg: &gossip.AliveMessage{
			Membership: &gossip.Member{Endpoint: "127.0.0.1:2", PkiId: []byte("another-peer"), Metadata: bytes.Repeat([]byte{1}, 3<<20)},
			Timestamp:  &gossip.PeerTime{IncNum: uint64(time.Now().UnixNano()), SeqNum: 1},
		}},
	})
	require.NoError(t, err)
	envelope := &gossip.Envelope{Payload: payload, Signature: []byte{1}}
	wireSize := proto.Size(envelope)

	allocated, longest := allocatedWhile(func() {
		require.NoError(t, remote.stream.Send(envelope))
		remote.announce(t, node.Node)
	})
	t.Logf("a %d byte alive message cost %d allocated bytes, longest log line %d bytes", wireSize, allocated, longest)
	require.Less(t, longest, int64(1024))
	if measure {
		require.Less(t, allocated, uint64(8*wireSize))
	}
}

const isolatedTestEnv = "GOSSIP_GOSSIP_ISOLATED_TEST"

// measuresAllocations reruns the test in a child process and reports whether t is that child, which alone asserts
// allocation bounds: the counters are process-wide and would include goroutines other tests leave running.
func measuresAllocations(t *testing.T) bool {
	t.Helper()
	if os.Getenv(isolatedTestEnv) == t.Name() {
		return true
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
	cmd.Env = append(os.Environ(), isolatedTestEnv+"="+t.Name())
	if output, err := cmd.CombinedOutput(); err != nil {
		// The failed assertion is at the end; a test's own log lines can exceed what testify prints.
		t.Fatalf("isolated run: %v\n%s", err, output[max(0, len(output)-4<<10):])
	}
	return false
}
