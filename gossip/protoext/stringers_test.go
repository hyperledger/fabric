/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package protoext_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestMembershipResponseToString(t *testing.T) {
	mr := &gossip.MembershipResponse{
		Alive: envelopes(),
		Dead:  envelopes(),
	}
	output := "MembershipResponse with Alive: 1, Dead: 1"
	output = strings.ReplaceAll(output, " ", "")
	tmp := strings.ReplaceAll(protoext.MembershipResponseToString(mr), " ", "")
	require.Equal(t, output, tmp)
}

func TestMembershipRequestToString(t *testing.T) {
	gossipMessage := &gossip.GossipMessage{
		Nonce:   5,
		Channel: []byte("A"),
		Tag:     0,
		Content: &gossip.GossipMessage_DataMsg{
			DataMsg: &gossip.DataMessage{
				Payload: &gossip.Payload{
					SeqNum: 3,
					Data:   []byte{2, 2, 2, 2, 2},
				},
			},
		},
	}
	nn, _ := protoext.NoopSign(gossipMessage)
	sMsg := &protoext.SignedGossipMessage{
		GossipMessage: &gossip.GossipMessage{
			Tag:     gossip.GossipMessage_EMPTY,
			Nonce:   5,
			Channel: []byte("A"),
			Content: &gossip.GossipMessage_DataMsg{
				DataMsg: &gossip.DataMessage{
					Payload: &gossip.Payload{
						SeqNum: 3,
						Data:   []byte{2, 2, 2, 2, 2},
					},
				},
			},
		},
		Envelope: &gossip.Envelope{
			Payload:   nn.GetPayload(),
			Signature: []byte{0, 1, 2},
			SecretEnvelope: &gossip.SecretEnvelope{
				Payload:   []byte{0, 1, 2, 3, 4, 5},
				Signature: []byte{0, 1, 2},
			},
		},
	}
	mr := &gossip.MembershipRequest{
		SelfInformation: sMsg.Envelope,
		Known:           [][]byte{},
	}

	// Self information other than an alive message is only described by type and size.
	require.Equal(t, "Membership Request with self information of a *gossip.GossipMessage_DataMsg message (18 bytes)", protoext.MembershipRequestToString(mr))

	alive, _ := protoext.NoopSign(&gossip.GossipMessage{
		Tag: gossip.GossipMessage_EMPTY,
		Content: &gossip.GossipMessage_AliveMsg{AliveMsg: &gossip.AliveMessage{
			Membership: &gossip.Member{Endpoint: "localhost", PkiId: []byte{17}},
			Timestamp:  &gossip.PeerTime{IncNum: 1, SeqNum: 1},
		}},
	})
	output := "Membership Request with self information of GossipMessage: Channel: , nonce: 0, tag: EMPTY Alive Message:Membership: Endpoint:localhost PKI-id:11Identity:Timestamp:inc_num:1 seq_num:1, Envelope: 26 bytes, Signature: 0 bytes "
	output = strings.ReplaceAll(output, " ", "")
	tmp := strings.ReplaceAll(protoext.MembershipRequestToString(&gossip.MembershipRequest{SelfInformation: alive.Envelope}), " ", "")
	require.Equal(t, output, tmp)

	mr1 := &gossip.MembershipRequest{
		SelfInformation: &gossip.Envelope{
			Payload:   []byte{1, 2, 3},
			Signature: []byte{0, 1, 2},
			SecretEnvelope: &gossip.SecretEnvelope{
				Payload:   []byte{0, 1, 2, 3, 4, 5},
				Signature: []byte{0, 1, 2},
			},
		},
		Known: [][]byte{},
	}
	require.Empty(t, protoext.MembershipRequestToString(mr1))

	mr2 := &gossip.MembershipRequest{
		SelfInformation: nil,
		Known:           [][]byte{},
	}

	require.Empty(t, protoext.MembershipRequestToString(mr2))
}

