/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package gossip

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/asn1"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/bccsp/utils"
	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/hyperledger/fabric-lib-go/common/flogging/floggingtest"
	gp "github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric/gossip/api"
	"github.com/hyperledger/fabric/gossip/common"
	"github.com/hyperledger/fabric/gossip/discovery"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

// fixedGossip has fixed views, and returns copies of them as gossip does.
type fixedGossip struct {
	Gossip
	identities api.PeerIdentitySet
	peers      []discovery.NetworkMember
}

func (g *fixedGossip) IdentityInfo() api.PeerIdentitySet { return slices.Clone(g.identities) }
func (g *fixedGossip) Peers() []discovery.NetworkMember  { return slices.Clone(g.peers) }
func (g *fixedGossip) SelfMembershipInfo() discovery.NetworkMember {
	return discovery.NetworkMember{PKIid: common.PKIidType("self"), Endpoint: "self"}
}

func longerIdentity(identity []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(slices.Clone(identity), 99, protowire.BytesType), make([]byte, maxPeerBytes))
}

// An identity as every kind of MSP encodes it is returned as it is, and in a longer encoding as its owner encodes it.
func TestEncodeIdentity(t *testing.T) {
	x509 := []byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n")
	idemix := protoutil.MarshalOrPanic(&msp.SerializedIdemixIdentity{NymX: []byte{1}, NymY: []byte{2}, Ou: []byte{3}, Role: []byte{4}, Proof: make([]byte, 700)})
	for name, idBytes := range map[string][]byte{"X.509": x509, "Idemix": idemix, "empty": nil} {
		t.Run(name, func(t *testing.T) {
			identity := api.PeerIdentityType(protoutil.MarshalOrPanic(&msp.SerializedIdentity{Mspid: "Org1MSP", IdBytes: idBytes}))
			require.Same(t, &identity[0], &encodeIdentity(identity)[0])
			require.Equal(t, identity, encodeIdentity(longerIdentity(identity)))
		})
	}
	other := api.PeerIdentityType("not an identity")
	require.Equal(t, other, encodeIdentity(other))
}

// An identity is encoded once while gossip stores it.
func TestIdentitiesAreEncodedOnce(t *testing.T) {
	g := &fixedGossip{}
	for i := range 3 {
		identity := protoutil.MarshalOrPanic(&msp.SerializedIdentity{Mspid: fmt.Sprintf("Org%dMSP", i), IdBytes: []byte("cert")})
		g.identities = append(g.identities, api.PeerIdentityInfo{PKIId: []byte{byte(i)}, Identity: longerIdentity(identity)})
	}
	support := NewDiscoverySupport(g)
	first := support.IdentityInfo()
	for i, info := range support.IdentityInfo() {
		require.Same(t, &first[i].Identity[0], &info.Identity[0])
	}

	// Gossip forgets an identity, and learns another copy of the next.
	g.identities = slices.Delete(g.identities, 0, 1)
	g.identities[0].Identity = slices.Clone(g.identities[0].Identity)
	current := support.IdentityInfo()
	require.Equal(t, first[1:], current)
	require.NotSame(t, &first[1].Identity[0], &current[0].Identity[0])
	require.Same(t, &first[2].Identity[0], &current[1].Identity[0])
	require.Len(t, support.encodings, 2)
}

// An ECDSA signature is returned as its algorithm makes it, and the others as they are.
func TestEncodeSignature(t *testing.T) {
	digest := make([]byte, 32)
	for _, curve := range []elliptic.Curve{elliptic.P256(), elliptic.P384(), elliptic.P521()} {
		key, err := ecdsa.GenerateKey(curve, rand.Reader)
		require.NoError(t, err)
		signature, err := ecdsa.SignASN1(rand.Reader, key, digest)
		require.NoError(t, err)
		require.Equal(t, signature, encodeSignature(signature))
		r, s, err := utils.UnmarshalECDSASignature(signature)
		require.NoError(t, err)
		within, err := asn1.Marshal(struct {
			R, S *big.Int
			More []byte
		}{r, s, make([]byte, maxPeerBytes)})
		require.NoError(t, err)
		for _, longer := range [][]byte{append(slices.Clone(signature), make([]byte, maxPeerBytes)...), within} {
			require.Equal(t, signature, encodeSignature(longer))
		}
	}
	largest, err := utils.MarshalECDSASignature(elliptic.P521().Params().N, elliptic.P521().Params().N)
	require.NoError(t, err)
	require.Len(t, largest, maxECDSASignature)

	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	require.Len(t, encodeSignature(ed25519.Sign(key, digest)), ed25519.SignatureSize)
	// RSA of 4096 bits, and ML-DSA-44 to 87. None of these is the encoding of an ECDSA signature.
	for _, size := range []int{512, 2420, 3309, 4627} {
		signature := bytes.Repeat([]byte{0x31}, size)
		require.Equal(t, signature, encodeSignature(signature))
	}
}

// The peers that are omitted are logged again after a minute, and those of each message apart.
func TestOmittedPeersAreLogged(t *testing.T) {
	large := func(name string) discovery.NetworkMember {
		return discovery.NetworkMember{PKIid: common.PKIidType(name), Endpoint: name + ".example.com", Envelope: &gp.Envelope{Payload: make([]byte, maxPeerBytes+1)}}
	}
	g := &fixedGossip{
		peers: []discovery.NetworkMember{large("a"), large("b")},
		identities: api.PeerIdentitySet{
			{PKIId: common.PKIidType("c"), Organization: api.OrgIdentityType("Org3MSP"), Identity: make([]byte, maxPeerBytes+1)},
		},
	}
	// A logger of its own, as the nodes of other tests may still log.
	defer func(l *flogging.FabricLogger) { logger = l }(logger)
	testLogger, logs := floggingtest.NewTestLogger(t)
	logger = testLogger
	support := NewDiscoverySupport(g)
	for range 3 {
		support.Peers()
		support.IdentityInfo()
	}
	require.Len(t, logs.MessagesContaining("Omitting"), 2)
	for _, text := range []string{
		"Omitting 2 peers", "alive message exceeds 65536 bytes", `61 of endpoint "a.example.com" with 65676 bytes`, `62 of endpoint "b.example.com"`,
		"Omitting 1 peers", "identity exceeds 65536 bytes", `63 of MSP "Org3MSP" with 65537 bytes`,
	} {
		require.Contains(t, strings.Join(logs.Messages(), "\n"), text)
	}

	support.warned[aliveMessage].Store(time.Now().Add(-time.Minute).UnixNano())
	support.Peers()
	require.Len(t, logs.MessagesContaining("Omitting"), 3)

	// A line names ten peers at most.
	logs.Reset()
	g.peers = slices.Repeat([]discovery.NetworkMember{large(strings.Repeat("d", 1000))}, 100)
	support.warned[aliveMessage].Store(0)
	support.Peers()
	require.Len(t, logs.Messages(), 1)
	require.Contains(t, logs.Messages()[0], "Omitting 100 peers")
	require.Less(t, len(logs.Messages()[0]), 4096)
}
