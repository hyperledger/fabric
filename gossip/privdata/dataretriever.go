/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package privdata

import (
	"sync"

	protosgossip "github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric-protos-go-apiv2/ledger/rwset"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/core/committer"
	"github.com/hyperledger/fabric/core/ledger"
	"github.com/hyperledger/fabric/core/transientstore"
	gcommon "github.com/hyperledger/fabric/gossip/common"
	"github.com/hyperledger/fabric/gossip/privdata/common"
	"github.com/hyperledger/fabric/gossip/util"
	"github.com/pkg/errors"
)

//go:generate mockery -dir . -name RWSetScanner -case underscore -output mocks/

// RWSetScanner is the local interface used to generate mocks for foreign interface.
type RWSetScanner interface {
	transientstore.RWSetScanner
}

// StorageDataRetriever defines an API to retrieve private data from the storage.
type StorageDataRetriever interface {
	// CollectionRWSet retrieves for give digest relevant private data if
	// available otherwise returns nil, bool which is true if data fetched from ledger and false if was fetched from transient store, and an error
	CollectionRWSet(dig []*protosgossip.PvtDataDigest, blockNum uint64) (Dig2PvtRWSetWithConfig, bool, error)
}

type dataRetriever struct {
	logger    util.Logger
	store     *transientstore.Store
	committer committer.Committer

	configsLock sync.Mutex
	configs     *configCache
}

// NewDataRetriever constructing function for implementation of the
// StorageDataRetriever interface
func NewDataRetriever(channelID string, store *transientstore.Store, committer committer.Committer) StorageDataRetriever {
	return &dataRetriever{
		logger:    util.WithFields(logger, "channel", channelID),
		store:     store,
		committer: committer,
	}
}

// CollectionRWSet retrieves for give digest relevant private data if
// available otherwise returns nil, bool which is true if data fetched from ledger and false if was fetched from transient store, and an error
func (dr *dataRetriever) CollectionRWSet(digests []*protosgossip.PvtDataDigest, blockNum uint64) (Dig2PvtRWSetWithConfig, bool, error) {
	height, err := dr.committer.LedgerHeight()
	if err != nil {
		// if there is an error getting info from the ledger, we need to try to read from transient store
		return nil, false, errors.Wrap(err, "wasn't able to read ledger height")
	}

	// The condition may be true for either commit or reconciliation case when another peer sends a request to retrieve private data.
	// For the commit case, get the private data from the transient store because the block has not been committed.
	// For the reconciliation case, this peer is further behind the ledger height than the peer that requested for the private data.
	// In this case, the ledger does not have the requested private data. Also, the data cannot be queried in the transient store,
	// as the txID in the digest will be missing.
	if height <= blockNum { // Check whenever current ledger height is equal or below block sequence num.
		dr.logger.Debug("Current ledger height ", height, "is below requested block sequence number",
			blockNum, "retrieving private data from transient store")

		configs := dr.configCacheAtHeight(height)
		results := make(Dig2PvtRWSetWithConfig)
		for _, dig := range digests {
			// skip retrieving from transient store if txid is not available
			if dig.GetTxId() == "" {
				dr.logger.Infof("Skip querying transient store for chaincode %s, collection name %s, block number %d, sequence in block %d, "+
					"as the txid is missing, perhaps because it is a reconciliation request",
					gcommon.TextPrefix(dig.GetNamespace()), gcommon.TextPrefix(dig.GetCollection()), blockNum, dig.GetSeqInBlock())

				continue
			}

			filter := map[string]ledger.PvtCollFilter{
				dig.GetNamespace(): map[string]bool{
					dig.GetCollection(): true,
				},
			}
			pvtRWSet, err := dr.fromTransientStore(dig, filter, configs)
			if err != nil {
				dr.logger.Errorf("couldn't read from transient store private read-write set of tx %s, chaincode %s, collection %s, "+
					"because of %s", gcommon.TextPrefix(dig.GetTxId()), gcommon.TextPrefix(dig.GetNamespace()), gcommon.TextPrefix(dig.GetCollection()), gcommon.TextEnds(err.Error()))
				continue
			}
			results[common.DigKey{
				Namespace:  dig.GetNamespace(),
				Collection: dig.GetCollection(),
				TxId:       dig.GetTxId(),
				BlockSeq:   dig.GetBlockSeq(),
				SeqInBlock: dig.GetSeqInBlock(),
			}] = pvtRWSet
		}

		return results, false, nil
	}
	// Since ledger height is above block sequence number private data is might be available in the ledger
	results, err := dr.fromLedger(digests, blockNum, dr.configCacheAtHeight(height))
	return results, true, err
}

