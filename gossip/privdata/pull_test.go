/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package privdata

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"sync"
	"testing"

	"github.com/hyperledger/fabric-lib-go/common/metrics/disabled"
	proto "github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric-protos-go-apiv2/ledger/rwset"
	mspproto "github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/core/common/privdata"
	"github.com/hyperledger/fabric/core/ledger"
	"github.com/hyperledger/fabric/core/transientstore"
	"github.com/hyperledger/fabric/gossip/api"
	"github.com/hyperledger/fabric/gossip/comm"
	"github.com/hyperledger/fabric/gossip/common"
	"github.com/hyperledger/fabric/gossip/discovery"
	"github.com/hyperledger/fabric/gossip/filter"
	"github.com/hyperledger/fabric/gossip/metrics"
	gmetricsmocks "github.com/hyperledger/fabric/gossip/metrics/mocks"
	privdatacommon "github.com/hyperledger/fabric/gossip/privdata/common"
	"github.com/hyperledger/fabric/gossip/privdata/mocks"
	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/hyperledger/fabric/gossip/util"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	pb "google.golang.org/protobuf/proto"
)

func init() {
	policy2Filter = make(map[privdata.CollectionAccessPolicy]privdata.Filter)
}

// protoMatcher is used to test that a slice of protos equals another slice of protos.
// This is needed because in general reflect.Equal(proto1, proto1) may not be true.
func protoMatcher(pvds ...*proto.PvtDataDigest) func([]*proto.PvtDataDigest) bool {
	return func(ipvds []*proto.PvtDataDigest) bool {
		if len(pvds) != len(ipvds) {
			return false
		}

		for i, pvd := range pvds {
			if !pb.Equal(pvd, ipvds[i]) {
				return false
			}
		}

		return true
	}
}

var (
	policyLock    sync.Mutex
	policy2Filter map[privdata.CollectionAccessPolicy]privdata.Filter
)

type mockCollectionStore struct {
	m            map[string]*mockCollectionAccess
	accessFilter privdata.Filter
}

func newCollectionStore() *mockCollectionStore {
	return &mockCollectionStore{
		m:            make(map[string]*mockCollectionAccess),
		accessFilter: nil,
	}
}

func (cs *mockCollectionStore) withPolicy(collection string, btl uint64) *mockCollectionAccess {
	coll := &mockCollectionAccess{cs: cs, btl: btl}
	cs.m[collection] = coll
	return coll
}

func (cs *mockCollectionStore) withAccessFilter(filter privdata.Filter) *mockCollectionStore {
	cs.accessFilter = filter
	return cs
}

func (cs mockCollectionStore) RetrieveCollectionAccessPolicy(cc privdata.CollectionCriteria) (privdata.CollectionAccessPolicy, error) {
	return cs.m[cc.Collection], nil
}

func (cs mockCollectionStore) RetrieveCollection(privdata.CollectionCriteria) (privdata.Collection, error) {
	panic("implement me")
}

func (cs mockCollectionStore) RetrieveCollectionConfig(privdata.CollectionCriteria) (*peer.StaticCollectionConfig, error) {
	panic("implement me")
}

func (cs mockCollectionStore) RetrieveCollectionConfigPackage(privdata.CollectionCriteria) (*peer.CollectionConfigPackage, error) {
	panic("implement me")
}

func (cs mockCollectionStore) RetrieveCollectionPersistenceConfigs(cc privdata.CollectionCriteria) (privdata.CollectionPersistenceConfigs, error) {
	return cs.m[cc.Collection], nil
}

func (cs mockCollectionStore) RetrieveReadWritePermission(cc privdata.CollectionCriteria, sp *peer.SignedProposal, qe ledger.QueryExecutor) (bool, bool, error) {
	panic("implement me")
}

func (cs mockCollectionStore) AccessFilter(channelName string, collectionPolicyConfig *peer.CollectionPolicyConfig) (privdata.Filter, error) {
	if cs.accessFilter != nil {
		return cs.accessFilter, nil
	}
	panic("implement me")
}

type mockCollectionAccess struct {
	cs  *mockCollectionStore
	btl uint64
}

func (mc *mockCollectionAccess) BlockToLive() uint64 {
	return mc.btl
}

func (mc *mockCollectionAccess) thatMapsTo(peers ...string) *mockCollectionStore {
	policyLock.Lock()
	defer policyLock.Unlock()
	policy2Filter[mc] = func(sd protoutil.SignedData) bool {
		for _, peer := range peers {
			if bytes.Equal(sd.Identity, []byte(peer)) {
				return true
			}
		}
		return false
	}
	return mc.cs
}

func (mc *mockCollectionAccess) MemberOrgs() map[string]struct{} {
	return nil
}

func (mc *mockCollectionAccess) AccessFilter() privdata.Filter {
	policyLock.Lock()
	defer policyLock.Unlock()
	return policy2Filter[mc]
}

func (mc *mockCollectionAccess) RequiredPeerCount() int {
	return 0
}

func (mc *mockCollectionAccess) MaximumPeerCount() int {
	return 0
}

func (mc *mockCollectionAccess) IsMemberOnlyRead() bool {
	return false
}

func (mc *mockCollectionAccess) IsMemberOnlyWrite() bool {
	return false
}

type dataRetrieverMock struct {
	mock.Mock
}

func (dr *dataRetrieverMock) CollectionRWSet(dig []*proto.PvtDataDigest, blockNum uint64) (Dig2PvtRWSetWithConfig, bool, error) {
	args := dr.Called(dig, blockNum)
	return args.Get(0).(Dig2PvtRWSetWithConfig), args.Bool(1), args.Error(2)
}

type receivedMsg struct {
	responseChan chan protoext.ReceivedMessage
	*comm.RemotePeer
	*protoext.SignedGossipMessage
}

func (msg *receivedMsg) Ack(_ error) {
}

func (msg *receivedMsg) Respond(message *proto.GossipMessage) {
	m, _ := protoext.NoopSign(message)
	msg.responseChan <- &receivedMsg{SignedGossipMessage: m, RemotePeer: &comm.RemotePeer{}}
}

func (msg *receivedMsg) GetGossipMessage() *protoext.SignedGossipMessage {
	return msg.SignedGossipMessage
}

func (msg *receivedMsg) GetSourceEnvelope() *proto.Envelope {
	panic("implement me")
}

func (msg *receivedMsg) GetConnectionInfo() *protoext.ConnectionInfo {
	return &protoext.ConnectionInfo{
		Identity: api.PeerIdentityType(msg.PKIID),
		Auth: &protoext.AuthInfo{
			SignedData: []byte{},
			Signature:  []byte{},
		},
	}
}

type mockGossip struct {
	mock.Mock
	msgChan chan protoext.ReceivedMessage
	id      *comm.RemotePeer
	network *gossipNetwork
}

func newMockGossip(id *comm.RemotePeer) *mockGossip {
	return &mockGossip{
		msgChan: make(chan protoext.ReceivedMessage),
		id:      id,
	}
}

func (g *mockGossip) PeerFilter(channel common.ChannelID, messagePredicate api.SubChannelSelectionCriteria) (filter.RoutingFilter, error) {
	for _, call := range g.ExpectedCalls {
		if call.Method == "PeerFilter" {
			args := g.Called(channel, messagePredicate)
			if args.Get(1) != nil {
				return nil, args.Get(1).(error)
			}
			return args.Get(0).(filter.RoutingFilter), nil
		}
	}
	return func(member discovery.NetworkMember) bool {
		return messagePredicate(api.PeerSignature{
			PeerIdentity: api.PeerIdentityType(member.PKIid),
		})
	}, nil
}

func (g *mockGossip) Send(msg *proto.GossipMessage, peers ...*comm.RemotePeer) {
	sMsg, _ := protoext.NoopSign(msg)
	for _, peer := range g.network.peers {
		if bytes.Equal(peer.id.PKIID, peers[0].PKIID) {
			peer.msgChan <- &receivedMsg{
				RemotePeer:          g.id,
				SignedGossipMessage: sMsg,
				responseChan:        g.msgChan,
			}
			return
		}
	}
}

