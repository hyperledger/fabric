/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package kvledger

import (
	"bytes"
	errors2 "errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric/common/configtx"
	db "github.com/hyperledger/fabric/common/ledger"
	"github.com/hyperledger/fabric/common/ledger/blkstorage"
	"github.com/hyperledger/fabric/common/ledger/dataformat"
	"github.com/hyperledger/fabric/common/ledger/util/dbfactory"
	"github.com/hyperledger/fabric/core/ledger"
	"github.com/hyperledger/fabric/core/ledger/confighistory"
	"github.com/hyperledger/fabric/core/ledger/kvledger/bookkeeping"
	"github.com/hyperledger/fabric/core/ledger/kvledger/history"
	"github.com/hyperledger/fabric/core/ledger/kvledger/msgs"
	"github.com/hyperledger/fabric/core/ledger/kvledger/txmgmt/privacyenabledstate"
	"github.com/hyperledger/fabric/core/ledger/pvtdatastorage"
	"github.com/hyperledger/fabric/internal/fileutil"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/proto"
)

var (
	// genesisBlkKeyPrefix is the prefix for each ledger key in idStore db
	genesisBlkKeyPrefix = []byte{'l'}
	// genesisBlkKeyStop is the end key when querying idStore db by ledger key
	genesisBlkKeyStop = []byte{'l' + 1}
	// metadataKeyPrefix is the prefix for each metadata key in idStore db
	metadataKeyPrefix = []byte{'s'}
	// metadataKeyStop is the end key when querying idStore db by metadata key
	metadataKeyStop = []byte{'s' + 1}

	// formatKey
	formatKey = []byte("f")

	attrsToIndex = []blkstorage.IndexableAttr{
		blkstorage.IndexableAttrBlockHash,
		blkstorage.IndexableAttrBlockNum,
		blkstorage.IndexableAttrTxID,
		blkstorage.IndexableAttrBlockNumTranNum,
	}
)

const maxBlockFileSize = 64 * 1024 * 1024

// maxLedgerIDLength bounds the length of a ledger ID so that the paths of the
// per-ledger stores stay within the limits of the filesystem. It is the same
// limit that configtx.MaxLength puts on a channel name, so a valid channel name
// is never rejected because of its length.
var maxLedgerIDLength = configtx.MaxLength

// windowsDeviceNames are the names that Win32 resolves to a device in every
// directory, with or without an extension, and that therefore cannot be used as
// a directory name on Windows.
var windowsDeviceNames = map[string]struct{}{
	"con": {}, "prn": {}, "aux": {}, "nul": {},
	"com1": {}, "com2": {}, "com3": {}, "com4": {}, "com5": {},
	"com6": {}, "com7": {}, "com8": {}, "com9": {},
	"lpt1": {}, "lpt2": {}, "lpt3": {}, "lpt4": {}, "lpt5": {},
	"lpt6": {}, "lpt7": {}, "lpt8": {}, "lpt9": {},
}

// Provider implements interface ledger.PeerLedgerProvider
type Provider struct {
	idStore              *idStore
	blkStoreProvider     *blkstorage.BlockStoreProvider
	pvtdataStoreProvider *pvtdatastorage.Provider
	dbProvider           *privacyenabledstate.DBProvider
	historydbProvider    *history.DBProvider
	configHistoryMgr     *confighistory.Mgr
	stateListeners       []ledger.StateListener
	bookkeepingProvider  *bookkeeping.Provider
	initializer          *ledger.Initializer
	collElgNotifier      *collElgNotifier
	stats                *stats
	fileLock             db.FileLock
	dbType               string

	// storeNamesLock guards storeNames, the names the ledger store carried when
	// they were last read. readStoreNames explains why they are kept.
	storeNamesLock sync.Mutex
	storeNames     *ledgerStoreNames
}

// NewProvider instantiates a new Provider.
// This is not thread-safe and assumed to be synchronized by the caller
func NewProvider(initializer *ledger.Initializer) (pr *Provider, e error) {
	p := &Provider{
		initializer: initializer,
		dbType:      initializer.Config.StateDatabase,
	}

	defer func() {
		if e != nil {
			p.Close()
			if errFormatMismatch, ok := errors2.AsType[*dataformat.ErrFormatMismatch](e); ok {
				if errFormatMismatch.Format == dataformat.PreviousFormat && errFormatMismatch.ExpectedFormat == dataformat.CurrentFormat {
					logger.Errorf("Please execute the 'peer node upgrade-dbs' command to upgrade the database format: %s", errFormatMismatch)
				} else {
					logger.Errorf("Please check the Fabric version matches the ledger data format: %s", errFormatMismatch)
				}
			}
		}
	}()

	fileLockPath := fileLockPath(initializer.Config.RootFSPath)
	fileLock := dbfactory.NewFileLock(p.dbType, fileLockPath)
	if err := fileLock.Lock(); err != nil {
		return nil, errors.Wrap(err, "as another peer node command is executing,"+
			" wait for that command to complete its execution or terminate it before retrying")
	}

	p.fileLock = fileLock

	if err := p.initLedgerIDInventory(); err != nil {
		return nil, err
	}
	if err := p.initBlockStoreProvider(); err != nil {
		return nil, err
	}
	if err := p.initPvtDataStoreProvider(); err != nil {
		return nil, err
	}
	if err := p.initHistoryDBProvider(); err != nil {
		return nil, err
	}
	if err := p.initConfigHistoryManager(); err != nil {
		return nil, err
	}
	p.initCollElgNotifier()
	p.initStateListeners()
	if err := p.initStateDBProvider(); err != nil {
		return nil, err
	}
	p.initLedgerStatistics()
	if err := p.deletePartialLedgers(); err != nil {
		return nil, err
	}
	if err := p.initSnapshotDir(); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *Provider) initLedgerIDInventory() error {
	idStore, err := openIDStore(LedgerProviderPath(p.initializer.Config.RootFSPath), p.dbType)
	if err != nil {
		return err
	}
	p.idStore = idStore
	return nil
}

func (p *Provider) initBlockStoreProvider() error {
	indexConfig := &blkstorage.IndexConfig{AttrsToIndex: attrsToIndex}
	blkStoreProvider, err := blkstorage.NewProvider(
		blkstorage.NewConf(
			BlockStorePath(p.initializer.Config.RootFSPath),
			maxBlockFileSize,
		),
		indexConfig,
		p.initializer.MetricsProvider,
		p.dbType,
	)
	if err != nil {
		return err
	}
	p.blkStoreProvider = blkStoreProvider
	return nil
}

