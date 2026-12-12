/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package kvledger

import (
	"bufio"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"hash"
	"io"
	"math"
	"os"
	"path/filepath"

	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/common/ledger/blkstorage"
	"github.com/hyperledger/fabric/core/chaincode/implicitcollection"
	"github.com/hyperledger/fabric/core/ledger"
	"github.com/hyperledger/fabric/core/ledger/confighistory"
	"github.com/hyperledger/fabric/core/ledger/internal/version"
	"github.com/hyperledger/fabric/core/ledger/kvledger/msgs"
	"github.com/hyperledger/fabric/core/ledger/kvledger/txmgmt/pvtstatepurgemgmt"
	"github.com/hyperledger/fabric/core/ledger/pvtdatapolicy"
	"github.com/hyperledger/fabric/internal/fileutil"
	"github.com/pkg/errors"
)

const (
	SnapshotSignableMetadataFileName   = "_snapshot_signable_metadata.json"
	snapshotAdditionalMetadataFileName = "_snapshot_additional_metadata.json"
	jsonFileIndent                     = "    "
	simpleKeyValueDB                   = "SimpleKeyValueDB"

	// snapshotMetadataFileMaxBytes caps the size of each of the two metadata
	// files of an imported snapshot. They are read in full before anything in
	// the snapshot has been verified, and they carry a channel name, a block
	// number, two block hashes and one entry per data file, which is a few
	// hundred bytes in the snapshots that Fabric generates.
	snapshotMetadataFileMaxBytes = 1024 * 1024
)

// SnapshotSignableMetadata is used to build a JSON that represents a unique snapshot and
// can be signed by the peer. Hashsum of the resultant JSON is intended to be used as a single
// hash of the snapshot, if need be.
type SnapshotSignableMetadata struct {
	ChannelName            string            `json:"channel_name"`
	LastBlockNumber        uint64            `json:"last_block_number"`
	LastBlockHashInHex     string            `json:"last_block_hash"`
	PreviousBlockHashInHex string            `json:"previous_block_hash"`
	FilesAndHashes         map[string]string `json:"snapshot_files_raw_hashes"`
	StateDBType            string            `json:"state_db_type"`
}

func (m *SnapshotSignableMetadata) ToJSON() ([]byte, error) {
	return marshalIndentJSON(m)
}

type snapshotAdditionalMetadata struct {
	SnapshotHashInHex        string `json:"snapshot_hash"`
	LastBlockCommitHashInHex string `json:"last_block_commit_hash"`
}

func (m *snapshotAdditionalMetadata) ToJSON() ([]byte, error) {
	return marshalIndentJSON(m)
}

type SnapshotMetadata struct {
	*SnapshotSignableMetadata
	*snapshotAdditionalMetadata
}

type SnapshotMetadataJSONs struct {
	signableMetadata   string
	additionalMetadata string
}

func (j *SnapshotMetadataJSONs) ToMetadata() (*SnapshotMetadata, error) {
	metadata := &SnapshotSignableMetadata{}
	if err := json.Unmarshal([]byte(j.signableMetadata), metadata); err != nil {
		return nil, errors.Wrap(err, "error while unmarshalling signable metadata")
	}

	additionalMetadata := &snapshotAdditionalMetadata{}
	if err := json.Unmarshal([]byte(j.additionalMetadata), additionalMetadata); err != nil {
		return nil, errors.Wrap(err, "error while unmarshalling additional metadata")
	}
	return &SnapshotMetadata{
		SnapshotSignableMetadata:   metadata,
		snapshotAdditionalMetadata: additionalMetadata,
	}, nil
}