func (g *mockGossip) PeersOfChannel(common.ChannelID) []discovery.NetworkMember {
	return g.Called().Get(0).([]discovery.NetworkMember)
}

func (g *mockGossip) Accept(acceptor common.MessageAcceptor, passThrough bool) (<-chan *proto.GossipMessage, <-chan protoext.ReceivedMessage) {
	return nil, g.msgChan
}

type peerData struct {
	id           string
	ledgerHeight uint64
}

func membership(knownPeers ...peerData) []discovery.NetworkMember {
	var peers []discovery.NetworkMember
	for _, peer := range knownPeers {
		peers = append(peers, discovery.NetworkMember{
			Endpoint: peer.id,
			PKIid:    common.PKIidType(peer.id),
			Properties: &proto.Properties{
				LedgerHeight: peer.ledgerHeight,
			},
		})
	}
	return peers
}

type gossipNetwork struct {
	peers []*mockGossip
}

func (gn *gossipNetwork) newPullerWithMetrics(metrics *metrics.PrivdataMetrics, id string, ps privdata.CollectionStore,
	factory CollectionAccessFactory, knownMembers ...discovery.NetworkMember,
) *puller {
	g := newMockGossip(&comm.RemotePeer{PKIID: common.PKIidType(id), Endpoint: id})
	g.network = gn
	g.On("PeersOfChannel", mock.Anything).Return(knownMembers)

	p := NewPuller(metrics, ps, g, &dataRetrieverMock{}, factory, "A", 10)
	gn.peers = append(gn.peers, g)
	return p
}

func (gn *gossipNetwork) newPuller(id string, ps privdata.CollectionStore, factory CollectionAccessFactory,
	knownMembers ...discovery.NetworkMember,
) *puller {
	metrics := metrics.NewGossipMetrics(&disabled.Provider{}).PrivdataMetrics
	return gn.newPullerWithMetrics(metrics, id, ps, factory, knownMembers...)
}

func newPRWSet() []util.PrivateRWSet {
	b1 := make([]byte, 10)
	b2 := make([]byte, 10)
	rand.Read(b1)
	rand.Read(b2)
	return []util.PrivateRWSet{b1, b2}
}

func TestPullerFromOnly1Peer(t *testing.T) {
	// Scenario: p1 pulls from p2 and not from p3
	// and succeeds - p1 asks from p2 (and not from p3!) for the
	// expected digest
	gn := &gossipNetwork{}
	policyStore := newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p2")
	factoryMock1 := &mocks.CollectionAccessFactory{}
	policyMock1 := &mocks.CollectionAccessPolicy{}
	Setup(policyMock1, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p2"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock1.On("AccessPolicy", mock.Anything, mock.Anything).Return(policyMock1, nil)
	p1 := gn.newPuller("p1", policyStore, factoryMock1, membership(peerData{"p2", uint64(1)}, peerData{"p3", uint64(1)})...)

	p2TransientStore := &util.PrivateRWSetWithConfig{
		RWSet: newPRWSet(),
		CollectionConfig: &peer.CollectionConfig{
			Payload: &peer.CollectionConfig_StaticCollectionConfig{
				StaticCollectionConfig: &peer.StaticCollectionConfig{
					Name: "col1",
				},
			},
		},
	}
	policyStore = newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p1")
	factoryMock2 := &mocks.CollectionAccessFactory{}
	policyMock2 := &mocks.CollectionAccessPolicy{}
	Setup(policyMock2, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p1"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock2.On("AccessPolicy", mock.Anything, mock.Anything).Return(policyMock2, nil)

	p2 := gn.newPuller("p2", policyStore, factoryMock2)
	dig := &proto.PvtDataDigest{
		TxId:       "txID1",
		Collection: "col1",
		Namespace:  "ns1",
	}

	store := Dig2PvtRWSetWithConfig{
		privdatacommon.DigKey{
			TxId:       "txID1",
			Collection: "col1",
			Namespace:  "ns1",
		}: p2TransientStore,
	}

	p2.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig)), uint64(0)).Return(store, true, nil)

	factoryMock3 := &mocks.CollectionAccessFactory{}
	policyMock3 := &mocks.CollectionAccessPolicy{}
	Setup(policyMock3, 1, 2, func(data protoutil.SignedData) bool {
		return false
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock3.On("AccessPolicy", mock.Anything, mock.Anything).Return(policyMock3, nil)

	p3 := gn.newPuller("p3", newCollectionStore(), factoryMock3)
	p3.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig)), uint64(0)).Run(func(_ mock.Arguments) {
		t.Fatal("p3 shouldn't have been selected for pull")
	})

	dasf := &digestsAndSourceFactory{}

	fetchedMessages, err := p1.fetch(dasf.mapDigest(toDigKey(dig)).toSources().create())
	rws1 := util.PrivateRWSet(fetchedMessages.AvailableElements[0].GetPayload()[0])
	rws2 := util.PrivateRWSet(fetchedMessages.AvailableElements[0].GetPayload()[1])
	fetched := []util.PrivateRWSet{rws1, rws2}
	require.NoError(t, err)
	require.Equal(t, p2TransientStore.RWSet, fetched)
}

func TestPullerDataNotAvailable(t *testing.T) {
	// Scenario: p1 pulls from p2 and not from p3
	// but the data in p2 doesn't exist
	gn := &gossipNetwork{}
	policyStore := newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p2")
	factoryMock := &mocks.CollectionAccessFactory{}
	factoryMock.On("AccessPolicy", mock.Anything, mock.Anything).Return(&mocks.CollectionAccessPolicy{}, nil)

	p1 := gn.newPuller("p1", policyStore, factoryMock, membership(peerData{"p2", uint64(1)}, peerData{"p3", uint64(1)})...)

	policyStore = newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p1")
	p2 := gn.newPuller("p2", policyStore, factoryMock)
	dig := &proto.PvtDataDigest{
		TxId:       "txID1",
		Collection: "col1",
		Namespace:  "ns1",
	}

	store := Dig2PvtRWSetWithConfig{
		privdatacommon.DigKey{
			TxId:       "txID1",
			Collection: "col1",
			Namespace:  "ns1",
		}: &util.PrivateRWSetWithConfig{
			RWSet: []util.PrivateRWSet{},
		},
	}

	p2.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig)), mock.Anything).Return(store, true, nil)

	p3 := gn.newPuller("p3", newCollectionStore(), factoryMock)
	p3.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig)), mock.Anything).Run(func(_ mock.Arguments) {
		t.Fatal("p3 shouldn't have been selected for pull")
	})

	dasf := &digestsAndSourceFactory{}
	fetchedMessages, err := p1.fetch(dasf.mapDigest(toDigKey(dig)).toSources().create())
	require.Empty(t, fetchedMessages.AvailableElements)
	require.NoError(t, err)
}

func TestPullerNoPeersKnown(t *testing.T) {
	// Scenario: p1 doesn't know any peer and therefore fails fetching
	gn := &gossipNetwork{}
	policyStore := newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p2", "p3")
	factoryMock := &mocks.CollectionAccessFactory{}
	factoryMock.On("AccessPolicy", mock.Anything, mock.Anything).Return(&mocks.CollectionAccessPolicy{}, nil)

	p1 := gn.newPuller("p1", policyStore, factoryMock)
	dasf := &digestsAndSourceFactory{}
	d2s := dasf.mapDigest(&privdatacommon.DigKey{Collection: "col1", TxId: "txID1", Namespace: "ns1"}).toSources().create()
	fetchedMessages, err := p1.fetch(d2s)
	require.Empty(t, fetchedMessages)
	require.Error(t, err)
	require.Contains(t, err.Error(), "Empty membership")
}

