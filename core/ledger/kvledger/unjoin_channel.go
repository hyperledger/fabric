/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package kvledger

import (
	"github.com/hyperledger/fabric-lib-go/common/metrics/disabled"
	"github.com/hyperledger/fabric-lib-go/healthz"
	"github.com/hyperledger/fabric-protos-go-apiv2/ledger/rwset/kvrwset"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/common/ledger/blkstorage"
	"github.com/hyperledger/fabric/common/ledger/util/dbfactory"
	"github.com/hyperledger/fabric/core/ledger"
	"github.com/hyperledger/fabric/core/ledger/confighistory"
	"github.com/hyperledger/fabric/core/ledger/kvledger/bookkeeping"
	"github.com/hyperledger/fabric/core/ledger/kvledger/history"
	"github.com/hyperledger/fabric/core/ledger/kvledger/msgs"
	"github.com/hyperledger/fabric/core/ledger/kvledger/txmgmt/privacyenabledstate"
	"github.com/hyperledger/fabric/core/ledger/pvtdatastorage"
	"github.com/pkg/errors"
)

// UnjoinChannel removes the data for a ledger and sets the status to UNDER_DELETION.  This function is to be
// invoked while the peer is shut down.
func UnjoinChannel(config *ledger.Config, ledgerID string) error {
	// A ledger ID persisted by a release that did not validate it must not be
	// joined into the paths of the per-ledger stores, nor name the stores of
	// another ledger, since the data of this ledger is about to be removed.
	if err := validatePersistedLedgerID(ledgerID); err != nil {
		return errors.WithMessagef(err, "unjoin channel %q", ledgerID)
	}

	// Ensure the routine is invoked while the peer is down.
	fileLock := dbfactory.NewFileLock(config.StateDatabase, fileLockPath(config.RootFSPath))
	if err := fileLock.Lock(); err != nil {
		return errors.WithMessage(err, "as another peer node command is executing,"+
			" wait for that command to complete its execution or terminate it before retrying")
	}
	defer fileLock.Unlock()

	idStore, err := openIDStore(LedgerProviderPath(config.RootFSPath), config.StateDatabase)
	if err != nil {
		return errors.WithMessagef(err, "unjoin channel [%s]", ledgerID)
	}
	defer idStore.db.Close()

	// The data of this ledger is about to be removed, so the ID must not name the
	// stores of another ledger.
	storeNames, err := readLedgerStoreNames(config.RootFSPath, idStore)
	if err != nil {
		return errors.WithMessagef(err, "unjoin channel [%s]", ledgerID)
	}
	if err := storeNames.checkPersistedLedgerID(ledgerID); err != nil {
		return errors.WithMessagef(err, "unjoin channel %q", ledgerID)
	}

	// Set the ledger to a pending deletion status.  If the contents of the ledger are not
	// fully removed (e.g. a crash during deletion, i/o error, etc.), the deletion may be
	// resumed at the next peer start.
	if err = idStore.updateLedgerStatus(ledgerID, msgs.Status_UNDER_DELETION); err != nil {
		return errors.WithMessagef(err, "unjoin channel [%s]", ledgerID)
	}

	// remove the ledger data
	if err = removeLedgerData(config, ledgerID); err != nil {
		return errors.WithMessagef(err, "deleting ledger [%s]", ledgerID)
	}

	// Delete the ledger from the ID storage after the contents have been purged.
	if err = idStore.deleteLedgerID(ledgerID); err != nil {
		return errors.WithMessagef(err, "deleting ledger [%s]", ledgerID)
	}

	logger.Infow("channel has been successfully unjoined", "ledgerID", ledgerID)
	return nil
}

