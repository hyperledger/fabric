/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package gossip

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/bccsp/factory"
	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/hyperledger/fabric-lib-go/common/metrics/disabled"
	pgossip "github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	pmsp "github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric/common/grpclogging"
	"github.com/hyperledger/fabric/common/util"
	"github.com/hyperledger/fabric/gossip/api"
	gcomm "github.com/hyperledger/fabric/gossip/comm"
	gcommon "github.com/hyperledger/fabric/gossip/common"
	gidentity "github.com/hyperledger/fabric/gossip/identity"
	gmetrics "github.com/hyperledger/fabric/gossip/metrics"
	"github.com/hyperledger/fabric/gossip/protoext"
	gutil "github.com/hyperledger/fabric/gossip/util"
	"github.com/hyperledger/fabric/internal/peer/gossip/mocks"
	"github.com/hyperledger/fabric/msp"
	"github.com/hyperledger/fabric/msp/mgmt"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/proto"
)

type entrySizeRecorder struct {
	reasonEnd string // the end of the rejection reason the peer must log

	mu        sync.Mutex
	rejected  bool
	reason    bool
	completed bool
	largest   int
	largestAt string
}

func (r *entrySizeRecorder) Check(zapcore.Entry, *zapcore.CheckedEntry) {}

func (r *entrySizeRecorder) WriteEntry(e zapcore.Entry, fields []zapcore.Field) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rejected = r.rejected || strings.HasPrefix(e.Message, "Identity store rejected")
	r.reason = r.reason || strings.HasPrefix(e.Message, "Identity store rejected") && strings.HasSuffix(e.Message, r.reasonEnd)
	r.completed = r.completed || e.Message == "streaming call completed"
	values := []string{e.Message}
	for _, f := range fields {
		switch f.Type {
		case zapcore.StringType:
			values = append(values, f.String)
		case zapcore.ErrorType:
			values = append(values, f.Interface.(error).Error())
		}
	}
	for _, v := range values {
		if len(v) > r.largest {
			r.largest, r.largestAt = len(v), e.LoggerName+": "+e.Message
		}
	}
}

// A client without a key of the network echoes the peer's identity with megabytes appended.
// No log entry of the peer, and no error the client gets back, may grow with it.
func TestHandshakeWithLargeIdentityIsLoggedWithinCap(t *testing.T) {
	rejectLargeHandshake(t, func(identity *pmsp.SerializedIdentity) {
		identity.IdBytes = append(identity.IdBytes, bytes.Repeat([]byte{'A'}, 3<<20)...)
	}, "exceeds the limit of 65536 bytes", 12)
}

// The MSP ID is checked before the identity is, by the local MSP and by the MSP manager of every
// channel. Rejecting an identity whose MSP no channel defines must not cost more with more channels.
func TestHandshakeWithLargeMSPIDIsLoggedWithinCap(t *testing.T) {
	cryptoProvider := factory.GetDefault()
	for i := range 256 {
		channelMSPs := msp.NewMSPManager()
		require.NoError(t, channelMSPs.Setup([]msp.MSP{mgmt.GetLocalMSP(cryptoProvider)}))
		mgmt.XXXSetMSPManager(fmt.Sprintf("handshake-test-channel-%d", i), channelMSPs)
	}
	require.Contains(t, mgmt.GetDeserializers(), "handshake-test-channel-255")

	rejectLargeHandshake(t, func(identity *pmsp.SerializedIdentity) {
		identity.Mspid = strings.Repeat("M", 60<<10)
	}, "cannot be validated. No MSP found able to do that.", 100)
}