func TestPullPeerFilterError(t *testing.T) {
	// Scenario: p1 attempts to fetch for the wrong channel
	gn := &gossipNetwork{}
	policyStore := newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p2")
	factoryMock := &mocks.CollectionAccessFactory{}
	factoryMock.On("AccessPolicy", mock.Anything, mock.Anything).Return(&mocks.CollectionAccessPolicy{}, nil)

	p1 := gn.newPuller("p1", policyStore, factoryMock)
	gn.peers[0].On("PeerFilter", mock.Anything, mock.Anything).Return(nil, errors.New("Failed obtaining filter"))
	dasf := &digestsAndSourceFactory{}
	d2s := dasf.mapDigest(&privdatacommon.DigKey{Collection: "col1", TxId: "txID1", Namespace: "ns1"}).toSources().create()
	fetchedMessages, err := p1.fetch(d2s)
	require.Error(t, err)
	require.Contains(t, err.Error(), "Failed obtaining filter")
	require.Empty(t, fetchedMessages)
}

func TestPullerPeerNotEligible(t *testing.T) {
	// Scenario: p1 pulls from p2 or from p3
	// but it's not eligible for pulling data from p2 or from p3
	gn := &gossipNetwork{}
	policyStore := newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p2", "p3")
	factoryMock1 := &mocks.CollectionAccessFactory{}
	accessPolicyMock1 := &mocks.CollectionAccessPolicy{}
	Setup(accessPolicyMock1, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p2")) || bytes.Equal(data.Identity, []byte("p3"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock1.On("AccessPolicy", mock.Anything, mock.Anything).Return(accessPolicyMock1, nil)

	p1 := gn.newPuller("p1", policyStore, factoryMock1, membership(peerData{"p2", uint64(1)}, peerData{"p3", uint64(1)})...)

	policyStore = newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p2")
	factoryMock2 := &mocks.CollectionAccessFactory{}
	accessPolicyMock2 := &mocks.CollectionAccessPolicy{}
	Setup(accessPolicyMock2, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p2"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock2.On("AccessPolicy", mock.Anything, mock.Anything).Return(accessPolicyMock2, nil)

	p2 := gn.newPuller("p2", policyStore, factoryMock2)

	dig := &proto.PvtDataDigest{
		TxId:       "txID1",
		Collection: "col1",
		Namespace:  "ns1",
	}

	store := Dig2PvtRWSetWithConfig{
		privdatacommon.DigKey{
			TxId:       "txID1",
			Collection: "col1",
			Namespace:  "ns1",
		}: &util.PrivateRWSetWithConfig{
			RWSet: newPRWSet(),
			CollectionConfig: &peer.CollectionConfig{
				Payload: &peer.CollectionConfig_StaticCollectionConfig{
					StaticCollectionConfig: &peer.StaticCollectionConfig{
						Name: "col1",
					},
				},
			},
		},
	}

	p2.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig)), mock.Anything).Return(store, true, nil)

	policyStore = newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p3")
	factoryMock3 := &mocks.CollectionAccessFactory{}
	accessPolicyMock3 := &mocks.CollectionAccessPolicy{}
	Setup(accessPolicyMock3, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p3"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock3.On("AccessPolicy", mock.Anything, mock.Anything).Return(accessPolicyMock1, nil)

	p3 := gn.newPuller("p3", policyStore, factoryMock3)
	p3.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig)), mock.Anything).Return(store, true, nil)
	dasf := &digestsAndSourceFactory{}
	d2s := dasf.mapDigest(&privdatacommon.DigKey{Collection: "col1", TxId: "txID1", Namespace: "ns1"}).toSources().create()
	fetchedMessages, err := p1.fetch(d2s)
	require.Empty(t, fetchedMessages.AvailableElements)
	require.NoError(t, err)
}

func TestPullerDifferentPeersDifferentCollections(t *testing.T) {
	// Scenario: p1 pulls from p2 and from p3
	// and each has different collections
	gn := &gossipNetwork{}
	factoryMock1 := &mocks.CollectionAccessFactory{}
	accessPolicyMock1 := &mocks.CollectionAccessPolicy{}
	Setup(accessPolicyMock1, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p2")) || bytes.Equal(data.Identity, []byte("p3"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock1.On("AccessPolicy", mock.Anything, mock.Anything).Return(accessPolicyMock1, nil)

	policyStore := newCollectionStore().withPolicy("col2", uint64(100)).thatMapsTo("p2").withPolicy("col3", uint64(100)).thatMapsTo("p3")
	p1 := gn.newPuller("p1", policyStore, factoryMock1, membership(peerData{"p2", uint64(1)}, peerData{"p3", uint64(1)})...)

	p2TransientStore := &util.PrivateRWSetWithConfig{
		RWSet: newPRWSet(),
		CollectionConfig: &peer.CollectionConfig{
			Payload: &peer.CollectionConfig_StaticCollectionConfig{
				StaticCollectionConfig: &peer.StaticCollectionConfig{
					Name: "col2",
				},
			},
		},
	}

	policyStore = newCollectionStore().withPolicy("col2", uint64(100)).thatMapsTo("p1")
	factoryMock2 := &mocks.CollectionAccessFactory{}
	accessPolicyMock2 := &mocks.CollectionAccessPolicy{}
	Setup(accessPolicyMock2, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p1"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock2.On("AccessPolicy", mock.Anything, mock.Anything).Return(accessPolicyMock2, nil)

	p2 := gn.newPuller("p2", policyStore, factoryMock2)
	dig1 := &proto.PvtDataDigest{
		TxId:       "txID1",
		Collection: "col2",
		Namespace:  "ns1",
	}

	store1 := Dig2PvtRWSetWithConfig{
		privdatacommon.DigKey{
			TxId:       "txID1",
			Collection: "col2",
			Namespace:  "ns1",
		}: p2TransientStore,
	}

	p2.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig1)), mock.Anything).Return(store1, true, nil)

	p3TransientStore := &util.PrivateRWSetWithConfig{
		RWSet: newPRWSet(),
		CollectionConfig: &peer.CollectionConfig{
			Payload: &peer.CollectionConfig_StaticCollectionConfig{
				StaticCollectionConfig: &peer.StaticCollectionConfig{
					Name: "col3",
				},
			},
		},
	}

	store2 := Dig2PvtRWSetWithConfig{
		privdatacommon.DigKey{
			TxId:       "txID1",
			Collection: "col3",
			Namespace:  "ns1",
		}: p3TransientStore,
	}
	policyStore = newCollectionStore().withPolicy("col3", uint64(100)).thatMapsTo("p1")
	factoryMock3 := &mocks.CollectionAccessFactory{}
	accessPolicyMock3 := &mocks.CollectionAccessPolicy{}
	Setup(accessPolicyMock3, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p1"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock3.On("AccessPolicy", mock.Anything, mock.Anything).Return(accessPolicyMock3, nil)

	p3 := gn.newPuller("p3", policyStore, factoryMock3)
	dig2 := &proto.PvtDataDigest{
		TxId:       "txID1",
		Collection: "col3",
		Namespace:  "ns1",
	}

	p3.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig2)), mock.Anything).Return(store2, true, nil)

	dasf := &digestsAndSourceFactory{}
	fetchedMessages, err := p1.fetch(dasf.mapDigest(toDigKey(dig1)).toSources().mapDigest(toDigKey(dig2)).toSources().create())
	require.NoError(t, err)
	rws1 := util.PrivateRWSet(fetchedMessages.AvailableElements[0].GetPayload()[0])
	rws2 := util.PrivateRWSet(fetchedMessages.AvailableElements[0].GetPayload()[1])
	rws3 := util.PrivateRWSet(fetchedMessages.AvailableElements[1].GetPayload()[0])
	rws4 := util.PrivateRWSet(fetchedMessages.AvailableElements[1].GetPayload()[1])
	fetched := []util.PrivateRWSet{rws1, rws2, rws3, rws4}
	require.Contains(t, fetched, p2TransientStore.RWSet[0])
	require.Contains(t, fetched, p2TransientStore.RWSet[1])
	require.Contains(t, fetched, p3TransientStore.RWSet[0])
	require.Contains(t, fetched, p3TransientStore.RWSet[1])
}

