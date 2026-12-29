/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package privdata

import (
	"bytes"
	"strings"
	"sync"
	"testing"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/hyperledger/fabric-lib-go/common/metrics/disabled"
	proto "github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric-protos-go-apiv2/transientstore"
	"github.com/hyperledger/fabric/gossip/api"
	gcommon "github.com/hyperledger/fabric/gossip/common"
	"github.com/hyperledger/fabric/gossip/discovery"
	"github.com/hyperledger/fabric/gossip/metrics"
	privdatacommon "github.com/hyperledger/fabric/gossip/privdata/common"
	"github.com/hyperledger/fabric/gossip/privdata/mocks"
	"github.com/hyperledger/fabric/gossip/util"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// debugLogger returns a gossip logger with debug on, and the length of the first message containing marker.
func debugLogger(t *testing.T, name, marker string) (util.Logger, func() int) {
	spec := flogging.Global.Spec()
	t.Cleanup(func() { flogging.ActivateSpec(spec) })
	flogging.ActivateSpec(name + "=debug")
	var mu sync.Mutex
	length := 0
	logger := util.CapLogEntries(flogging.MustGetLogger(name).WithOptions(zap.Hooks(func(e zapcore.Entry) error {
		mu.Lock()
		defer mu.Unlock()
		if length == 0 && strings.Contains(e.Message, marker) {
			length = len(e.Message)
		}
		return nil
	})))
	return logger, func() int {
		mu.Lock()
		defer mu.Unlock()
		return length
	}
}

// Members advertise their own endpoints, and the dissemination plan lists those it selected.
func TestDisseminationPlanListsEndpointsBounded(t *testing.T) {
	logger, reported := debugLogger(t, "gossip.privdata.disttest", "Disseminating private RWSet")
	g := &gossipMock{Signature: []byte{3}, Message: []byte{6}, PeerIdentity: []byte{0}}
	g.On("PeersOfChannel", gcommon.ChannelID("test")).Return([]discovery.NetworkMember{
		{PKIid: gcommon.PKIidType{1}, Endpoint: strings.Repeat("e", 3<<20)},
	})
	g.On("IdentityInfo").Return(api.PeerIdentitySet{{PKIId: gcommon.PKIidType{1}, Organization: api.OrgIdentityType("org1")}})
	g.On("SendByCriteria", mock.Anything, mock.Anything).Return(nil)
	policy := &mocks.CollectionAccessPolicy{}
	Setup(policy, 1, 1, func(protoutil.SignedData) bool { return true }, map[string]struct{}{"org1": {}}, false)
	factory := &mocks.CollectionAccessFactory{}
	factory.On("AccessPolicy", mock.Anything, "test").Return(policy, nil)
	colConfig := &peer.CollectionConfig{Payload: &peer.CollectionConfig_StaticCollectionConfig{
		StaticCollectionConfig: &peer.StaticCollectionConfig{Name: "c1", RequiredPeerCount: 1, MaximumPeerCount: 1},
	}}

	d := NewDistributor("test", g, factory, metrics.NewGossipMetrics(&disabled.Provider{}).PrivdataMetrics, 0)
	d.(*distributorImpl).logger = logger
	pvtData := (&pvtDataFactory{}).addRWSet().addNSRWSet("ns1", "c1").create()
	err := d.Distribute("tx1", &transientstore.TxPvtReadWriteSetWithConfigInfo{
		PvtRwset:          pvtData[0].WriteSet,
		CollectionConfigs: map[string]*peer.CollectionConfigPackage{"ns1": {Config: []*peer.CollectionConfig{colConfig}}},
	}, 0)
	require.NoError(t, err)
	require.NotZero(t, reported())
	require.Less(t, reported(), 4096)
}

// The namespace and collection of a requested digest come from a block's transactions.
func TestPullRequestDebugLineIsBounded(t *testing.T) {
	logger, reported := debugLogger(t, "gossip.privdata.pulltest", "a request for")
	long := strings.Repeat("c", 1<<20)
	gn := &gossipNetwork{}
	policy1 := &mocks.CollectionAccessPolicy{}
	Setup(policy1, 1, 2, func(data protoutil.SignedData) bool { return bytes.Equal(data.Identity, []byte("p2")) }, map[string]struct{}{"org1": {}}, false)
	factory1 := &mocks.CollectionAccessFactory{}
	factory1.On("AccessPolicy", mock.Anything, mock.Anything).Return(policy1, nil)
	p1 := gn.newPuller("p1", newCollectionStore().withPolicy(long, 100).thatMapsTo("p2"), factory1, membership(peerData{"p2", 1})...)
	p1.logger = logger

	policy2 := &mocks.CollectionAccessPolicy{}
	Setup(policy2, 1, 2, func(data protoutil.SignedData) bool { return bytes.Equal(data.Identity, []byte("p1")) }, map[string]struct{}{"org1": {}}, false)
	factory2 := &mocks.CollectionAccessFactory{}
	factory2.On("AccessPolicy", mock.Anything, mock.Anything).Return(policy2, nil)
	p2 := gn.newPuller("p2", newCollectionStore().withPolicy(long, 100).thatMapsTo("p1"), factory2)
	dig := &proto.PvtDataDigest{TxId: "txID1", Namespace: long, Collection: long}
	p2.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig)), uint64(0)).Return(Dig2PvtRWSetWithConfig{
		privdatacommon.DigKey{TxId: "txID1", Namespace: long, Collection: long}: &util.PrivateRWSetWithConfig{
			RWSet: newPRWSet(),
			CollectionConfig: &peer.CollectionConfig{Payload: &peer.CollectionConfig_StaticCollectionConfig{
				StaticCollectionConfig: &peer.StaticCollectionConfig{Name: long},
			}},
		},
	}, true, nil)

	fetched, err := p1.fetch((&digestsAndSourceFactory{}).mapDigest(toDigKey(dig)).toSources().create())
	require.NoError(t, err)
	require.Len(t, fetched.AvailableElements, 1)
	require.NotZero(t, reported())
	require.Less(t, reported(), 4096)
}
