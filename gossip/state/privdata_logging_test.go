/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package state

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	proto "github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/hyperledger/fabric/gossip/state/mocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
)

type malformedPrivateDataWarning struct {
	mu     sync.Mutex
	length int
}

func (*malformedPrivateDataWarning) Check(zapcore.Entry, *zapcore.CheckedEntry) {}

func (w *malformedPrivateDataWarning) WriteEntry(e zapcore.Entry, _ []zapcore.Field) {
	if strings.HasPrefix(e.Message, "Malformed private data message, no rwset provided") {
		w.mu.Lock()
		w.length = len(e.Message)
		w.mu.Unlock()
	}
}

// Any channel member can send private data without a rwset; its collection name is not echoed in full.
func TestMalformedPrivateDataWarningBoundsCollectionName(t *testing.T) {
	mc := &mockCommitter{Mock: &mock.Mock{}}
	mc.On("LedgerHeight", mock.Anything).Return(uint64(1), nil)
	g := &mocks.GossipMock{}
	commChannel := make(chan protoext.ReceivedMessage, 1)
	g.On("Accept", mock.Anything, false).Return(make(<-chan *proto.GossipMessage), nil)
	g.On("Accept", mock.Anything, true).Return(nil, commChannel)
	p := newPeerNodeWithGossip(0, mc, noopPeerIdentityAcceptor, g)
	defer p.shutdown()

	sMsg, err := protoext.NoopSign(&proto.GossipMessage{
		Channel: []byte("testchannelid"),
		Tag:     proto.GossipMessage_CHAN_ONLY,
		Content: &proto.GossipMessage_PrivateData{PrivateData: &proto.PrivateDataMessage{
			Payload: &proto.PrivatePayload{CollectionName: strings.Repeat("c", 3<<20), TxId: "tx"},
		}},
	})
	require.NoError(t, err)

	warning := &malformedPrivateDataWarning{}
	defer flogging.SetObserver(flogging.SetObserver(warning))
	msg := new(receivedMessageMock)
	msg.On("GetGossipMessage").Return(sMsg)
	msg.On("GetConnectionInfo").Return(&protoext.ConnectionInfo{ID: []byte("member"), Auth: &protoext.AuthInfo{}})
	commChannel <- msg
	require.Eventually(t, func() bool {
		warning.mu.Lock()
		defer warning.mu.Unlock()
		return warning.length > 0
	}, 30*time.Second, 10*time.Millisecond)
	warning.mu.Lock()
	defer warning.mu.Unlock()
	require.Less(t, warning.length, 1024)
}
