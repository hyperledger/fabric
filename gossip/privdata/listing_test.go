/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package privdata

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/bccsp/factory"
	"github.com/hyperledger/fabric-lib-go/common/flogging"
	mspproto "github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	db "github.com/hyperledger/fabric/common/ledger"
	util2 "github.com/hyperledger/fabric/common/util"
	"github.com/hyperledger/fabric/core/ledger"
	"github.com/hyperledger/fabric/core/transientstore"
	privdatacommon "github.com/hyperledger/fabric/gossip/privdata/common"
	"github.com/hyperledger/fabric/gossip/privdata/mocks"
	"github.com/hyperledger/fabric/gossip/util"
	mspmgmt "github.com/hyperledger/fabric/msp/mgmt"
	msptesttools "github.com/hyperledger/fabric/msp/mgmt/testtools"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
)

func TestWarningsListAtMostSixteenKeys(t *testing.T) {
	keys := rwsetKeys{}
	for i := range 500 {
		keys[rwSetKey{txID: fmt.Sprintf("tx%d", i), namespace: "marbles", collection: "collectionMarbles"}] = rwsetInfo{}
	}
	lines := strings.Split(strings.TrimSuffix(keys.String(), "\n"), "\n")
	require.Len(t, lines, 17)
	require.Equal(t, "...(500 in total)", lines[16])

	few := rwsetKeys{{txID: "tx1"}: rwsetInfo{}}
	require.Equal(t, "txID: tx1, seq: 0, namespace: , collection: \n", few.String())

	require.Equal(t, "[1 2 3]", firstItems([]int{1, 2, 3}))
	many := make([]int, 40)
	require.Equal(t, fmt.Sprint(many[:16])+" ...(40 in total)", firstItems(many))
}

type warningRecorder struct {
	mu       sync.Mutex
	warnings []string
}

func (r *warningRecorder) Check(zapcore.Entry, *zapcore.CheckedEntry) {}

func (r *warningRecorder) WriteEntry(e zapcore.Entry, _ []zapcore.Field) {
	if e.Level != zapcore.WarnLevel {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.warnings = append(r.warnings, e.Message)
}

func (r *warningRecorder) find(t *testing.T, prefix string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range r.warnings {
		if strings.HasPrefix(w, prefix) {
			return w
		}
	}
	t.Fatalf("no warning starting with %q", prefix)
	return ""
}

func TestNoAvailablePeersWarningListsFirstDigests(t *testing.T) {
	// p2 serves col1 but has none of its 20 write sets; p3 and p4 serve col2 and have its write set.
	// Whichever of them is not asked in the first round cannot serve col1 in the second.
	gn := &gossipNetwork{}
	factoryMock := &mocks.CollectionAccessFactory{}
	factoryMock.On("AccessPolicy", mock.Anything, mock.Anything).Return(&mocks.CollectionAccessPolicy{}, nil)
	policyStore := newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p2").withPolicy("col2", uint64(100)).thatMapsTo("p3", "p4")
	p1 := gn.newPuller("p1", policyStore, factoryMock,
		membership(peerData{"p2", uint64(1)}, peerData{"p3", uint64(1)}, peerData{"p4", uint64(1)})...)

	missing := Dig2PvtRWSetWithConfig{}
	dasf := &digestsAndSourceFactory{}
	for i := range 20 {
		dig := privdatacommon.DigKey{TxId: fmt.Sprintf("txID%d", i), Collection: "col1", Namespace: "ns1"}
		missing[dig] = &util.PrivateRWSetWithConfig{RWSet: []util.PrivateRWSet{}}
		dasf.mapDigest(&dig).toSources()
	}
	p2 := gn.newPuller("p2", newCollectionStore().withPolicy("col1", uint64(100)).thatMapsTo("p1"), factoryMock)
	p2.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.Anything, mock.Anything).Return(missing, true, nil)

	col2Dig := privdatacommon.DigKey{TxId: "txID20", Collection: "col2", Namespace: "ns1"}
	dasf.mapDigest(&col2Dig).toSources()
	available := Dig2PvtRWSetWithConfig{col2Dig: &util.PrivateRWSetWithConfig{
		RWSet: newPRWSet(),
		CollectionConfig: &peer.CollectionConfig{Payload: &peer.CollectionConfig_StaticCollectionConfig{
			StaticCollectionConfig: &peer.StaticCollectionConfig{Name: "col2"},
		}},
	}}
	for _, name := range []string{"p3", "p4"} {
		accessPolicy := &mocks.CollectionAccessPolicy{}
		Setup(accessPolicy, 1, 2, func(data protoutil.SignedData) bool {
			return bytes.Equal(data.Identity, []byte("p1"))
		}, map[string]struct{}{"org1": {}, "org2": {}}, false)
		accessFactory := &mocks.CollectionAccessFactory{}
		accessFactory.On("AccessPolicy", mock.Anything, mock.Anything).Return(accessPolicy, nil)
		server := gn.newPuller(name, newCollectionStore().withPolicy("col2", uint64(100)).thatMapsTo("p1"), accessFactory)
		server.PrivateDataRetriever.(*dataRetrieverMock).On("CollectionRWSet", mock.Anything, mock.Anything).Return(available, true, nil)
	}

	recorder := &warningRecorder{}
	defer flogging.SetObserver(flogging.SetObserver(recorder))
	fetched, err := p1.fetch(dasf.create())
	require.NoError(t, err)
	require.Len(t, fetched.AvailableElements, 1)
	require.Contains(t, recorder.find(t, "No available peers for digests request"), "...(20 in total)")
}

