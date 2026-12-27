/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package gossip

import (
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/common/metrics/disabled"
	"github.com/hyperledger/fabric/gossip/common"
	"github.com/hyperledger/fabric/gossip/metrics"
	"github.com/hyperledger/fabric/gossip/util"
	"github.com/stretchr/testify/require"
)

// A peer that stores 10 blocks catches up by pull alone, without state transfer, from a peer that
// stores 1000: every round it receives the next 11 blocks it misses, and nothing beyond them.
func TestBlockPullCatchesUpFromPeerWithLargerStore(t *testing.T) {
	channel := common.ChannelID("A")
	gossipMetrics := metrics.NewGossipMetrics(&disabled.Provider{})
	mcs := &naiveCryptoService{}

	port0, grpc0, certs0, secDialOpts0, _ := util.CreateGRPCLayer()
	responder := newGossipInstanceWithGRPCWithOnlyPull(0, port0, grpc0, certs0, secDialOpts0, 1000, mcs, gossipMetrics)
	defer responder.Stop()
	// Requests arrive one digest wait (200ms) after the hello; keep its nonce valid longer than that.
	responder.conf.RequestWaitTime = time.Second
	responder.JoinChan(&joinChanMsg{}, channel)
	responder.UpdateLedgerHeight(1001, channel)
	for seq := uint64(1); seq <= 1000; seq++ {
		responder.Gossip(createDataMsg(seq, []byte{}, channel))
	}

	puller := newGossipInstanceCreateGRPCWithOnlyPull(1, 10, mcs, gossipMetrics, port0)
	defer puller.Stop()
	received, _ := puller.Accept(acceptData, false)
	puller.JoinChan(&joinChanMsg{}, channel)
	puller.UpdateLedgerHeight(1, channel)

	const bound = 11 // MaxBlockCountToStore + 1
	got := map[uint64]bool{}
	for height := uint64(1); height < 1+4*bound; height += bound {
		deadline := time.After(30 * time.Second)
		for missing := bound; missing > 0; {
			select {
			case m := <-received:
				seq := m.GetDataMsg().GetPayload().GetSeqNum()
				require.Less(t, seq, height+bound, "block %d pulled at height %d", seq, height)
				if seq >= height && !got[seq] {
					missing--
				}
				got[seq] = true
			case <-deadline:
				t.Fatalf("blocks [%d, %d) not pulled, got %d blocks", height, height+bound, len(got))
			}
		}
		// The ledger committed the blocks.
		puller.UpdateLedgerHeight(height+bound, channel)
	}
}
