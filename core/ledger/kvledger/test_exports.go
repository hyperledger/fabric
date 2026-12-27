/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package kvledger

import (
	"crypto/sha256"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/hyperledger/fabric/common/ledger/util/dbfactory"
	"github.com/stretchr/testify/require"
)

// UpgradeIDStoreFormat updates ledger idStore to current format
func UpgradeIDStoreFormat(t *testing.T, rootFSPath, dbType string) {
	dbPath := LedgerProviderPath(rootFSPath)
	db := dbfactory.CreateDB(dbType, dbPath, "")
	db.Open()
	defer db.Close()

	idStore := &idStore{db, dbPath}
	require.NoError(t, idStore.upgradeFormat())
}

// LedgerDataDigest returns a digest of every ledger file under rootFSPath, leaving out the
// ledger ID store and the file lock, which a rollback opens even when it is refused.
func LedgerDataDigest(t *testing.T, rootFSPath string) map[string][sha256.Size]byte {
	skip := map[string]bool{LedgerProviderPath(rootFSPath): true, fileLockPath(rootFSPath): true}
	digest := map[string][sha256.Size]byte{}
	err := filepath.WalkDir(rootFSPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if skip[path] {
			return filepath.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		digest[path] = sha256.Sum256(content)
		return nil
	})
	require.NoError(t, err)
	return digest
}