// nestedMembershipRequest returns a membership request whose self information
// is itself a membership request, depth levels deep.
func nestedMembershipRequest(t *testing.T, depth int) *protoext.SignedGossipMessage {
	inner := &gossip.Envelope{}
	var m *gossip.GossipMessage
	for range depth {
		m = &gossip.GossipMessage{
			Tag:     gossip.GossipMessage_EMPTY,
			Content: &gossip.GossipMessage_MemReq{MemReq: &gossip.MembershipRequest{SelfInformation: inner}},
		}
		payload, err := proto.Marshal(m)
		require.NoError(t, err)
		inner = &gossip.Envelope{Payload: payload}
	}
	sm, err := protoext.NoopSign(m)
	require.NoError(t, err)
	return sm
}

func TestNestedMembershipRequestToStringIsBounded(t *testing.T) {
	// Both are below the size cutoff, so only the alive message check keeps them short.
	shallow := nestedMembershipRequest(t, 100)
	deep := nestedMembershipRequest(t, 500)
	require.Less(t, proto.Size(deep.Envelope), 16<<10)
	direct := protoext.MembershipRequestToString(deep.GetMemReq())
	require.Less(t, len(direct), 128)
	require.Contains(t, direct, "self information of a *gossip.GossipMessage_MemReq message")
	require.Less(t, len(deep.String()), 512)
	require.InDelta(t, len(shallow.String()), len(deep.String()), 8, "string length must not depend on nesting depth")

	// Above the cutoff the self information is described by its size alone.
	require.Contains(t, nestedMembershipRequest(t, 2000).String(), "Membership Request with self information of 23452 bytes")
}

func TestToStringMember(t *testing.T) {
	member := &gossip.Member{
		Endpoint: "localhost",
		Metadata: []byte{1, 2, 3, 4, 5},
		PkiId:    []byte{15},
	}
	output := "Membership: Endpoint:localhost PKI-id:0f"
	output = strings.ReplaceAll(output, " ", "")
	tmp := strings.ReplaceAll(protoext.MemberToString(member), " ", "")
	require.Equal(t, output, tmp)
}

func TestToStringAliveMessage(t *testing.T) {
	am1 := &gossip.AliveMessage{
		Membership: &gossip.Member{
			Endpoint: "localhost",
			Metadata: []byte{1, 2, 3, 4, 5},
			PkiId:    []byte{17},
		},
		Timestamp: &gossip.PeerTime{
			IncNum: 1,
			SeqNum: 1,
		},
		Identity: []byte("peerID1"),
	}
	output1 := "Alive Message:Membership: Endpoint:localhost PKI-id:11Identity:Timestamp:inc_num:1 seq_num:1 "
	output1 = strings.ReplaceAll(output1, " ", "")
	tmp1 := strings.ReplaceAll(protoext.AliveMessageToString(am1), " ", "")
	require.Equal(t, output1, tmp1)
	am2 := &gossip.AliveMessage{
		Membership: nil,
		Timestamp: &gossip.PeerTime{
			IncNum: 1,
			SeqNum: 1,
		},
		Identity: []byte("peerID1"),
	}
	output2 := "nil Membership"
	output2 = strings.ReplaceAll(output2, " ", "")
	tmp2 := strings.ReplaceAll(protoext.AliveMessageToString(am2), " ", "")
	require.Equal(t, output2, tmp2)
}

func TestToStringStateInfoPullRequest(t *testing.T) {
	// Create State info pull request
	sipr := &gossip.StateInfoPullRequest{
		Channel_MAC: []byte{17},
	}

	output := "state_info_pull_req: Channel MAC:11"
	output = strings.ReplaceAll(output, " ", "")
	tmp := strings.ReplaceAll(protoext.StateInfoPullRequestToString(sipr), " ", "")
	require.Equal(t, output, tmp)
}