func TestPullerRetries(t *testing.T) {
	// Scenario: p1 pulls from p2, p3, p4 and p5.
	// Only p3 considers p1 to be eligible to receive the data.
	// The rest consider p1 as not eligible.
	gn := &gossipNetwork{}
	factoryMock1 := &mocks.CollectionAccessFactory{}
	accessPolicyMock1 := &mocks.CollectionAccessPolicy{}
	Setup(accessPolicyMock1, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p2")) || bytes.Equal(data.Identity, []byte("p3")) ||
			bytes.Equal(data.Identity, []byte("p4")) ||
			bytes.Equal(data.Identity, []byte("p5"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock1.On("AccessPolicy", mock.Anything, mock.Anything).Return(accessPolicyMock1, nil)

	// p1
	policyStore := newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p2", "p3", "p4", "p5")
	p1 := gn.newPuller("p1", policyStore, factoryMock1, membership(peerData{"p2", uint64(1)},
		peerData{"p3", uint64(1)}, peerData{"p4", uint64(1)}, peerData{"p5", uint64(1)})...)

	// p2, p3, p4, and p5 have the same transient store
	transientStore := &util.PrivateRWSetWithConfig{
		RWSet: newPRWSet(),
		CollectionConfig: &peer.CollectionConfig{
			Payload: &peer.CollectionConfig_StaticCollectionConfig{
				StaticCollectionConfig: &peer.StaticCollectionConfig{
					Name: "col1",
				},
			},
		},
	}

	dig := &proto.PvtDataDigest{
		TxId:       "txID1",
		Collection: "col1",
		Namespace:  "ns1",
	}

	store := Dig2PvtRWSetWithConfig{
		privdatacommon.DigKey{
			TxId:       "txID1",
			Collection: "col1",
			Namespace:  "ns1",
		}: transientStore,
	}

	// p2
	policyStore = newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p2")
	factoryMock2 := &mocks.CollectionAccessFactory{}
	accessPolicyMock2 := &mocks.CollectionAccessPolicy{}
	Setup(accessPolicyMock2, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p2"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock2.On("AccessPolicy", mock.Anything, mock.Anything).Return(accessPolicyMock2, nil)

	p2 := gn.newPuller("p2", policyStore, factoryMock2)
	p2.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig)), uint64(0)).Return(store, true, nil)

	// p3
	policyStore = newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p1")
	factoryMock3 := &mocks.CollectionAccessFactory{}
	accessPolicyMock3 := &mocks.CollectionAccessPolicy{}
	Setup(accessPolicyMock3, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p1"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock3.On("AccessPolicy", mock.Anything, mock.Anything).Return(accessPolicyMock3, nil)

	p3 := gn.newPuller("p3", policyStore, factoryMock3)
	p3.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig)), uint64(0)).Return(store, true, nil)

	// p4
	policyStore = newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p4")
	factoryMock4 := &mocks.CollectionAccessFactory{}
	accessPolicyMock4 := &mocks.CollectionAccessPolicy{}
	Setup(accessPolicyMock4, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p4"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock4.On("AccessPolicy", mock.Anything, mock.Anything).Return(accessPolicyMock4, nil)

	p4 := gn.newPuller("p4", policyStore, factoryMock4)
	p4.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig)), uint64(0)).Return(store, true, nil)

	// p5
	policyStore = newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p5")
	factoryMock5 := &mocks.CollectionAccessFactory{}
	accessPolicyMock5 := &mocks.CollectionAccessPolicy{}
	Setup(accessPolicyMock5, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p5"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock5.On("AccessPolicy", mock.Anything, mock.Anything).Return(accessPolicyMock5, nil)

	p5 := gn.newPuller("p5", policyStore, factoryMock5)
	p5.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig)), uint64(0)).Return(store, true, nil)

	// Fetch from someone
	dasf := &digestsAndSourceFactory{}
	fetchedMessages, err := p1.fetch(dasf.mapDigest(toDigKey(dig)).toSources().create())
	require.NoError(t, err)
	rws1 := util.PrivateRWSet(fetchedMessages.AvailableElements[0].GetPayload()[0])
	rws2 := util.PrivateRWSet(fetchedMessages.AvailableElements[0].GetPayload()[1])
	fetched := []util.PrivateRWSet{rws1, rws2}
	require.NoError(t, err)
	require.Equal(t, transientStore.RWSet, fetched)
}

func TestPullerPreferEndorsers(t *testing.T) {
	// Scenario: p1 pulls from p2, p3, p4, p5
	// and the only endorser for col1 is p3, so it should be selected
	// at the top priority for col1.
	// for col2, only p2 should have the data, but its not an endorser of the data.
	gn := &gossipNetwork{}
	factoryMock := &mocks.CollectionAccessFactory{}
	accessPolicyMock := &mocks.CollectionAccessPolicy{}
	Setup(accessPolicyMock, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p2")) || bytes.Equal(data.Identity, []byte("p1"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock.On("AccessPolicy", mock.Anything, mock.Anything).Return(accessPolicyMock, nil)

	policyStore := newCollectionStore().
		withPolicy("col1", uint64(100)).
		thatMapsTo("p1", "p2", "p3", "p4", "p5").
		withPolicy("col2", uint64(100)).
		thatMapsTo("p1", "p2")
	p1 := gn.newPuller("p1", policyStore, factoryMock, membership(peerData{"p2", uint64(1)},
		peerData{"p3", uint64(1)}, peerData{"p4", uint64(1)}, peerData{"p5", uint64(1)})...)

	p3TransientStore := &util.PrivateRWSetWithConfig{
		RWSet: newPRWSet(),
		CollectionConfig: &peer.CollectionConfig{
			Payload: &peer.CollectionConfig_StaticCollectionConfig{
				StaticCollectionConfig: &peer.StaticCollectionConfig{
					Name: "col2",
				},
			},
		},
	}

	p2TransientStore := &util.PrivateRWSetWithConfig{
		RWSet: newPRWSet(),
		CollectionConfig: &peer.CollectionConfig{
			Payload: &peer.CollectionConfig_StaticCollectionConfig{
				StaticCollectionConfig: &peer.StaticCollectionConfig{
					Name: "col2",
				},
			},
		},
	}

	p2 := gn.newPuller("p2", policyStore, factoryMock)
	p3 := gn.newPuller("p3", policyStore, factoryMock)
	gn.newPuller("p4", policyStore, factoryMock)
	gn.newPuller("p5", policyStore, factoryMock)

	dig1 := &proto.PvtDataDigest{
		TxId:       "txID1",
		Collection: "col1",
		Namespace:  "ns1",
	}

	dig2 := &proto.PvtDataDigest{
		TxId:       "txID1",
		Collection: "col2",
		Namespace:  "ns1",
	}

	store := Dig2PvtRWSetWithConfig{
		privdatacommon.DigKey{
			TxId:       "txID1",
			Collection: "col1",
			Namespace:  "ns1",
		}: p3TransientStore,
		privdatacommon.DigKey{
			TxId:       "txID1",
			Collection: "col2",
			Namespace:  "ns1",
		}: p2TransientStore,
	}

	// We only define an action for dig2 on p2, and the test would fail with panic if any other peer is asked for
	// a private RWSet on dig2
	p2.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig2)), uint64(0)).Return(store, true, nil)

	// We only define an action for dig1 on p3, and the test would fail with panic if any other peer is asked for
	// a private RWSet on dig1
	p3.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig1)), uint64(0)).Return(store, true, nil)

	dasf := &digestsAndSourceFactory{}
	d2s := dasf.mapDigest(toDigKey(dig1)).toSources("p3").mapDigest(toDigKey(dig2)).toSources().create()
	fetchedMessages, err := p1.fetch(d2s)
	require.NoError(t, err)
	rws1 := util.PrivateRWSet(fetchedMessages.AvailableElements[0].GetPayload()[0])
	rws2 := util.PrivateRWSet(fetchedMessages.AvailableElements[0].GetPayload()[1])
	rws3 := util.PrivateRWSet(fetchedMessages.AvailableElements[1].GetPayload()[0])
	rws4 := util.PrivateRWSet(fetchedMessages.AvailableElements[1].GetPayload()[1])
	fetched := []util.PrivateRWSet{rws1, rws2, rws3, rws4}
	require.Contains(t, fetched, p3TransientStore.RWSet[0])
	require.Contains(t, fetched, p3TransientStore.RWSet[1])
	require.Contains(t, fetched, p2TransientStore.RWSet[0])
	require.Contains(t, fetched, p2TransientStore.RWSet[1])
}