// rejectLargeHandshake sends the peer's own identity, changed by enlarge, as the client's, and checks
// that the rejection states the reason, which ends with reasonEnd, and allocates at most maxCopies of the message.
func rejectLargeHandshake(t *testing.T, enlarge func(*pmsp.SerializedIdentity), reasonEnd string, maxCopies int) {
	measure := measuresAllocations(t)
	cryptoProvider := factory.GetDefault()
	localMSP := mgmt.GetLocalMSP(cryptoProvider)
	signer, err := localMSP.GetDefaultSigningIdentity()
	require.NoError(t, err)
	selfIdentity, err := signer.Serialize()
	require.NoError(t, err)
	mcs := NewMCS(&mocks.ChannelPolicyManagerGetter{}, signer, NewDeserializersManager(localMSP), cryptoProvider, mockChannelConfigGetter)
	idMapper := gidentity.NewIdentityMapper(mcs, selfIdentity, func(gcommon.PKIidType, api.PeerIdentityType) {}, orgOfAnyIdentity{})
	defer idMapper.Stop()

	// The peer's gRPC server logs every finished stream with its error, as internal/peer/node does.
	_, unusedServer, certs, secureDialOpts, _ := gutil.CreateGRPCLayer()
	unusedServer.Stop()
	server := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{*certs.TLSServerCert.Load().(*tls.Certificate)}, ClientAuth: tls.RequestClientCert})),
		grpc.StreamInterceptor(grpclogging.StreamServerInterceptor(flogging.MustGetLogger("comm.grpc.server").Zap())),
	)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	comm, err := gcomm.NewCommInstance(server, certs, idMapper, selfIdentity, secureDialOpts, orgOfAnyIdentity{}, mcs,
		gmetrics.NewGossipMetrics(&disabled.Provider{}).CommMetrics,
		gcomm.CommConfig{DialTimeout: 3 * time.Second, ConnTimeout: 2 * time.Second, RecvBuffSize: 20, SendBuffSize: 20})
	require.NoError(t, err)
	go server.Serve(listener)
	defer server.Stop()
	defer comm.Stop()

	_, _, clientCerts, _, dialOpts := gutil.CreateGRPCLayer()
	conn, err := grpc.NewClient(listener.Addr().String(), dialOpts...)
	require.NoError(t, err)
	defer conn.Close()
	stream, err := pgossip.NewGossipClient(conn).GossipStream(context.Background())
	require.NoError(t, err)

	// The peer sends its own identity first.
	envelope, err := stream.Recv()
	require.NoError(t, err)
	hello, err := protoext.EnvelopeToGossipMessage(envelope)
	require.NoError(t, err)
	identity := &pmsp.SerializedIdentity{}
	require.NoError(t, proto.Unmarshal(hello.GetConn().GetIdentity(), identity))
	enlarge(identity)
	largeIdentity, err := proto.Marshal(identity)
	require.NoError(t, err)
	connMsg := &protoext.SignedGossipMessage{GossipMessage: &pgossip.GossipMessage{
		Tag: pgossip.GossipMessage_EMPTY,
		Content: &pgossip.GossipMessage_Conn{Conn: &pgossip.ConnEstablish{
			PkiId:       []byte("client"),
			Identity:    largeIdentity,
			TlsCertHash: util.ComputeSHA256(clientCerts.TLSClientCert.Load().(*tls.Certificate).Certificate[0]),
		}},
	}}
	_, err = connMsg.Sign(func([]byte) ([]byte, error) { return []byte{1}, nil })
	require.NoError(t, err)

	defer flogging.ActivateSpec(flogging.Global.Spec())
	flogging.ActivateSpec("gossip,peer.gossip=debug:info")
	recorder := &entrySizeRecorder{reasonEnd: reasonEnd}
	defer flogging.SetObserver(flogging.SetObserver(recorder))
	wireSize := proto.Size(connMsg.Envelope)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	require.NoError(t, stream.Send(connMsg.Envelope))
	var streamErr error
	for streamErr == nil {
		_, streamErr = stream.Recv()
	}

	require.Less(t, len(streamErr.Error()), 1024)
	require.ErrorContains(t, streamErr, reasonEnd, "the client must learn why it was rejected")
	require.Eventually(t, func() bool {
		recorder.mu.Lock()
		defer recorder.mu.Unlock()
		return recorder.rejected && recorder.completed
	}, 30*time.Second, 10*time.Millisecond)
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("a rejected %d byte handshake cost %d allocated bytes", wireSize, allocated)
	// Sending, receiving and validating take a few copies of the identity; quoting it whole in errors took more.
	if measure {
		require.Less(t, allocated, uint64(maxCopies*wireSize))
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	require.True(t, recorder.reason, "the peer log must state why the identity was rejected")
	require.LessOrEqual(t, recorder.largest, gutil.MaxLogEntryBytes+len("...(18446744073709551615 bytes)"), "%.200s", recorder.largestAt)
}

const isolatedTestEnv = "PEER_GOSSIP_ISOLATED_TEST"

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