func (p *Provider) initPvtDataStoreProvider() error {
	privateDataConfig := &pvtdatastorage.PrivateDataConfig{
		PrivateDataConfig: p.initializer.Config.PrivateDataConfig,
		StorePath:         PvtDataStorePath(p.initializer.Config.RootFSPath),
		DBType:            p.dbType,
	}
	ledgerIDs, err := p.idStore.getActiveAndInactiveLedgerIDs()
	if err != nil {
		return err
	}
	if err = pvtdatastorage.CheckAndConstructHashedIndex(privateDataConfig.StorePath, ledgerIDs, privateDataConfig.DBType); err != nil {
		return err
	}
	pvtdataStoreProvider, err := pvtdatastorage.NewProvider(privateDataConfig)
	if err != nil {
		return err
	}
	p.pvtdataStoreProvider = pvtdataStoreProvider
	return nil
}

func (p *Provider) initHistoryDBProvider() error {
	if !p.initializer.Config.HistoryDBConfig.Enabled {
		return nil
	}

	// Initialize the history database (index for history of values by key)
	historydbProvider, err := history.NewDBProvider(HistoryDBPath(p.initializer.Config.RootFSPath), p.dbType)
	if err != nil {
		return err
	}
	p.historydbProvider = historydbProvider
	return nil
}

func (p *Provider) initConfigHistoryManager() error {
	var err error
	configHistoryMgr, err := confighistory.NewMgr(
		ConfigHistoryDBPath(p.initializer.Config.RootFSPath),
		p.initializer.DeployedChaincodeInfoProvider,
		p.dbType,
	)
	if err != nil {
		return err
	}
	p.configHistoryMgr = configHistoryMgr
	return nil
}

func (p *Provider) initCollElgNotifier() {
	collElgNotifier := &collElgNotifier{
		p.initializer.DeployedChaincodeInfoProvider,
		p.initializer.MembershipInfoProvider,
		make(map[string]collElgListener),
	}
	p.collElgNotifier = collElgNotifier
}

func (p *Provider) initStateListeners() {
	stateListeners := p.initializer.StateListeners
	stateListeners = append(stateListeners, p.collElgNotifier)
	stateListeners = append(stateListeners, p.configHistoryMgr)
	p.stateListeners = stateListeners
}

func (p *Provider) initStateDBProvider() error {
	var err error
	p.bookkeepingProvider, err = bookkeeping.NewProvider(
		BookkeeperDBPath(p.initializer.Config.RootFSPath),
		p.dbType,
	)
	if err != nil {
		return err
	}
	stateDBConfig := &privacyenabledstate.StateDBConfig{
		StateDBConfig: p.initializer.Config.StateDBConfig,
		LevelDBPath:   StateDBPath(p.initializer.Config.RootFSPath),
	}
	sysNamespaces := p.initializer.DeployedChaincodeInfoProvider.Namespaces()
	p.dbProvider, err = privacyenabledstate.NewDBProvider(
		p.bookkeepingProvider,
		p.initializer.MetricsProvider,
		p.initializer.HealthCheckRegistry,
		stateDBConfig,
		sysNamespaces,
	)
	return err
}

func (p *Provider) initLedgerStatistics() {
	p.stats = newStats(p.initializer.MetricsProvider)
}

func (p *Provider) initSnapshotDir() error {
	snapshotsRootDir := p.initializer.Config.SnapshotsConfig.RootDir
	if !filepath.IsAbs(snapshotsRootDir) {
		return errors.Errorf("invalid path: %s. The path for the snapshot dir is expected to be an absolute path", snapshotsRootDir)
	}

	inProgressSnapshotsPath := SnapshotsTempDirPath(snapshotsRootDir)
	completedSnapshotsPath := CompletedSnapshotsPath(snapshotsRootDir)

	if err := os.RemoveAll(inProgressSnapshotsPath); err != nil {
		return errors.Wrapf(err, "error while deleting the dir: %s", inProgressSnapshotsPath)
	}
	if err := os.MkdirAll(inProgressSnapshotsPath, 0o755); err != nil {
		return errors.Wrapf(err, "error while creating the dir: %s, ensure peer has write access to configured ledger.snapshots.rootDir directory", inProgressSnapshotsPath)
	}
	if err := os.MkdirAll(completedSnapshotsPath, 0o755); err != nil {
		return errors.Wrapf(err, "error while creating the dir: %s, ensure peer has write access to configured ledger.snapshots.rootDir directory", completedSnapshotsPath)
	}
	return fileutil.SyncDir(snapshotsRootDir)
}

// CreateFromGenesisBlock implements the corresponding method from interface ledger.PeerLedgerProvider
// This function creates a new ledger and commits the genesis block. If a failure happens during this
// process, the partially created ledger is deleted
func (p *Provider) CreateFromGenesisBlock(genesisBlock *common.Block) (ledger.PeerLedger, error) {
	ledgerID, err := protoutil.GetChannelIDFromBlock(genesisBlock)
	if err != nil {
		return nil, err
	}
	if err = validateNewLedgerID(ledgerID); err != nil {
		return nil, err
	}
	// the record and the block store dir of this ledger are about to be added,
	// and removed again if the creation fails
	defer p.forgetStoreNames()
	storeNames, err := p.readStoreNames()
	if err != nil {
		return nil, errors.WithMessage(err, "error while reading the ledger store")
	}
	if err = storeNames.checkNewLedgerID(ledgerID); err != nil {
		return nil, err
	}
	if err = p.idStore.createLedgerID(
		ledgerID,
		&msgs.LedgerMetadata{
			Status: msgs.Status_UNDER_CONSTRUCTION,
		},
	); err != nil {
		return nil, err
	}

	lgr, err := p.open(ledgerID, nil, false)
	if err != nil {
		return nil, p.deleteUnderConstructionLedger(lgr, ledgerID, err)
	}

	if err = lgr.CommitLegacy(&ledger.BlockAndPvtData{Block: genesisBlock}, &ledger.CommitOptions{}); err != nil {
		return nil, p.deleteUnderConstructionLedger(lgr, ledgerID, err)
	}

	if err = p.idStore.updateLedgerStatus(ledgerID, msgs.Status_ACTIVE); err != nil {
		return nil, p.deleteUnderConstructionLedger(lgr, ledgerID, err)
	}
	return lgr, nil
}