func TestPullerFetchReconciledItemsPreferPeersFromOriginalConfig(t *testing.T) {
	// Scenario: p1 pulls from p2, p3, p4, p5
	// the only peer that was in the collection config while data was created for col1 is p3, so it should be selected
	// at the top priority for col1.
	// for col2, p3 was in the collection config while the data was created but was removed from collection and now only p2 should have the data.
	// so obviously p2 should be selected for col2.
	gn := &gossipNetwork{}
	factoryMock := &mocks.CollectionAccessFactory{}
	accessPolicyMock := &mocks.CollectionAccessPolicy{}
	Setup(accessPolicyMock, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p2")) || bytes.Equal(data.Identity, []byte("p1"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock.On("AccessPolicy", mock.Anything, mock.Anything).Return(accessPolicyMock, nil)

	policyStore := newCollectionStore().
		withPolicy("col1", uint64(100)).
		thatMapsTo("p1", "p2", "p3", "p4", "p5").
		withPolicy("col2", uint64(100)).
		thatMapsTo("p1", "p2").
		withAccessFilter(func(data protoutil.SignedData) bool {
			return bytes.Equal(data.Identity, []byte("p3"))
		})

	p1 := gn.newPuller("p1", policyStore, factoryMock, membership(peerData{"p2", uint64(1)},
		peerData{"p3", uint64(1)}, peerData{"p4", uint64(1)}, peerData{"p5", uint64(1)})...)

	p3TransientStore := &util.PrivateRWSetWithConfig{
		RWSet: newPRWSet(),
		CollectionConfig: &peer.CollectionConfig{
			Payload: &peer.CollectionConfig_StaticCollectionConfig{
				StaticCollectionConfig: &peer.StaticCollectionConfig{
					Name: "col2",
				},
			},
		},
	}

	p2TransientStore := &util.PrivateRWSetWithConfig{
		RWSet: newPRWSet(),
		CollectionConfig: &peer.CollectionConfig{
			Payload: &peer.CollectionConfig_StaticCollectionConfig{
				StaticCollectionConfig: &peer.StaticCollectionConfig{
					Name: "col2",
				},
			},
		},
	}

	p2 := gn.newPuller("p2", policyStore, factoryMock)
	p3 := gn.newPuller("p3", policyStore, factoryMock)
	gn.newPuller("p4", policyStore, factoryMock)
	gn.newPuller("p5", policyStore, factoryMock)

	dig1 := &proto.PvtDataDigest{
		TxId:       "txID1",
		Collection: "col1",
		Namespace:  "ns1",
	}

	dig2 := &proto.PvtDataDigest{
		TxId:       "txID1",
		Collection: "col2",
		Namespace:  "ns1",
	}

	store := Dig2PvtRWSetWithConfig{
		privdatacommon.DigKey{
			TxId:       "txID1",
			Collection: "col1",
			Namespace:  "ns1",
		}: p3TransientStore,
		privdatacommon.DigKey{
			TxId:       "txID1",
			Collection: "col2",
			Namespace:  "ns1",
		}: p2TransientStore,
	}

	// We only define an action for dig2 on p2, and the test would fail with panic if any other peer is asked for
	// a private RWSet on dig2
	p2.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig2)), uint64(0)).Return(store, true, nil)

	// We only define an action for dig1 on p3, and the test would fail with panic if any other peer is asked for
	// a private RWSet on dig1
	p3.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig1)), uint64(0)).Return(store, true, nil)

	d2cc := privdatacommon.Dig2CollectionConfig{
		privdatacommon.DigKey{
			TxId:       "txID1",
			Collection: "col1",
			Namespace:  "ns1",
		}: &peer.StaticCollectionConfig{
			Name: "col1",
		},
		privdatacommon.DigKey{
			TxId:       "txID1",
			Collection: "col2",
			Namespace:  "ns1",
		}: &peer.StaticCollectionConfig{
			Name: "col2",
		},
	}

	fetchedMessages, err := p1.FetchReconciledItems(d2cc)
	require.NoError(t, err)
	rws1 := util.PrivateRWSet(fetchedMessages.AvailableElements[0].GetPayload()[0])
	rws2 := util.PrivateRWSet(fetchedMessages.AvailableElements[0].GetPayload()[1])
	rws3 := util.PrivateRWSet(fetchedMessages.AvailableElements[1].GetPayload()[0])
	rws4 := util.PrivateRWSet(fetchedMessages.AvailableElements[1].GetPayload()[1])
	fetched := []util.PrivateRWSet{rws1, rws2, rws3, rws4}
	require.Contains(t, fetched, p3TransientStore.RWSet[0])
	require.Contains(t, fetched, p3TransientStore.RWSet[1])
	require.Contains(t, fetched, p2TransientStore.RWSet[0])
	require.Contains(t, fetched, p2TransientStore.RWSet[1])
}

func TestPullerAvoidPullingPurgedData(t *testing.T) {
	// Scenario: p1 missing private data for col1
	// p2 and p3 is suppose to have it, while p3 has more advanced
	// ledger and based on BTL already purged data for, so p1
	// suppose to fetch data only from p2
	gn := &gossipNetwork{}
	factoryMock := &mocks.CollectionAccessFactory{}
	accessPolicyMock := &mocks.CollectionAccessPolicy{}
	Setup(accessPolicyMock, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p1"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock.On("AccessPolicy", mock.Anything, mock.Anything).Return(accessPolicyMock, nil)

	policyStore := newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p1", "p2", "p3").
		withPolicy("col2", uint64(1000)).thatMapsTo("p1", "p2", "p3")

	// p2 is at ledger height 1, while p2 is at 111 which is beyond BTL defined for col1 (100)
	p1 := gn.newPuller("p1", policyStore, factoryMock, membership(peerData{"p2", uint64(1)},
		peerData{"p3", uint64(111)})...)

	privateData1 := &util.PrivateRWSetWithConfig{
		RWSet: newPRWSet(),
		CollectionConfig: &peer.CollectionConfig{
			Payload: &peer.CollectionConfig_StaticCollectionConfig{
				StaticCollectionConfig: &peer.StaticCollectionConfig{
					Name: "col1",
				},
			},
		},
	}
	privateData2 := &util.PrivateRWSetWithConfig{
		RWSet: newPRWSet(),
		CollectionConfig: &peer.CollectionConfig{
			Payload: &peer.CollectionConfig_StaticCollectionConfig{
				StaticCollectionConfig: &peer.StaticCollectionConfig{
					Name: "col2",
				},
			},
		},
	}

	p2 := gn.newPuller("p2", policyStore, factoryMock)
	p3 := gn.newPuller("p3", policyStore, factoryMock)

	dig1 := &proto.PvtDataDigest{
		TxId:       "txID1",
		Collection: "col1",
		Namespace:  "ns1",
	}

	dig2 := &proto.PvtDataDigest{
		TxId:       "txID1",
		Collection: "col2",
		Namespace:  "ns1",
	}

	store := Dig2PvtRWSetWithConfig{
		privdatacommon.DigKey{
			TxId:       "txID1",
			Collection: "col1",
			Namespace:  "ns1",
		}: privateData1,
		privdatacommon.DigKey{
			TxId:       "txID1",
			Collection: "col2",
			Namespace:  "ns1",
		}: privateData2,
	}

	p2.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig1)), 0).Return(store, true, nil)
	p3.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig1)), 0).Return(store, true, nil).
		Run(
			func(arg mock.Arguments) {
				require.Fail(t, "we should not fetch private data from peers where it was purged")
			},
		)

	p3.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig2)), uint64(0)).Return(store, true, nil)
	p2.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig2)), uint64(0)).Return(store, true, nil).
		Run(
			func(mock.Arguments) {
				require.Fail(t, "we should not fetch private data of collection2 from peer 2")
			},
		)

	dasf := &digestsAndSourceFactory{}
	d2s := dasf.mapDigest(toDigKey(dig1)).toSources("p3", "p2").mapDigest(toDigKey(dig2)).toSources("p3").create()
	// trying to fetch missing pvt data for block seq 1
	fetchedMessages, err := p1.fetch(d2s)

	require.NoError(t, err)
	require.Len(t, fetchedMessages.PurgedElements, 1)
	require.True(t, pb.Equal(dig1, fetchedMessages.PurgedElements[0]))
	p3.PrivateDataRetriever.(*dataRetrieverMock).AssertNumberOfCalls(t, "CollectionRWSet", 1)
}