// generateSnapshot generates a snapshot. This function should be invoked when commit on the kvledger are paused
// after committing the last block fully and further the commits should not be resumed till this function finishes
func (l *kvLedger) generateSnapshot() error {
	snapshotsRootDir := l.config.SnapshotsConfig.RootDir
	bcInfo, err := l.GetBlockchainInfo()
	if err != nil {
		return err
	}
	lastBlockNum := bcInfo.GetHeight() - 1
	snapshotTempDir, err := os.MkdirTemp(
		SnapshotsTempDirPath(snapshotsRootDir),
		fmt.Sprintf("%s-%d-", l.ledgerID, lastBlockNum),
	)
	if err != nil {
		return errors.Wrapf(err, "error while creating temp dir [%s]", snapshotTempDir)
	}
	defer os.RemoveAll(snapshotTempDir)

	newHashFunc := func() (hash.Hash, error) {
		return l.hashProvider.GetHash(snapshotHashOpts)
	}

	txIDsExportSummary, err := l.blockStore.ExportTxIds(snapshotTempDir, newHashFunc)
	if err != nil {
		return err
	}
	logger.Debugw("Exported TxIDs from blockstore", "channelID", l.ledgerID)

	configsHistoryExportSummary, err := l.configHistoryRetriever.ExportConfigHistory(snapshotTempDir, newHashFunc)
	if err != nil {
		return err
	}
	logger.Debugw("Exported collection config history", "channelID", l.ledgerID)

	stateDBExportSummary, err := l.txmgr.ExportPubStateAndPvtStateHashes(snapshotTempDir, newHashFunc)
	if err != nil {
		return err
	}
	logger.Debugw("Exported public state and private state hashes", "channelID", l.ledgerID)

	if err := l.generateSnapshotMetadataFiles(
		snapshotTempDir, txIDsExportSummary,
		configsHistoryExportSummary, stateDBExportSummary,
	); err != nil {
		return err
	}
	logger.Debugw("Generated metadata files", "channelID", l.ledgerID)

	if err := fileutil.SyncDir(snapshotTempDir); err != nil {
		return err
	}
	slgr := SnapshotsDirForLedger(snapshotsRootDir, l.ledgerID)
	if err := os.MkdirAll(slgr, 0o755); err != nil {
		return errors.Wrapf(err, "error while creating final dir for snapshot:%s", slgr)
	}
	if err := fileutil.SyncParentDir(slgr); err != nil {
		return err
	}
	slgrht := SnapshotDirForLedgerBlockNum(snapshotsRootDir, l.ledgerID, lastBlockNum)
	if err := os.Rename(snapshotTempDir, slgrht); err != nil {
		return errors.Wrapf(err, "error while renaming dir [%s] to [%s]:", snapshotTempDir, slgrht)
	}
	return fileutil.SyncParentDir(slgrht)
}

func (l *kvLedger) generateSnapshotMetadataFiles(
	dir string,
	txIDsExportSummary,
	configsHistoryExportSummary,
	stateDBExportSummary map[string][]byte,
) error {
	// generate metadata file
	filesAndHashes := map[string]string{}
	for fileName, hashsum := range txIDsExportSummary {
		filesAndHashes[fileName] = hex.EncodeToString(hashsum)
	}
	for fileName, hashsum := range configsHistoryExportSummary {
		filesAndHashes[fileName] = hex.EncodeToString(hashsum)
	}
	for fileName, hashsum := range stateDBExportSummary {
		filesAndHashes[fileName] = hex.EncodeToString(hashsum)
	}
	bcInfo, err := l.GetBlockchainInfo()
	if err != nil {
		return err
	}

	stateDBType := l.config.StateDBConfig.StateDatabase
	if stateDBType != ledger.CouchDB {
		stateDBType = simpleKeyValueDB
	}
	signableMetadata := &SnapshotSignableMetadata{
		ChannelName:            l.ledgerID,
		LastBlockNumber:        bcInfo.GetHeight() - 1,
		LastBlockHashInHex:     hex.EncodeToString(bcInfo.GetCurrentBlockHash()),
		PreviousBlockHashInHex: hex.EncodeToString(bcInfo.GetPreviousBlockHash()),
		FilesAndHashes:         filesAndHashes,
		StateDBType:            stateDBType,
	}

	signableMetadataBytes, err := signableMetadata.ToJSON()
	if err != nil {
		return errors.Wrap(err, "error while marshelling snapshot metadata to JSON")
	}
	if err := fileutil.CreateAndSyncFile(filepath.Join(dir, SnapshotSignableMetadataFileName), signableMetadataBytes, 0o444); err != nil {
		return err
	}

	// generate metadata hash file
	hash, err := l.hashProvider.GetHash(snapshotHashOpts)
	if err != nil {
		return err
	}
	if _, err := hash.Write(signableMetadataBytes); err != nil {
		return err
	}

	additionalMetadata := &snapshotAdditionalMetadata{
		SnapshotHashInHex:        hex.EncodeToString(hash.Sum(nil)),
		LastBlockCommitHashInHex: hex.EncodeToString(l.commitHash),
	}

	additionalMetadataBytes, err := additionalMetadata.ToJSON()
	if err != nil {
		return errors.Wrap(err, "error while marshalling snapshot additional metadata to JSON")
	}
	return fileutil.CreateAndSyncFile(filepath.Join(dir, snapshotAdditionalMetadataFileName), additionalMetadataBytes, 0o444)
}