func (p *Provider) deleteUnderConstructionLedger(ledger ledger.PeerLedger, ledgerID string, creationErr error) error {
	if creationErr == nil {
		return nil
	} else {
		logger.Errorf("ledger creation error = %+v", creationErr)
	}

	if ledger != nil {
		ledger.Close()
	}
	cleanupErr := p.runCleanup(ledgerID)
	if cleanupErr == nil {
		return creationErr
	}
	return errors.WithMessage(cleanupErr, creationErr.Error())
}

// validateLedgerID rejects ledger IDs that cannot safely be used as a single
// directory name, since the ledger ID is joined into the paths of the per-ledger
// stores. Only characters from [A-Za-z0-9._-] are allowed and the ID cannot be
// made up of dots alone.
//
// This is the portable filesystem safety floor and it is applied to IDs read
// back from the idStore as well, so it carries no rule that depends on the host
// platform and stays wider than the channel name policy in
// configtx.ValidateChannelID, in order not to make a peer skip a ledger that an
// earlier release created. It does not on its own guarantee that the ID names a
// directory of its own, which is what ledgerStoreNames is for.
//
// Newly created ledgers are additionally validated with validateNewLedgerID.
func validateLedgerID(ledgerID string) error {
	if ledgerID == "" {
		return errors.New("ledger ID cannot be empty")
	}
	if len(ledgerID) > maxLedgerIDLength {
		return errors.Errorf("ledger ID cannot be longer than %d bytes, got %d", maxLedgerIDLength, len(ledgerID))
	}
	// An ID made up of dots alone never names a directory of its own: "." and
	// ".." are the directory itself and its parent, and on Windows, where Win32
	// strips the trailing dots from a path component, a longer run such as "..."
	// resolves to one of those two as well. ledgerStoreNames cannot catch these,
	// since os.ReadDir does not report an entry under such a name.
	if strings.Trim(ledgerID, ".") == "" {
		return errors.Errorf("ledger ID %q cannot be made up of dots alone", ledgerID)
	}
	for _, r := range ledgerID {
		if !isLedgerIDChar(r) {
			return errors.Errorf("ledger ID %q contains characters outside [A-Za-z0-9._-]", ledgerID)
		}
	}
	return nil
}

// validatePersistedLedgerID validates a ledger ID that the idStore already has a
// record for. On top of validateLedgerID it rejects the names that do not denote
// a directory on the host platform at all, because the per-ledger stores of such
// a record can neither be opened nor dropped here.
func validatePersistedLedgerID(ledgerID string) error {
	return validatePersistedLedgerIDForOS(ledgerID, runtime.GOOS)
}

// validatePersistedLedgerIDForOS is validatePersistedLedgerID with the platform
// as a parameter so that the Windows rules can be exercised on any host.
//
// A record for a name in windowsDeviceNames can be reached on Windows: an
// earlier release wrote the UNDER_CONSTRUCTION record of a ledger before it
// created the per-ledger stores, so an import that failed on the device name
// left the record behind. Win32 resolves such a path to the device rather than
// to a directory, so os.RemoveAll in runCleanup and the mkdir in Open run
// against the device, and LoadPreResetHeight reads a file under it.
//
// Unlike for a new ledger, a trailing dot is not rejected here: it is a legal
// channel ID that an earlier release could hold on Windows, and the directory
// Win32 named for it belongs to that ledger, which checkPersistedLedgerID
// resolves.
func validatePersistedLedgerIDForOS(ledgerID, goos string) error {
	if err := validateLedgerID(ledgerID); err != nil {
		return err
	}
	if goos != "windows" {
		return nil
	}
	if _, ok := windowsDeviceNames[windowsDeviceNameOf(ledgerID)]; ok {
		return errors.Errorf("ledger ID %q is a reserved device name on Windows", ledgerID)
	}
	return nil
}

// validateNewLedgerID validates a ledger ID for a ledger that is about to be
// created on this peer. On top of validateLedgerID it applies the rules of the
// host platform, which cannot be applied to a persisted ID, where the same name
// is an ordinary directory created by an earlier release on another platform.
func validateNewLedgerID(ledgerID string) error {
	return validateNewLedgerIDForOS(ledgerID, runtime.GOOS)
}

// validateNewLedgerIDForOS is validateNewLedgerID with the platform as a
// parameter so that the Windows rules can be exercised on any host.
//
// On Windows a path component cannot end with a "." (Win32 strips trailing dots,
// so "mychannel." and "mychannel" are the same directory) and the names in
// windowsDeviceNames do not denote a directory at all, with or without an
// extension. configtx.ValidateChannelID accepts both, so such a channel can be
// created and joined elsewhere in Fabric; a Windows peer simply cannot hold its
// ledger, and the rules are not applied on other platforms.
func validateNewLedgerIDForOS(ledgerID, goos string) error {
	if err := validateLedgerID(ledgerID); err != nil {
		return err
	}
	if goos != "windows" {
		return nil
	}
	if strings.HasSuffix(ledgerID, ".") {
		return errors.Errorf("ledger ID %q cannot end with \".\" on Windows", ledgerID)
	}
	if _, ok := windowsDeviceNames[windowsDeviceNameOf(ledgerID)]; ok {
		return errors.Errorf("ledger ID %q is a reserved device name on Windows", ledgerID)
	}
	return nil
}

// windowsDeviceNameOf returns the name that Win32 resolves ledgerID to as a
// device: the trailing dots and spaces are stripped and an extension is ignored,
// so "aux." and "com1.block" name a device just like "aux" and "com1".
func windowsDeviceNameOf(ledgerID string) string {
	name := strings.TrimRight(ledgerID, ". ")
	if i := strings.IndexByte(name, '.'); i >= 0 {
		name = name[:i]
	}
	return strings.ToLower(name)
}

func isLedgerIDChar(r rune) bool {
	return ('a' <= r && r <= 'z') || ('A' <= r && r <= 'Z') || ('0' <= r && r <= '9') || r == '.' || r == '_' || r == '-'
}

