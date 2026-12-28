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
	pcomm "github.com/hyperledger/fabric-protos-go-apiv2/common"
	proto "github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric-protos-go-apiv2/ledger/rwset"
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
// source answers a request for [start, end] with. It runs until done reports
// true, or for d, and returns every requested range and the final ledger height.
func runStateTransfer(t *testing.T, config *StateConfig, ourHeight, srcHeight uint64, respond func(start, end uint64) []uint64, done func(requests int, height uint64) bool, d time.Duration) ([][2]uint64, uint64) {
	return runStateTransferWith(t, config, ourHeight, srcHeight, respond, nil, nil, done, d)
}

// runStateTransferWith is runStateTransfer where privateData, if set, gives the private data the
// source attaches to each block, and pushed are delivered by gossip before the transfer starts.
func runStateTransferWith(t *testing.T, config *StateConfig, ourHeight, srcHeight uint64, respond func(start, end uint64) []uint64,
	privateData func(seq uint64) [][]byte, pushed []*proto.Payload, done func(requests int, height uint64) bool, d time.Duration,
) ([][2]uint64, uint64) {
	chainID := "testchannelid"
	g := &mocks.GossipMock{}
	commChannel := make(chan protoext.ReceivedMessage, 16)
	gossipChannel := make(chan *proto.GossipMessage, len(pushed))
	for _, payload := range pushed {
		gossipChannel <- &proto.GossipMessage{
			Channel: []byte(chainID),
			Tag:     proto.GossipMessage_CHAN_AND_ORG,
			Content: &proto.GossipMessage_DataMsg{DataMsg: &proto.DataMessage{Payload: payload}},
		}
	}
	g.On("Accept", mock.Anything, false).Return((<-chan *proto.GossipMessage)(gossipChannel), nil)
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
			payload := &proto.Payload{SeqNum: seq, Data: block}
			if privateData != nil {
				payload.PrivateData = privateData(seq)
			}
			resp.Payloads = append(resp.Payloads, payload)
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

	ledger := &heightLedger{coordinatorMock: new(coordinatorMock), t: t, height: ourHeight}
	ledger.On("Close")

	services := &ServicesMediator{GossipAdapter: g, MCSAdapter: &cryptoServiceMock{acceptor: noopPeerIdentityAcceptor}}
	st := NewGossipStateProvider(flogging.MustGetLogger(gossiputil.StateLogger), chainID, services, ledger,
		metrics.NewGossipMetrics(&disabled.Provider{}).StateMetrics, blocking, config)
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		lock.Lock()
		finished := done(len(requested), ledger.Height())
		lock.Unlock()
		if finished {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st.Stop()

	lock.Lock()
	defer lock.Unlock()
	return append([][2]uint64(nil), requested...), ledger.Height()
}

// heightLedger commits blocks only in order, so a gap stops the ledger height.
type heightLedger struct {
	*coordinatorMock
	t      *testing.T
	lock   sync.Mutex
	height uint64
}

func (l *heightLedger) LedgerHeight() (uint64, error) {
	return l.Height(), nil
}

func (l *heightLedger) Height() uint64 {
	l.lock.Lock()
	defer l.lock.Unlock()
	return l.height
}

func (l *heightLedger) StoreBlock(block *pcomm.Block, _ gossiputil.PvtDataCollections) error {
	l.lock.Lock()
	defer l.lock.Unlock()
	if block.GetHeader().GetNumber() != l.height {
		l.t.Errorf("block %d committed at ledger height %d", block.GetHeader().GetNumber(), l.height)
		return nil
	}
	l.height++
	return nil
}

func fastStateConfig() *StateConfig {
	return &StateConfig{
		StateCheckInterval:   50 * time.Millisecond,
		StateResponseTimeout: 200 * time.Millisecond,
		StateBatchSize:       DefStateBatchSize,
		StateMaxRetries:      DefStateMaxRetries,
		StateBlockBufferSize: DefStateBlockBufferSize,
		StateChannelSize:     DefStateChannelSize,
		StateEnabled:         true,
	}
}

func requestsAtLeast(n int) func(int, uint64) bool {
	return func(requests int, _ uint64) bool { return requests >= n }
}

func heightAtLeast(h uint64) func(int, uint64) bool {
	return func(_ int, height uint64) bool { return height >= h }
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
		requested, _ := runStateTransfer(t, fastStateConfig(), 100, 1000, oldBlock, func(int, uint64) bool { return false }, time.Second)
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
		requested, _ := runStateTransfer(t, fastStateConfig(), 100, 1000, skipAhead, requestsAtLeast(2), 10*time.Second)
		require.GreaterOrEqual(t, len(requested), 2)
		require.Equal(t, [][2]uint64{{100, 110}, {101, 111}}, requested[:2], "blocks 101 to 500 must not be skipped")
	})

	t.Run("source adds an old block to the requested ones", func(t *testing.T) {
		withOldBlock := func(start, end uint64) []uint64 { return append([]uint64{1}, requestedBlocks(start, end)...) }
		requested, _ := runStateTransfer(t, fastStateConfig(), 100, 131, withOldBlock, requestsAtLeast(3), 10*time.Second)
		require.GreaterOrEqual(t, len(requested), 3)
		require.Equal(t, [][2]uint64{{100, 110}, {111, 121}, {122, 130}}, requested[:3])
	})

	t.Run("source answers with the requested blocks", func(t *testing.T) {
		requested, _ := runStateTransfer(t, fastStateConfig(), 100, 131, requestedBlocks, requestsAtLeast(3), 10*time.Second)
		require.GreaterOrEqual(t, len(requested), 3)
		require.Equal(t, [][2]uint64{{100, 110}, {111, 121}, {122, 130}}, requested[:3])
	})
}