func (dr *dataRetriever) fromLedger(digests []*protosgossip.PvtDataDigest, blockNum uint64, configs *configCache) (Dig2PvtRWSetWithConfig, error) {
	filter := make(map[string]ledger.PvtCollFilter)
	for _, dig := range digests {
		if _, ok := filter[dig.GetNamespace()]; !ok {
			filter[dig.GetNamespace()] = make(ledger.PvtCollFilter)
		}
		filter[dig.GetNamespace()][dig.GetCollection()] = true
	}

	pvtData, err := dr.committer.GetPvtDataByNum(blockNum, filter)
	if err != nil {
		return nil, errors.Errorf("wasn't able to obtain private data, block sequence number %d, due to %s", blockNum, err)
	}

	results := make(Dig2PvtRWSetWithConfig)
	for _, dig := range digests {
		pvtRWSetWithConfig := &util.PrivateRWSetWithConfig{}
		for _, data := range pvtData {
			if data.WriteSet == nil {
				dr.logger.Warning("Received nil write set for collection tx in block", data.SeqInBlock, "block number", blockNum)
				continue
			}

			// private data doesn't hold rwsets for namespace and collection or
			// belongs to different transaction
			if !data.Has(dig.GetNamespace(), dig.GetCollection()) || data.SeqInBlock != dig.GetSeqInBlock() {
				continue
			}

			pvtRWSet := dr.extractPvtRWsets(data.WriteSet.GetNsPvtRwset(), dig.GetNamespace(), dig.GetCollection())
			pvtRWSetWithConfig.RWSet = append(pvtRWSetWithConfig.RWSet, pvtRWSet...)
		}

		configPackage, err := configs.configPackage(dig.GetNamespace(), dig.GetBlockSeq())
		if err != nil {
			return nil, errors.WithMessagef(err, "cannot obtain the collection config for collection <%s>"+
				" txID <%s>", gcommon.TextPrefix(dig.GetCollection()), gcommon.TextPrefix(dig.GetTxId()))
		}
		if configPackage == nil {
			return nil, errors.Errorf("no collection config update below block sequence = <%d>"+
				" collection name = <%s> for chaincode <%s> is available ", dig.GetBlockSeq(), gcommon.TextPrefix(dig.GetCollection()), gcommon.TextPrefix(dig.GetNamespace()))
		}
		collectionConfig := extractCollectionConfig(configPackage, dig.GetCollection())
		if collectionConfig == nil {
			return nil, errors.Errorf("no collection config was found for collection <%s>"+
				" namespace <%s> txID <%s>", gcommon.TextPrefix(dig.GetCollection()), gcommon.TextPrefix(dig.GetNamespace()), gcommon.TextPrefix(dig.GetTxId()))
		}
		pvtRWSetWithConfig.CollectionConfig = collectionConfig
		results[common.DigKey{
			Namespace:  dig.GetNamespace(),
			Collection: dig.GetCollection(),
			TxId:       dig.GetTxId(),
			BlockSeq:   dig.GetBlockSeq(),
			SeqInBlock: dig.GetSeqInBlock(),
		}] = pvtRWSetWithConfig
	}

	return results, nil
}

// configCache looks up collection configs in the ledger's config history, caching each
// (namespace, block sequence) lookup. The lookup is not only a config history read: for
// implicit collections the kvledger wrapper creates a query executor and reads the state DB.
// A single pull request can carry a digest per collection and name any number of block
// sequences, and createResponse calls CollectionRWSet once per block sequence, so without a
// cache one request triggers a ledger lookup per digest.
//
// A cache is pinned to the ledger height it was created at. Both halves of the lookup, the
// config history and the chaincode definitions behind implicit collections, are only written
// when a block commits, and a commit raises the ledger height, so an entry stays valid for as
// long as the height does.
type configCache struct {
	committer committer.Committer
	height    uint64

	lock      sync.Mutex
	retriever ledger.ConfigHistoryRetriever
	packages  map[configCacheKey]*peer.CollectionConfigPackage
}

type configCacheKey struct {
	namespace string
	blockSeq  uint64
}

// maxCachedConfigPackages bounds a cache, since the block sequences a pull request asks about
// are the requester's choice. Beyond the bound the lookup simply runs again.
const maxCachedConfigPackages = 1024