// ledgerStoreNames is what the ledger store already holds: the names of the dirs
// in the chains dir and the ledger IDs the idStore has a record for. It answers
// whether a ledger ID has a block store dir of its own, which is the uniqueness
// half of the ledger ID rules: validateLedgerID keeps the ID inside the ledger
// store, this keeps it off another ledger's data.
//
// A ledger ID that differs from another one only in case or in trailing dots
// resolves to the same dir on a case-insensitive filesystem such as NTFS or the
// macOS APFS default, or on Windows, where Win32 strips trailing dots from a
// path component. Opening the per-ledger stores under such an ID would work on
// the data of that other ledger, and dropping them, which os.RemoveAll does,
// would delete it.
//
// Both checks are made against the names the store carries rather than against
// the result of a stat, so the outcome is the same on every platform and a pair
// of ledger IDs that collides on one filesystem is refused on all of them. That
// keeps the ledger data dir portable. Whether an entry of the chains dir is a
// dir is the one fact of the host that is taken into account, because a block
// store cannot be held by an entry that is not one, wherever it came from.
//
// An ID made up of dots alone has no dir that can be matched here, since
// os.ReadDir reports no entry under such a name; validateLedgerID rejects it.
type ledgerStoreNames struct {
	// chainsDir is the dir that holds the block store dir of every ledger. A
	// ledger ID is resolved against it rather than against its name alone,
	// because a record that an earlier release left as a path can leave that dir
	// and come back into it.
	chainsDir string
	// dirNames and nonDirNames are the entries of the chains dir, kept apart
	// because only a dir can hold a block store: the per-ledger stores can
	// neither be created in a regular file or a symlink nor dropped from one, so
	// a ledger ID that resolves to such an entry is refused here rather than
	// left to fail with the stores half built.
	dirNames    []string
	nonDirNames []string
	// persistedIDs are the ledger IDs the idStore has a record for.
	persistedIDs []string
}

// readLedgerStoreNames lists the chains dir and the records of the idStore once,
// so that a caller which checks a list of ledger IDs reads each of them once.
func readLedgerStoreNames(rootFSPath string, idStore *idStore) (*ledgerStoreNames, error) {
	chainsDir := chainsDirPath(rootFSPath)
	entries, err := readChainsDir(chainsDir)
	if err != nil {
		return nil, err
	}
	names := &ledgerStoreNames{chainsDir: chainsDir}
	for _, entry := range entries {
		// os.ReadDir does not follow a symlink, so a symlink to a dir is not a
		// dir here either, and its target is not necessarily in the ledger store.
		if entry.IsDir() {
			names.dirNames = append(names.dirNames, entry.Name())
			continue
		}
		names.nonDirNames = append(names.nonDirNames, entry.Name())
	}
	if names.persistedIDs, err = idStore.getAllLedgerIDs(); err != nil {
		return nil, err
	}
	return names, nil
}

// readStoreNames returns the names the ledger store carries, reading the chains
// dir and the idStore records at most once until a ledger is created or dropped.
//
// Provider.List and the Open of each channel at start are a pass over every
// ledger ID the peer holds, and reading the chains dir and unmarshalling every
// idStore record once per ID would make the start of a peer quadratic in the
// number of its channels. Every path that adds or removes a record or a block
// store dir drops the names again, so a creation is still checked against the
// store as it is, and no other process can change it in the meantime: the peer
// holds the ledger store file lock.
func (p *Provider) readStoreNames() (*ledgerStoreNames, error) {
	p.storeNamesLock.Lock()
	defer p.storeNamesLock.Unlock()
	if p.storeNames != nil {
		return p.storeNames, nil
	}
	storeNames, err := readLedgerStoreNames(p.initializer.Config.RootFSPath, p.idStore)
	if err != nil {
		return nil, err
	}
	p.storeNames = storeNames
	return storeNames, nil
}

// forgetStoreNames drops the names readStoreNames keeps, so that the next call
// reads them from the ledger store again.
func (p *Provider) forgetStoreNames() {
	p.storeNamesLock.Lock()
	defer p.storeNamesLock.Unlock()
	p.storeNames = nil
}

// noteStoreDirName records that the chains dir now holds the block store dir of
// ledgerID, which blkstorage creates when the ledger is opened for the first
// time. The names are replaced rather than appended to, so that a caller still
// reading the ones it was given is unaffected.
func (p *Provider) noteStoreDirName(ledgerID string) {
	p.storeNamesLock.Lock()
	defer p.storeNamesLock.Unlock()
	if p.storeNames == nil || slices.Contains(p.storeNames.dirNames, ledgerID) {
		return
	}
	updated := *p.storeNames
	updated.dirNames = append(slices.Clone(p.storeNames.dirNames), ledgerID)
	p.storeNames = &updated
}

// readChainsDir lists chainsDir, which does not exist until the first ledger is
// created.
func readChainsDir(chainsDir string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(chainsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, errors.Wrapf(err, "error while reading the dir: %s", chainsDir)
	}
	return entries, nil
}

// checkNewLedgerID verifies that a ledger ID for a ledger that is about to be
// created on this peer has a block store dir of its own.
//
// An ID that the idStore already has a record for owns its block store dir
// whatever that dir is called, so the records are checked before the dir names:
// an exact dir name does not make the dir the candidate's own. On Windows the
// dir of a persisted "mychannel." is "mychannel", and a record that an earlier
// release left as a path rather than a name, such as "mychannel/", has its block
// store in the dir that path resolves to, here "mychannel" as well. Taking that
// dir for a new "mychannel" would hand the new ledger the block store of the old
// one and drop it when the creation fails.
func (n *ledgerStoreNames) checkNewLedgerID(ledgerID string) error {
	for _, id := range n.persistedIDs {
		if id == ledgerID {
			continue
		}
		for _, dir := range ledgerDirNames(n.chainsDir, id) {
			if equivalentDirNames(dir, ledgerID) {
				return ledgerDirCollisionError(ledgerID, id)
			}
		}
	}
	if name := n.equivalentNonDirName(ledgerID); name != "" {
		return ledgerStoreEntryNotADirError(ledgerID, name)
	}
	if slices.Contains(n.dirNames, ledgerID) {
		return nil
	}
	if name := n.equivalentDirName(ledgerID); name != "" {
		return ledgerDirCollisionError(ledgerID, name)
	}
	return nil
}

// checkPersistedLedgerID verifies that a ledger ID the idStore already has a
// record for has a block store dir of its own. Such an ID was never validated by
// the release that persisted it, so it is checked on every path that opens or
// drops the per-ledger stores and on the list of IDs the peer reads at start.
//
// A dir that carries the ID byte for byte is this ledger's own. So is the dir
// that Win32 named for it: Win32 strips the trailing dots from a path component,
// so a ledger created on Windows under an ID such as "mychannel." has its block
// store under "mychannel", and refusing that ID would make the peer skip a
// channel that configtx.ValidateChannelID accepts and leave no way to unjoin it.
// That dir belongs to this ledger unless the idStore has a record whose own
// block store is in it, which is then the ledger the dir was created for.
func (n *ledgerStoreNames) checkPersistedLedgerID(ledgerID string) error {
	if name := n.equivalentNonDirName(ledgerID); name != "" {
		return ledgerStoreEntryNotADirError(ledgerID, name)
	}
	if slices.Contains(n.dirNames, ledgerID) {
		return nil
	}
	if trimmed := strings.TrimRight(ledgerID, ". "); trimmed != ledgerID {
		if slices.Contains(n.dirNames, trimmed) && n.persistedIDForDirName(ledgerID, trimmed) == "" {
			return nil
		}
	}
	if name := n.equivalentDirName(ledgerID); name != "" {
		return ledgerDirCollisionError(ledgerID, name)
	}
	return nil
}

