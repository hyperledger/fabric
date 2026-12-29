/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package discovery

import (
	"bytes"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	proto "github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric/gossip/common"
	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// A peer chooses the metadata of its own membership, and a refused membership request reports that peer.
func TestRefusedMembershipRequestDescribesMemberBounded(t *testing.T) {
	var reported atomic.Int64
	logger := flogging.MustGetLogger("gossip.discovery.membertest").WithOptions(zap.Hooks(func(e zapcore.Entry) error {
		if strings.Contains(e.Message, "shouldn't have sent one") {
			reported.CompareAndSwap(0, int64(len(e.Message)))
		}
		return nil
	}))
	discloseNothing := func(*NetworkMember) (Sieve, EnvelopeFilter) {
		return func(*protoext.SignedGossipMessage) bool { return false },
			func(m *protoext.SignedGossipMessage) *proto.Envelope { return m.Envelope }
	}
	inst := createDiscoveryInstanceWithAnchorPeerTracker(0, "refusing", nil, false, discloseNothing,
		func(*protoext.SignedGossipMessage) {}, defaultTestConfig, &mockAnchorPeerTracker{}, logger)
	defer inst.Stop()

	alive, err := protoext.NoopSign(&proto.GossipMessage{
		Tag: proto.GossipMessage_EMPTY,
		Content: &proto.GossipMessage_AliveMsg{AliveMsg: &proto.AliveMessage{
			Membership: &proto.Member{Endpoint: "localhost:1", PkiId: []byte("requester"), Metadata: bytes.Repeat([]byte{0xff}, 1<<20)},
			Timestamp:  &proto.PeerTime{IncNum: uint64(time.Now().UnixNano()), SeqNum: 1},
		}},
	})
	require.NoError(t, err)
	memReq, err := protoext.NoopSign(&proto.GossipMessage{
		Tag:     proto.GossipMessage_EMPTY,
		Content: &proto.GossipMessage_MemReq{MemReq: &proto.MembershipRequest{SelfInformation: alive.Envelope}},
	})
	require.NoError(t, err)
	inst.comm.incMsgs <- &dummyReceivedMessage{msg: memReq, info: &protoext.ConnectionInfo{ID: common.PKIidType("requester")}}

	require.Eventually(t, func() bool { return reported.Load() > 0 }, 30*time.Second, 10*time.Millisecond)
	require.Less(t, reported.Load(), int64(2048), "the member is described without its metadata")
}
