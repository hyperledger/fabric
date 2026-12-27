/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package protoext

import (
	"fmt"

	"github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric/gossip/common"
	"google.golang.org/protobuf/proto"
)

// Fields of remote messages are described in full only up to these limits, so that
// the description of a message stays small whatever its size.
const (
	// Larger than any alive self-information, serialized identity or peer properties an honest peer sends.
	maxDescribedBytes   = common.MaxDescribedBytes
	maxDescribedDigests = 16
	// A private data digest carries a channel name (at most 249 bytes), a tx ID, two names and two numbers.
	maxDescribedPvtDigestBytes = 512
)

// MemberToString prints Endpoint and PKI-id
func MemberToString(m *gossip.Member) string {
	return fmt.Sprint("Membership: Endpoint:", common.TextPrefix(m.GetEndpoint()), " PKI-id:", common.HexPrefix(m.GetPkiId()))
}

// MembershipResponseToString of MembershipResponse prints number of Alive and number of Dead
func MembershipResponseToString(mr *gossip.MembershipResponse) string {
	return fmt.Sprintf("MembershipResponse with Alive: %d, Dead: %d", len(mr.GetAlive()), len(mr.GetDead()))
}

// AliveMessageToString of AliveMessage prints Alive Message, Identity and Timestamp
func AliveMessageToString(am *gossip.AliveMessage) string {
	if am.GetMembership() == nil {
		return "nil Membership"
	}
	var sI string
	if len(am.GetIdentity()) > maxDescribedBytes {
		sI = fmt.Sprintf("%d bytes", len(am.GetIdentity()))
	} else {
		serializeIdentity := &msp.SerializedIdentity{}
		if err := proto.Unmarshal(am.GetIdentity(), serializeIdentity); err == nil {
			sI = serializeIdentity.GetMspid() + string(serializeIdentity.GetIdBytes())
		}
	}
	return fmt.Sprint("Alive Message:", MemberToString(am.GetMembership()), "Identity:", sI, "Timestamp:", peerTimeToString(am.GetTimestamp()))
}

// peerTimeToString prints the two numbers only; the generated stringer would also print unknown fields.
func peerTimeToString(t *gossip.PeerTime) string {
	if t == nil {
		return "<nil>"
	}
	return fmt.Sprintf("inc_num:%d seq_num:%d", t.GetIncNum(), t.GetSeqNum())
}

// PayloadToString prints Block message: Data and seq
func PayloadToString(p *gossip.Payload) string {
	return fmt.Sprintf("Block message: {Data: %d bytes, seq: %d}", len(p.GetData()), p.GetSeqNum())
}

// DataUpdateToString prints Type, items and nonce
func DataUpdateToString(du *gossip.DataUpdate) string {
	mType := gossip.PullMsgType_name[int32(du.GetMsgType())]
	return fmt.Sprintf("Type: %s, items: %d, nonce: %d", mType, len(du.GetData()), du.GetNonce())
}

// StateInfoSnapshotToString prints items
func StateInfoSnapshotToString(sis *gossip.StateInfoSnapshot) string {
	return fmt.Sprintf("StateInfoSnapshot with %d items", len(sis.GetElements()))
}

// MembershipRequestToString prints self information
func MembershipRequestToString(mr *gossip.MembershipRequest) string {
	if mr.GetSelfInformation() == nil {
		return ""
	}
	size := len(mr.GetSelfInformation().GetPayload())
	if size > maxDescribedBytes {
		return fmt.Sprintf("Membership Request with self information of %d bytes", size)
	}
	signGM, err := EnvelopeToGossipMessage(mr.GetSelfInformation())
	if err != nil {
		return ""
	}
	// Describing anything but an alive message could recurse into nested requests.
	if !IsAliveMsg(signGM.GossipMessage) {
		return fmt.Sprintf("Membership Request with self information of a %T message (%d bytes)", signGM.GetContent(), size)
	}
	return fmt.Sprintf("Membership Request with self information of %s ", signGM.String())
}

// StateInfoPullRequestToString prints Channel MAC
func StateInfoPullRequestToString(sipr *gossip.StateInfoPullRequest) string {
	return fmt.Sprint("state_info_pull_req: Channel MAC:", common.HexPrefix(sipr.GetChannel_MAC()))
}

// StateInfoToString prints Timestamp and PKI-id
func StateInfoToString(si *gossip.StateInfo) string {
	var properties any = si.GetProperties()
	if size := proto.Size(si.GetProperties()); size > maxDescribedBytes {
		properties = fmt.Sprintf("%d bytes", size)
	}
	return fmt.Sprint("state_info_message: Timestamp:", peerTimeToString(si.GetTimestamp()), "PKI-id:", common.HexPrefix(si.GetPkiId()),
		" channel MAC:", common.HexPrefix(si.GetChannel_MAC()), " properties:", properties)
}

// formatDigests formats at most maxDescribedDigests digests, depending on the message type
func formatDigests(msgType gossip.PullMsgType, givenDigests [][]byte) []string {
	var digests []string
	for _, digest := range givenDigests[:min(len(givenDigests), maxDescribedDigests)] {
		switch msgType {
		case gossip.PullMsgType_BLOCK_MSG:
			digests = append(digests, common.TextPrefix(digest))
		case gossip.PullMsgType_IDENTITY_MSG:
			digests = append(digests, common.HexPrefix(digest))
		}
	}
	if len(givenDigests) > maxDescribedDigests {
		digests = append(digests, fmt.Sprintf("...(%d digests)", len(givenDigests)))
	}
	return digests
}

// DataDigestToString prints nonce, msg_type and digests
func DataDigestToString(dig *gossip.DataDigest) string {
	digests := formatDigests(dig.GetMsgType(), dig.GetDigests())
	return fmt.Sprintf("data_dig: nonce: %d , Msg_type: %s, digests: %v", dig.GetNonce(), dig.GetMsgType(), digests)
}

// DataRequestToString prints nonce, msg_type and digests
func DataRequestToString(dataReq *gossip.DataRequest) string {
	digests := formatDigests(dataReq.GetMsgType(), dataReq.GetDigests())
	return fmt.Sprintf("data request: nonce: %d , Msg_type: %s, digests: %v", dataReq.GetNonce(), dataReq.GetMsgType(), digests)
}

// LeadershipMessageToString prints PKI-id, Timestamp and Is Declaration
func LeadershipMessageToString(lm *gossip.LeadershipMessage) string {
	return fmt.Sprint("Leadership Message: PKI-id:", common.HexPrefix(lm.GetPkiId()), " Timestamp:", peerTimeToString(lm.GetTimestamp()),
		"Is Declaration ", lm.GetIsDeclaration())
}

// RemovePvtDataResponseToString returns a string representation of this RemotePvtDataResponse
func RemovePvtDataResponseToString(res *gossip.RemotePvtDataResponse) string {
	elements := res.GetElements()
	a := make([]string, 0, min(len(elements), maxDescribedDigests)+1)
	for _, el := range elements[:min(len(elements), maxDescribedDigests)] {
		var digest any = el.GetDigest()
		if size := proto.Size(el.GetDigest()); size > maxDescribedPvtDigestBytes {
			digest = fmt.Sprintf("digest of %d bytes", size)
		}
		a = append(a, fmt.Sprintf("%s with %d elements", digest, len(el.GetPayload())))
	}
	if len(elements) > maxDescribedDigests {
		a = append(a, fmt.Sprintf("...(%d elements)", len(elements)))
	}
	return fmt.Sprintf("%v", a)
}