// persistedIDForDirName returns a ledger ID other than ledgerID that the idStore
// has a record for and whose block store is the dir dirName, or "" if there is
// none.
func (n *ledgerStoreNames) persistedIDForDirName(ledgerID, dirName string) string {
	for _, id := range n.persistedIDs {
		if id != ledgerID && slices.Contains(ledgerDirNames(n.chainsDir, id), dirName) {
			return id
		}
	}
	return ""
}

// equivalentDirName returns the name of a dir that is not ledgerID but can be
// the same dir, or "" if the chains dir holds no such name.
func (n *ledgerStoreNames) equivalentDirName(ledgerID string) string {
	for _, name := range n.dirNames {
		if name != ledgerID && equivalentDirNames(name, ledgerID) {
			return name
		}
	}
	return ""
}

// equivalentNonDirName returns the name of an entry of the chains dir that is
// not a dir and that can be the dir the block store of ledgerID would be in, or
// "" if there is no such entry.
func (n *ledgerStoreNames) equivalentNonDirName(ledgerID string) string {
	for _, name := range n.nonDirNames {
		if equivalentDirNames(name, ledgerID) {
			return name
		}
	}
	return ""
}

// ledgerStoreEntryNotADirError reports that the block store dir of ledgerID is
// an entry of the chains dir that is not a dir. Creating the per-ledger stores
// under such an ID fails halfway, with the idStore record written and the block
// store mkdir refused, and dropping them fails the same way, which leaves the
// record behind and stops the next peer start.
func ledgerStoreEntryNotADirError(ledgerID, name string) error {
	return errors.Errorf(
		"ledger ID %q would resolve to the entry %q of the chains dir, which is not a directory; remove it or rename the ledger",
		ledgerID, name,
	)
}

// ledgerDirCollisionError reports that ledgerID cannot be used because the block
// store dir it names is the dir of the ledger existingLedgerID. The refusal is a
// portability rule rather than a property of this host: the two names can be
// separate dirs on a case-sensitive filesystem, and the ledger data dir has to
// stay usable on the others.
func ledgerDirCollisionError(ledgerID, existingLedgerID string) error {
	return errors.Errorf(
		"ledger ID %q would resolve to the block store dir of ledger %q on a case-insensitive filesystem or on Windows; rename the ledger or its directory",
		ledgerID, existingLedgerID,
	)
}

// equivalentDirNames reports whether two path components can name the same
// directory on a filesystem that ignores case or on Windows, which strips the
// trailing dots and spaces from a path component.
func equivalentDirNames(a, b string) bool {
	return strings.EqualFold(strings.TrimRight(a, ". "), strings.TrimRight(b, ". "))
}

