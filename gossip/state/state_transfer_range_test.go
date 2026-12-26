/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package state

import (
	"sync"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/hyperledger/fabric-lib-go/common/metrics/disabled"
	proto "github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric/gossip/discovery"
	"github.com/hyperledger/fabric/gossip/metrics"
	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/hyperledger/fabric/gossip/state/mocks"
	gossiputil "github.com/hyperledger/fabric/gossip/util"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	pb "google.golang.org/protobuf/proto"
)

// runStateTransfer runs anti-entropy of a peer at height ourHeight against a
// single source advertising srcHeight. respond returns the block numbers the
// source answers a request for [start, end] with. It runs until enough ranges
// were requested, or for d if enough is 0, and returns every requested range.
func runStateTransfer(t *testing.T, ourHeight, srcHeight uint64, respond func(start, end uint64) []uint64, enough int, d time.Duration) [][2]uint64 {
	chainID := "testchannelid"
	g := &mocks.GossipMock{}
	commChannel := make(chan protoext.ReceivedMessage, 16)
	g.On("Accept", mock.Anything, false).Return((<-chan *proto.GossipMessage)(make(chan *proto.GossipMessage)), nil)
	g.On("Accept", mock.Anything, true).Return(nil, commChannel)
	g.On("UpdateChannelMetadata", mock.Anything, mock.Anything)
	g.On("PeersOfChannel", mock.Anything).Return([]discovery.NetworkMember{{
		Endpoint: "source:7051", PKIid: []byte("source"), Properties: &proto.Properties{LedgerHeight: srcHeight},
	}})
	g.On("Close")

	var lock sync.Mutex
	var requested [][2]uint64
	g.On("Send", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		req := args.Get(0).(*proto.GossipMessage)
		start, end := req.GetStateRequest().GetStartSeqNum(), req.GetStateRequest().GetEndSeqNum()
		lock.Lock()
		requested = append(requested, [2]uint64{start, end})
		lock.Unlock()

		resp := &proto.RemoteStateResponse{}
		for _, seq := range respond(start, end) {
			block, err := pb.Marshal(protoutil.NewBlock(seq, []byte{}))
			if err != nil {
				t.Error(err) // the callback runs on the anti-entropy goroutine
				return
			}
			resp.Payloads = append(resp.Payloads, &proto.Payload{SeqNum: seq, Data: block})
		}
		sMsg, err := protoext.NoopSign(&proto.GossipMessage{
			Nonce:   req.GetNonce(),
			Tag:     proto.GossipMessage_CHAN_OR_ORG,
			Channel: []byte(chainID),
			Content: &proto.GossipMessage_StateResponse{StateResponse: resp},
		})
		if err != nil {
			t.Error(err)
			return
		}
		msg := new(receivedMessageMock)
		msg.On("GetGossipMessage").Return(sMsg)
		msg.On("GetConnectionInfo").Return(&protoext.ConnectionInfo{ID: []byte("source"), Auth: &protoext.AuthInfo{}})
		commChannel <- msg
	})

	ledger := new(coordinatorMock)
	ledger.On("LedgerHeight", mock.Anything).Return(ourHeight, nil)
	ledger.On("StoreBlock", mock.Anything, mock.Anything).Return(nil, nil)
	ledger.On("Close")

	config := &StateConfig{
		StateCheckInterval:   50 * time.Millisecond,
		StateResponseTimeout: 200 * time.Millisecond,
		StateBatchSize:       DefStateBatchSize,
		StateMaxRetries:      DefStateMaxRetries,
		StateBlockBufferSize: DefStateBlockBufferSize,
		StateChannelSize:     DefStateChannelSize,
		StateEnabled:         true,
	}
	services := &ServicesMediator{GossipAdapter: g, MCSAdapter: &cryptoServiceMock{acceptor: noopPeerIdentityAcceptor}}
	st := NewGossipStateProvider(flogging.MustGetLogger(gossiputil.StateLogger), chainID, services, ledger,
		metrics.NewGossipMetrics(&disabled.Provider{}).StateMetrics, blocking, config)
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		lock.Lock()
		done := enough > 0 && len(requested) >= enough
		lock.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st.Stop()

	lock.Lock()
	defer lock.Unlock()
	return append([][2]uint64(nil), requested...)
}

func TestStateTransferIgnoresOutOfRangeResponse(t *testing.T) {
	requestedBlocks := func(start, end uint64) []uint64 {
		var seqs []uint64
		for seq := start; seq <= end; seq++ {
			seqs = append(seqs, seq)
		}
		return seqs
	}

	t.Run("source answers with an old block", func(t *testing.T) {
		oldBlock := func(_, _ uint64) []uint64 { return []uint64{1} }
		requested := runStateTransfer(t, 100, 1000, oldBlock, 0, time.Second)
		require.NotEmpty(t, requested)
		for _, r := range requested {
			require.Equal(t, [2]uint64{100, 110}, r, "the requested range must never move below our height")
		}
		// Every anti-entropy round gives up after the configured retries.
		rounds := int(time.Second/(50*time.Millisecond)) + 1
		require.LessOrEqual(t, len(requested), rounds*(DefStateMaxRetries+1))
	})

	t.Run("source answers with a block far ahead", func(t *testing.T) {
		skipAhead := func(start, _ uint64) []uint64 { return []uint64{start, 500} }
		requested := runStateTransfer(t, 100, 1000, skipAhead, 2, 10*time.Second)
		require.GreaterOrEqual(t, len(requested), 2)
		require.Equal(t, [][2]uint64{{100, 110}, {101, 111}}, requested[:2], "blocks 101 to 500 must not be skipped")
	})

	t.Run("source adds an old block to the requested ones", func(t *testing.T) {
		withOldBlock := func(start, end uint64) []uint64 { return append([]uint64{1}, requestedBlocks(start, end)...) }
		requested := runStateTransfer(t, 100, 131, withOldBlock, 3, 10*time.Second)
		require.GreaterOrEqual(t, len(requested), 3)
		require.Equal(t, [][2]uint64{{100, 110}, {111, 121}, {122, 130}}, requested[:3])
	})

	t.Run("source answers with the requested blocks", func(t *testing.T) {
		requested := runStateTransfer(t, 100, 131, requestedBlocks, 3, 10*time.Second)
		require.GreaterOrEqual(t, len(requested), 3)
		require.Equal(t, [][2]uint64{{100, 110}, {111, 121}, {122, 130}}, requested[:3])
	})
}
