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

// memberWork is a member or an identity of a view, which a request copies and indexes once.
const memberWork = 2048

// views are what gossip tells a request about the peers, fetched once per request so that its queries and
// interests share them. Their size is known once they are fetched, so they are charged then.
type views struct {
	aliveByID  map[string]gossipdiscovery.NetworkMember
	identities api.PeerIdentitySet
	byPKIID    map[string]api.PeerIdentityInfo
	channels   map[string]gossipdiscovery.Members
}

// Alive returns the alive peers that fetch returns by PKI-ID, fetching them once per request.
func (w *Work) Alive(fetch func() gossipdiscovery.Members) (map[string]gossipdiscovery.NetworkMember, error) {
	if w.views.aliveByID == nil {
		alive := fetch()
		w.views.aliveByID = alive.ByID()
		if err := w.spend(uint64(len(alive)), memberWork); err != nil {
			return nil, err
		}
	}
	return w.views.aliveByID, nil
}

// Identities returns the peer identities that fetch returns, and by PKI-ID, fetching them once per request.
func (w *Work) Identities(fetch func() api.PeerIdentitySet) (api.PeerIdentitySet, map[string]api.PeerIdentityInfo, error) {
	if w.views.byPKIID == nil {
		w.views.identities = fetch()
		w.views.byPKIID = w.views.identities.ByID()
		if err := w.spend(uint64(len(w.views.identities)), memberWork); err != nil {
			return nil, nil, err
		}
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
		if err := w.spend(uint64(len(peers)), memberWork); err != nil {
			return nil, err
		}
	}
	return peers, nil
}

// Charge charges units of work the request does outside of the analyzer, before it does it.
func (w *Work) Charge(units uint64) error {
	return w.budget.Spend(units)
}
