/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package channel

import (
	"testing"
	"time"

	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// The state provider refuses a block with unparsable private data. If the channel stored such a
// copy, it would drop the honest copy of the same block as a duplicate, and a peer that gets blocks
// only by gossip would stay behind.
func TestChannelRejectsBlockWithMalformedPrivateData(t *testing.T) {
	cs := &cryptoService{}
	cs.On("VerifyBlock", mock.Anything).Return(nil)
	demuxed := make(chan *protoext.SignedGossipMessage, 2)
	forwarded := make(chan *protoext.SignedGossipMessage, 2)
	adapter := new(gossipAdapterMock)
	configureAdapter(adapter)
	gc := NewGossipChannel(pkiIDInOrg1, orgInChannelA, cs, channelA, adapter, &joinChanMsg{}, disabledMetrics, nil)
	defer gc.Stop()
	adapter.On("Gossip", mock.Anything)
	adapter.On("Send", mock.Anything, mock.Anything)
	adapter.On("Forward", mock.Anything).Run(func(arg mock.Arguments) {
		forwarded <- arg.Get(0).(protoext.ReceivedMessage).GetGossipMessage()
	})
	adapter.On("DeMultiplex", mock.Anything).Run(func(arg mock.Arguments) {
		demuxed <- arg.Get(0).(*protoext.SignedGossipMessage)
	})

	poisoned := dataMsgOfChannel(11, channelA)
	poisoned.GetDataMsg().GetPayload().PrivateData = [][]byte{{0xff}}
	gc.HandleMessage(&receivedMsg{msg: poisoned, PKIID: pkiIDInOrg1})
	gc.HandleMessage(&receivedMsg{msg: dataMsgOfChannel(11, channelA), PKIID: pkiIDInOrg1})

	select {
	case m := <-demuxed:
		require.Empty(t, m.GetDataMsg().GetPayload().GetPrivateData(), "only the honest copy may be delivered")
	case <-time.After(time.Second):
		t.Fatal("the honest copy of block 11 was not delivered")
	}
	select {
	case m := <-forwarded:
		require.Empty(t, m.GetDataMsg().GetPayload().GetPrivateData(), "only the honest copy may be forwarded")
	case <-time.After(time.Second):
		t.Fatal("the honest copy of block 11 was not forwarded")
	}
}
