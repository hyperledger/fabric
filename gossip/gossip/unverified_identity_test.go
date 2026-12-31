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
	"github.com/stretchr/testify/require"
)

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

	require.False(t, adapter.ValidateAliveMsg(alive(func([]byte) ([]byte, error) { return []byte("signature of another peer"), nil })))
	_, err := idMapper.Get(mcs.GetPKIidOfCert(peer))
	require.Error(t, err)

	require.True(t, adapter.ValidateAliveMsg(alive(mcs.Sign)))
	stored, err := idMapper.Get(mcs.GetPKIidOfCert(peer))
	require.NoError(t, err)
	require.Equal(t, peer, stored)
}
