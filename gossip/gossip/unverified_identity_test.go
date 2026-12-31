/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package gossip

import (
	"testing"

	pg "github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric/gossip/api"
	"github.com/hyperledger/fabric/gossip/common"
	"github.com/hyperledger/fabric/gossip/identity"
	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/hyperledger/fabric/gossip/util"
	peergossip "github.com/hyperledger/fabric/internal/peer/gossip"
	"github.com/stretchr/testify/require"
)

// The service has no deserializer, hasher or policies, so it would panic if it did more than check the size.
func TestPulledIdentityAboveTheLimitIsNotParsed(t *testing.T) {
	store := &certStore{mcs: peergossip.NewMCS(nil, nil, nil, nil, nil), logger: util.GetLogger(util.GossipLogger, "")}
	for _, pkiID := range []string{"peer", ""} {
		m := &protoext.SignedGossipMessage{GossipMessage: &pg.GossipMessage{Tag: pg.GossipMessage_EMPTY, Content: &pg.GossipMessage_PeerIdentity{
			PeerIdentity: &pg.PeerIdentity{PkiId: []byte(pkiID), Cert: make([]byte, 64<<10+1)},
		}}}
		_, err := m.Sign(func([]byte) ([]byte, error) { return []byte("signature"), nil })
		require.NoError(t, err)
		require.Error(t, store.validateIdentityMsg(m))
	}
}

// An alive message stores the identity in it only if that identity signed the message.
func TestAliveMessageStoresOnlyTheIdentityOfItsSigner(t *testing.T) {
	mcs := &naiveCryptoService{}
	self := api.PeerIdentityType("self")
	peer := api.PeerIdentityType("peer")
	idMapper := identity.NewIdentityMapper(mcs, self, func(common.PKIidType, api.PeerIdentityType) {}, &orgCryptoService{})
	defer idMapper.Stop()
	adapter := &discoverySecurityAdapter{idMapper: idMapper, mcs: mcs, logger: util.GetLogger(util.GossipLogger, "")}

	alive := func(sign func([]byte) ([]byte, error)) *protoext.SignedGossipMessage {
		m := &protoext.SignedGossipMessage{GossipMessage: &pg.GossipMessage{Tag: pg.GossipMessage_EMPTY, Content: &pg.GossipMessage_AliveMsg{AliveMsg: &pg.AliveMessage{
			Membership: &pg.Member{PkiId: mcs.GetPKIidOfCert(peer)}, Timestamp: &pg.PeerTime{IncNum: 1, SeqNum: 1}, Identity: peer,
		}}}}
		_, err := m.Sign(sign)
		require.NoError(t, err)
		return m
	}

	anotherPeer := func([]byte) ([]byte, error) { return []byte("signature of another peer"), nil }
	secret := &pg.Secret{Content: &pg.Secret_InternalEndpoint{InternalEndpoint: "peer:7051"}}

	require.False(t, adapter.ValidateAliveMsg(alive(anotherPeer)))
	_, err := idMapper.Get(mcs.GetPKIidOfCert(peer))
	require.Error(t, err)

	m := alive(mcs.Sign)
	require.NoError(t, protoext.SignSecret(m.Envelope, anotherPeer, secret))
	require.False(t, adapter.ValidateAliveMsg(m))
	_, err = idMapper.Get(mcs.GetPKIidOfCert(peer))
	require.Error(t, err, "the identity must have signed the secret envelope too")

	m = alive(mcs.Sign)
	require.NoError(t, protoext.SignSecret(m.Envelope, mcs.Sign, secret))
	require.True(t, adapter.ValidateAliveMsg(m))
	stored, err := idMapper.Get(mcs.GetPKIidOfCert(peer))
	require.NoError(t, err)
	require.Equal(t, peer, stored)
}