type counterDataRetreiver struct {
	numberOfCalls int
	PrivateDataRetriever
}

func (c *counterDataRetreiver) CollectionRWSet(dig []*proto.PvtDataDigest, blockNum uint64) (Dig2PvtRWSetWithConfig, bool, error) {
	c.numberOfCalls += 1
	return c.PrivateDataRetriever.CollectionRWSet(dig, blockNum)
}

func (c *counterDataRetreiver) getNumberOfCalls() int {
	return c.numberOfCalls
}

func TestPullerIntegratedWithDataRetreiver(t *testing.T) {
	gn := &gossipNetwork{}

	ns1, ns2 := "testChaincodeName1", "testChaincodeName2"
	col1, col2 := "testCollectionName1", "testCollectionName2"

	ap := &mocks.CollectionAccessPolicy{}
	Setup(ap, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p1"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)

	factoryMock := &mocks.CollectionAccessFactory{}
	factoryMock.On("AccessPolicy", mock.Anything, mock.Anything).Return(ap, nil)

	policyStore := newCollectionStore().withPolicy(col1, uint64(1000)).thatMapsTo("p1", "p2").
		withPolicy(col2, uint64(1000)).thatMapsTo("p1", "p2")

	p1 := gn.newPuller("p1", policyStore, factoryMock, membership(peerData{"p2", uint64(10)})...)
	p2 := gn.newPuller("p2", policyStore, factoryMock, membership(peerData{"p1", uint64(1)})...)

	committer := &mocks.Committer{}
	tempdir := t.TempDir()
	storeProvider, err := transientstore.NewStoreProvider(tempdir, ledger.GoLevelDB)
	if err != nil {
		t.Fatalf("Failed to open store, got err %s", err)
		return
	}
	store, err := storeProvider.OpenStore("test")
	if err != nil {
		t.Fatalf("Failed to open store, got err %s", err)
		return
	}
	defer storeProvider.Close()
	result := []*ledger.TxPvtData{
		{
			WriteSet: &rwset.TxPvtReadWriteSet{
				DataModel: rwset.TxReadWriteSet_KV,
				NsPvtRwset: []*rwset.NsPvtReadWriteSet{
					pvtReadWriteSet(ns1, col1, []byte{1}),
					pvtReadWriteSet(ns1, col1, []byte{2}),
				},
			},
			SeqInBlock: 1,
		},
		{
			WriteSet: &rwset.TxPvtReadWriteSet{
				DataModel: rwset.TxReadWriteSet_KV,
				NsPvtRwset: []*rwset.NsPvtReadWriteSet{
					pvtReadWriteSet(ns2, col2, []byte{3}),
					pvtReadWriteSet(ns2, col2, []byte{4}),
				},
			},
			SeqInBlock: 2,
		},
	}

	committer.On("LedgerHeight").Return(uint64(10), nil)
	committer.On("GetPvtDataByNum", uint64(5), mock.Anything).Return(result, nil)
	historyRetreiver := &mocks.ConfigHistoryRetriever{}
	historyRetreiver.On("MostRecentCollectionConfigBelow", mock.Anything, ns1).Return(newCollectionConfig(col1), nil)
	historyRetreiver.On("MostRecentCollectionConfigBelow", mock.Anything, ns2).Return(newCollectionConfig(col2), nil)
	committer.On("GetConfigHistoryRetriever").Return(historyRetreiver, nil)

	dataRetreiver := &counterDataRetreiver{PrivateDataRetriever: NewDataRetriever("testchannel", store, committer), numberOfCalls: 0}
	p2.PrivateDataRetriever = dataRetreiver

	dig1 := &privdatacommon.DigKey{
		TxId:       "txID1",
		Collection: col1,
		Namespace:  ns1,
		BlockSeq:   5,
		SeqInBlock: 1,
	}

	dig2 := &privdatacommon.DigKey{
		TxId:       "txID1",
		Collection: col2,
		Namespace:  ns2,
		BlockSeq:   5,
		SeqInBlock: 2,
	}

	dasf := &digestsAndSourceFactory{}
	d2s := dasf.mapDigest(dig1).toSources("p2").mapDigest(dig2).toSources("p2").create()
	fetchedMessages, err := p1.fetch(d2s)
	require.NoError(t, err)
	require.Len(t, fetchedMessages.AvailableElements, 2)
	require.Equal(t, 1, dataRetreiver.getNumberOfCalls())
	require.Len(t, fetchedMessages.AvailableElements[0].GetPayload(), 2)
	require.Len(t, fetchedMessages.AvailableElements[1].GetPayload(), 2)
}

// memberOrgsAccessFactory derives the access policy from the collection config it is given,
// granting access to a requester whose identity is one of the MSP IDs in the member orgs policy.
type memberOrgsAccessFactory struct{}

func (memberOrgsAccessFactory) AccessPolicy(config *peer.CollectionConfig, _ string) (privdata.CollectionAccessPolicy, error) {
	identities := config.GetStaticCollectionConfig().GetMemberOrgsPolicy().GetSignaturePolicy().GetIdentities()
	if len(identities) == 0 {
		return nil, errors.New("collection config has no member orgs policy")
	}
	members := make(map[string]struct{}, len(identities))
	for _, identity := range identities {
		role := &mspproto.MSPRole{}
		if err := pb.Unmarshal(identity.GetPrincipal(), role); err != nil {
			return nil, err
		}
		members[role.GetMspIdentifier()] = struct{}{}
	}
	policy := &mocks.CollectionAccessPolicy{}
	Setup(policy, 1, 2, func(data protoutil.SignedData) bool {
		_, member := members[string(data.Identity)]
		return member
	}, members, false)
	return policy, nil
}

// transientStorePullerSetup describes the transient store and ledger state a pull request is
// served from. The ledger is at height 5 and the digest names a higher block, so the request is
// served from the transient store.
type transientStorePullerSetup struct {
	// ledgerPolicy is the member orgs policy of the collection config committed to the ledger.
	// A nil policy means the ledger holds no config for the collection.
	ledgerPolicy *peer.CollectionPolicyConfig
	// storedPolicy is the member orgs policy of the collection config the real private write set
	// was stored with. It differs from ledgerPolicy while a collection config update is in flight.
	storedPolicy *peer.CollectionPolicyConfig
	// forgedEntries is the number of entries another channel member pushed for the same txID
	// under forgedPolicy, each holding a write set that is not the private data of the block.
	forgedEntries int
	forgedPolicy  *peer.CollectionPolicyConfig
}

// newTransientStorePuller creates a puller that serves pull requests from a real transient store
// through the real dataRetriever. The transient store holds the real private write set for txID1,
// received by dissemination and therefore stored with EndorsedAt 0, plus the described forged
// entries for the same txID.
func newTransientStorePuller(t *testing.T, setup transientStorePullerSetup) (*puller, *proto.PvtDataDigest) {
	store := newTransientStore(t)
	t.Cleanup(store.tearDown)

	namespace, collection, txID := "ns1", "col1", "txID1"

	var ledgerConfigInfo *ledger.CollectionConfigInfo
	if setup.ledgerPolicy != nil {
		ledgerConfigInfo = &ledger.CollectionConfigInfo{
			CollectionConfig: &peer.CollectionConfigPackage{Config: []*peer.CollectionConfig{
				collectionConfigWithPolicy(collection, setup.ledgerPolicy, 1),
			}},
		}
	}

	committer := &mocks.Committer{}
	committer.On("LedgerHeight").Return(uint64(5), nil)
	historyRetriever := &mocks.ConfigHistoryRetriever{}
	historyRetriever.On("MostRecentCollectionConfigBelow", mock.Anything, namespace).Return(ledgerConfigInfo, nil)
	committer.On("GetConfigHistoryRetriever").Return(historyRetriever, nil)

	storedConfig := collectionConfigWithPolicy(collection, setup.storedPolicy, 1)
	require.NoError(t, store.Persist(txID, 5, transientStoreEntry(namespace, collection, []byte("private"), storedConfig)))
	forgedConfig := collectionConfigWithPolicy(collection, setup.forgedPolicy, 1)
	for range setup.forgedEntries {
		require.NoError(t, store.Persist(txID, 5, transientStoreEntry(namespace, collection, []byte("forged"), forgedConfig)))
	}

	gn := &gossipNetwork{}
	p := gn.newPuller("p1", newCollectionStore(), memberOrgsAccessFactory{})
	p.PrivateDataRetriever = NewDataRetriever("A", store.store, committer)

	// A block sequence above the ledger height makes the peer serve the request from the transient store.
	return p, &proto.PvtDataDigest{TxId: txID, Collection: collection, Namespace: namespace, BlockSeq: 6}
}

func pullRequestFrom(identity string, dig *proto.PvtDataDigest) protoext.ReceivedMessage {
	msg, err := protoext.NoopSign(&proto.GossipMessage{
		Channel: []byte("A"),
		Tag:     proto.GossipMessage_CHAN_ONLY,
		Content: &proto.GossipMessage_PrivateReq{
			PrivateReq: &proto.RemotePvtDataRequest{Digests: []*proto.PvtDataDigest{dig}},
		},
	})
	if err != nil {
		panic(err)
	}
	return &receivedMsg{
		RemotePeer:          &comm.RemotePeer{PKIID: common.PKIidType(identity), Endpoint: identity},
		SignedGossipMessage: msg,
	}
}

func TestPullerTransientStoreNonMemberWithForgedConfig(t *testing.T) {
	// Scenario: org2 is a channel member outside the collection. It pushed entries for txID1 whose
	// collection config lists org2 as a member, and now pulls txID1 for a block the peer has not
	// committed yet. The response must not contain any element, in particular not the real write set.
	//
	// Without the ledger config check the served config is that of the last entry iterated, and the
	// transient store iterates entries of a txID in random order, so the real entry wins for one in
	// forgedEntries+1 requests. Running the scenario over several fresh stores makes the leak show
	// up in all practical runs on such code, while the fixed code is deterministic.
	const stores, forgedEntries = 5, 100
	for i := range stores {
		t.Run(fmt.Sprintf("store%d", i), func(t *testing.T) {
			p, dig := newTransientStorePuller(t, transientStorePullerSetup{
				ledgerPolicy:  memberOrgsPolicy("org1"),
				storedPolicy:  memberOrgsPolicy("org1"),
				forgedEntries: forgedEntries,
				forgedPolicy:  memberOrgsPolicy("org2"),
			})

			require.Empty(t, p.createResponse(pullRequestFrom("org2", dig)))
		})
	}
}

func TestPullerTransientStoreMemberWithForgedEntries(t *testing.T) {
	// Scenario: org1 is a member of the collection and pulls txID1 while the transient store also
	// holds entries pushed by org2 under a collection config that names org2 instead. org1 must
	// receive the real write set, and not the forged ones: org1 is not eligible under the config
	// they were stored with, and a write set is only served to a requester that is eligible under
	// both the ledger config and the config the write set was stored with.
	const forgedEntries = 20
	p, dig := newTransientStorePuller(t, transientStorePullerSetup{
		ledgerPolicy:  memberOrgsPolicy("org1"),
		storedPolicy:  memberOrgsPolicy("org1"),
		forgedEntries: forgedEntries,
		forgedPolicy:  memberOrgsPolicy("org2"),
	})

	elements := p.createResponse(pullRequestFrom("org1", dig))
	require.Len(t, elements, 1)
	require.Equal(t, [][]byte{[]byte("private")}, elements[0].GetPayload())
}

func TestPullerTransientStoreForgedEntriesUnderLedgerPolicy(t *testing.T) {
	// Scenario: the entries org2 pushed for txID1 copy the collection config the ledger holds,
	// which org2 can read from the channel config. The config an entry was pushed with then says
	// nothing about whether the entry is genuine, so the forged write sets are relayed to org1
	// along with the real one and org1 discards them when it checks them against the hashes in
	// the block. org2 is still not a member of the collection and receives nothing. Validating
	// the sender when the push is received is what would stop the pollution itself.
	const forgedEntries = 20
	for _, requester := range []string{"org1", "org2"} {
		t.Run(requester, func(t *testing.T) {
			p, dig := newTransientStorePuller(t, transientStorePullerSetup{
				ledgerPolicy:  memberOrgsPolicy("org1"),
				storedPolicy:  memberOrgsPolicy("org1"),
				forgedEntries: forgedEntries,
				forgedPolicy:  memberOrgsPolicy("org1"),
			})

			elements := p.createResponse(pullRequestFrom(requester, dig))
			if requester == "org2" {
				require.Empty(t, elements)
				return
			}
			require.Len(t, elements, 1)
			payload := elements[0].GetPayload()
			require.Len(t, payload, forgedEntries+1)
			require.Contains(t, payload, []byte("private"))
		})
	}
}

func TestPullerTransientStoreConfigUpdateInFlight(t *testing.T) {
	// Scenario: a collection config update changes the collection's members between the block that
	// commits it and the block the pulled transaction is in, so the config the entry was stored
	// with and the config the peer finds in its ledger name different orgs. Whichever side of the
	// update the peer is on, a requester is served only when both configs make it a member.
	tests := []struct {
		name         string
		ledgerPolicy *peer.CollectionPolicyConfig
		storedPolicy *peer.CollectionPolicyConfig
		served       []string
		notServed    []string
	}{
		{
			// The peer has not committed the update that removed org2 from the collection, but the
			// endorser that disseminated the private data has, so the entry carries the new config
			// while the ledger lookup returns the one the update replaced. org2 can pick such a
			// peer from the ledger height gossip advertises, and the stored config is what keeps
			// the write set from being released to it under the config it was removed by.
			//
			// The same state is reached from the other direction, when the transaction was
			// endorsed before an update that added org2 and the peer has committed that update. In
			// that reading org2 is a member at the pulled block and the denial costs it the wait
			// until the block commits, after which the write set comes from the ledger. The peer
			// cannot tell the two apart, so it withholds in both.
			name:         "the stored config does not name the requester",
			ledgerPolicy: memberOrgsPolicy("org1", "org2"),
			storedPolicy: memberOrgsPolicy("org1"),
			served:       []string{"org1"},
			notServed:    []string{"org2"},
		},
		{
			// The ledger config is the one that grants, so an entry stored under a config that
			// names an org the committed config does not is served to neither.
			name:         "the ledger config does not name the requester",
			ledgerPolicy: memberOrgsPolicy("org1"),
			storedPolicy: memberOrgsPolicy("org1", "org2"),
			served:       []string{"org1"},
			notServed:    []string{"org2"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Serving a request does not change the peer's state, so one puller answers all of
			// the requesters. The transient store provider locks a file next to its directory,
			// which is why a subtest opens a single store.
			p, dig := newTransientStorePuller(t, transientStorePullerSetup{
				ledgerPolicy: test.ledgerPolicy,
				storedPolicy: test.storedPolicy,
				forgedPolicy: test.storedPolicy,
			})

			for _, requester := range test.served {
				elements := p.createResponse(pullRequestFrom(requester, dig))
				require.Len(t, elements, 1, requester)
				require.Equal(t, [][]byte{[]byte("private")}, elements[0].GetPayload(), requester)
			}
			for _, requester := range test.notServed {
				require.Empty(t, p.createResponse(pullRequestFrom(requester, dig)), requester)
			}
		})
	}
}

func TestPullerTransientStoreNoLedgerCollectionConfig(t *testing.T) {
	// Scenario: the ledger holds no collection config below the requested block, so there is no
	// committed config to grant access. Neither a member nor a non-member receives an element,
	// which is the fallback filterNotEligible applies to an empty write set list.
	p, dig := newTransientStorePuller(t, transientStorePullerSetup{
		storedPolicy:  memberOrgsPolicy("org1"),
		forgedEntries: 3,
		forgedPolicy:  memberOrgsPolicy("org2"),
	})

	require.Empty(t, p.createResponse(pullRequestFrom("org1", dig)))
	require.Empty(t, p.createResponse(pullRequestFrom("org2", dig)))
}

// newStoredConfigsPuller creates a puller whose retriever answers a pull request for txID1 from
// the transient store, with the given write sets and the collection configs they were stored
// with. It is the only way to reach filterNotEligible with the two out of step, since the real
// dataRetriever returns one stored config per write set.
func newStoredConfigsPuller(rwSets []util.PrivateRWSet, storedConfigs []*peer.CollectionConfig) (*puller, *proto.PvtDataDigest) {
	namespace, collection, txID := "ns1", "col1", "txID1"
	dig := &proto.PvtDataDigest{TxId: txID, Collection: collection, Namespace: namespace, BlockSeq: 6}

	results := Dig2PvtRWSetWithConfig{
		*toDigKey(dig): &util.PrivateRWSetWithConfig{
			RWSet:            rwSets,
			CollectionConfig: collectionConfigWithPolicy(collection, memberOrgsPolicy("org1"), 1),
			StoredConfigs:    storedConfigs,
		},
	}

	gn := &gossipNetwork{}
	p := gn.newPuller("p1", newCollectionStore(), memberOrgsAccessFactory{})
	retriever := &dataRetrieverMock{}
	// false is the transient store path, where the stored configs are what can withhold a write set.
	retriever.On("CollectionRWSet", mock.Anything, dig.GetBlockSeq()).Return(results, false, nil)
	p.PrivateDataRetriever = retriever

	return p, dig
}

func TestPullerTransientStoreStoredConfigsOutOfStep(t *testing.T) {
	// Scenario: a result served from the transient store does not carry one stored collection
	// config per write set. The stored config is what lets the peer withhold a write set that
	// the committed config alone would release, so the digest is answered with no element rather
	// than on the committed config alone, and no write set is served unchecked. org1 is a member
	// under the committed config, so it would receive the write sets if the check were skipped.
	ledgerConfig := collectionConfigWithPolicy("col1", memberOrgsPolicy("org1"), 1)
	rwSets := []util.PrivateRWSet{util.PrivateRWSet("private1"), util.PrivateRWSet("private2")}

	for _, test := range []struct {
		name          string
		storedConfigs []*peer.CollectionConfig
	}{
		{name: "no stored config at all", storedConfigs: nil},
		{name: "fewer stored configs than write sets", storedConfigs: []*peer.CollectionConfig{ledgerConfig}},
		{
			name:          "more stored configs than write sets",
			storedConfigs: []*peer.CollectionConfig{ledgerConfig, ledgerConfig, ledgerConfig},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			p, dig := newStoredConfigsPuller(rwSets, test.storedConfigs)
			require.Empty(t, p.createResponse(pullRequestFrom("org1", dig)))
		})
	}
}