// configCacheAtHeight returns the cache for the given ledger height, discarding one built at an
// earlier height.
func (dr *dataRetriever) configCacheAtHeight(height uint64) *configCache {
	dr.configsLock.Lock()
	defer dr.configsLock.Unlock()

	if dr.configs == nil || dr.configs.height != height {
		dr.configs = &configCache{
			committer: dr.committer,
			height:    height,
			packages:  make(map[configCacheKey]*peer.CollectionConfigPackage),
		}
	}
	return dr.configs
}

// configPackage returns the collection config package committed to the ledger most recently
// below the given block sequence, or nil if the ledger holds no config for the namespace below
// that block. Lookup failures are not cached, so a state DB error does not keep the peer from
// serving the next request.
func (c *configCache) configPackage(namespace string, blockSeq uint64) (*peer.CollectionConfigPackage, error) {
	key := configCacheKey{namespace: namespace, blockSeq: blockSeq}

	c.lock.Lock()
	configPackage, cached := c.packages[key]
	retriever := c.retriever
	c.lock.Unlock()

	if cached {
		return configPackage, nil
	}

	if retriever == nil {
		var err error
		retriever, err = c.committer.GetConfigHistoryRetriever()
		if err != nil {
			return nil, errors.Wrapf(err, "cannot obtain configuration history retriever, for chaincode <%s>"+
				" block sequence number <%d>", gcommon.TextPrefix(namespace), blockSeq)
		}
	}

	configInfo, err := retriever.MostRecentCollectionConfigBelow(blockSeq, namespace)
	if err != nil {
		return nil, errors.Wrapf(err, "cannot find recent collection config update below block sequence = %d,"+
			" for chaincode <%s>", blockSeq, gcommon.TextPrefix(namespace))
	}
	if configInfo != nil {
		configPackage = configInfo.CollectionConfig
	}

	c.lock.Lock()
	c.retriever = retriever
	if len(c.packages) < maxCachedConfigPackages {
		c.packages[key] = configPackage
	}
	c.lock.Unlock()

	return configPackage, nil
}

func (dr *dataRetriever) fromTransientStore(dig *protosgossip.PvtDataDigest, filter map[string]ledger.PvtCollFilter, configs *configCache) (*util.PrivateRWSetWithConfig, error) {
	results := &util.PrivateRWSetWithConfig{}
	entries, err := dr.transientStoreRWSets(dig, filter)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return results, nil
	}

	// A transient store entry can be written by any peer in the channel through a private data
	// push, and the collection config it carries is stored as it was received, so it cannot
	// decide who the private data may be released to. The requester is checked against the
	// collection config committed to the ledger instead, the same lookup fromLedger uses.
	//
	// The stored config is still returned alongside each write set, because it can deny access
	// where the ledger config cannot. A peer that has not committed a collection config update
	// looks up the config that preceded it, while an entry written by an endorser that has
	// committed the update already carries the new one; serving that entry under the old config
	// would release it to an org the update removed from the collection. filterNotEligible
	// therefore requires the requester to be eligible under both configs.
	//
	// Without a config from the ledger there is nothing to grant access, so nothing is served
	// for the digest and filterNotEligible skips it. A collection the ledger holds no config for
	// is expected here, for instance when a peer pushed an entry for a collection that does not
	// exist, so that case is logged at debug level, while a failure of the lookup itself is
	// logged as a warning.
	configPackage, err := configs.configPackage(dig.GetNamespace(), dig.GetBlockSeq())
	if err != nil {
		dr.logger.Warningf("Not serving %d transient store write sets for txID <%s>, collection <%s>, namespace <%s>,"+
			" because the collection config could not be read from the ledger: %s",
			len(entries), gcommon.TextPrefix(dig.GetTxId()), gcommon.TextPrefix(dig.GetCollection()), gcommon.TextPrefix(dig.GetNamespace()), err)
		return results, nil
	}

	collectionConfig := extractCollectionConfig(configPackage, dig.GetCollection())
	if collectionConfig == nil {
		dr.logger.Debugf("Not serving %d transient store write sets for txID <%s>, collection <%s>, namespace <%s>,"+
			" because the ledger holds no config for that collection below block sequence %d",
			len(entries), gcommon.TextPrefix(dig.GetTxId()), gcommon.TextPrefix(dig.GetCollection()), gcommon.TextPrefix(dig.GetNamespace()), dig.GetBlockSeq())
		return results, nil
	}

	results.CollectionConfig = collectionConfig
	results.RWSet = make([]util.PrivateRWSet, 0, len(entries))
	results.StoredConfigs = make([]*peer.CollectionConfig, 0, len(entries))
	for _, entry := range entries {
		results.RWSet = append(results.RWSet, entry.rwSet)
		results.StoredConfigs = append(results.StoredConfigs, entry.storedConfig)
	}
	return results, nil
}