func TestToStringStateInfo(t *testing.T) {
	si := &gossip.StateInfo{
		Timestamp: &gossip.PeerTime{
			IncNum: 1,
			SeqNum: 1,
		},
		PkiId:       []byte{17},
		Channel_MAC: []byte{17},
		Properties:  nil,
	}
	output := "state_info_message: Timestamp:inc_num:1 seq_num:1 PKI-id:11 channel MAC:11 properties:<nil>"
	output = strings.ReplaceAll(output, " ", "")
	tmp := strings.ReplaceAll(protoext.StateInfoToString(si), " ", "")
	require.Equal(t, output, tmp)
}

func TestToStringDataDigest(t *testing.T) {
	dig1 := &gossip.DataDigest{
		Nonce:   0,
		Digests: [][]byte{[]byte("msg1"), []byte("msg2"), []byte("msg3")},
		MsgType: gossip.PullMsgType_BLOCK_MSG,
	}
	output1 := "data_dig: nonce: 0 , Msg_type: BLOCK_MSG, digests: [msg1 msg2 msg3]"
	output1 = strings.ReplaceAll(output1, " ", "")
	tmp1 := strings.ReplaceAll(protoext.DataDigestToString(dig1), " ", "")
	require.Equal(t, output1, tmp1)
	dig2 := &gossip.DataDigest{
		Nonce:   0,
		Digests: [][]byte{[]byte("msg1"), []byte("msg2"), []byte("msg3")},
		MsgType: gossip.PullMsgType_IDENTITY_MSG,
	}
	output2 := "data_dig: nonce: 0 , Msg_type: IDENTITY_MSG, digests: [6d736731 6d736732 6d736733]"
	output2 = strings.ReplaceAll(output2, " ", "")
	tmp2 := strings.ReplaceAll(protoext.DataDigestToString(dig2), " ", "")
	require.Equal(t, output2, tmp2)
}

func TestToStringDataRequest(t *testing.T) {
	dataReq1 := &gossip.DataRequest{
		Nonce:   0,
		Digests: [][]byte{[]byte("msg1"), []byte("msg2"), []byte("msg3")},
		MsgType: gossip.PullMsgType_BLOCK_MSG,
	}
	output1 := "data request: nonce: 0 , Msg_type: BLOCK_MSG, digests: [msg1 msg2 msg3]"
	output1 = strings.ReplaceAll(output1, " ", "")
	tmp1 := strings.ReplaceAll(protoext.DataRequestToString(dataReq1), " ", "")
	require.Equal(t, output1, tmp1)
	dataReq2 := &gossip.DataRequest{
		Nonce:   0,
		Digests: [][]byte{[]byte("msg1"), []byte("msg2"), []byte("msg3")},
		MsgType: gossip.PullMsgType_IDENTITY_MSG,
	}
	output2 := "data request: nonce: 0 , Msg_type: IDENTITY_MSG, digests: [6d736731 6d736732 6d736733]"
	output2 = strings.ReplaceAll(output2, " ", "")
	tmp2 := strings.ReplaceAll(protoext.DataRequestToString(dataReq2), " ", "")
	require.Equal(t, output2, tmp2)
}

func TestToStringLeadershipMessage(t *testing.T) {
	lm := &gossip.LeadershipMessage{
		Timestamp: &gossip.PeerTime{
			IncNum: 1,
			SeqNum: 1,
		},
		PkiId:         []byte{17},
		IsDeclaration: true,
	}
	output := "Leadership Message: PKI-id:11 Timestamp:inc_num:1 seq_num:1 Is Declaration true"
	output = strings.ReplaceAll(output, " ", "")
	tmp := strings.ReplaceAll(protoext.LeadershipMessageToString(lm), " ", "")
	require.Equal(t, output, tmp)
}

func TestRemotePvtDataResponseToString(t *testing.T) {
	res := &gossip.RemotePvtDataResponse{
		Elements: []*gossip.PvtDataElement{
			{Digest: &gossip.PvtDataDigest{TxId: "tx-id"}, Payload: [][]byte{[]byte("abcde")}},
		},
	}

	output := `[tx_id:"tx-id"  with 1 elements]`
	output = strings.ReplaceAll(output, " ", "")
	tmp := strings.ReplaceAll(protoext.RemovePvtDataResponseToString(res), " ", "")
	require.Equal(t, output, tmp)
}

