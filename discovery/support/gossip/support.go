/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package gossip

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hyperledger/fabric-lib-go/bccsp/utils"
	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric/gossip/api"
	"github.com/hyperledger/fabric/gossip/common"
	"github.com/hyperledger/fabric/gossip/discovery"
	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/hyperledger/fabric/protoutil"
	"google.golang.org/protobuf/proto"
)

var logger = flogging.MustGetLogger("discovery.gossip")

// maxPeerBytes bounds each message and the identity of another peer, as requests pay for them: the power of two at
// least twice the state info of a peer with 1000 chaincodes whose name and version take 26 bytes, 32 KB.
const maxPeerBytes = 64 << 10

//go:generate counterfeiter -o mocks/gossip.go -fake-name Gossip . Gossip

type Gossip interface {
	// IdentityInfo returns identity information about peers
	IdentityInfo() api.PeerIdentitySet
	// GetPeers returns the NetworkMembers considered alive
	Peers() []discovery.NetworkMember
	// PeersOfChannel returns the NetworkMembers considered alive
	// and also subscribed to the channel given
	PeersOfChannel(common.ChannelID) []discovery.NetworkMember
	// SelfChannelInfo returns the peer's latest StateInfo message of a given channel
	SelfChannelInfo(common.ChannelID) *protoext.SignedGossipMessage
	// SelfMembershipInfo returns the peer's membership information
	SelfMembershipInfo() discovery.NetworkMember
}

// message is what a peer sends that the limit applies to.
type message int

const (
	stateInfo message = iota
	aliveMessage
	identity
)

func (m message) String() string {
	return [...]string{"state info", "alive message", "identity"}[m]
}

// DiscoverySupport implements support that is used for service discovery
// that is obtained from gossip
type DiscoverySupport struct {
	Gossip
	// warned is when the peers omitted for each message were last logged, in nanoseconds.
	warned [identity + 1]atomic.Int64

	mutex sync.Mutex
	// encodings holds the encoding to list for each identity that gossip stores, by its first byte.
	encodings map[*byte]*encoding
}

// encoding is the encoding of an identity from its MSP ID and certificate, made once.
type encoding struct {
	once  sync.Once
	bytes api.PeerIdentityType
}

// NewDiscoverySupport creates a new DiscoverySupport
func NewDiscoverySupport(g Gossip) *DiscoverySupport {
	return &DiscoverySupport{Gossip: g, encodings: map[*byte]*encoding{}}
}

// ChannelExists returns whether a given channel exists or not
func (s *DiscoverySupport) ChannelExists(channel string) bool {
	return s.SelfChannelInfo(common.ChannelID(channel)) != nil
}

// PeersOfChannel returns the NetworkMembers considered alive and also subscribed to the channel given,
// without other peers whose StateInfo or identity exceeds maxPeerBytes
func (s *DiscoverySupport) PeersOfChannel(chain common.ChannelID) discovery.Members {
	msg := s.SelfChannelInfo(chain)
	if msg == nil {
		return nil
	}
	stateInf := msg.GetStateInfo()
	selfMember := discovery.NetworkMember{
		Properties: stateInf.GetProperties(),
		PKIid:      stateInf.GetPkiId(),
		Envelope:   msg.Envelope,
	}
	return append(s.withinLimit(stateInfo, s.Gossip.PeersOfChannel(chain)), selfMember)
}

// Peers returns the NetworkMembers considered alive, without other peers whose alive message or identity
// exceeds maxPeerBytes
func (s *DiscoverySupport) Peers() discovery.Members {
	peers := append(s.withinLimit(aliveMessage, s.Gossip.Peers()), sanitizeEnvelope(s.SelfMembershipInfo()))
	// Return only the peers that have an external endpoint
	return discovery.Members(peers).Filter(discovery.HasExternalEndpoint)
}

// IdentityInfo returns identity information about peers, without the identities of other peers that exceed maxPeerBytes
func (s *DiscoverySupport) IdentityInfo() api.PeerIdentitySet {
	identities, _ := s.identities()
	return identities
}

// identities returns the identities to list, and the PKI-IDs of the peers whose identity exceeds maxPeerBytes.
func (s *DiscoverySupport) identities() (api.PeerIdentitySet, map[string]struct{}) {
	identities := s.Gossip.IdentityInfo()
	s.encode(identities)
	var omitted omissions
	oversized := map[string]struct{}{}
	identities = slices.DeleteFunc(identities, func(info api.PeerIdentityInfo) bool {
		if len(info.Identity) <= maxPeerBytes || bytes.Equal(info.PKIId, s.SelfMembershipInfo().PKIid) {
			return false
		}
		oversized[string(info.PKIId)] = struct{}{}
		omitted.add(info.PKIId, "MSP", string(info.Organization), len(info.Identity))
		return true
	})
	s.warn(identity, omitted)
	return identities, oversized
}