// ledgerDirNames returns the names of the dirs under the chains dir that the
// block store of ledgerID can be in, without the names that resolve to the
// chains dir itself or to a path outside it.
//
// A ledger ID that an earlier release persisted without validating it can be a
// path rather than a single name, and the path that the block store builds from
// it is cleaned, so such a record can resolve to a dir of another name: a record
// of "mychannel/" has its block store in the dir named mychannel, and so do
// "/mychannel" and "mychannel/../mychannel", while "mychannel/sub" puts it
// inside that dir.
//
// The resolution depends on the platform the record was persisted on, so both
// are returned and both are checked on every host. A backslash is an ordinary
// character in a file name on Linux and macOS and a separator on Windows, and
// Win32 also strips the trailing dots and spaces from a path component: the
// block store of a record of `mychannel/..\data` is in the dir mychannel on
// Linux, where the dir entry is named `..\data`, and in the dir data on
// Windows. Checking only one of the two would let a new ledger take the block
// store dir of such a record and drop it when the creation fails.
func ledgerDirNames(chainsDir, ledgerID string) []string {
	names := make([]string, 0, 2)
	for _, name := range []string{
		ledgerDirNameUnix(chainsDir, ledgerID),
		ledgerDirNameWin32(chainsDir, ledgerID),
	} {
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// ledgerDirNameUnix resolves ledgerID the way a Unix kernel does: "/" is the
// only separator and the name of a path component is taken as it is. It returns
// "" when ledgerID resolves to the chains dir itself or to a path outside it.
func ledgerDirNameUnix(chainsDir, ledgerID string) string {
	base := path.Clean(filepath.ToSlash(chainsDir))
	rest, inside := strings.CutPrefix(path.Join(base, ledgerID), strings.TrimSuffix(base, "/")+"/")
	if !inside {
		return ""
	}
	name, _, _ := strings.Cut(rest, "/")
	return name
}

// ledgerDirNameWin32 resolves ledgerID the way Win32 does: "\" is a separator as
// well, and the trailing dots and spaces of a path component are stripped before
// the "." and ".." components are resolved, which is the other way round from the
// lexical cleaning of a Unix path. The order is what decides the dir: Win32 reads
// ". " as the dir itself and ".. " as its parent, so the block store of a record
// of ". /mychannel" is the dir mychannel there and a dir named ". " here. It
// returns "" when ledgerID resolves to the chains dir itself or to a path outside
// it.
func ledgerDirNameWin32(chainsDir, ledgerID string) string {
	base := win32PathComponents(chainsDir)
	if len(base) == 0 {
		return ""
	}
	names := slices.Clone(base)
	for component := range strings.SplitSeq(strings.ReplaceAll(ledgerID, `\`, "/"), "/") {
		// ".." keeps its meaning once the trailing spaces are off it, while a
		// component of dots and spaces alone, such as "..." or ". ", is left
		// empty by the trim and names the dir the walk is in.
		if strings.TrimRight(component, " ") == ".." {
			// Win32 resolves a ".." in the root of the volume to the root itself.
			if len(names) > 1 {
				names = names[:len(names)-1]
			}
			continue
		}
		if name := strings.TrimRight(component, ". "); name != "" {
			names = append(names, name)
		}
	}
	// the walk can leave the chains dir and come back into it, which it does
	// under the name the chains dir carries, whatever its case: a record of
	// `..\chains\mychannel` or "../CHAINS/mychannel" has its block store in the
	// same dir as a record of "mychannel".
	if len(names) <= len(base) {
		return ""
	}
	for i, name := range base {
		if !strings.EqualFold(name, names[i]) {
			return ""
		}
	}
	return names[len(base)]
}

// win32PathComponents splits a path into the components Win32 resolves it to:
// "\" and "/" are both separators and the trailing dots and spaces of a
// component are not part of its name.
func win32PathComponents(p string) []string {
	var names []string
	for component := range strings.SplitSeq(strings.ReplaceAll(p, `\`, "/"), "/") {
		if name := strings.TrimRight(component, ". "); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// chainsDirPath is the directory that holds the block store dir of every ledger.
func chainsDirPath(rootFSPath string) string {
	return filepath.Join(BlockStorePath(rootFSPath), blkstorage.ChainsDir)
}

// Open implements the corresponding method from interface ledger.PeerLedgerProvider
func (p *Provider) Open(ledgerID string) (ledger.PeerLedger, error) {
	logger.Debugf("Open() opening kvledger: %q", ledgerID)
	// A ledger ID persisted by a release that did not validate it must not be
	// joined into the paths of the per-ledger stores, and must not name the
	// stores of another ledger. Peer initialization logs the error and moves on
	// to the next ledger.
	if err := validatePersistedLedgerID(ledgerID); err != nil {
		return nil, errors.WithMessagef(err, "cannot open ledger %q", ledgerID)
	}
	storeNames, err := p.readStoreNames()
	if err != nil {
		return nil, err
	}
	if err := storeNames.checkPersistedLedgerID(ledgerID); err != nil {
		return nil, errors.WithMessagef(err, "cannot open ledger %q", ledgerID)
	}
	// Check the ID store to ensure that the chainId/ledgerId exists
	ledgerMetadata, err := p.idStore.getLedgerMetadata(ledgerID)
	if err != nil {
		return nil, err
	}
	if ledgerMetadata == nil {
		return nil, errors.Errorf("cannot open ledger [%s], ledger does not exist", ledgerID)
	}
	if ledgerMetadata.GetStatus() != msgs.Status_ACTIVE {
		return nil, errors.Errorf("cannot open ledger [%s], ledger status is [%s]", ledgerID, ledgerMetadata.GetStatus())
	}

	bootSnapshotMetadata, err := snapshotMetadataFromProto(ledgerMetadata.GetBootSnapshotMetadata())
	if err != nil {
		return nil, err
	}
	lgr, err := p.open(ledgerID, bootSnapshotMetadata, false)
	if err != nil {
		return nil, err
	}
	// blkstorage creates the block store dir of a ledger when it is opened for
	// the first time
	p.noteStoreDirName(ledgerID)
	return lgr, nil
}

func (p *Provider) open(ledgerID string, bootSnapshotMetadata *SnapshotMetadata, initializingFromSnapshot bool) (ledger.PeerLedger, error) {
	// Get the block store for a chain/ledger
	blockStore, err := p.blkStoreProvider.Open(ledgerID)
	if err != nil {
		return nil, err
	}
	pvtdataStore, err := p.pvtdataStoreProvider.OpenStore(ledgerID)
	if err != nil {
		return nil, err
	}

	p.collElgNotifier.registerListener(ledgerID, pvtdataStore)

	// Get the versioned database (state database) for a chain/ledger
	channelInfoProvider := &channelInfoProvider{ledgerID, blockStore, p.collElgNotifier.deployedChaincodeInfoProvider}
	db, err := p.dbProvider.GetDBHandle(ledgerID, channelInfoProvider)
	if err != nil {
		return nil, err
	}

	// Get the history database (index for history of values by key) for a chain/ledger
	var historyDB *history.DB
	if p.historydbProvider != nil {
		historyDB = p.historydbProvider.GetDBHandle(ledgerID)
	}

	initializer := &lgrInitializer{
		ledgerID:                 ledgerID,
		blockStore:               blockStore,
		pvtdataStore:             pvtdataStore,
		stateDB:                  db,
		historyDB:                historyDB,
		configHistoryMgr:         p.configHistoryMgr,
		stateListeners:           p.stateListeners,
		bookkeeperProvider:       p.bookkeepingProvider,
		ccInfoProvider:           p.initializer.DeployedChaincodeInfoProvider,
		ccLifecycleEventProvider: p.initializer.ChaincodeLifecycleEventProvider,
		stats:                    p.stats.ledgerStats(ledgerID),
		customTxProcessors:       p.initializer.CustomTxProcessors,
		hashProvider:             p.initializer.HashProvider,
		config:                   p.initializer.Config,
		bootSnapshotMetadata:     bootSnapshotMetadata,
		initializingFromSnapshot: initializingFromSnapshot,
	}

	l, err := newKVLedger(initializer)
	if err != nil {
		return nil, err
	}
	return l, nil
}

// Exists implements the corresponding method from interface ledger.PeerLedgerProvider
func (p *Provider) Exists(ledgerID string) (bool, error) {
	return p.idStore.ledgerIDExists(ledgerID)
}

// List implements the corresponding method from interface ledger.PeerLedgerProvider
func (p *Provider) List() ([]string, error) {
	ids, err := p.idStore.getActiveLedgerIDs()
	if err != nil {
		return nil, err
	}
	// A ledger ID persisted by a release that did not validate it must not reach
	// a caller that joins it into a path. This list is passed to
	// blkstorage.LoadPreResetHeight and ClearPreResetHeight, which read and
	// delete a file under <blockStoreDir>/chains/<ledgerID>, before any ledger is
	// opened, so an ID that escapes the ledger store or names the block store dir
	// of another ledger has to be dropped here and not only in Open.
	storeNames, err := p.readStoreNames()
	if err != nil {
		return nil, err
	}
	validIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		err := validatePersistedLedgerID(id)
		if err == nil {
			err = storeNames.checkPersistedLedgerID(id)
		}
		if err != nil {
			logger.Errorf("Skipping the ledger with the invalid ID %q: %s", id, err)
			continue
		}
		validIDs = append(validIDs, id)
	}
	return validIDs, nil
}

// Close implements the corresponding method from interface ledger.PeerLedgerProvider
func (p *Provider) Close() {
	if p.idStore != nil {
		p.idStore.close()
	}
	if p.blkStoreProvider != nil {
		p.blkStoreProvider.Close()
	}
	if p.pvtdataStoreProvider != nil {
		p.pvtdataStoreProvider.Close()
	}
	if p.dbProvider != nil {
		p.dbProvider.Close()
	}
	if p.bookkeepingProvider != nil {
		p.bookkeepingProvider.Close()
	}
	if p.configHistoryMgr != nil {
		p.configHistoryMgr.Close()
	}
	if p.historydbProvider != nil {
		p.historydbProvider.Close()
	}
	if p.fileLock != nil {
		p.fileLock.Unlock()
	}
}

// deletePartialLedgers scans for and deletes any ledger with a status of UNDER_CONSTRUCTION or UNDER_DELETION.
// UNDER_CONSTRUCTION ledgers represent residual structures created as a side effect of a crash during ledger creation.
// UNDER_DELETION ledgers represent residual structures created as a side effect of a crash during a peer channel unjoin.
func (p *Provider) deletePartialLedgers() error {
	logger.Debug("Removing ledgers in state UNDER_CONSTRUCTION or UNDER_DELETION")
	itr, err := p.idStore.db.GetIterator(metadataKeyPrefix, metadataKeyStop)
	if err != nil {
		return errors.WithMessage(err, "error obtaining iterator for incomplete ledger scans")
	}
	defer itr.Release()
	for {
		hasMore := itr.Next()
		err = itr.Error()
		if err != nil {
			return errors.WithMessage(err, "error while iterating over ledger list while scanning for incomplete ledgers")
		}
		if !hasMore {
			return nil
		}
		ledgerID := ledgerIDFromMetadataKey(itr.Key())
		metadata := &msgs.LedgerMetadata{}
		if err = proto.Unmarshal(itr.Value(), metadata); err != nil {
			return errors.Wrapf(err, "error while unmarshalling metadata bytes for ledger %q", ledgerID)
		}
		if metadata.GetStatus() == msgs.Status_UNDER_CONSTRUCTION || metadata.GetStatus() == msgs.Status_UNDER_DELETION {
			logger.Infof(
				"A partial ledger with the ID %q and the status [%s] was identified at peer launch, indicating a peer stop/crash during creation or a failed channel unjoin.  The partial ledger will be deleted if its ledger ID is valid.",
				ledgerID, metadata.GetStatus(),
			)
			if err = p.runCleanup(ledgerID); err != nil {
				logger.Errorf(
					"Error while deleting the partially created ledger with the ID %q and the status [%s] at start: %s",
					ledgerID, metadata.GetStatus(), err,
				)
				return errors.WithMessagef(err, "error while deleting a partially constructed ledger with status [%s] at start for ledger = %q", metadata.GetStatus(), ledgerID)
			}
		}
	}
}

// runCleanup cleans up blockstorage, statedb, and historydb for what
// may have got created during in-complete ledger creation
func (p *Provider) runCleanup(ledgerID string) error {
	// A ledger ID persisted by an older release was never validated. Refuse to
	// drop anything for an ID that could resolve outside the ledger store or
	// onto the data of another ledger.
	skip := func(err error) error {
		logger.Errorf(
			"Skipping cleanup of the partial ledger with the invalid ID %q, leaving its record in place: %s",
			ledgerID, err,
		)
		return nil
	}
	if err := validatePersistedLedgerID(ledgerID); err != nil {
		return skip(err)
	}
	// the record and the block store dir of this ledger are about to be removed
	defer p.forgetStoreNames()
	storeNames, err := p.readStoreNames()
	if err != nil {
		return err
	}
	if err := storeNames.checkPersistedLedgerID(ledgerID); err != nil {
		return skip(err)
	}
	ledgerDataRemover := &ledgerDataRemover{
		blkStoreProvider:     p.blkStoreProvider,
		statedbProvider:      p.dbProvider,
		bookkeepingProvider:  p.bookkeepingProvider,
		configHistoryMgr:     p.configHistoryMgr,
		historydbProvider:    p.historydbProvider,
		pvtdataStoreProvider: p.pvtdataStoreProvider,
	}
	if err := ledgerDataRemover.Drop(ledgerID); err != nil {
		return errors.WithMessagef(err, "error while deleting data from ledger [%s]", ledgerID)
	}

	return p.idStore.deleteLedgerID(ledgerID)
}

func snapshotMetadataFromProto(p *msgs.BootSnapshotMetadata) (*SnapshotMetadata, error) {
	if p == nil {
		return nil, nil
	}

	m := &SnapshotMetadataJSONs{
		signableMetadata:   p.GetSingableMetadata(),
		additionalMetadata: p.GetAdditionalMetadata(),
	}

	return m.ToMetadata()
}

// ////////////////////////////////////////////////////////////////////
// Ledger id persistence related code
// /////////////////////////////////////////////////////////////////////
type idStore struct {
	db     db.DB
	dbPath string
}

func openIDStore(path, dbType string) (s *idStore, e error) {
	d := dbfactory.CreateDB(dbType, path, "")
	d.Open()
	defer func() {
		if e != nil {
			d.Close()
		}
	}()

	emptyDB, err := d.IsEmpty()
	if err != nil {
		return nil, err
	}

	expectedFormatBytes := []byte(dataformat.CurrentFormat)
	if emptyDB {
		// add format key to a new db
		err = d.Put(formatKey, expectedFormatBytes, true)
		if err != nil {
			return nil, err
		}
		return &idStore{d, path}, nil
	}

	// verify the format is current for an existing db
	format, err := d.Get(formatKey)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(format, expectedFormatBytes) {
		logger.Errorf("The db at path [%s] contains data in unexpected format. expected data format = [%s] (%#v), data format = [%s] (%#v).",
			path, dataformat.CurrentFormat, expectedFormatBytes, format, format)
		return nil, &dataformat.ErrFormatMismatch{
			ExpectedFormat: dataformat.CurrentFormat,
			Format:         string(format),
			DBInfo:         fmt.Sprintf("leveldb for channel-IDs at [%s]", path),
		}
	}
	return &idStore{d, path}, nil
}

// checkUpgradeEligibility checks if the format is eligible to upgrade.
// It returns true if the format is eligible to upgrade to the current format.
// It returns false if either the format is the current format or the db is empty.
// Otherwise, an ErrFormatMismatch is returned.
func (s *idStore) checkUpgradeEligibility() (bool, error) {
	emptydb, err := s.db.IsEmpty()
	if err != nil {
		return false, err
	}
	if emptydb {
		logger.Warnf("Ledger database %s is empty, nothing to upgrade", s.dbPath)
		return false, nil
	}
	format, err := s.db.Get(formatKey)
	if err != nil {
		return false, err
	}
	if bytes.Equal(format, []byte(dataformat.CurrentFormat)) {
		logger.Debugf("Ledger database %s has current data format, nothing to upgrade", s.dbPath)
		return false, nil
	}
	if !bytes.Equal(format, []byte(dataformat.PreviousFormat)) {
		err = &dataformat.ErrFormatMismatch{
			ExpectedFormat: dataformat.PreviousFormat,
			Format:         string(format),
			DBInfo:         fmt.Sprintf("leveldb for channel-IDs at [%s]", s.dbPath),
		}
		return false, err
	}
	return true, nil
}

func (s *idStore) upgradeFormat() error {
	eligible, err := s.checkUpgradeEligibility()
	if err != nil {
		return err
	}
	if !eligible {
		return nil
	}

	logger.Infof("Upgrading ledgerProvider database to the new format %s", dataformat.CurrentFormat)

	batch := s.db.NewUpdateBatch()
	batch.Put(formatKey, []byte(dataformat.CurrentFormat))

	// add new metadata key for each ledger (channel)
	metadata, err := protoutil.Marshal(&msgs.LedgerMetadata{Status: msgs.Status_ACTIVE})
	if err != nil {
		logger.Errorf("Error marshalling ledger metadata: %s", err)
		return errors.Wrapf(err, "error marshalling ledger metadata")
	}
	itr, err := s.db.GetIterator(genesisBlkKeyPrefix, genesisBlkKeyStop)
	if err != nil {
		return err
	}
	defer itr.Release()
	for itr.Error() == nil && itr.Next() {
		id := ledgerIDFromGenesisBlockKey(itr.Key())
		batch.Put(metadataKey(id), metadata)
	}
	if err = itr.Error(); err != nil {
		logger.Errorf("Error while upgrading idStore format: %s", err)
		return errors.Wrapf(err, "error while upgrading idStore format")
	}

	return s.db.WriteBatch(batch, true)
}

func (s *idStore) createLedgerID(ledgerID string, metadata *msgs.LedgerMetadata) error {
	m, err := s.getLedgerMetadata(ledgerID)
	if err != nil {
		return err
	}
	if m != nil {
		return errors.Errorf("ledger [%s] already exists with state [%s]", ledgerID, m.GetStatus())
	}
	metadataBytes, err := protoutil.Marshal(metadata)
	if err != nil {
		return err
	}
	return s.db.Put(metadataKey(ledgerID), metadataBytes, true)
}

func (s *idStore) deleteLedgerID(ledgerID string) error {
	return s.db.Delete(metadataKey(ledgerID), true)
}

func (s *idStore) updateLedgerStatus(ledgerID string, newStatus msgs.Status) error {
	metadata, err := s.getLedgerMetadata(ledgerID)
	if err != nil {
		return err
	}
	if metadata == nil {
		logger.Errorf("LedgerID [%s] does not exist", ledgerID)
		return errors.Errorf("cannot update ledger status, ledger [%s] does not exist", ledgerID)
	}
	if metadata.GetStatus() == newStatus {
		logger.Infof("Ledger [%s] is already in [%s] status, nothing to do", ledgerID, newStatus)
		return nil
	}
	metadata.Status = newStatus
	metadataBytes, err := proto.Marshal(metadata)
	if err != nil {
		logger.Errorf("Error marshalling ledger metadata: %s", err)
		return errors.Wrapf(err, "error marshalling ledger metadata")
	}
	logger.Infof("Updating ledger [%s] status to [%s]", ledgerID, newStatus)
	key := metadataKey(ledgerID)
	return s.db.Put(key, metadataBytes, true)
}

func (s *idStore) getLedgerMetadata(ledgerID string) (*msgs.LedgerMetadata, error) {
	val, err := s.db.Get(metadataKey(ledgerID))
	if val == nil || err != nil {
		return nil, err
	}
	metadata := &msgs.LedgerMetadata{}
	if err = proto.Unmarshal(val, metadata); err != nil {
		logger.Errorf("Error unmarshalling ledger metadata: %s", err)
		return nil, errors.Wrapf(err, "error unmarshalling ledger metadata")
	}
	return metadata, nil
}

func (s *idStore) ledgerIDExists(ledgerID string) (bool, error) {
	key := metadataKey(ledgerID)
	val, err := s.db.Get(key)
	if err != nil {
		return false, err
	}
	return val != nil, nil
}

func (s *idStore) getActiveAndInactiveLedgerIDs() ([]string, error) {
	return s.getLedgerIDs(
		map[msgs.Status]struct{}{
			msgs.Status_ACTIVE:   {},
			msgs.Status_INACTIVE: {},
		},
	)
}

func (s *idStore) getActiveLedgerIDs() ([]string, error) {
	return s.getLedgerIDs(
		map[msgs.Status]struct{}{
			msgs.Status_ACTIVE: {},
		},
	)
}

// getAllLedgerIDs returns every ledger ID the idStore has a record for,
// whatever its status. A record owns the block store dir of its ledger while it
// is there, including an UNDER_CONSTRUCTION or UNDER_DELETION one.
func (s *idStore) getAllLedgerIDs() ([]string, error) {
	return s.getLedgerIDs(nil)
}

// getLedgerIDs returns the ledger IDs whose status is in filterIn, or all of
// them when filterIn is nil.
func (s *idStore) getLedgerIDs(filterIn map[msgs.Status]struct{}) ([]string, error) {
	var ids []string
	itr, err := s.db.GetIterator(metadataKeyPrefix, metadataKeyStop)
	if err != nil {
		return nil, err
	}
	defer itr.Release()
	for itr.Error() == nil && itr.Next() {
		metadata := &msgs.LedgerMetadata{}
		if err = proto.Unmarshal(itr.Value(), metadata); err != nil {
			logger.Errorf("Error unmarshalling ledger metadata: %s", err)
			return nil, errors.Wrapf(err, "error unmarshalling ledger metadata")
		}
		if _, ok := filterIn[metadata.GetStatus()]; ok || filterIn == nil {
			id := ledgerIDFromMetadataKey(itr.Key())
			ids = append(ids, id)
		}
	}
	if err = itr.Error(); err != nil {
		logger.Errorf("Error getting ledger ids from idStore: %s", err)
		return nil, errors.Wrapf(err, "error getting ledger ids from idStore")
	}
	return ids, nil
}

func (s *idStore) close() {
	s.db.Close()
}

func ledgerIDFromGenesisBlockKey(key []byte) string {
	return string(key[len(genesisBlkKeyPrefix):])
}

func metadataKey(ledgerID string) []byte {
	return append(metadataKeyPrefix, []byte(ledgerID)...)
}

func ledgerIDFromMetadataKey(key []byte) string {
	return string(key[len(metadataKeyPrefix):])
}