func TestPullerTransientStoreNilStoredConfig(t *testing.T) {
	// Scenario: one of the write sets served from the transient store carries a nil stored
	// collection config. There is no verdict to withhold it by, so it is not served, while the
	// write set whose stored config names the requester still is.
	storedConfig := collectionConfigWithPolicy("col1", memberOrgsPolicy("org1"), 1)
	rwSets := []util.PrivateRWSet{util.PrivateRWSet("private1"), util.PrivateRWSet("private2")}

	p, dig := newStoredConfigsPuller(rwSets, []*peer.CollectionConfig{nil, storedConfig})
	elements := p.createResponse(pullRequestFrom("org1", dig))
	require.Len(t, elements, 1)
	require.Equal(t, [][]byte{[]byte("private2")}, elements[0].GetPayload())
}

func toDigKey(dig *proto.PvtDataDigest) *privdatacommon.DigKey {
	return &privdatacommon.DigKey{
		TxId:       dig.GetTxId(),
		BlockSeq:   dig.GetBlockSeq(),
		SeqInBlock: dig.GetSeqInBlock(),
		Namespace:  dig.GetNamespace(),
		Collection: dig.GetCollection(),
	}
}

func TestPullerMetrics(t *testing.T) {
	// Scenario: p1 pulls from p2 and sends metric reports
	gn := &gossipNetwork{}
	policyStore := newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p2")
	factoryMock1 := &mocks.CollectionAccessFactory{}
	policyMock1 := &mocks.CollectionAccessPolicy{}
	Setup(policyMock1, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p2"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock1.On("AccessPolicy", mock.Anything, mock.Anything).Return(policyMock1, nil)

	testMetricProvider := gmetricsmocks.TestUtilConstructMetricProvider()
	metrics := metrics.NewGossipMetrics(testMetricProvider.FakeProvider).PrivdataMetrics

	p1 := gn.newPullerWithMetrics(metrics, "p1", policyStore, factoryMock1, membership(peerData{"p2", uint64(1)})...)

	p2TransientStore := &util.PrivateRWSetWithConfig{
		RWSet: newPRWSet(),
		CollectionConfig: &peer.CollectionConfig{
			Payload: &peer.CollectionConfig_StaticCollectionConfig{
				StaticCollectionConfig: &peer.StaticCollectionConfig{
					Name: "col1",
				},
			},
		},
	}
	policyStore = newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p1")
	factoryMock2 := &mocks.CollectionAccessFactory{}
	policyMock2 := &mocks.CollectionAccessPolicy{}
	Setup(policyMock2, 1, 2, func(data protoutil.SignedData) bool {
		return bytes.Equal(data.Identity, []byte("p1"))
	}, map[string]struct{}{"org1": {}, "org2": {}}, false)
	factoryMock2.On("AccessPolicy", mock.Anything, mock.Anything).Return(policyMock2, nil)

	p2 := gn.newPullerWithMetrics(metrics, "p2", policyStore, factoryMock2)

	dig := &proto.PvtDataDigest{
		TxId:       "txID1",
		Collection: "col1",
		Namespace:  "ns1",
	}

	store := Dig2PvtRWSetWithConfig{
		privdatacommon.DigKey{
			TxId:       "txID1",
			Collection: "col1",
			Namespace:  "ns1",
		}: p2TransientStore,
	}

	p2.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.MatchedBy(protoMatcher(dig)),
		uint64(0)).Return(store, true, nil)

	dasf := &digestsAndSourceFactory{}

	fetchedMessages, err := p1.fetch(dasf.mapDigest(toDigKey(dig)).toSources().create())
	rws1 := util.PrivateRWSet(fetchedMessages.AvailableElements[0].GetPayload()[0])
	rws2 := util.PrivateRWSet(fetchedMessages.AvailableElements[0].GetPayload()[1])
	fetched := []util.PrivateRWSet{rws1, rws2}
	require.NoError(t, err)
	require.Equal(t, p2TransientStore.RWSet, fetched)

	require.Equal(
		t,
		[]string{"channel", "A"},
		testMetricProvider.FakePullDuration.WithArgsForCall(0),
	)
	require.Positive(t, testMetricProvider.FakePullDuration.ObserveArgsForCall(0))
	require.Equal(
		t,
		[]string{"channel", "A"},
		testMetricProvider.FakeRetrieveDuration.WithArgsForCall(0),
	)
	require.Positive(t, testMetricProvider.FakeRetrieveDuration.ObserveArgsForCall(0))
}