func TestFetchFailureWarningsListFirstKeys(t *testing.T) {
	require.NoError(t, msptesttools.LoadMSPSetupForTesting())
	identity, err := mspmgmt.GetLocalMSP(factory.GetDefault()).GetDefaultSigningIdentity()
	require.NoError(t, err)
	serializedID, err := identity.Serialize()
	require.NoError(t, err)
	signature, err := identity.Sign([]byte{1, 2, 3})
	require.NoError(t, err)
	selfSignedData := protoutil.SignedData{Identity: serializedID, Signature: signature, Data: []byte{1, 2, 3}}
	endorser := protoutil.MarshalOrPanic(&mspproto.SerializedIdentity{
		Mspid:   identity.GetMSPIdentifier(),
		IdBytes: fmt.Appendf(nil, "p0%s", identity.GetMSPIdentifier()),
	})
	ts := testSupport{
		preHash:            []byte("rws-pre-image"),
		hash:               util2.ComputeSHA256([]byte("rws-pre-image")),
		channelID:          "testchannelid",
		blockNum:           uint64(1),
		endorsers:          []string{identity.GetMSPIdentifier()},
		peerSelfSignedData: selfSignedData,
	}

	// A block of 20 transactions whose private data no peer can deliver.
	var expectedDigKeys []privdatacommon.DigKey
	var pvtdataToRetrieve []*ledger.TxPvtdataInfo
	for i := range 20 {
		txID := fmt.Sprintf("tx%d", i)
		expectedDigKeys = append(expectedDigKeys, privdatacommon.DigKey{TxId: txID, Namespace: "ns1", Collection: "c1", BlockSeq: ts.blockNum, SeqInBlock: uint64(i + 1)})
		pvtdataToRetrieve = append(pvtdataToRetrieve, &ledger.TxPvtdataInfo{
			TxID:                  txID,
			SeqInBlock:            uint64(i + 1),
			CollectionPvtdataInfo: []*ledger.CollectionPvtdataInfo{collectionPvtdataInfoFromTemplate("ns1", "c1", identity.GetMSPIdentifier(), ts.hash, endorser, signature)},
		})
	}
	storeProvider, err := transientstore.NewStoreProvider(t.TempDir(), db.GoLevelDB)
	require.NoError(t, err)
	defer storeProvider.Close()
	store, err := storeProvider.OpenStore(ts.channelID)
	require.NoError(t, err)
	config := testConfig
	config.PullRetryThreshold = time.Millisecond
	pdp := setupPrivateDataProvider(t, ts, config, true, false, store, nil, nil, nil, expectedDigKeys)
	fetcher := &fetcherMock{t: t}
	fetcher.On("fetch", mock.Anything).expectingDigests(expectedDigKeys).expectingEndorsers(ts.endorsers...).Return(nil, errors.New("no peer answered"))
	pdp.fetcher = fetcher

	recorder := &warningRecorder{}
	defer flogging.SetObserver(flogging.SetObserver(recorder))
	_, err = pdp.RetrievePvtdata(pvtdataToRetrieve)
	require.NoError(t, err)
	require.Contains(t, recorder.find(t, "Failed fetching private data from remote peers"), "...(20 in total)")
	require.Contains(t, recorder.find(t, "Could not fetch (or mark to reconcile later) 20 eligible"), "...(20 in total)")
}