// CreateFromSnapshot implements the corresponding method from interface ledger.PeerLedgerProvider
// This function creates a new ledger from the supplied snapshot. If a failure happens during this
// process, the partially created ledger is deleted
func (p *Provider) CreateFromSnapshot(snapshotDir string) (ledger.PeerLedger, string, error) {
	metadataJSONs, err := loadSnapshotMetadataJSONs(snapshotDir)
	if err != nil {
		return nil, "", errors.WithMessagef(err, "error while loading metadata")
	}

	metadata, err := metadataJSONs.ToMetadata()
	if err != nil {
		return nil, "", errors.WithMessagef(err, "error while unmarshalling metadata")
	}

	if err := verifySnapshot(snapshotDir, metadata, p.initializer.HashProvider); err != nil {
		return nil, "", errors.WithMessagef(err, "error while verifying snapshot")
	}

	ledgerID := metadata.ChannelName
	lastBlockNum := metadata.LastBlockNumber
	logger.Debugw("Verified hashes", "snapshotDir", snapshotDir, "ledgerID", ledgerID)

	lastBlkHash, err := hex.DecodeString(metadata.LastBlockHashInHex)
	if err != nil {
		return nil, "", errors.Wrapf(err, "error while decoding last block hash")
	}
	previousBlkHash, err := hex.DecodeString(metadata.PreviousBlockHashInHex)
	if err != nil {
		return nil, "", errors.Wrapf(err, "error while decoding previous block hash")
	}

	snapshotInfo := &blkstorage.SnapshotInfo{
		LastBlockNum:      lastBlockNum,
		LastBlockHash:     lastBlkHash,
		PreviousBlockHash: previousBlkHash,
	}

	if err = p.idStore.createLedgerID(
		ledgerID,
		&msgs.LedgerMetadata{
			Status: msgs.Status_UNDER_CONSTRUCTION,
			BootSnapshotMetadata: &msgs.BootSnapshotMetadata{
				SingableMetadata:   metadataJSONs.signableMetadata,
				AdditionalMetadata: metadataJSONs.additionalMetadata,
			},
		},
	); err != nil {
		return nil, "", errors.WithMessagef(err, "error while creating ledger id")
	}

	savepoint := version.NewHeight(lastBlockNum, math.MaxUint64)

	if err = p.blkStoreProvider.ImportFromSnapshot(ledgerID, snapshotDir, snapshotInfo); err != nil {
		return nil, "", p.deleteUnderConstructionLedger(
			nil,
			ledgerID,
			errors.WithMessage(err, "error while importing data into block store"),
		)
	}
	logger.Debugw("Imported data into blockstore", "ledgerID", ledgerID)

	if err = p.configHistoryMgr.ImportFromSnapshot(metadata.ChannelName, snapshotDir); err != nil {
		return nil, "", p.deleteUnderConstructionLedger(
			nil,
			ledgerID,
			errors.WithMessage(err, "error while importing data into config history Mgr"),
		)
	}
	logger.Debugw("Imported data into collection config history", "ledgerID", ledgerID)

	configHistoryRetiever := p.configHistoryMgr.GetRetriever(ledgerID)
	btlPolicy := pvtdatapolicy.ConstructBTLPolicy(
		&mostRecentCollectionConfigFetcher{
			DeployedChaincodeInfoProvider: p.initializer.DeployedChaincodeInfoProvider,
			Retriever:                     configHistoryRetiever,
		},
	)
	purgeMgrBuilder := pvtstatepurgemgmt.NewPurgeMgrBuilder(ledgerID, btlPolicy, p.bookkeepingProvider)
	logger.Debugw("Constructed pvtdata hashes consumer for purge Mgr", "ledgerID", ledgerID)

	pvtdataStoreBuilder, err := p.pvtdataStoreProvider.SnapshotDataImporterFor(
		ledgerID, lastBlockNum, p.initializer.MembershipInfoProvider, configHistoryRetiever,
		SnapshotsTempDirPath(p.initializer.Config.SnapshotsConfig.RootDir),
	)
	if err != nil {
		return nil, "", p.deleteUnderConstructionLedger(
			nil,
			ledgerID,
			errors.WithMessage(err, "error while getting pvtdata hashes consumer for pvtdata store"),
		)
	}
	logger.Debugw("Constructed pvtdata hashes consumer for pvt data store", "ledgerID", ledgerID)

	if err = p.dbProvider.ImportFromSnapshot(ledgerID, savepoint, snapshotDir, purgeMgrBuilder, pvtdataStoreBuilder); err != nil {
		return nil, "", p.deleteUnderConstructionLedger(
			nil,
			ledgerID,
			errors.WithMessage(err, "error while importing data into state db"),
		)
	}
	logger.Debugw("Imported data into statedb, purgeMgr, and pvtdata store", "ledgerID", ledgerID)

	if p.historydbProvider != nil {
		if err := p.historydbProvider.MarkStartingSavepoint(ledgerID, savepoint); err != nil {
			return nil, "", p.deleteUnderConstructionLedger(
				nil,
				ledgerID,
				errors.WithMessage(err, "error while preparing history db"),
			)
		}
		logger.Debugw("Preparing history db", "ledgerID", ledgerID)
	}

	lgr, err := p.open(ledgerID, metadata, true)
	if err != nil {
		return nil, "", p.deleteUnderConstructionLedger(
			lgr,
			ledgerID,
			errors.WithMessage(err, "error while opening ledger"),
		)
	}

	if err = p.idStore.updateLedgerStatus(ledgerID, msgs.Status_ACTIVE); err != nil {
		return nil, "", p.deleteUnderConstructionLedger(
			lgr,
			ledgerID,
			errors.WithMessage(err, "error while updating the ledger status to Status_ACTIVE"),
		)
	}
	return lgr, ledgerID, nil
}