func TestStateTransferCommitsOnlyContiguousBlocks(t *testing.T) {
	blocksUpTo := func(start, end uint64, skip func(uint64) bool) []uint64 {
		var seqs []uint64
		for seq := start; seq <= end; seq++ {
			if !skip(seq) {
				seqs = append(seqs, seq)
			}
		}
		return seqs
	}

	t.Run("source answers with only the last block of each batch", func(t *testing.T) {
		lastOnly := func(_, end uint64) []uint64 { return []uint64{end} }
		requested, height := runStateTransfer(t, fastStateConfig(), 100, 1000, lastOnly, func(int, uint64) bool { return false }, time.Second)
		require.NotEmpty(t, requested)
		for _, r := range requested {
			require.Equal(t, [2]uint64{100, 110}, r, "the transfer must not move past the missing block 100")
		}
		require.Equal(t, uint64(100), height)
	})

	t.Run("source leaves a gap inside each batch", func(t *testing.T) {
		gap := func(start, end uint64) []uint64 {
			return blocksUpTo(start, end, func(seq uint64) bool { return seq == start+5 })
		}
		requested, height := runStateTransfer(t, fastStateConfig(), 100, 131, gap, heightAtLeast(131), 10*time.Second)
		require.Equal(t, uint64(131), height)
		require.Equal(t, [][2]uint64{{100, 110}, {105, 115}, {110, 120}}, requested[:3], "the transfer resumes at the first missing block")
	})

	t.Run("lagging source answers a few blocks per request", func(t *testing.T) {
		few := func(start, end uint64) []uint64 {
			return blocksUpTo(start, min(end, start+2), func(uint64) bool { return false })
		}
		_, height := runStateTransfer(t, fastStateConfig(), 100, 131, few, heightAtLeast(131), 10*time.Second)
		require.Equal(t, uint64(131), height)
	})

	t.Run("gap-skipping source does not stall a later honest transfer", func(t *testing.T) {
		requests := 0 // only the anti-entropy goroutine calls respond
		lastOnlyThenHonest := func(start, end uint64) []uint64 {
			requests++
			if requests <= 100 {
				return []uint64{end}
			}
			return blocksUpTo(start, end, func(uint64) bool { return false })
		}
		_, height := runStateTransfer(t, fastStateConfig(), 100, 1000, lastOnlyThenHonest, heightAtLeast(1000), 20*time.Second)
		require.Equal(t, uint64(1000), height)
	})

	t.Run("lagging source at the default timing", func(t *testing.T) {
		config := fastStateConfig()
		config.StateCheckInterval = DefStateCheckInterval
		config.StateResponseTimeout = DefStateResponseTimeout
		few := func(start, end uint64) []uint64 {
			return blocksUpTo(start, min(end, start+2), func(uint64) bool { return false })
		}
		_, height := runStateTransfer(t, config, 100, 131, few, heightAtLeast(131), 2*DefStateCheckInterval)
		require.Equal(t, uint64(131), height)
	})
}

// Private data travels with a block but is parsed only when the block is committed, after the
// payload buffer has moved past it, so a payload with unparsable private data must not be buffered.
func TestStateTransferRejectsMalformedPrivateData(t *testing.T) {
	malformed := [][]byte{{0xff}}
	honest := func(start, end uint64) []uint64 {
		var seqs []uint64
		for seq := start; seq <= end; seq++ {
			seqs = append(seqs, seq)
		}
		return seqs
	}

	t.Run("state transfer source", func(t *testing.T) {
		answers := 0 // only the anti-entropy goroutine calls respond and privateData
		firstAnswerMalformed := func(seq uint64) [][]byte {
			if seq == 100 && answers == 1 {
				return malformed
			}
			return nil
		}
		counting := func(start, end uint64) []uint64 {
			answers++
			return honest(start, end)
		}
		requested, height := runStateTransferWith(t, fastStateConfig(), 100, 131, counting, firstAnswerMalformed, nil, heightAtLeast(131), 10*time.Second)
		require.Equal(t, uint64(131), height)
		require.Equal(t, [][2]uint64{{100, 110}, {100, 110}}, requested[:2], "the range is asked for again")
	})

	t.Run("source that always sends malformed private data", func(t *testing.T) {
		alwaysMalformed := func(seq uint64) [][]byte { return malformed }
		requested, height := runStateTransferWith(t, fastStateConfig(), 100, 131, honest, alwaysMalformed, nil, func(int, uint64) bool { return false }, time.Second)
		require.Equal(t, uint64(100), height)
		for _, r := range requested {
			require.Equal(t, [2]uint64{100, 110}, r)
		}
	})

	t.Run("source with well-formed private data", func(t *testing.T) {
		collections := gossiputil.PvtDataCollections{{SeqInBlock: 0, WriteSet: &rwset.TxPvtReadWriteSet{}}}
		wellFormed, err := collections.Marshal()
		require.NoError(t, err)
		_, height := runStateTransferWith(t, fastStateConfig(), 100, 131, honest, func(uint64) [][]byte { return wellFormed }, nil, heightAtLeast(131), 10*time.Second)
		require.Equal(t, uint64(131), height)
	})

	t.Run("gossiped block", func(t *testing.T) {
		block, err := pb.Marshal(protoutil.NewBlock(100, []byte{}))
		require.NoError(t, err)
		pushed := []*proto.Payload{{SeqNum: 100, Data: block, PrivateData: malformed}}
		_, height := runStateTransferWith(t, fastStateConfig(), 100, 131, honest, nil, pushed, heightAtLeast(131), 10*time.Second)
		require.Equal(t, uint64(131), height)
	})
}