// transientStoreRWSet is a write set the transient store holds for a digest, together with the
// collection config of the entry it was stored in.
type transientStoreRWSet struct {
	rwSet        util.PrivateRWSet
	storedConfig *peer.CollectionConfig
}

// transientStoreRWSets returns the write sets the transient store holds for the digest's txID,
// namespace and collection. The iterator is closed before the caller looks up the ledger.
//
// An entry whose stored collection config does not cover the digest's namespace and collection
// is skipped: its write sets cannot be checked against a stored config, and the config is what
// lets the peer withhold an entry that the ledger config alone would release. Any channel member
// can push such an entry, so the skip is logged at debug level.
func (dr *dataRetriever) transientStoreRWSets(dig *protosgossip.PvtDataDigest, filter map[string]ledger.PvtCollFilter) ([]transientStoreRWSet, error) {
	it, err := dr.store.GetTxPvtRWSetByTxid(dig.GetTxId(), filter)
	if err != nil {
		return nil, errors.Errorf("was not able to retrieve private data from transient store, namespace <%s>"+
			", collection name %s, txID <%s>, due to <%s>", gcommon.TextPrefix(dig.GetNamespace()), gcommon.TextPrefix(dig.GetCollection()), gcommon.TextPrefix(dig.GetTxId()), err)
	}
	defer it.Close()

	var rwSets []transientStoreRWSet
	for {
		res, err := it.Next()
		if err != nil {
			return nil, errors.Errorf("error getting next element out of private data iterator, namespace <%s>"+
				", collection name <%s>, txID <%s>, due to <%s>", gcommon.TextPrefix(dig.GetNamespace()), gcommon.TextPrefix(dig.GetCollection()), gcommon.TextPrefix(dig.GetTxId()), err)
		}
		if res == nil {
			return rwSets, nil
		}
		rws := res.PvtSimulationResultsWithConfig
		if rws == nil {
			dr.logger.Debug("Skipping nil PvtSimulationResultsWithConfig received at block height", res.ReceivedAtBlockHeight)
			continue
		}
		txPvtRWSet := rws.GetPvtRwset()
		if txPvtRWSet == nil {
			dr.logger.Debug("Skipping empty PvtRwset of PvtSimulationResultsWithConfig received at block height", res.ReceivedAtBlockHeight)
			continue
		}

		colConfigs, found := rws.GetCollectionConfigs()[dig.GetNamespace()]
		if !found {
			dr.logger.Debugf("No collection config was found for chaincode %s collection name %s txID %s",
				gcommon.TextPrefix(dig.GetNamespace()), gcommon.TextPrefix(dig.GetCollection()), gcommon.TextPrefix(dig.GetTxId()))
			continue
		}

		storedConfig := extractCollectionConfig(colConfigs, dig.GetCollection())
		if storedConfig == nil {
			dr.logger.Debugf("No collection config was found for collection %s namespace %s txID %s",
				gcommon.TextPrefix(dig.GetCollection()), gcommon.TextPrefix(dig.GetNamespace()), gcommon.TextPrefix(dig.GetTxId()))
			continue
		}

		for _, rwSet := range dr.extractPvtRWsets(txPvtRWSet.GetNsPvtRwset(), dig.GetNamespace(), dig.GetCollection()) {
			rwSets = append(rwSets, transientStoreRWSet{rwSet: rwSet, storedConfig: storedConfig})
		}
	}
}

func (dr *dataRetriever) extractPvtRWsets(pvtRWSets []*rwset.NsPvtReadWriteSet, namespace string, collectionName string) []util.PrivateRWSet {
	pRWsets := []util.PrivateRWSet{}

	// Iterate over all namespaces
	for _, nsws := range pvtRWSets {
		// and in each namespace - iterate over all collections
		if nsws.GetNamespace() != namespace {
			dr.logger.Debugf("Received private data namespace %s instead of %s skipping...", gcommon.TextPrefix(nsws.GetNamespace()), gcommon.TextPrefix(namespace))
			continue
		}
		for _, col := range nsws.GetCollectionPvtRwset() {
			// This isn't the collection we're looking for
			if col.GetCollectionName() != collectionName {
				dr.logger.Debugf("Received private data collection %s instead of %s skipping...", gcommon.TextPrefix(col.GetCollectionName()), gcommon.TextPrefix(collectionName))
				continue
			}
			// Add the collection pRWset to the accumulated set
			pRWsets = append(pRWsets, col.GetRwset())
		}
	}

	return pRWsets
}
