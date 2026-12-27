/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package kvledger

import (
	"github.com/hyperledger/fabric/common/ledger/blkstorage"
	"github.com/hyperledger/fabric/common/ledger/util/dbfactory"
	"github.com/hyperledger/fabric/core/ledger/kvledger/msgs"
	"github.com/pkg/errors"
)

// RollbackKVLedger rollbacks a ledger to a specified block number
func RollbackKVLedger(rootFSPath, ledgerID string, blockNum uint64, dbType string) error {
	fileLockPath := fileLockPath(rootFSPath)
	fileLock := dbfactory.NewFileLock(dbType, fileLockPath)
	if err := fileLock.Lock(); err != nil {
		return errors.Wrap(err, "as another peer node command is executing,"+
			" wait for that command to complete its execution or terminate it before retrying")
	}
	defer fileLock.Unlock()

	blockstorePath := BlockStorePath(rootFSPath)
	ledgerIDs, err := blkstorage.GetLedgersBootstrappedFromSnapshot(blockstorePath)
	if err != nil {
		return errors.WithMessage(err, "error while checking if any ledger has been bootstrapped from snapshot")
	}
	if len(ledgerIDs) > 0 {
		return errors.Errorf("cannot rollback any channel because the peer contains channel(s) %s that were bootstrapped from snapshot", ledgerIDs)
	}

	// the ID becomes a path, so only a ledger the peer has joined may name the files to rewrite
	if err := checkLedgerCanRollback(rootFSPath, dbType, ledgerID); err != nil {
		return err
	}

	if err := blkstorage.ValidateRollbackParams(blockstorePath, ledgerID, blockNum); err != nil {
		return err
	}

	logger.Infof("Dropping databases")
	if err := dropDBs(rootFSPath); err != nil {
		return err
	}

	logger.Info("Rolling back ledger store")
	indexConfig := &blkstorage.IndexConfig{AttrsToIndex: attrsToIndex}
	if err = blkstorage.Rollback(blockstorePath, ledgerID, blockNum, indexConfig, dbType); err != nil {
		return err
	}
	logger.Infof("The channel [%s] has been successfully rolled back to the block number [%d]", ledgerID, blockNum)
	return nil
}

// checkLedgerCanRollback accepts active and paused ledgers; a ledger under construction or
// deletion is partial and is removed when the peer next starts
func checkLedgerCanRollback(rootFSPath, dbType, ledgerID string) error {
	idStore, err := openIDStore(LedgerProviderPath(rootFSPath), dbType)
	if err != nil {
		return err
	}
	defer idStore.db.Close()

	metadata, err := idStore.getLedgerMetadata(ledgerID)
	if err != nil {
		return err
	}
	if metadata == nil {
		return errors.Errorf("ledgerID [%s] does not exist", ledgerID)
	}
	if status := metadata.GetStatus(); status != msgs.Status_ACTIVE && status != msgs.Status_INACTIVE {
		return errors.Errorf("cannot rollback ledger [%s], ledger status is [%s]", ledgerID, status)
	}
	return nil
}
