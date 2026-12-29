/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package channel

import (
	"bytes"
	"strings"
	"sync"
	"testing"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	proto "github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric/gossip/discovery"
	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	gproto "google.golang.org/protobuf/proto"
)

type longestLineObserver struct {
	mu      sync.Mutex
	longest int
}

func (o *longestLineObserver) Check(zapcore.Entry, *zapcore.CheckedEntry) {}

func (o *longestLineObserver) WriteEntry(e zapcore.Entry, _ []zapcore.Field) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.longest = max(o.longest, len(e.Message))
}

func TestStateInfoSnapshotWithForeignElementIsLoggedBriefly(t *testing.T) {
	adapter := new(gossipAdapterMock)
	configureAdapter(adapter, discovery.NetworkMember{PKIid: pkiIDInOrg1})
	adapter.On("Gossip", mock.Anything)
	adapter.On("Forward", mock.Anything)
	adapter.On("DeMultiplex", mock.Anything)
	gc := NewGossipChannel(pkiIDInOrg1, orgInChannelA, &cryptoService{}, channelA, adapter, &joinChanMsg{}, disabledMetrics, nil)
	defer gc.Stop()

	// A private data response carrying 17 digests of almost 16 KiB each, inside a snapshot.
	var elements []*proto.PvtDataElement
	for range 17 {
		elements = append(elements, &proto.PvtDataElement{Digest: &proto.PvtDataDigest{TxId: strings.Repeat("x", 16<<10-16)}})
	}
	element, err := protoext.NoopSign(&proto.GossipMessage{Content: &proto.GossipMessage_PrivateRes{PrivateRes: &proto.RemotePvtDataResponse{Elements: elements}}})
	require.NoError(t, err)
	snapshot, err := protoext.NoopSign(&proto.GossipMessage{
		Tag:     proto.GossipMessage_CHAN_OR_ORG,
		Channel: channelA,
		Content: &proto.GossipMessage_StateSnapshot{StateSnapshot: &proto.StateInfoSnapshot{Elements: []*proto.Envelope{element.Envelope}}},
	})
	require.NoError(t, err)
	require.Greater(t, gproto.Size(snapshot.Envelope), 256<<10)

	obs := &longestLineObserver{}
	defer flogging.SetObserver(flogging.SetObserver(obs))
	gc.HandleMessage(&receivedMsg{PKIID: pkiIDInOrg1, msg: snapshot})

	obs.mu.Lock()
	defer obs.mu.Unlock()
	require.NotZero(t, obs.longest)
	require.Less(t, obs.longest, 1024)
}

func TestStateInfoOfUnknownPeerIsLoggedBriefly(t *testing.T) {
	adapter := new(gossipAdapterMock)
	configureAdapter(adapter, discovery.NetworkMember{PKIid: pkiIDInOrg1})
	adapter.On("Gossip", mock.Anything)
	adapter.On("Forward", mock.Anything)
	adapter.On("DeMultiplex", mock.Anything)
	gc := NewGossipChannel(pkiIDInOrg1, orgInChannelA, &cryptoService{}, channelA, adapter, &joinChanMsg{}, disabledMetrics, nil)
	defer gc.Stop()

	// Snapshot elements are checked before their signatures, so the PKI-ID is whatever the sender put there.
	element, err := protoext.NoopSign(&proto.GossipMessage{
		Tag:     proto.GossipMessage_CHAN_OR_ORG,
		Content: &proto.GossipMessage_StateInfo{StateInfo: &proto.StateInfo{PkiId: bytes.Repeat([]byte{'x'}, 3<<20)}},
	})
	require.NoError(t, err)
	snapshot, err := protoext.NoopSign(&proto.GossipMessage{
		Tag:     proto.GossipMessage_CHAN_OR_ORG,
		Channel: channelA,
		Content: &proto.GossipMessage_StateSnapshot{StateSnapshot: &proto.StateInfoSnapshot{Elements: []*proto.Envelope{element.Envelope}}},
	})
	require.NoError(t, err)

	defer flogging.ActivateSpec(flogging.Global.Spec())
	flogging.ActivateSpec("debug")
	obs := &longestLineObserver{}
	defer flogging.SetObserver(flogging.SetObserver(obs))
	gc.HandleMessage(&receivedMsg{PKIID: pkiIDInOrg1, msg: snapshot})

	obs.mu.Lock()
	defer obs.mu.Unlock()
	require.NotZero(t, obs.longest)
	require.Less(t, obs.longest, 1024)
}