func loadSnapshotMetadataJSONs(snapshotDir string) (*SnapshotMetadataJSONs, error) {
	root, err := os.OpenRoot(snapshotDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	signableMetadataBytes, err := readSnapshotMetadataFile(root, SnapshotSignableMetadataFileName)
	if err != nil {
		return nil, err
	}
	additionalMetadataBytes, err := readSnapshotMetadataFile(root, snapshotAdditionalMetadataFileName)
	if err != nil {
		return nil, err
	}
	return &SnapshotMetadataJSONs{
		signableMetadata:   string(signableMetadataBytes),
		additionalMetadata: string(additionalMetadataBytes),
	}, nil
}

// readSnapshotMetadataFile reads one of the two metadata files of an imported
// snapshot. Both are read before any hash in the snapshot has been verified, so
// the entry is opened through openSnapshotFile instead of os.ReadFile and the
// read is capped.
func readSnapshotMetadataFile(root *os.Root, file string) ([]byte, error) {
	f, err := openSnapshotFile(root, file)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	content, err := io.ReadAll(io.LimitReader(f, snapshotMetadataFileMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(content) > snapshotMetadataFileMaxBytes {
		return nil, errors.Errorf(
			"file [%s] in the snapshot directory is larger than %d bytes",
			file, snapshotMetadataFileMaxBytes,
		)
	}
	return content, nil
}

func verifySnapshot(snapshotDir string, snapshotMetadata *SnapshotMetadata, hashProvider ledger.HashProvider) error {
	root, err := os.OpenRoot(snapshotDir)
	if err != nil {
		return err
	}
	defer root.Close()

	if err := verifyFileHash(
		root,
		SnapshotSignableMetadataFileName,
		snapshotMetadata.SnapshotHashInHex,
		hashProvider,
	); err != nil {
		return err
	}

	filesAndHashes := snapshotMetadata.FilesAndHashes
	for f, h := range filesAndHashes {
		if err := verifyFileHash(root, f, h, hashProvider); err != nil {
			return err
		}
	}
	return verifyNoUnlistedFiles(root, filesAndHashes)
}

// verifyNoUnlistedFiles requires every entry in the snapshot directory to be
// listed in snapshot_files_raw_hashes or to be one of the two metadata files.
// The loop above only walks the keys of that map, which comes from the snapshot
// and may omit a name, while the importers open the data files by fixed name
// with os.Open (importTxIDsFromSnapshot on txids.data, for example), so an
// omitted name is read without ever being checked: a FIFO under it blocks that
// open while LedgerMgr.lock is held and joinBySnapshotStatus.InProgress stays
// set, and a symlink redirects the read out of the snapshot directory. Together
// with the per-entry checks in openSnapshotFile this leaves every file in the
// directory a regular file whose hash has been verified.
func verifyNoUnlistedFiles(root *os.Root, filesAndHashes map[string]string) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()

	names, err := dir.Readdirnames(-1)
	if err != nil {
		return err
	}
	for _, name := range names {
		if name == SnapshotSignableMetadataFileName || name == snapshotAdditionalMetadataFileName {
			continue
		}
		if _, ok := filesAndHashes[name]; !ok {
			return errors.Errorf(
				"file [%s] in the snapshot directory is not listed in the snapshot metadata",
				name,
			)
		}
	}
	return nil
}

// openSnapshotFile opens a file of an imported snapshot for reading. The keys of
// snapshot_files_raw_hashes come from the snapshot itself and are untrusted, so
// the name must be a single path component. filepath.IsLocal is lexical and
// accepts sub/escape.data, and a stat resolves every component but the last, so a
// symlinked directory in the snapshot directory would otherwise redirect the read
// out of it; every key Fabric writes is a flat file name (txids.data,
// public_state.data, private_state_hashes.data, confighistory.data and the
// matching .metadata files), so a separator in a key has no legitimate use. The
// entry must also be a regular file, or the open follows a symlink or blocks
// forever on a FIFO while LedgerMgr.lock is held. Both the stat and the open go
// through root, so they resolve the same directory even if the snapshot directory
// is replaced between them, and an entry replaced in that window still resolves
// inside it; a FIFO swapped in at that moment would still block, which would take
// an O_NONBLOCK open to rule out, so the snapshot directory is assumed not to be
// writable by untrusted processes while the import runs.
func openSnapshotFile(root *os.Root, file string) (*os.File, error) {
	if !filepath.IsLocal(file) || file != filepath.Base(file) {
		return nil, errors.Errorf("invalid file name [%s] in snapshot metadata", file)
	}

	fileInfo, err := root.Lstat(file)
	if err != nil {
		return nil, snapshotPathError(err, root, file)
	}
	if !fileInfo.Mode().IsRegular() {
		return nil, errors.Errorf("file [%s] in the snapshot directory is not a regular file", file)
	}

	f, err := root.Open(file)
	if err != nil {
		return nil, snapshotPathError(err, root, file)
	}
	return f, nil
}

// snapshotPathError names the full path in an error raised by a method on root,
// which reports the name as it was passed in. The path is filled in here rather
// than obtained by resolving the snapshot directory again outside root, which
// would inspect a different directory if that directory were replaced between
// the two calls and would also lose the checks that os.Root performs.
func snapshotPathError(err error, root *os.Root, file string) error {
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		return err
	}
	return &os.PathError{
		Op:   pathErr.Op,
		Path: filepath.Join(root.Name(), file),
		Err:  pathErr.Err,
	}
}

func verifyFileHash(root *os.Root, file string, expectedHashInHex string, hashProvider ledger.HashProvider) error {
	f, err := openSnapshotFile(root, file)
	if err != nil {
		return err
	}
	defer f.Close()

	hashImpl, err := hashProvider.GetHash(snapshotHashOpts)
	if err != nil {
		return err
	}
	if _, err := io.Copy(hashImpl, bufio.NewReader(f)); err != nil {
		return err
	}
	hashInHex := hex.EncodeToString(hashImpl.Sum(nil))
	if hashInHex != expectedHashInHex {
		return errors.Errorf(
			"hash mismatch for file [%s]. Expected hash = [%s], Actual hash = [%s]",
			file, expectedHashInHex, hashInHex,
		)
	}
	return nil
}

type mostRecentCollectionConfigFetcher struct {
	*confighistory.Retriever
	ledger.DeployedChaincodeInfoProvider
}

func (c *mostRecentCollectionConfigFetcher) CollectionInfo(chaincodeName, collectionName string) (*peer.StaticCollectionConfig, error) {
	isImplicitCollection, mspID := implicitcollection.MspIDIfImplicitCollection(collectionName)
	if isImplicitCollection {
		return c.GenerateImplicitCollectionForOrg(mspID), nil
	}

	explicitCollections, err := c.MostRecentCollectionConfigBelow(math.MaxUint64, chaincodeName)
	if err != nil || explicitCollections == nil || explicitCollections.CollectionConfig == nil {
		return nil, errors.WithMessage(err, "error while fetching most recent collection config")
	}

	for _, c := range explicitCollections.CollectionConfig.GetConfig() {
		stateCollectionConfig := c.GetStaticCollectionConfig()
		if stateCollectionConfig.GetName() == collectionName {
			return stateCollectionConfig, nil
		}
	}
	return nil, nil
}

func marshalIndentJSON(v any) ([]byte, error) {
	return json.Marshal(
		v,
		json.Deterministic(true),
		jsontext.EscapeForHTML(true),
		json.FormatNilSliceAsNull(true),
		json.FormatNilMapAsNull(true),
		jsontext.WithIndent(jsonFileIndent),
	)
}