func TestStringOfOversizedMessageIsBounded(t *testing.T) {
	measure := measuresAllocations(t)
	big := bytes.Repeat([]byte{0xab}, 3<<20)
	text := strings.Repeat("a", 1<<20)
	manyDigests := func(n int, digest func(int) []byte) [][]byte {
		d := make([][]byte, n)
		for i := range d {
			d[i] = digest(i)
		}
		return d
	}
	member := &gossip.Member{Endpoint: text, PkiId: big[:1<<20], Metadata: big}
	alive := &gossip.GossipMessage{Tag: gossip.GossipMessage_EMPTY, Content: &gossip.GossipMessage_AliveMsg{
		AliveMsg: &gossip.AliveMessage{Membership: member, Identity: big},
	}}
	aliveEnv, err := protoext.NoopSign(alive)
	require.NoError(t, err)
	chaincodes := make([]*gossip.Chaincode, 100_000)
	for i := range chaincodes {
		chaincodes[i] = &gossip.Chaincode{Name: fmt.Sprintf("cc%d", i), Version: "1.0"}
	}

	for name, content := range map[string]*gossip.GossipMessage{
		"alive message":      alive,
		"membership request": {Content: &gossip.GossipMessage_MemReq{MemReq: &gossip.MembershipRequest{SelfInformation: aliveEnv.Envelope}}},
		"block digest": {Content: &gossip.GossipMessage_DataDig{DataDig: &gossip.DataDigest{
			MsgType: gossip.PullMsgType_BLOCK_MSG,
			Digests: manyDigests(1_000_000, func(i int) []byte { return fmt.Appendf(nil, "%d", i) }),
		}}},
		"identity request": {Content: &gossip.GossipMessage_DataReq{DataReq: &gossip.DataRequest{
			MsgType: gossip.PullMsgType_IDENTITY_MSG,
			Digests: manyDigests(100_000, func(int) []byte { return big[:1024] }),
		}}},
		"state info": {Channel: big[:1<<20], Content: &gossip.GossipMessage_StateInfo{StateInfo: &gossip.StateInfo{
			PkiId: big[:1<<20], Channel_MAC: big[:1<<20], Properties: &gossip.Properties{Chaincodes: chaincodes},
		}}},
		"state info pull request": {Content: &gossip.GossipMessage_StateInfoPullReq{StateInfoPullReq: &gossip.StateInfoPullRequest{Channel_MAC: big}}},
		"leadership message":      {Content: &gossip.GossipMessage_LeadershipMsg{LeadershipMsg: &gossip.LeadershipMessage{PkiId: big}}},
		"private data response": {Content: &gossip.GossipMessage_PrivateRes{PrivateRes: &gossip.RemotePvtDataResponse{
			Elements: []*gossip.PvtDataElement{{Digest: &gossip.PvtDataDigest{TxId: text}}},
		}}},
		"private data response with many large digests": {Content: &gossip.GossipMessage_PrivateRes{PrivateRes: &gossip.RemotePvtDataResponse{
			Elements: slices.Repeat([]*gossip.PvtDataElement{{Digest: &gossip.PvtDataDigest{TxId: text[:16<<10-16]}}}, 16),
		}}},
		"connection message": {Content: &gossip.GossipMessage_Conn{Conn: &gossip.ConnEstablish{Identity: big}}},
	} {
		t.Run(name, func(t *testing.T) {
			msg, err := protoext.NoopSign(content)
			require.NoError(t, err)
			var s string
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			s = msg.String()
			runtime.ReadMemStats(&after)
			require.Less(t, len(s), 4096)
			// The messages are megabytes large; describing them must not cost a copy of them.
			if measure {
				require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(256<<10))
			}
		})
	}
}

const isolatedTestEnv = "GOSSIP_PROTOEXT_ISOLATED_TEST"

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
