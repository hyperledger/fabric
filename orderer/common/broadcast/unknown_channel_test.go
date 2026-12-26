/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package broadcast_test

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/hyperledger/fabric-lib-go/bccsp/sw"
	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/hyperledger/fabric-lib-go/common/metrics/disabled"
	cb "github.com/hyperledger/fabric-protos-go-apiv2/common"
	ab "github.com/hyperledger/fabric-protos-go-apiv2/orderer"
	"github.com/hyperledger/fabric/common/configtx"
	"github.com/hyperledger/fabric/common/ledger/blockledger/fileledger"
	"github.com/hyperledger/fabric/internal/pkg/comm"
	"github.com/hyperledger/fabric/orderer/common/broadcast"
	"github.com/hyperledger/fabric/orderer/common/broadcast/mock"
	"github.com/hyperledger/fabric/orderer/common/localconfig"
	"github.com/hyperledger/fabric/orderer/common/multichannel"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// registrarSupport adapts the registrar the same way orderer/common/server does.
type registrarSupport struct{ *multichannel.Registrar }

func (r registrarSupport) BroadcastChannelSupport(msg *cb.Envelope) (*cb.ChannelHeader, bool, broadcast.ChannelSupport, error) {
	return r.Registrar.BroadcastChannelSupport(msg)
}

type syncBuffer struct {
	sync.Mutex
	bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.Write(p)
}

func TestBroadcastUnknownChannelLabelsAndLog(t *testing.T) {
	dir := t.TempDir()
	lf, err := fileledger.New(dir, "goleveldb", &disabled.Provider{})
	require.NoError(t, err)
	csp, err := sw.NewDefaultSecurityLevelWithKeystore(sw.NewDummyKeyStore())
	require.NoError(t, err)
	conf := localconfig.TopLevel{}
	conf.FileLedger.Location = dir
	registrar := multichannel.NewRegistrar(conf, lf, nil, &disabled.Provider{}, csp, nil)

	metrics := testBroadcastMetrics()
	srv, err := comm.NewGRPCServer("127.0.0.1:0", comm.ServerConfig{})
	require.NoError(t, err)
	ab.RegisterAtomicBroadcastServer(srv.Server(), &atomicBroadcastService{
		h: &broadcast.Handler{SupportRegistrar: registrarSupport{registrar}, Metrics: metrics},
	})
	go func() { _ = srv.Start() }()
	defer srv.Stop()
	conn, err := grpc.NewClient(srv.Address(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()

	logs := &syncBuffer{}
	defer flogging.SetWriter(flogging.SetWriter(logs))

	channelIDs := []string{"no-such-channel", strings.Repeat("a", 64*1024)}
	for i, channelID := range channelIDs {
		stream, err := ab.NewAtomicBroadcastClient(conn).Broadcast(context.Background())
		require.NoError(t, err)
		env := &cb.Envelope{Payload: protoutil.MarshalOrPanic(&cb.Payload{
			Header: protoutil.MakePayloadHeader(protoutil.MakeChannelHeader(cb.HeaderType(1000+i), 0, channelID, 0), &cb.SignatureHeader{}),
		})}
		require.NoError(t, stream.Send(env))
		resp, err := stream.Recv()
		require.NoError(t, err)
		require.Equal(t, cb.Status_BAD_REQUEST, resp.GetStatus())
	}

	processed := metrics.ProcessedCount.(*mock.MetricsCounter)
	require.Equal(t, len(channelIDs), processed.WithCallCount())
	for i := range channelIDs {
		require.Equal(t, []string{"status", "BAD_REQUEST", "channel", "unknown", "type", "unknown"}, processed.WithArgsForCall(i))
	}

	// The rejection is logged with the channel ID cut to the longest valid channel name.
	logged := logs.String()
	require.Contains(t, logged, `[channel: "`+strings.Repeat("a", configtx.MaxLength)+`"] Could not get message processor`)
	require.NotContains(t, logged, strings.Repeat("a", configtx.MaxLength+1))
	require.Contains(t, logged, `[channel: "no-such-channel"] Could not get message processor`)
}