// removeLedgerData removes the data for a given ledger. This function should be invoked when the peer is not running and the caller should hold the file lock for the KVLedgerProvider
func removeLedgerData(config *ledger.Config, ledgerID string) error {
	blkStoreProvider, err := blkstorage.NewProvider(
		blkstorage.NewConf(
			BlockStorePath(config.RootFSPath),
			maxBlockFileSize,
		),
		&blkstorage.IndexConfig{AttrsToIndex: attrsToIndex},
		&disabled.Provider{},
		config.StateDatabase,
	)
	if err != nil {
		return err
	}
	defer blkStoreProvider.Close()

	bookkeepingProvider, err := bookkeeping.NewProvider(BookkeeperDBPath(config.RootFSPath), config.StateDatabase)
	if err != nil {
		return err
	}
	defer bookkeepingProvider.Close()

	dbProvider, err := privacyenabledstate.NewDBProvider(
		bookkeepingProvider,
		&disabled.Provider{},
		&noopHealthCheckRegistry{},
		&privacyenabledstate.StateDBConfig{
			StateDBConfig: config.StateDBConfig,
			LevelDBPath:   StateDBPath(config.RootFSPath),
		},
		[]string{},
	)
	if err != nil {
		return err
	}
	defer dbProvider.Close()

	pvtdataStoreProvider, err := pvtdatastorage.NewProvider(
		&pvtdatastorage.PrivateDataConfig{
			PrivateDataConfig: config.PrivateDataConfig,
			StorePath:         PvtDataStorePath(config.RootFSPath),
			DBType:            config.StateDatabase,
		},
	)
	if err != nil {
		return err
	}
	defer pvtdataStoreProvider.Close()

	historydbProvider, err := history.NewDBProvider(HistoryDBPath(config.RootFSPath), config.StateDatabase)
	if err != nil {
		return err
	}
	defer historydbProvider.Close()

	configHistoryMgr, err := confighistory.NewMgr(
		ConfigHistoryDBPath(config.RootFSPath),
		&noopDeployedChaincodeInfoProvider{},
		config.StateDatabase,
	)
	if err != nil {
		return err
	}
	defer configHistoryMgr.Close()

	ledgerDataRemover := &ledgerDataRemover{
		blkStoreProvider:     blkStoreProvider,
		statedbProvider:      dbProvider,
		bookkeepingProvider:  bookkeepingProvider,
		configHistoryMgr:     configHistoryMgr,
		historydbProvider:    historydbProvider,
		pvtdataStoreProvider: pvtdataStoreProvider,
	}
	return ledgerDataRemover.Drop(ledgerID)
}

type noopHealthCheckRegistry struct{}

func (n *noopHealthCheckRegistry) RegisterChecker(string, healthz.HealthChecker) error {
	return nil
}

type noopDeployedChaincodeInfoProvider struct{}

func (n *noopDeployedChaincodeInfoProvider) Namespaces() []string {
	return nil
}

func (n *noopDeployedChaincodeInfoProvider) UpdatedChaincodes(stateUpdates map[string][]*kvrwset.KVWrite) ([]*ledger.ChaincodeLifecycleInfo, error) {
	return nil, nil
}

func (n *noopDeployedChaincodeInfoProvider) ChaincodeInfo(channelName, chaincodeName string, qe ledger.SimpleQueryExecutor) (*ledger.DeployedChaincodeInfo, error) {
	return nil, nil
}

func (n *noopDeployedChaincodeInfoProvider) AllChaincodesInfo(channelName string, qe ledger.SimpleQueryExecutor) (map[string]*ledger.DeployedChaincodeInfo, error) {
	return nil, nil
}

func (n *noopDeployedChaincodeInfoProvider) CollectionInfo(channelName, chaincodeName, collectionName string, qe ledger.SimpleQueryExecutor) (*peer.StaticCollectionConfig, error) {
	return nil, nil
}

func (n *noopDeployedChaincodeInfoProvider) ImplicitCollections(channelName, chaincodeName string, qe ledger.SimpleQueryExecutor) ([]*peer.StaticCollectionConfig, error) {
	return nil, nil
}

func (n *noopDeployedChaincodeInfoProvider) GenerateImplicitCollectionForOrg(mspid string) *peer.StaticCollectionConfig {
	return nil
}

func (n *noopDeployedChaincodeInfoProvider) AllCollectionsConfigPkg(channelName, chaincodeName string, qe ledger.SimpleQueryExecutor) (*peer.CollectionConfigPackage, error) {
	return nil, nil
}
