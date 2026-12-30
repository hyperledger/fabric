/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package endorsement

import (
	"github.com/hyperledger/fabric/gossip/api"
	"github.com/hyperledger/fabric/gossip/common"
	gossipdiscovery "github.com/hyperledger/fabric/gossip/discovery"
)

// Work of a member of each view, which gossip copies for the request and the request indexes once: eight units
// per byte, for 1.8 to 3.2 times what the discovery support of gossip allocated per member when measured
// (1429 bytes for an alive peer, 875 for an identity and 641 for a peer of a channel).
const (
	memberWork   = 2048
	channelWork  = 1 << 14
	aliveWork    = 20480
	identityWork = 1 << 14
)

// views are what gossip tells a request about the peers, fetched once per request so that its queries and
// interests share them. Their size is known once they are fetched, so they are charged then, before they
// are indexed.
type views struct {
	fetchedAlive, fetchedIdentities bool
	aliveByID                       map[string]gossipdiscovery.NetworkMember
	identities                      api.PeerIdentitySet
	byPKIID                         map[string]api.PeerIdentityInfo
	channels                        map[string]gossipdiscovery.Members
}

// Alive returns the alive peers that fetch returns by PKI-ID, fetching them once per request.
func (w *Work) Alive(fetch func() gossipdiscovery.Members) (map[string]gossipdiscovery.NetworkMember, error) {
	if !w.views.fetchedAlive {
		w.views.fetchedAlive = true
		alive := fetch()
		if err := w.spend(uint64(len(alive)), aliveWork); err != nil {
			return nil, err
		}
		w.views.aliveByID = alive.ByID()
	}
	if w.views.aliveByID == nil {
		return nil, w.budget.Spend(0)
	}
	return w.views.aliveByID, nil
}

// Identities returns the peer identities that fetch returns, and by PKI-ID, fetching them once per request.
func (w *Work) Identities(fetch func() api.PeerIdentitySet) (api.PeerIdentitySet, map[string]api.PeerIdentityInfo, error) {
	if !w.views.fetchedIdentities {
		w.views.fetchedIdentities = true
		identities := fetch()
		if err := w.spend(uint64(len(identities)), identityWork); err != nil {
			return nil, nil, err
		}
		w.views.identities, w.views.byPKIID = identities, identities.ByID()
	}
	if w.views.byPKIID == nil {
		return nil, nil, w.budget.Spend(0)
	}
	return w.views.identities, w.views.byPKIID, nil
}

// PeersOfChannel returns the peers of the channel that fetch returns, fetching them once per request.
func (w *Work) PeersOfChannel(channel common.ChannelID, fetch func(common.ChannelID) gossipdiscovery.Members) (gossipdiscovery.Members, error) {
	peers, exists := w.views.channels[string(channel)]
	if !exists {
		peers = fetch(channel)
		if w.views.channels == nil {
			w.views.channels = make(map[string]gossipdiscovery.Members)
		}
		w.views.channels[string(channel)] = peers
		if err := w.spend(uint64(len(peers)), channelWork); err != nil {
			return nil, err
		}
	}
	return peers, w.budget.Spend(0)
}

// Charge charges units of work the request does outside of the analyzer, before it does it.
func (w *Work) Charge(units uint64) error {
	return w.budget.Spend(units)
}