// encode replaces each identity with its encoding, which is made once for each copy that gossip stores.
func (s *DiscoverySupport) encode(identities api.PeerIdentitySet) {
	encodings := make([]*encoding, len(identities))
	s.mutex.Lock()
	for i, info := range identities {
		e := s.encodings[firstByte(info.Identity)]
		if e == nil {
			e = &encoding{}
			s.encodings[firstByte(info.Identity)] = e
		}
		encodings[i] = e
	}
	if len(s.encodings) > len(identities) {
		// Gossip no longer stores some of them.
		clear(s.encodings)
		for i, info := range identities {
			s.encodings[firstByte(info.Identity)] = encodings[i]
		}
	}
	s.mutex.Unlock()
	for i, e := range encodings {
		e.once.Do(func() { e.bytes = encodeIdentity(identities[i].Identity) })
		identities[i].Identity = e.bytes
	}
}

func firstByte(identity api.PeerIdentityType) *byte {
	if len(identity) == 0 {
		return nil
	}
	return &identity[0]
}

// encodeIdentity returns the identity encoded from the MSP ID and the certificate, which are what its PKI-ID covers.
func encodeIdentity(stored api.PeerIdentityType) api.PeerIdentityType {
	id := &msp.SerializedIdentity{}
	if err := (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(stored, id); err != nil || proto.Size(id) >= len(stored) {
		return stored
	}
	return protoutil.MarshalOrPanic(id)
}

// withinLimit sanitizes the envelopes of the other peers, and returns those whose message, with its signature, and
// identity do not exceed maxPeerBytes.
func (s *DiscoverySupport) withinLimit(m message, peers []discovery.NetworkMember) []discovery.NetworkMember {
	_, oversized := s.identities()
	for i := range peers {
		peers[i] = sanitizeEnvelope(peers[i])
	}
	var omitted omissions
	peers = slices.DeleteFunc(peers, func(member discovery.NetworkMember) bool {
		if _, exists := oversized[string(member.PKIid)]; exists {
			return true
		}
		// The signature is listed too. It counts as at least maxECDSASignature, as the sizes below that vary.
		size := len(member.GetPayload()) + max(len(member.GetSignature()), maxECDSASignature)
		if size <= maxPeerBytes {
			return false
		}
		omitted.add(member.PKIid, "endpoint", member.Endpoint, size)
		return true
	})
	s.warn(m, omitted)
	return peers
}

// omissions describes the first peers that a view omits, and counts all of them.
type omissions struct {
	peers []string
	count int
}

func (o *omissions) add(peer common.PKIidType, kind, name string, size int) {
	if o.count++; o.count <= 10 {
		o.peers = append(o.peers, fmt.Sprintf("%.32x of %s %.64q with %d bytes", []byte(peer), kind, name, size))
	}
}

// warn logs the omitted peers, at most once a minute for each message, as every request meets the same peers.
func (s *DiscoverySupport) warn(m message, omitted omissions) {
	if omitted.count == 0 {
		return
	}
	if now, last := time.Now().UnixNano(), s.warned[m].Load(); now-last >= int64(time.Minute) && s.warned[m].CompareAndSwap(last, now) {
		logger.Warningf("Omitting %d peers from the answers of service discovery, as their %s exceeds %d bytes, among them: %s",
			omitted.count, m, maxPeerBytes, strings.Join(omitted.peers, "; "))
	}
}

// maxECDSASignature is the size of the longest encoding of an ECDSA signature, of curve P-521.
const maxECDSASignature = 139

// sanitizeEnvelope returns the member with only the payload and the signature in its envelope.
func sanitizeEnvelope(member discovery.NetworkMember) discovery.NetworkMember {
	e := member.Envelope
	if e == nil || e.GetSecretEnvelope() == nil && len(e.ProtoReflect().GetUnknown()) == 0 && len(e.GetSignature()) <= maxECDSASignature {
		return member
	}
	member.Envelope = &gossip.Envelope{
		Payload:   e.GetPayload(),
		Signature: encodeSignature(e.GetSignature()),
	}
	return member
}

// encodeSignature returns an ECDSA signature encoded from its r and s, which are all that its verification uses.
// Other signatures are returned as they are.
func encodeSignature(signature []byte) []byte {
	if len(signature) <= maxECDSASignature {
		return signature
	}
	r, s, err := utils.UnmarshalECDSASignature(signature)
	if err != nil {
		return signature
	}
	if encoded, err := utils.MarshalECDSASignature(r, s); err == nil && len(encoded) <= maxECDSASignature {
		return encoded
	}
	return signature
}
