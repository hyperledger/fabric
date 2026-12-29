/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package privdata

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/bccsp/factory"
	"github.com/hyperledger/fabric-lib-go/common/flogging"
	mspproto "github.com/hyperledger/fabric-protos-go-apiv2/msp"
	db "github.com/hyperledger/fabric/common/ledger"
	util2 "github.com/hyperledger/fabric/common/util"
	"github.com/hyperledger/fabric/core/common/privdata"
	"github.com/hyperledger/fabric/core/ledger"
	"github.com/hyperledger/fabric/core/transientstore"
	privdatacommon "github.com/hyperledger/fabric/gossip/privdata/common"
	"github.com/hyperledger/fabric/gossip/privdata/mocks"
	"github.com/hyperledger/fabric/gossip/util"
	mspmgmt "github.com/hyperledger/fabric/msp/mgmt"
	msptesttools "github.com/hyperledger/fabric/msp/mgmt/testtools"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

type failingCollectionStore struct {
	*mockCollectionStore
}

func (failingCollectionStore) RetrieveCollectionAccessPolicy(privdata.CollectionCriteria) (privdata.CollectionAccessPolicy, error) {
	return nil, errors.New("no such collection")
}

// The namespace and collection of a missing digest come from a block's transactions.
func TestFetchErrorsQuoteCollectionBounded(t *testing.T) {
	long := strings.Repeat("c", 1<<20)
	dig2src := dig2sources{privdatacommon.DigKey{TxId: "tx1", Namespace: long, Collection: long}: nil}
	gn := &gossipNetwork{}

	for name, store := range map[string]privdata.CollectionStore{
		"no access filter": newCollectionStore(),
		"no access policy": failingCollectionStore{newCollectionStore()},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := gn.newPuller("p1", store, &mocks.CollectionAccessFactory{}).fetch(dig2src)
			require.Error(t, err)
			require.Less(t, len(err.Error()), 4096)
		})
	}
}

type failingFetcher struct{ err error }

func (f failingFetcher) fetch(dig2sources) (*privdatacommon.FetchedPvtDataContainer, error) {
	return nil, f.err
}

// A fetch error can quote what remote peers sent, so its warning keeps only the ends of it.
func TestFailedRemoteFetchWarningIsBounded(t *testing.T) {
	require.NoError(t, msptesttools.LoadMSPSetupForTesting())
	identity, err := mspmgmt.GetLocalMSP(factory.GetDefault()).GetDefaultSigningIdentity()
	require.NoError(t, err)
	serializedID, err := identity.Serialize()
	require.NoError(t, err)
	signature, err := identity.Sign([]byte{1, 2, 3})
	require.NoError(t, err)
	endorser := protoutil.MarshalOrPanic(&mspproto.SerializedIdentity{
		Mspid:   identity.GetMSPIdentifier(),
		IdBytes: fmt.Appendf(nil, "p0%s", identity.GetMSPIdentifier()),
	})
	ts := testSupport{
		preHash:            []byte("rws-pre-image"),
		hash:               util2.ComputeSHA256([]byte("rws-pre-image")),
		channelID:          "testchannelid",
		blockNum:           1,
		endorsers:          []string{identity.GetMSPIdentifier()},
		peerSelfSignedData: protoutil.SignedData{Identity: serializedID, Signature: signature, Data: []byte{1, 2, 3}},
	}
	storeProvider, err := transientstore.NewStoreProvider(t.TempDir(), db.GoLevelDB)
	require.NoError(t, err)
	defer storeProvider.Close()
	store, err := storeProvider.OpenStore(ts.channelID)
	require.NoError(t, err)

	pdp := setupPrivateDataProvider(t, ts, testConfig, true, false, store, nil, nil, nil, nil)
	var warning atomic.Int64
	pdp.logger = util.CapLogEntries(flogging.MustGetLogger("gossip.privdata.fetchtest").WithOptions(zap.Hooks(func(e zapcore.Entry) error {
		if strings.Contains(e.Message, "Failed fetching private data from remote peers") {
			warning.CompareAndSwap(0, int64(len(e.Message)))
		}
		return nil
	})))
	pdp.fetcher = failingFetcher{err: errors.New(strings.Repeat("e", 3<<20))}
	// One attempt: the first retry sleep outlasts the pull threshold.
	pdp.pullRetryThreshold = 50 * time.Millisecond
	sleeper := &mocks.Sleeper{}
	sleeper.SleepStub = func(time.Duration) { time.Sleep(100 * time.Millisecond) }
	SetSleeper(pdp, sleeper)

	_, err = pdp.RetrievePvtdata([]*ledger.TxPvtdataInfo{{
		TxID:                  "tx1",
		SeqInBlock:            1,
		CollectionPvtdataInfo: []*ledger.CollectionPvtdataInfo{collectionPvtdataInfoFromTemplate("ns1", "c1", identity.GetMSPIdentifier(), ts.hash, endorser, signature)},
	}})
	require.NoError(t, err)
	require.NotZero(t, warning.Load())
	require.Less(t, warning.Load(), int64(4096))
}
