/*
Copyright IBM Corp. 2016 All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package kvledger

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/bccsp/sw"
	"github.com/hyperledger/fabric-lib-go/common/metrics/disabled"
	"github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/ledger/queryresult"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/common/configtx"
	configtxtest "github.com/hyperledger/fabric/common/configtx/test"
	dbpkg "github.com/hyperledger/fabric/common/ledger"
	"github.com/hyperledger/fabric/common/ledger/blkstorage"
	"github.com/hyperledger/fabric/common/ledger/dataformat"
	"github.com/hyperledger/fabric/common/ledger/testutil"
	"github.com/hyperledger/fabric/common/ledger/util/dbfactory"
	"github.com/hyperledger/fabric/common/util"
	"github.com/hyperledger/fabric/core/ledger"
	"github.com/hyperledger/fabric/core/ledger/kvledger/msgs"
	"github.com/hyperledger/fabric/core/ledger/mock"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestLedgerProvider(t *testing.T) {
	testcases := []struct {
		enableHistoryDB bool
	}{
		{
			enableHistoryDB: true,
		},
		{
			enableHistoryDB: false,
		},
	}

	for i, tc := range testcases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			testLedgerProvider(t, tc.enableHistoryDB)
		})
	}
}

func testLedgerProvider(t *testing.T, enableHistoryDB bool) {
	conf := testConfig(t)
	conf.HistoryDBConfig.Enabled = enableHistoryDB
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	numLedgers := 10
	existingLedgerIDs, err := provider.List()
	require.NoError(t, err)
	require.Empty(t, existingLedgerIDs)
	genesisBlocks := make([]*common.Block, numLedgers)
	for i := range numLedgers {
		genesisBlock, _ := configtxtest.MakeGenesisBlock(constructTestLedgerID(i))
		genesisBlocks[i] = genesisBlock
		_, err := provider.CreateFromGenesisBlock(genesisBlock)
		require.NoError(t, err)
	}
	existingLedgerIDs, err = provider.List()
	require.NoError(t, err)
	require.Len(t, existingLedgerIDs, numLedgers)

	// verify formatKey is present in idStore
	s := provider.idStore
	val, err := s.db.Get(formatKey)
	require.NoError(t, err)
	require.Equal(t, []byte(dataformat.CurrentFormat), val)

	provider.Close()

	provider = testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()
	ledgerIds, _ := provider.List()
	require.Len(t, ledgerIds, numLedgers)
	for i := range numLedgers {
		require.Equal(t, constructTestLedgerID(i), ledgerIds[i])
	}
	for i := range numLedgers {
		ledgerid := constructTestLedgerID(i)
		status, _ := provider.Exists(ledgerid)
		require.True(t, status)
		ledger, err := provider.Open(ledgerid)
		require.NoError(t, err)
		bcInfo, err := ledger.GetBlockchainInfo()
		ledger.Close()
		require.NoError(t, err)
		require.Equal(t, uint64(1), bcInfo.GetHeight())

		// check that ledger metadata keys were persisted in idStore with active status
		s := provider.idStore
		val, err := s.db.Get(metadataKey(ledgerid))
		require.NoError(t, err)
		metadata := &msgs.LedgerMetadata{}
		require.NoError(t, proto.Unmarshal(val, metadata))
		require.Equal(t, msgs.Status_ACTIVE, metadata.GetStatus())
	}
	gb, _ := configtxtest.MakeGenesisBlock(constructTestLedgerID(2))
	_, err = provider.CreateFromGenesisBlock(gb)
	require.EqualError(t, err, "ledger [ledger_000002] already exists with state [ACTIVE]")

	status, err := provider.Exists(constructTestLedgerID(numLedgers))
	require.NoError(t, err, "Failed to check for ledger existence")
	require.False(t, status)

	_, err = provider.Open(constructTestLedgerID(numLedgers))
	require.EqualError(t, err, "cannot open ledger [ledger_000010], ledger does not exist")
}

func TestValidateLedgerID(t *testing.T) {
	// the floor carries no platform-specific rule, so that a ledger created by
	// an earlier release on another platform is still opened here
	for _, ledgerID := range []string{
		"mychannel",
		"testLedger",
		"ledger_000010",
		"my-channel.v2",
		"A1",
		"con",
		"mychannel.",
		"..a",
		strings.Repeat("a", maxLedgerIDLength),
	} {
		require.NoError(t, validateLedgerID(ledgerID), ledgerID)
	}

	tooLong := strings.Repeat("a", maxLedgerIDLength+1)
	for _, tc := range []struct {
		ledgerID    string
		expectedErr string
	}{
		{"", "ledger ID cannot be empty"},
		{
			tooLong,
			fmt.Sprintf("ledger ID cannot be longer than %d bytes, got %d", maxLedgerIDLength, len(tooLong)),
		},
		{".", `ledger ID "." cannot be made up of dots alone`},
		{"..", `ledger ID ".." cannot be made up of dots alone`},
		// Win32 strips the trailing dots, so these name the chains dir or its
		// parent there, and os.ReadDir reports no entry under either name
		{"...", `ledger ID "..." cannot be made up of dots alone`},
		{"....", `ledger ID "...." cannot be made up of dots alone`},
		{"../outside", `ledger ID "../outside" contains characters outside [A-Za-z0-9._-]`},
		{"a/b", `ledger ID "a/b" contains characters outside [A-Za-z0-9._-]`},
		{`a\b`, `ledger ID "a\\b" contains characters outside [A-Za-z0-9._-]`},
		{".. ", `ledger ID ".. " contains characters outside [A-Za-z0-9._-]`},
		{"A b", `ledger ID "A b" contains characters outside [A-Za-z0-9._-]`},
		{"/abs", `ledger ID "/abs" contains characters outside [A-Za-z0-9._-]`},
		// the ID reaches the error before it is rejected, so it is quoted
		{"my\nchannel", `ledger ID "my\nchannel" contains characters outside [A-Za-z0-9._-]`},
		{"my\x1b[2Kchannel", `ledger ID "my\x1b[2Kchannel" contains characters outside [A-Za-z0-9._-]`},
	} {
		require.EqualError(t, validateLedgerID(tc.ledgerID), tc.expectedErr, tc.ledgerID)
	}
}

func TestValidatePersistedLedgerID(t *testing.T) {
	// a trailing dot is a legal channel ID that an earlier release could hold on
	// Windows, where the dir Win32 named for it is resolved by
	// checkPersistedLedgerID rather than refused here
	for _, ledgerID := range []string{"mychannel", "testLedger", "ledger_000010", "console", "com0", "mychannel."} {
		for _, goos := range []string{"linux", "windows"} {
			require.NoError(t, validatePersistedLedgerIDForOS(ledgerID, goos), ledgerID)
		}
		require.NoError(t, validatePersistedLedgerID(ledgerID), ledgerID)
	}

	// a device name is an ordinary dir elsewhere, so a peer on another platform
	// keeps such a ledger
	for _, ledgerID := range []string{"con", "NUL", "com1.block", "aux."} {
		require.NoError(t, validatePersistedLedgerIDForOS(ledgerID, "linux"), ledgerID)
	}

	// an earlier release wrote the UNDER_CONSTRUCTION record before it created
	// the per-ledger stores, so a record for a name that Win32 resolves to a
	// device rather than to a dir can be there, and neither dropping it at start
	// nor opening it nor reading its __preResetHeight can work on Windows
	for _, tc := range []struct {
		ledgerID    string
		expectedErr string
	}{
		{"", "ledger ID cannot be empty"},
		{"...", `ledger ID "..." cannot be made up of dots alone`},
		{"../outside", `ledger ID "../outside" contains characters outside [A-Za-z0-9._-]`},
		{"con", `ledger ID "con" is a reserved device name on Windows`},
		{"NUL", `ledger ID "NUL" is a reserved device name on Windows`},
		{"com1.block", `ledger ID "com1.block" is a reserved device name on Windows`},
		{"aux.", `ledger ID "aux." is a reserved device name on Windows`},
	} {
		require.EqualError(t, validatePersistedLedgerIDForOS(tc.ledgerID, "windows"), tc.expectedErr, tc.ledgerID)
	}
}

func TestValidateNewLedgerID(t *testing.T) {
	// a trailing dot and a device name are rejected only where they are a
	// problem, so a channel that the rest of Fabric accepts can still be joined
	for _, ledgerID := range []string{"mychannel", "testLedger", "ledger_000010", "console", "mychannel.", "con", "com1.block"} {
		require.NoError(t, validateNewLedgerIDForOS(ledgerID, "linux"), ledgerID)
	}
	for _, ledgerID := range []string{"mychannel", "testLedger", "ledger_000010", "console"} {
		require.NoError(t, validateNewLedgerIDForOS(ledgerID, "windows"), ledgerID)
		require.NoError(t, validateNewLedgerID(ledgerID), ledgerID)
	}

	for _, tc := range []struct {
		ledgerID    string
		expectedErr string
	}{
		{"", "ledger ID cannot be empty"},
		{"../outside", `ledger ID "../outside" contains characters outside [A-Za-z0-9._-]`},
		{"mychannel.", `ledger ID "mychannel." cannot end with "." on Windows`},
		{"con", `ledger ID "con" is a reserved device name on Windows`},
		{"NUL", `ledger ID "NUL" is a reserved device name on Windows`},
		{"com1.block", `ledger ID "com1.block" is a reserved device name on Windows`},
	} {
		require.EqualError(t, validateNewLedgerIDForOS(tc.ledgerID, "windows"), tc.expectedErr, tc.ledgerID)
	}

	// a run of dots is refused by the floor, so it cannot be created on any
	// platform and is kept out of the persisted IDs that reach a path
	for _, goos := range []string{"linux", "windows"} {
		require.EqualError(t, validateNewLedgerIDForOS("...", goos), `ledger ID "..." cannot be made up of dots alone`)
	}
}

// testChainsDir stands in for the dir that holds the block store dir of every
// ledger. A ledger ID is resolved against the path of that dir, since a record
// an earlier release left as a path can leave it and come back into it.
const testChainsDir = "/root/ledgersData/chains"

func TestLedgerDirNames(t *testing.T) {
	for _, tc := range []struct {
		ledgerID string
		dirNames []string
	}{
		{"mychannel", []string{"mychannel"}},
		{"Mychannel", []string{"Mychannel"}},
		// the path the block store builds from the ID is cleaned, so a record
		// that an earlier release left as a path has its block store in the dir
		// that path resolves to
		{"mychannel/", []string{"mychannel"}},
		{"/mychannel", []string{"mychannel"}},
		{"./mychannel", []string{"mychannel"}},
		{"mychannel/../mychannel", []string{"mychannel"}},
		{"mychannel/sub", []string{"mychannel"}},
		// a path that leaves the chains dir and comes back into it is a path
		// inside it all the same, and Win32 matches the name of that dir whatever
		// its case
		{"../chains/mychannel", []string{"mychannel"}},
		{"foo/../../chains/mychannel", []string{"mychannel"}},
		{"../../ledgersData/chains/mychannel", []string{"mychannel"}},
		{"../CHAINS/mychannel", []string{"mychannel"}},
		{`..\chains\mychannel`, []string{`..\chains\mychannel`, "mychannel"}},
		{`foo\..\..\chains\mychannel`, []string{`foo\..\..\chains\mychannel`, "mychannel"}},
		{".. /chains/mychannel", []string{".. ", "mychannel"}},
		// a backslash is an ordinary character in a file name on Linux and macOS
		// and a separator on Windows, so the two platforms put the block store of
		// such a record in different dirs and both are reported
		{`mychannel\sub`, []string{`mychannel\sub`, "mychannel"}},
		{`mychannel\`, []string{`mychannel\`, "mychannel"}},
		{`mychannel/..\data`, []string{"mychannel", "data"}},
		{`sub\..\mychannel`, []string{`sub\..\mychannel`, "mychannel"}},
		// the dir entry is inside the chains dir on Linux and macOS, while Win32
		// resolves the record to a path outside it
		{`..\data`, []string{`..\data`}},
		// Win32 strips the trailing dots and spaces from a path component
		{"mychannel.", []string{"mychannel.", "mychannel"}},
		{"mychannel ", []string{"mychannel ", "mychannel"}},
		{"...", []string{"..."}},
		// Win32 strips them before it resolves the "." and ".." components, so a
		// component of dots and spaces alone is the dir the walk is in there and
		// an ordinary dir name here, and ".. " is the parent dir there
		{". /mychannel", []string{". ", "mychannel"}},
		{".../mychannel", []string{"...", "mychannel"}},
		{"foo/.. /bar", []string{"foo", "bar"}},
		{". ", []string{". "}},
		{".. ", []string{".. "}},
		// the chains dir itself, or a path outside it
		{"", []string{}},
		{".", []string{}},
		{"..", []string{}},
		{"/", []string{}},
		{"../outside", []string{}},
	} {
		require.Equal(t, tc.dirNames, ledgerDirNames(testChainsDir, tc.ledgerID), tc.ledgerID)
	}
}

// requireFileContent asserts that a file still holds what was written to it,
// which require.FileExists does not: the block store truncates a block file it
// takes over rather than removing it.
func requireFileContent(t *testing.T, path string, expected []byte) {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, expected, content)
}

// collisionErr is the message the ledger ID checks return when ledgerID and
// another ledger would have the same block store dir.
func collisionErr(ledgerID, existingLedgerID string) string {
	return fmt.Sprintf(
		"ledger ID %q would resolve to the block store dir of ledger %q on a case-insensitive filesystem or on Windows; rename the ledger or its directory",
		ledgerID, existingLedgerID,
	)
}

// newTestLedgerStoreNames builds the view of the ledger store that the ledger ID
// checks run against, so that a listing only one platform produces, such as the
// dir Win32 gives an ID that ends in a dot, is exercised on any host.
func newTestLedgerStoreNames(dirNames, persistedIDs []string) *ledgerStoreNames {
	return newTestLedgerStoreNamesWithNonDirs(dirNames, nil, persistedIDs)
}

// newTestLedgerStoreNamesWithNonDirs is newTestLedgerStoreNames with entries of
// the chains dir that are not dirs, such as a regular file or a symlink.
func newTestLedgerStoreNamesWithNonDirs(dirNames, nonDirNames, persistedIDs []string) *ledgerStoreNames {
	return &ledgerStoreNames{
		chainsDir:    testChainsDir,
		dirNames:     dirNames,
		nonDirNames:  nonDirNames,
		persistedIDs: persistedIDs,
	}
}

// notADirErr is the message the ledger ID checks return when the block store dir
// of ledgerID is an entry of the chains dir that is not a dir.
func notADirErr(ledgerID, name string) string {
	return fmt.Sprintf(
		"ledger ID %q would resolve to the entry %q of the chains dir, which is not a directory; remove it or rename the ledger",
		ledgerID, name,
	)
}

func TestCheckNewLedgerID(t *testing.T) {
	// an empty store holds nothing that can collide
	require.NoError(t, newTestLedgerStoreNames(nil, nil).checkNewLedgerID("mychannel"))

	existing := newTestLedgerStoreNames([]string{"mychannel"}, []string{"mychannel"})
	// no dir yet, the block store creates one
	require.NoError(t, existing.checkNewLedgerID("otherchannel"))

	for _, tc := range []struct {
		ledgerID    string
		expectedErr string
	}{
		{"Mychannel", collisionErr("Mychannel", "mychannel")},
		{"MYCHANNEL", collisionErr("MYCHANNEL", "mychannel")},
		{"mychannel.", collisionErr("mychannel.", "mychannel")},
		{"Mychannel..", collisionErr("Mychannel..", "mychannel")},
	} {
		require.EqualError(t, existing.checkNewLedgerID(tc.ledgerID), tc.expectedErr, tc.ledgerID)
	}

	// a dir the idStore has no record for is refused as well, so that the ledger
	// data dir stays usable on a filesystem that ignores case
	require.EqualError(
		t,
		newTestLedgerStoreNames([]string{"mychannel"}, nil).checkNewLedgerID("Mychannel"),
		collisionErr("Mychannel", "mychannel"),
	)

	// the block store dir of a ledger that Windows persisted as "mychannel." is
	// "mychannel", since Win32 strips the trailing dot. The dir name matches the
	// new ID byte for byte, but the dir belongs to that ledger: taking it would
	// hand the new ledger its block store and drop it when the creation fails.
	require.EqualError(
		t,
		newTestLedgerStoreNames([]string{"mychannel"}, []string{"mychannel."}).checkNewLedgerID("mychannel"),
		collisionErr("mychannel", "mychannel."),
	)

	// the same holds for a record that an earlier release left as a path rather
	// than a name: the path the block store builds from it is cleaned, so its
	// block store is the dir "mychannel" whatever the record looks like
	for _, persistedID := range []string{
		"mychannel/",
		"/mychannel",
		"./mychannel",
		"mychannel/../mychannel",
		"mychannel/sub",
		"mychannel ",
		"Mychannel/",
		// a backslash is an ordinary character in a file name on Linux and macOS
		// and a separator on Windows, so a record that carries one has its block
		// store in a different dir on the two platforms and both are refused
		`mychannel/..\data`,
		`mychannel\`,
		`sub\..\mychannel`,
		// Win32 strips the trailing dots and spaces of a component before it
		// resolves "." and "..", so these records resolve to the dir mychannel
		// there while the dir they name here is another one
		". /mychannel",
		".../mychannel",
	} {
		require.EqualError(
			t,
			newTestLedgerStoreNames([]string{"mychannel"}, []string{persistedID}).checkNewLedgerID("mychannel"),
			collisionErr("mychannel", persistedID),
			persistedID,
		)
	}

	// ".. " is the parent dir on Windows, so the block store of this record is
	// the dir "bar" there and the dir "foo" here
	require.EqualError(
		t,
		newTestLedgerStoreNames([]string{"bar"}, []string{"foo/.. /bar"}).checkNewLedgerID("bar"),
		collisionErr("bar", "foo/.. /bar"),
	)

	// a record that leaves the chains dir and comes back into it owns the dir it
	// comes back to, on the platform that resolves it that way
	for _, persistedID := range []string{
		"../chains/mychannel",
		"../CHAINS/mychannel",
		"../../ledgersData/chains/mychannel",
		`..\chains\mychannel`,
		`foo\..\..\chains\mychannel`,
		".. /chains/mychannel",
	} {
		require.EqualError(
			t,
			newTestLedgerStoreNames([]string{"mychannel"}, []string{persistedID}).checkNewLedgerID("mychannel"),
			collisionErr("mychannel", persistedID),
			persistedID,
		)
	}

	// an entry of the chains dir that is not a dir cannot hold the block store of
	// the new ledger: its mkdir is refused after the idStore record is written,
	// and the cleanup is refused the same way, which leaves the record behind
	for _, nonDirName := range []string{"mychannel", "Mychannel", "mychannel."} {
		require.EqualError(
			t,
			newTestLedgerStoreNamesWithNonDirs(nil, []string{nonDirName}, nil).checkNewLedgerID("mychannel"),
			notADirErr("mychannel", nonDirName),
			nonDirName,
		)
	}
	require.EqualError(
		t,
		newTestLedgerStoreNames([]string{"foo"}, []string{"foo/.. /bar"}).checkNewLedgerID("foo"),
		collisionErr("foo", "foo/.. /bar"),
	)
}

func TestCheckPersistedLedgerID(t *testing.T) {
	// a record whose dir carries the ID byte for byte, next to a case variant
	// that an earlier release persisted
	existing := newTestLedgerStoreNames([]string{"mychannel"}, []string{"mychannel", "Mychannel"})
	require.NoError(t, existing.checkPersistedLedgerID("mychannel"))
	require.EqualError(t, existing.checkPersistedLedgerID("Mychannel"), collisionErr("Mychannel", "mychannel"))

	// a record with no dir of its own yet
	require.NoError(t, newTestLedgerStoreNames(nil, []string{"mychannel"}).checkPersistedLedgerID("mychannel"))

	// a case variant with no dir of its own, next to the dir of another ledger
	require.EqualError(
		t,
		newTestLedgerStoreNames([]string{"mychannel"}, []string{"Mychannel"}).checkPersistedLedgerID("Mychannel"),
		collisionErr("Mychannel", "mychannel"),
	)

	// configtx.ValidateChannelID accepts "mychannel.", and on Windows the block
	// store dir of that ledger is "mychannel". That dir is the ledger's own, so
	// the channel is still listed, opened and unjoined after an upgrade.
	require.NoError(
		t,
		newTestLedgerStoreNames([]string{"mychannel"}, []string{"mychannel."}).checkPersistedLedgerID("mychannel."),
	)

	// unless the idStore also has a record carrying the dir name itself, which is
	// then the ledger the dir was created for
	both := newTestLedgerStoreNames([]string{"mychannel"}, []string{"mychannel", "mychannel."})
	require.NoError(t, both.checkPersistedLedgerID("mychannel"))
	require.EqualError(t, both.checkPersistedLedgerID("mychannel."), collisionErr("mychannel.", "mychannel"))

	// the record that owns the dir does not have to carry its name: a record left
	// as a path resolves to the same dir, on either platform
	for _, owner := range []string{"mychannel/", `mychannel/..\data`, `mychannel\sub`, ". /mychannel", "foo/.. /mychannel"} {
		alias := newTestLedgerStoreNames([]string{"mychannel"}, []string{"mychannel.", owner})
		require.EqualError(t, alias.checkPersistedLedgerID("mychannel."), collisionErr("mychannel.", "mychannel"), owner)
	}

	// where the two names are separate dirs, each ledger has one of its own
	separate := newTestLedgerStoreNames([]string{"mychannel", "Mychannel"}, []string{"mychannel", "Mychannel"})
	require.NoError(t, separate.checkPersistedLedgerID("mychannel"))
	require.NoError(t, separate.checkPersistedLedgerID("Mychannel"))

	// an entry of the chains dir that is not a dir holds no block store, so the
	// record is skipped rather than opened, listed or dropped
	for _, nonDirName := range []string{"mychannel", "Mychannel"} {
		require.EqualError(
			t,
			newTestLedgerStoreNamesWithNonDirs(nil, []string{nonDirName}, []string{"mychannel"}).checkPersistedLedgerID("mychannel"),
			notADirErr("mychannel", nonDirName),
			nonDirName,
		)
	}
	// including the dir that Win32 named for a record with a trailing dot
	require.EqualError(
		t,
		newTestLedgerStoreNamesWithNonDirs(nil, []string{"mychannel"}, []string{"mychannel."}).checkPersistedLedgerID("mychannel."),
		notADirErr("mychannel.", "mychannel"),
	)
}

func TestCreateFromGenesisBlockInvalidLedgerID(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()

	for _, tc := range []struct {
		ledgerID    string
		expectedErr string
	}{
		{"", "ledger ID cannot be empty"},
		{".", `ledger ID "." cannot be made up of dots alone`},
		{"..", `ledger ID ".." cannot be made up of dots alone`},
		{"...", `ledger ID "..." cannot be made up of dots alone`},
		{"../outside", `ledger ID "../outside" contains characters outside [A-Za-z0-9._-]`},
		{"a/b", `ledger ID "a/b" contains characters outside [A-Za-z0-9._-]`},
		{`a\b`, `ledger ID "a\\b" contains characters outside [A-Za-z0-9._-]`},
	} {
		genesisBlock, err := configtxtest.MakeGenesisBlock(tc.ledgerID)
		require.NoError(t, err)
		_, err = provider.CreateFromGenesisBlock(genesisBlock)
		require.EqualError(t, err, tc.expectedErr)
		exists, err := provider.idStore.ledgerIDExists(tc.ledgerID)
		require.NoError(t, err)
		require.False(t, exists)
	}
	require.NoDirExists(t, filepath.Join(BlockStorePath(conf.RootFSPath), "outside"))
}

func TestCreateFromGenesisBlockLedgerIDCaseCollision(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()

	genesisBlock, err := configtxtest.MakeGenesisBlock("mychannel")
	require.NoError(t, err)
	lgr, err := provider.CreateFromGenesisBlock(genesisBlock)
	require.NoError(t, err)
	lgr.Close()
	blockFile := filepath.Join(chainsDirPath(conf.RootFSPath), "mychannel", "blockfile_000000")
	committed, err := os.ReadFile(blockFile)
	require.NoError(t, err)
	require.NotEmpty(t, committed)

	// cscc does not apply the channel name policy, so a config block can carry a
	// name that is path-safe but the same dir as "mychannel" on a
	// case-insensitive filesystem
	genesisBlock, err = configtxtest.MakeGenesisBlock("Mychannel")
	require.NoError(t, err)
	_, err = provider.CreateFromGenesisBlock(genesisBlock)
	require.EqualError(t, err, collisionErr("Mychannel", "mychannel"))

	exists, err := provider.idStore.ledgerIDExists("Mychannel")
	require.NoError(t, err)
	require.False(t, exists)
	requireFileContent(t, blockFile, committed)
}

func TestCreateFromGenesisBlockCollidesWithPersistedPathAlias(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()

	// a record persisted by a release that did not validate the ledger ID. The
	// path the block store builds from it is cleaned, so its block store is the
	// dir "mychannel" and not a dir of the name the record carries
	persistedID := "mychannel/"
	require.NoError(
		t,
		provider.idStore.createLedgerID(persistedID, &msgs.LedgerMetadata{
			Status: msgs.Status_ACTIVE,
		}),
	)
	dir := filepath.Join(chainsDirPath(conf.RootFSPath), "mychannel")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	blockFile := filepath.Join(dir, "blockfile_000000")
	require.NoError(t, os.WriteFile(blockFile, []byte("content"), 0o600))

	// the dir name matches the new ledger ID byte for byte, so the dir is not the
	// new ledger's own: committing the genesis block would write over the block
	// file of the persisted ledger
	genesisBlock, err := configtxtest.MakeGenesisBlock("mychannel")
	require.NoError(t, err)
	_, err = provider.CreateFromGenesisBlock(genesisBlock)
	require.EqualError(t, err, collisionErr("mychannel", persistedID))

	exists, err := provider.idStore.ledgerIDExists("mychannel")
	require.NoError(t, err)
	require.False(t, exists)
	requireFileContent(t, blockFile, []byte("content"))
}

func TestCreateFromGenesisBlockCollidesWithPersistedBackslashAlias(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip(`a backslash is a path separator on Windows, where the record resolves to another dir`)
	}
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()

	// a record persisted by a release that did not validate the ledger ID. A
	// backslash is an ordinary character in a file name here, so the block store
	// of this record is the dir entry `..\data` inside the dir "mychannel"
	persistedID := `mychannel/..\data`
	require.NoError(
		t,
		provider.idStore.createLedgerID(persistedID, &msgs.LedgerMetadata{
			Status: msgs.Status_ACTIVE,
		}),
	)
	dir := filepath.Join(chainsDirPath(conf.RootFSPath), "mychannel", `..\data`)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	blockFile := filepath.Join(dir, "blockfile_000000")
	require.NoError(t, os.WriteFile(blockFile, []byte("content"), 0o600))

	// the chains dir holds "mychannel" and no record carries that name, but the
	// dir is the one the block store of the persisted ledger is in: the import
	// would fail on a dir that is not empty and the cleanup would remove the dir
	// with the block file in it
	genesisBlock, err := configtxtest.MakeGenesisBlock("mychannel")
	require.NoError(t, err)
	_, err = provider.CreateFromGenesisBlock(genesisBlock)
	require.EqualError(t, err, collisionErr("mychannel", persistedID))

	exists, err := provider.idStore.ledgerIDExists("mychannel")
	require.NoError(t, err)
	require.False(t, exists)
	requireFileContent(t, blockFile, []byte("content"))
}

func TestCreateFromGenesisBlockCollidesWithPersistedDotComponentAlias(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()

	// a record persisted by a release that did not validate the ledger ID. Win32
	// strips the trailing spaces of a path component before it resolves the "."
	// and ".." components, so ". " is the chains dir itself there and the block
	// store of this record is the dir "mychannel", which is what is seeded here.
	// On Linux and macOS the same record puts it in "mychannel" under a dir
	// named ". ", and the dir seeded below is not its own.
	persistedID := ". /mychannel"
	require.NoError(
		t,
		provider.idStore.createLedgerID(persistedID, &msgs.LedgerMetadata{
			Status: msgs.Status_ACTIVE,
		}),
	)
	dir := filepath.Join(chainsDirPath(conf.RootFSPath), "mychannel")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	blockFile := filepath.Join(dir, "blockfile_000000")
	require.NoError(t, os.WriteFile(blockFile, []byte("content"), 0o600))

	// the refusal is a portability rule, so it does not depend on the platform
	// the peer runs on: committing the genesis block would write over the block
	// file of the persisted ledger on Windows, and a failed creation would drop
	// the dir with that file in it
	genesisBlock, err := configtxtest.MakeGenesisBlock("mychannel")
	require.NoError(t, err)
	_, err = provider.CreateFromGenesisBlock(genesisBlock)
	require.EqualError(t, err, collisionErr("mychannel", persistedID))

	exists, err := provider.idStore.ledgerIDExists("mychannel")
	require.NoError(t, err)
	require.False(t, exists)
	requireFileContent(t, blockFile, []byte("content"))
}

func TestCreateFromGenesisBlockCollidesWithPersistedReentrantAlias(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()

	// a record persisted by a release that did not validate the ledger ID. The
	// path leaves the chains dir and comes back into it, so the block store of
	// this record is the dir "mychannel" on Windows, which is what is seeded
	// here. On Linux and macOS a backslash is an ordinary character in a file
	// name, so the same record puts it in a dir entry of its own.
	persistedID := `..\chains\mychannel`
	require.NoError(
		t,
		provider.idStore.createLedgerID(persistedID, &msgs.LedgerMetadata{
			Status: msgs.Status_ACTIVE,
		}),
	)
	dir := filepath.Join(chainsDirPath(conf.RootFSPath), "mychannel")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	blockFile := filepath.Join(dir, "blockfile_000000")
	require.NoError(t, os.WriteFile(blockFile, []byte("content"), 0o600))

	// the refusal is a portability rule, so it does not depend on the platform
	// the peer runs on: committing the genesis block would write over the block
	// file of the persisted ledger on Windows, and a failed creation would drop
	// the dir with that file in it
	genesisBlock, err := configtxtest.MakeGenesisBlock("mychannel")
	require.NoError(t, err)
	_, err = provider.CreateFromGenesisBlock(genesisBlock)
	require.EqualError(t, err, collisionErr("mychannel", persistedID))

	exists, err := provider.idStore.ledgerIDExists("mychannel")
	require.NoError(t, err)
	require.False(t, exists)
	requireFileContent(t, blockFile, []byte("content"))
}

func TestCreateFromGenesisBlockWithNonDirInChainsDir(t *testing.T) {
	for _, tc := range []struct {
		name   string
		create func(t *testing.T, path string)
	}{
		{
			name: "regular-file",
			create: func(t *testing.T, path string) {
				require.NoError(t, os.WriteFile(path, []byte("content"), 0o600))
			},
		},
		{
			name: "symlink",
			create: func(t *testing.T, path string) {
				target := filepath.Join(t.TempDir(), "target")
				require.NoError(t, os.MkdirAll(target, 0o700))
				if err := os.Symlink(target, path); err != nil {
					t.Skipf("a symlink cannot be created here: %s", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := testConfig(t)
			provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
			defer provider.Close()

			// an entry of the chains dir that is not a dir. The block store of
			// the new ledger cannot be created in it: the mkdir is refused after
			// the UNDER_CONSTRUCTION record is written, newBlockfileMgr panics on
			// that error, and the cleanup is refused the same way, which leaves
			// the record behind and stops the next peer start.
			chainsDir := chainsDirPath(conf.RootFSPath)
			require.NoError(t, os.MkdirAll(chainsDir, 0o700))
			entry := filepath.Join(chainsDir, "mychannel")
			tc.create(t, entry)

			genesisBlock, err := configtxtest.MakeGenesisBlock("mychannel")
			require.NoError(t, err)
			_, err = provider.CreateFromGenesisBlock(genesisBlock)
			require.EqualError(t, err, notADirErr("mychannel", "mychannel"))

			exists, err := provider.idStore.ledgerIDExists("mychannel")
			require.NoError(t, err)
			require.False(t, exists)
			info, err := os.Lstat(entry)
			require.NoError(t, err)
			require.False(t, info.IsDir())
		})
	}
}

func TestDeletePartialLedgersSkipsLedgerIDWithNonDirInChainsDir(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})

	// a record persisted by a release that did not validate the ledger ID, next
	// to an entry of the chains dir that is not a dir. Dropping the block store
	// of such a record fails on that entry and leaves the record behind, which
	// stopped the next peer start.
	ledgerID := "mychannel"
	require.NoError(
		t,
		provider.idStore.createLedgerID(ledgerID, &msgs.LedgerMetadata{
			Status: msgs.Status_UNDER_CONSTRUCTION,
		}),
	)
	chainsDir := chainsDirPath(conf.RootFSPath)
	require.NoError(t, os.MkdirAll(chainsDir, 0o700))
	entry := filepath.Join(chainsDir, ledgerID)
	require.NoError(t, os.WriteFile(entry, []byte("content"), 0o600))
	provider.Close()

	// construct a new provider to invoke the partial ledger cleanup at start
	provider = testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()
	requireFileContent(t, entry, []byte("content"))
	verifyLedgerIDExists(t, provider, ledgerID, msgs.Status_UNDER_CONSTRUCTION)
}

func TestListAndOpenSkipLedgerIDWithNonDirInChainsDir(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})

	// an active record persisted by a release that did not validate the ledger
	// ID, next to an entry of the chains dir that is not a dir
	ledgerID := "mychannel"
	require.NoError(
		t,
		provider.idStore.createLedgerID(ledgerID, &msgs.LedgerMetadata{
			Status: msgs.Status_ACTIVE,
		}),
	)
	chainsDir := chainsDirPath(conf.RootFSPath)
	require.NoError(t, os.MkdirAll(chainsDir, 0o700))
	entry := filepath.Join(chainsDir, ledgerID)
	require.NoError(t, os.WriteFile(entry, []byte("content"), 0o600))
	provider.Close()

	provider = testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()

	ledgerIDs, err := provider.List()
	require.NoError(t, err)
	require.Empty(t, ledgerIDs)

	// peer initialization logs this error and continues with the next ledger
	_, err = provider.Open(ledgerID)
	require.EqualError(t, err, `cannot open ledger "mychannel": `+notADirErr(ledgerID, ledgerID))
	requireFileContent(t, entry, []byte("content"))
}

func TestDeletePartialLedgersSkipsInvalidLedgerID(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})

	// a record persisted by a release that did not validate the ledger ID
	ledgerID := "../outside"
	require.NoError(
		t,
		provider.idStore.createLedgerID(ledgerID, &msgs.LedgerMetadata{
			Status: msgs.Status_UNDER_CONSTRUCTION,
		}),
	)
	// the block store dir is <blockStorePath>/chains/../outside
	outsideDir := filepath.Join(BlockStorePath(conf.RootFSPath), "outside")
	require.NoError(t, os.MkdirAll(outsideDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(outsideDir, "file"), []byte("content"), 0o600))
	provider.Close()

	// construct a new provider to invoke the partial ledger cleanup at start
	provider = testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()
	requireFileContent(t, filepath.Join(outsideDir, "file"), []byte("content"))
	verifyLedgerIDExists(t, provider, ledgerID, msgs.Status_UNDER_CONSTRUCTION)
}

func TestDeletePartialLedgersSkipsCaseVariantLedgerID(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})

	// the block store of an existing ledger
	existingDir := filepath.Join(chainsDirPath(conf.RootFSPath), "mychannel")
	require.NoError(t, os.MkdirAll(existingDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(existingDir, "blockfile_000000"), []byte("content"), 0o600))

	// a record persisted by a release that did not validate the ledger ID, for a
	// name that is the same dir on a case-insensitive filesystem
	ledgerID := "Mychannel"
	require.NoError(
		t,
		provider.idStore.createLedgerID(ledgerID, &msgs.LedgerMetadata{
			Status: msgs.Status_UNDER_CONSTRUCTION,
		}),
	)
	provider.Close()

	// construct a new provider to invoke the partial ledger cleanup at start
	provider = testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()
	requireFileContent(t, filepath.Join(existingDir, "blockfile_000000"), []byte("content"))
	verifyLedgerIDExists(t, provider, ledgerID, msgs.Status_UNDER_CONSTRUCTION)
}

func TestOpenInvalidLedgerID(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})

	// an active record persisted by a release that did not validate the ledger ID
	ledgerID := "../outside"
	require.NoError(
		t,
		provider.idStore.createLedgerID(ledgerID, &msgs.LedgerMetadata{
			Status: msgs.Status_ACTIVE,
		}),
	)
	outsideDir := filepath.Join(BlockStorePath(conf.RootFSPath), "outside")
	require.NoError(t, os.MkdirAll(outsideDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(outsideDir, "file"), []byte("content"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(outsideDir, "__preResetHeight"), []byte("42"), 0o600))
	provider.Close()

	provider = testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()

	// the peer passes List() to LoadPreResetHeight before it opens any ledger,
	// and that joins each ID into <blockStoreDir>/chains/<ledgerID>
	ledgerIDs, err := provider.List()
	require.NoError(t, err)
	require.Empty(t, ledgerIDs)
	preResetHeights, err := LoadPreResetHeight(conf.RootFSPath, ledgerIDs)
	require.NoError(t, err)
	require.Empty(t, preResetHeights)

	// peer initialization logs this error and continues with the next ledger
	_, err = provider.Open(ledgerID)
	require.EqualError(t, err, `cannot open ledger "../outside": ledger ID "../outside" contains characters outside [A-Za-z0-9._-]`)
	requireFileContent(t, filepath.Join(outsideDir, "file"), []byte("content"))
	requireFileContent(t, filepath.Join(outsideDir, "__preResetHeight"), []byte("42"))
}

func TestOpenCaseVariantLedgerID(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})

	genesisBlock, err := configtxtest.MakeGenesisBlock("mychannel")
	require.NoError(t, err)
	lgr, err := provider.CreateFromGenesisBlock(genesisBlock)
	require.NoError(t, err)
	lgr.Close()
	blockFile := filepath.Join(chainsDirPath(conf.RootFSPath), "mychannel", "blockfile_000000")
	committed, err := os.ReadFile(blockFile)
	require.NoError(t, err)
	require.NotEmpty(t, committed)

	// an active record persisted by a release that did not validate the ledger ID
	ledgerID := "Mychannel"
	require.NoError(
		t,
		provider.idStore.createLedgerID(ledgerID, &msgs.LedgerMetadata{
			Status: msgs.Status_ACTIVE,
		}),
	)
	provider.Close()

	provider = testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()

	// the peer passes List() to LoadPreResetHeight before it opens any ledger,
	// and that joins each ID into <blockStoreDir>/chains/<ledgerID>, so the
	// case variant must not reach it: it would report a height under its own key
	// that no ledger ever clears, and the reset filter would reject every
	// endorsement until the peer is restarted
	require.NoError(t, os.WriteFile(filepath.Join(chainsDirPath(conf.RootFSPath), "mychannel", "__preResetHeight"), []byte("42"), 0o600))
	ledgerIDs, err := provider.List()
	require.NoError(t, err)
	require.Equal(t, []string{"mychannel"}, ledgerIDs)
	preResetHeights, err := LoadPreResetHeight(conf.RootFSPath, ledgerIDs)
	require.NoError(t, err)
	require.Equal(t, map[string]uint64{"mychannel": 42}, preResetHeights)

	// peer initialization logs this error and continues with the next ledger
	_, err = provider.Open(ledgerID)
	require.EqualError(t, err, `cannot open ledger "Mychannel": `+collisionErr("Mychannel", "mychannel"))
	requireFileContent(t, blockFile, committed)
}

func TestDeletePartialLedgersSkipsDotsOnlyLedgerID(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})

	// the block store of an existing ledger
	existingDir := filepath.Join(chainsDirPath(conf.RootFSPath), "mychannel")
	require.NoError(t, os.MkdirAll(existingDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(existingDir, "blockfile_000000"), []byte("content"), 0o600))

	// a record persisted by a release that did not validate the ledger ID. On
	// Windows, where Win32 strips the trailing dots, the block store dir of this
	// ID is the chains dir itself, so dropping it takes every ledger with it
	ledgerID := "..."
	require.NoError(
		t,
		provider.idStore.createLedgerID(ledgerID, &msgs.LedgerMetadata{
			Status: msgs.Status_UNDER_CONSTRUCTION,
		}),
	)
	provider.Close()

	// construct a new provider to invoke the partial ledger cleanup at start
	provider = testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()
	requireFileContent(t, filepath.Join(existingDir, "blockfile_000000"), []byte("content"))
	verifyLedgerIDExists(t, provider, ledgerID, msgs.Status_UNDER_CONSTRUCTION)
}

func TestOpenDotsOnlyLedgerID(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})

	genesisBlock, err := configtxtest.MakeGenesisBlock("mychannel")
	require.NoError(t, err)
	lgr, err := provider.CreateFromGenesisBlock(genesisBlock)
	require.NoError(t, err)
	lgr.Close()
	blockFile := filepath.Join(chainsDirPath(conf.RootFSPath), "mychannel", "blockfile_000000")
	committed, err := os.ReadFile(blockFile)
	require.NoError(t, err)
	require.NotEmpty(t, committed)

	// an active record persisted by a release that did not validate the ledger ID
	ledgerID := "..."
	require.NoError(
		t,
		provider.idStore.createLedgerID(ledgerID, &msgs.LedgerMetadata{
			Status: msgs.Status_ACTIVE,
		}),
	)
	provider.Close()

	provider = testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()

	ledgerIDs, err := provider.List()
	require.NoError(t, err)
	require.Equal(t, []string{"mychannel"}, ledgerIDs)

	// peer initialization logs this error and continues with the next ledger
	_, err = provider.Open(ledgerID)
	require.EqualError(t, err, `cannot open ledger "...": ledger ID "..." cannot be made up of dots alone`)
	requireFileContent(t, blockFile, committed)
}

func TestOpenLedgerIDWithTrailingDot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip(`a dir name cannot end with a "." on Windows`)
	}
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})

	// a legal channel ID, so an earlier release could create this ledger on a
	// platform where it is a dir of its own, and the peer must still open it
	ledgerID := "mychannel."
	require.NoError(t, configtx.ValidateChannelID(ledgerID))
	genesisBlock, err := configtxtest.MakeGenesisBlock(ledgerID)
	require.NoError(t, err)
	lgr, err := provider.CreateFromGenesisBlock(genesisBlock)
	require.NoError(t, err)
	lgr.Close()
	provider.Close()

	provider = testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()

	ledgerIDs, err := provider.List()
	require.NoError(t, err)
	require.Equal(t, []string{ledgerID}, ledgerIDs)

	lgr, err = provider.Open(ledgerID)
	require.NoError(t, err)
	defer lgr.Close()
	bcInfo, err := lgr.GetBlockchainInfo()
	require.NoError(t, err)
	require.Equal(t, uint64(1), bcInfo.GetHeight())
}

// seedWin32TrailingDotLedger seeds the ledger store as a Windows peer running an
// earlier release left it: an ACTIVE record for a ledger ID that ends in a dot,
// which configtx.ValidateChannelID accepts, and the block store dir that Win32
// gave it, which is the ID without the trailing dot.
func seedWin32TrailingDotLedger(t *testing.T, provider *Provider, conf *ledger.Config) (string, string) {
	ledgerID := "mychannel."
	require.NoError(t, configtx.ValidateChannelID(ledgerID))
	require.NoError(
		t,
		provider.idStore.createLedgerID(ledgerID, &msgs.LedgerMetadata{
			Status: msgs.Status_ACTIVE,
		}),
	)
	dir := filepath.Join(chainsDirPath(conf.RootFSPath), strings.TrimRight(ledgerID, "."))
	require.NoError(t, os.MkdirAll(dir, 0o700))
	blockFile := filepath.Join(dir, "blockfile_000000")
	require.NoError(t, os.WriteFile(blockFile, []byte("content"), 0o600))
	return ledgerID, blockFile
}

func TestWin32TrailingDotLedgerIDKeepsItsDir(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	ledgerID, blockFile := seedWin32TrailingDotLedger(t, provider, conf)
	provider.Close()

	provider = testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})

	// the dir is this ledger's own, so the peer must neither skip the channel at
	// start nor refuse to open or unjoin it
	storeNames, err := readLedgerStoreNames(conf.RootFSPath, provider.idStore)
	require.NoError(t, err)
	require.NoError(t, storeNames.checkPersistedLedgerID(ledgerID))

	ledgerIDs, err := provider.List()
	require.NoError(t, err)
	require.Equal(t, []string{ledgerID}, ledgerIDs)
	requireFileContent(t, blockFile, []byte("content"))
	provider.Close()

	// unjoin is the path that removes the data of the channel, so the ID has to
	// be accepted there as well. On Windows the dir is this ledger's own and goes
	// with it; on a host where Win32 does not apply, the ID is a dir of its own
	// and the seeded dir is left alone
	require.NoError(t, UnjoinChannel(conf, ledgerID))
	if runtime.GOOS != "windows" {
		requireFileContent(t, blockFile, []byte("content"))
	}
}

func TestCreateFromGenesisBlockCollidesWithPersistedLedgerID(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()
	ledgerID, blockFile := seedWin32TrailingDotLedger(t, provider, conf)

	// the dir name matches the new ledger ID byte for byte, but it belongs to the
	// persisted ledger, so creating this one would open its block store, fail,
	// and drop it on the way out
	genesisBlock, err := configtxtest.MakeGenesisBlock(strings.TrimRight(ledgerID, "."))
	require.NoError(t, err)
	_, err = provider.CreateFromGenesisBlock(genesisBlock)
	require.EqualError(t, err, collisionErr("mychannel", ledgerID))

	exists, err := provider.idStore.ledgerIDExists("mychannel")
	require.NoError(t, err)
	require.False(t, exists)
	requireFileContent(t, blockFile, []byte("content"))
}

func TestGetLedger(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})

	inputTestData := map[string]msgs.Status{
		"1": msgs.Status_UNDER_CONSTRUCTION,
		"2": msgs.Status_UNDER_DELETION,
		"3": msgs.Status_ACTIVE,
		"4": msgs.Status_ACTIVE,
		"5": msgs.Status_INACTIVE,
		"6": msgs.Status_INACTIVE,
	}

	for ledgerID, status := range inputTestData {
		require.NoError(t, provider.idStore.createLedgerID(ledgerID, &msgs.LedgerMetadata{Status: status}))
	}

	l, err := provider.idStore.getActiveLedgerIDs()
	require.NoError(t, err)
	require.Equal(t, []string{"3", "4"}, l)

	l, err = provider.idStore.getActiveAndInactiveLedgerIDs()
	require.NoError(t, err)
	require.Equal(t, []string{"3", "4", "5", "6"}, l)

	// close provider to trigger db error
	provider.Close()
	_, err = provider.idStore.getActiveLedgerIDs()
	require.EqualError(t, err, "leveldb: closed")

	_, err = provider.idStore.getActiveAndInactiveLedgerIDs()
	require.EqualError(t, err, "leveldb: closed")
}

func TestLedgerMetataDataUnmarshalError(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()

	ledgerID := constructTestLedgerID(0)
	genesisBlock, _ := configtxtest.MakeGenesisBlock(ledgerID)
	_, err := provider.CreateFromGenesisBlock(genesisBlock)
	require.NoError(t, err)

	// put invalid bytes for the metadata key
	require.NoError(t, provider.idStore.db.Put(metadataKey(ledgerID), []byte("invalid"), true))

	_, err = provider.List()
	require.ErrorContains(t, err, "error unmarshalling ledger metadata")

	_, err = provider.Open(ledgerID)
	require.ErrorContains(t, err, "error unmarshalling ledger metadata")
}

func TestNewProviderIdStoreFormatError(t *testing.T) {
	conf := testConfig(t)

	require.NoError(t, testutil.Unzip("tests/testdata/v11/sample_ledgers/ledgersData.zip", conf.RootFSPath, false))

	// NewProvider fails because ledgerProvider (idStore) has old format
	_, err := NewProvider(
		&ledger.Initializer{
			DeployedChaincodeInfoProvider: &mock.DeployedChaincodeInfoProvider{},
			MetricsProvider:               &disabled.Provider{},
			Config:                        conf,
		},
	)
	require.EqualError(t, err, fmt.Sprintf("unexpected format. db info = [leveldb for channel-IDs at [%s]], data format = [], expected format = [2.0]", LedgerProviderPath(conf.RootFSPath)))
}

func TestUpgradeIDStoreFormatDBError(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	provider.Close()

	err := provider.idStore.upgradeFormat()
	dbPath := LedgerProviderPath(conf.RootFSPath)
	require.EqualError(t, err, fmt.Sprintf("error while trying to see if the leveldb at path [%s] is empty: leveldb: closed", dbPath))
}

func TestCheckUpgradeEligibilityV1x(t *testing.T) {
	conf := testConfig(t)
	dbPath := LedgerProviderPath(conf.RootFSPath)
	db := dbfactory.CreateDB(dbpkg.GoLevelDB, dbPath, "")
	idStore := &idStore{db, dbPath}
	db.Open()
	defer db.Close()

	// write a tmpKey so that idStore is not be empty
	err := idStore.db.Put([]byte("tmpKey"), []byte("tmpValue"), true)
	require.NoError(t, err)

	eligible, err := idStore.checkUpgradeEligibility()
	require.NoError(t, err)
	require.True(t, eligible)
}

func TestCheckUpgradeEligibilityCurrentVersion(t *testing.T) {
	conf := testConfig(t)
	dbPath := LedgerProviderPath(conf.RootFSPath)
	db := dbfactory.CreateDB(dbpkg.GoLevelDB, dbPath, "")
	idStore := &idStore{db, dbPath}
	db.Open()
	defer db.Close()

	err := idStore.db.Put(formatKey, []byte(dataformat.CurrentFormat), true)
	require.NoError(t, err)

	eligible, err := idStore.checkUpgradeEligibility()
	require.NoError(t, err)
	require.False(t, eligible)
}

func TestCheckUpgradeEligibilityBadFormat(t *testing.T) {
	conf := testConfig(t)
	dbPath := LedgerProviderPath(conf.RootFSPath)
	db := dbfactory.CreateDB(dbpkg.GoLevelDB, dbPath, "")
	idStore := &idStore{db, dbPath}
	db.Open()
	defer db.Close()

	err := idStore.db.Put(formatKey, []byte("x.0"), true)
	require.NoError(t, err)

	expectedErr := &dataformat.ErrFormatMismatch{
		ExpectedFormat: dataformat.PreviousFormat,
		Format:         "x.0",
		DBInfo:         fmt.Sprintf("leveldb for channel-IDs at [%s]", LedgerProviderPath(conf.RootFSPath)),
	}
	eligible, err := idStore.checkUpgradeEligibility()
	require.EqualError(t, err, expectedErr.Error())
	require.False(t, eligible)
}

func TestCheckUpgradeEligibilityEmptyDB(t *testing.T) {
	conf := testConfig(t)
	dbPath := LedgerProviderPath(conf.RootFSPath)
	db := dbfactory.CreateDB(dbpkg.GoLevelDB, dbPath, "")
	idStore := &idStore{db, dbPath}
	db.Open()
	defer db.Close()

	eligible, err := idStore.checkUpgradeEligibility()
	require.NoError(t, err)
	require.False(t, eligible)
}

func TestDeletionOfUnderConstructionLedgersAtStart(t *testing.T) {
	testcases := []struct {
		enableHistoryDB               bool
		mimicCrashAfterLedgerCreation bool
	}{
		{
			enableHistoryDB:               true,
			mimicCrashAfterLedgerCreation: true,
		},
		{
			enableHistoryDB:               false,
			mimicCrashAfterLedgerCreation: true,
		},
		{
			enableHistoryDB:               true,
			mimicCrashAfterLedgerCreation: false,
		},
		{
			enableHistoryDB:               false,
			mimicCrashAfterLedgerCreation: false,
		},
	}

	for i, tc := range testcases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			testDeletionOfUnderConstructionLedgersAtStart(t, tc.enableHistoryDB, tc.mimicCrashAfterLedgerCreation)
		})
	}
}

func testDeletionOfUnderConstructionLedgersAtStart(t *testing.T, enableHistoryDB, mimicCrashAfterLedgerCreation bool) {
	conf := testConfig(t)
	conf.HistoryDBConfig.Enabled = enableHistoryDB
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	idStore := provider.idStore
	ledgerID := "testLedger"
	defer func() {
		provider.Close()
	}()

	switch mimicCrashAfterLedgerCreation {
	case false:
		require.NoError(
			t,
			idStore.createLedgerID(ledgerID, &msgs.LedgerMetadata{
				Status: msgs.Status_UNDER_CONSTRUCTION,
			}),
		)
	case true:
		genesisBlock, err := configtxtest.MakeGenesisBlock(ledgerID)
		require.NoError(t, err)
		_, err = provider.CreateFromGenesisBlock(genesisBlock)
		require.NoError(t, err)
		m, err := provider.idStore.getLedgerMetadata(ledgerID)
		require.NoError(t, err)
		require.Equal(t, msgs.Status_ACTIVE, m.GetStatus())
		// mimic a situation that a crash happens after ledger creation but before changing the UNDER_CONSTRUCTION status
		// to Status_ACTIVE
		require.NoError(
			t,
			provider.idStore.updateLedgerStatus(ledgerID, msgs.Status_UNDER_CONSTRUCTION),
		)
	}
	provider.Close()
	// construct a new provider to invoke recovery
	provider = testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	exists, err := provider.Exists(ledgerID)
	require.NoError(t, err)
	require.False(t, exists)
	m, err := provider.idStore.getLedgerMetadata(ledgerID)
	require.NoError(t, err)
	require.Nil(t, m)
}

func TestLedgerCreationFailure(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	ledgerID := "testLedger"
	defer func() {
		provider.Close()
	}()

	genesisBlock, err := configtxtest.MakeGenesisBlock(ledgerID)
	require.NoError(t, err)
	genesisBlock.Header.Number = 1 // should cause an error during ledger creation
	_, err = provider.CreateFromGenesisBlock(genesisBlock)
	require.EqualError(t, err, "expected block number=0, received block number=1")

	verifyLedgerDoesNotExist(t, provider, ledgerID)
}

func TestLedgerCreationFailureDuringLedgerDeletion(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	ledgerID := "testLedger"
	defer func() {
		provider.Close()
	}()

	genesisBlock, err := configtxtest.MakeGenesisBlock(ledgerID)
	require.NoError(t, err)
	genesisBlock.Header.Number = 1 // should cause an error during ledger creation

	provider.dbProvider.Close()
	_, err = provider.CreateFromGenesisBlock(genesisBlock)
	require.Contains(t, err.Error(), "expected block number=0, received block number=1: error while deleting data from ledger [testLedger]")

	verifyLedgerIDExists(t, provider, ledgerID, msgs.Status_UNDER_CONSTRUCTION)
}

func TestMultipleLedgerBasicRW(t *testing.T) {
	conf := testConfig(t)
	provider1 := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider1.Close()

	numLedgers := 10
	ledgers := make([]ledger.PeerLedger, numLedgers)
	for i := range numLedgers {
		bg, gb := testutil.NewBlockGenerator(t, constructTestLedgerID(i), false)
		l, err := provider1.CreateFromGenesisBlock(gb)
		require.NoError(t, err)
		ledgers[i] = l
		txid := util.GenerateUUID()
		s, _ := l.NewTxSimulator(txid)
		err = s.SetState("ns", "testKey", fmt.Appendf(nil, "testValue_%d", i))
		s.Done()
		require.NoError(t, err)
		res, err := s.GetTxSimulationResults()
		require.NoError(t, err)
		pubSimBytes, _ := res.GetPubSimulationBytes()
		b := bg.NextBlock([][]byte{pubSimBytes})
		err = l.CommitLegacy(&ledger.BlockAndPvtData{Block: b}, &ledger.CommitOptions{})
		l.Close()
		require.NoError(t, err)
	}

	provider1.Close()

	provider2 := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider2.Close()
	ledgers = make([]ledger.PeerLedger, numLedgers)
	for i := range numLedgers {
		l, err := provider2.Open(constructTestLedgerID(i))
		require.NoError(t, err)
		ledgers[i] = l
	}

	for i, l := range ledgers {
		q, _ := l.NewQueryExecutor()
		val, err := q.GetState("ns", "testKey")
		q.Done()
		require.NoError(t, err)
		require.Equal(t, fmt.Appendf(nil, "testValue_%d", i), val)
		l.Close()
	}
}

func TestLedgerBackup(t *testing.T) {
	ledgerid := "TestLedger"
	basePath := t.TempDir()
	originalPath := filepath.Join(basePath, "kvledger1")
	restorePath := filepath.Join(basePath, "kvledger2")

	// create and populate a ledger in the original environment
	origConf := &ledger.Config{
		RootFSPath: originalPath,
		StateDBConfig: &ledger.StateDBConfig{
			StateDatabase: ledger.GoLevelDB,
		},
		PrivateDataConfig: &ledger.PrivateDataConfig{
			MaxBatchSize:                        5000,
			BatchesInterval:                     1000,
			PurgeInterval:                       100,
			DeprioritizedDataReconcilerInterval: 120 * time.Minute,
		},
		HistoryDBConfig: &ledger.HistoryDBConfig{
			Enabled: true,
		},
		SnapshotsConfig: &ledger.SnapshotsConfig{
			RootDir: filepath.Join(originalPath, "snapshots"),
		},
	}
	provider := testutilNewProvider(origConf, t, &mock.DeployedChaincodeInfoProvider{})
	bg, gb := testutil.NewBlockGenerator(t, ledgerid, false)
	gbHash := protoutil.BlockHeaderHash(gb.GetHeader())
	lgr, _ := provider.CreateFromGenesisBlock(gb)

	txid := util.GenerateUUID()
	simulator, _ := lgr.NewTxSimulator(txid)
	require.NoError(t, simulator.SetState("ns1", "key1", []byte("value1")))
	require.NoError(t, simulator.SetState("ns1", "key2", []byte("value2")))
	require.NoError(t, simulator.SetState("ns1", "key3", []byte("value3")))
	simulator.Done()
	simRes, _ := simulator.GetTxSimulationResults()
	pubSimBytes, _ := simRes.GetPubSimulationBytes()
	block1 := bg.NextBlock([][]byte{pubSimBytes})
	require.NoError(t, lgr.CommitLegacy(&ledger.BlockAndPvtData{Block: block1}, &ledger.CommitOptions{}))

	txid = util.GenerateUUID()
	simulator, _ = lgr.NewTxSimulator(txid)
	require.NoError(t, simulator.SetState("ns1", "key1", []byte("value4")))
	require.NoError(t, simulator.SetState("ns1", "key2", []byte("value5")))
	require.NoError(t, simulator.SetState("ns1", "key3", []byte("value6")))
	simulator.Done()
	simRes, _ = simulator.GetTxSimulationResults()
	pubSimBytes, _ = simRes.GetPubSimulationBytes()
	block2 := bg.NextBlock([][]byte{pubSimBytes})
	require.NoError(t, lgr.CommitLegacy(&ledger.BlockAndPvtData{Block: block2}, &ledger.CommitOptions{}))

	lgr.Close()
	provider.Close()

	// remove the statedb, historydb, and block indexes (they are supposed to be auto created during opening of an existing ledger)
	// and rename the originalPath to restorePath
	require.NoError(t, os.RemoveAll(StateDBPath(originalPath)))
	require.NoError(t, os.RemoveAll(HistoryDBPath(originalPath)))
	require.NoError(t, os.RemoveAll(filepath.Join(BlockStorePath(originalPath), blkstorage.IndexDir)))
	require.NoError(t, os.Rename(originalPath, restorePath))

	// Instantiate the ledger from restore environment and this should behave exactly as it would have in the original environment
	restoreConf := &ledger.Config{
		RootFSPath: restorePath,
		StateDBConfig: &ledger.StateDBConfig{
			StateDatabase: ledger.GoLevelDB,
		},
		PrivateDataConfig: &ledger.PrivateDataConfig{
			MaxBatchSize:                        5000,
			BatchesInterval:                     1000,
			PurgeInterval:                       100,
			DeprioritizedDataReconcilerInterval: 120 * time.Minute,
		},
		HistoryDBConfig: &ledger.HistoryDBConfig{
			Enabled: true,
		},
		SnapshotsConfig: &ledger.SnapshotsConfig{
			RootDir: filepath.Join(restorePath, "snapshots"),
		},
	}
	provider = testutilNewProvider(restoreConf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()

	_, err := provider.CreateFromGenesisBlock(gb)
	require.EqualError(t, err, "ledger [TestLedger] already exists with state [ACTIVE]")

	lgr, err = provider.Open(ledgerid)
	require.NoError(t, err)
	defer lgr.Close()

	block1Hash := protoutil.BlockHeaderHash(block1.GetHeader())
	block2Hash := protoutil.BlockHeaderHash(block2.GetHeader())
	bcInfo, _ := lgr.GetBlockchainInfo()
	require.Equal(t, &common.BlockchainInfo{
		Height: 3, CurrentBlockHash: block2Hash, PreviousBlockHash: block1Hash,
	}, bcInfo)

	b0, _ := lgr.GetBlockByHash(gbHash)
	require.True(t, proto.Equal(b0, gb), "proto messages are not equal")

	b1, _ := lgr.GetBlockByHash(block1Hash)
	require.True(t, proto.Equal(b1, block1), "proto messages are not equal")

	b2, _ := lgr.GetBlockByHash(block2Hash)
	require.True(t, proto.Equal(b2, block2), "proto messages are not equal")

	b0, _ = lgr.GetBlockByNumber(0)
	require.True(t, proto.Equal(b0, gb), "proto messages are not equal")

	b1, _ = lgr.GetBlockByNumber(1)
	require.True(t, proto.Equal(b1, block1), "proto messages are not equal")

	b2, _ = lgr.GetBlockByNumber(2)
	require.True(t, proto.Equal(b2, block2), "proto messages are not equal")

	// get the tran id from the 2nd block, then use it to test GetTransactionByID()
	txEnvBytes2 := block1.GetData().GetData()[0]
	txEnv2, err := protoutil.GetEnvelopeFromBlock(txEnvBytes2)
	require.NoError(t, err, "Error upon GetEnvelopeFromBlock")
	payload2, err := protoutil.UnmarshalPayload(txEnv2.GetPayload())
	require.NoError(t, err, "Error upon GetPayload")
	chdr, err := protoutil.UnmarshalChannelHeader(payload2.GetHeader().GetChannelHeader())
	require.NoError(t, err, "Error upon GetChannelHeaderFromBytes")
	txID2 := chdr.GetTxId()
	processedTran2, err := lgr.GetTransactionByID(txID2)
	require.NoError(t, err, "Error upon GetTransactionByID")
	// get the tran envelope from the retrieved ProcessedTransaction
	retrievedTxEnv2 := processedTran2.GetTransactionEnvelope()
	require.Equal(t, txEnv2, retrievedTxEnv2)

	qe, _ := lgr.NewQueryExecutor()
	value1, _ := qe.GetState("ns1", "key1")
	require.Equal(t, []byte("value4"), value1)

	hqe, err := lgr.NewHistoryQueryExecutor()
	require.NoError(t, err)
	itr, err := hqe.GetHistoryForKey("ns1", "key1")
	require.NoError(t, err)
	defer itr.Close()

	result1, err := itr.Next()
	require.NoError(t, err)
	require.Equal(t, []byte("value4"), result1.(*queryresult.KeyModification).GetValue())
	result2, err := itr.Next()
	require.NoError(t, err)
	require.Equal(t, []byte("value1"), result2.(*queryresult.KeyModification).GetValue())
}

func constructTestLedgerID(i int) string {
	return fmt.Sprintf("ledger_%06d", i)
}

func constructTestLedger(t *testing.T, provider *Provider, sequenceID int) string {
	ledgerID := constructTestLedgerID(sequenceID)
	gb, err := configtxtest.MakeGenesisBlock(ledgerID)
	require.NoError(t, err)
	require.NotNil(t, gb)

	lgr, err := provider.CreateFromGenesisBlock(gb)
	require.NoError(t, err)
	require.NotNil(t, lgr)

	return ledgerID
}

func testConfig(t testing.TB) (conf *ledger.Config) {
	path := t.TempDir()
	conf = &ledger.Config{
		RootFSPath: path,
		StateDBConfig: &ledger.StateDBConfig{
			StateDatabase: ledger.GoLevelDB,
		},
		PrivateDataConfig: &ledger.PrivateDataConfig{
			MaxBatchSize:                        5000,
			BatchesInterval:                     1000,
			PurgeInterval:                       100,
			DeprioritizedDataReconcilerInterval: 120 * time.Minute,
		},
		HistoryDBConfig: &ledger.HistoryDBConfig{
			Enabled: true,
		},
		SnapshotsConfig: &ledger.SnapshotsConfig{
			RootDir: filepath.Join(path, "snapshots"),
		},
	}

	return conf
}

func testutilNewProvider(conf *ledger.Config, t testing.TB, ccInfoProvider *mock.DeployedChaincodeInfoProvider) *Provider {
	cryptoProvider, err := sw.NewDefaultSecurityLevelWithKeystore(sw.NewDummyKeyStore())
	require.NoError(t, err)

	provider, err := NewProvider(
		&ledger.Initializer{
			DeployedChaincodeInfoProvider:   ccInfoProvider,
			MetricsProvider:                 &disabled.Provider{},
			Config:                          conf,
			HashProvider:                    cryptoProvider,
			HealthCheckRegistry:             &mock.HealthCheckRegistry{},
			ChaincodeLifecycleEventProvider: &mock.ChaincodeLifecycleEventProvider{},
			MembershipInfoProvider:          &mock.MembershipInfoProvider{},
		},
	)
	require.NoError(t, err, "Failed to create new Provider")
	return provider
}

type nsCollBtlConfig struct {
	namespace string
	btlConfig map[string]uint64
}

func testutilNewProviderWithCollectionConfig(
	t *testing.T,
	nsCollBtlConfigs []*nsCollBtlConfig,
	conf *ledger.Config,
) *Provider {
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	mockCCInfoProvider := provider.initializer.DeployedChaincodeInfoProvider.(*mock.DeployedChaincodeInfoProvider)
	collectionConfPkgs := []*peer.CollectionConfigPackage{}

	nsCollMap := map[string]map[string]*peer.StaticCollectionConfig{}
	for _, nsCollBtlConf := range nsCollBtlConfigs {
		collMap := map[string]*peer.StaticCollectionConfig{}
		var collConf []*peer.CollectionConfig
		for collName, btl := range nsCollBtlConf.btlConfig {
			staticConf := &peer.StaticCollectionConfig{Name: collName, BlockToLive: btl}
			collMap[collName] = staticConf
			collectionConf := &peer.CollectionConfig{}
			collectionConf.Payload = &peer.CollectionConfig_StaticCollectionConfig{StaticCollectionConfig: staticConf}
			collConf = append(collConf, collectionConf)
		}
		collectionConfPkgs = append(collectionConfPkgs, &peer.CollectionConfigPackage{Config: collConf})
		nsCollMap[nsCollBtlConf.namespace] = collMap
	}

	mockCCInfoProvider.ChaincodeInfoStub = func(channelName, ccName string, qe ledger.SimpleQueryExecutor) (*ledger.DeployedChaincodeInfo, error) {
		for i, nsCollBtlConf := range nsCollBtlConfigs {
			if ccName == nsCollBtlConf.namespace {
				return &ledger.DeployedChaincodeInfo{
					Name: nsCollBtlConf.namespace, ExplicitCollectionConfigPkg: collectionConfPkgs[i],
				}, nil
			}
		}
		return nil, nil
	}

	mockCCInfoProvider.AllCollectionsConfigPkgStub = func(channelName, ccName string, qe ledger.SimpleQueryExecutor) (*peer.CollectionConfigPackage, error) {
		for i, nsCollBtlConf := range nsCollBtlConfigs {
			if ccName == nsCollBtlConf.namespace {
				return collectionConfPkgs[i], nil
			}
		}
		return nil, nil
	}

	mockCCInfoProvider.CollectionInfoStub = func(channelName, ccName, collName string, qe ledger.SimpleQueryExecutor) (*peer.StaticCollectionConfig, error) {
		for _, nsCollBtlConf := range nsCollBtlConfigs {
			if ccName == nsCollBtlConf.namespace {
				return nsCollMap[nsCollBtlConf.namespace][collName], nil
			}
		}
		return nil, nil
	}
	return provider
}

func verifyLedgerDoesNotExist(t *testing.T, provider *Provider, ledgerID string) {
	exists, err := provider.idStore.ledgerIDExists(ledgerID)
	require.NoError(t, err)
	require.False(t, exists)

	metadata, err := provider.idStore.getLedgerMetadata(ledgerID)
	require.NoError(t, err)
	require.Nil(t, metadata)

	activeLedgerIDs, err := provider.List()
	require.NoError(t, err)
	require.NotContains(t, activeLedgerIDs, ledgerID)

	exists, err = provider.blkStoreProvider.Exists(ledgerID)
	require.NoError(t, err)
	require.False(t, exists)

	db, err := provider.dbProvider.GetDBHandle(ledgerID, nil)
	require.NoError(t, err)
	itr, err := db.GetFullScanIterator(func(string) bool { return false })
	require.NoError(t, err)
	kv, err := itr.Next()
	require.NoError(t, err)
	require.Nil(t, kv)
	sp, err := db.GetLatestSavePoint()
	require.NoError(t, err)
	require.Nil(t, sp)

	historydb := provider.historydbProvider.GetDBHandle(ledgerID)
	sp, err = historydb.GetLastSavepoint()
	require.NoError(t, err)
	require.Nil(t, sp)
}

func verifyLedgerIDExists(t *testing.T, provider *Provider, ledgerID string, expectedStatus msgs.Status) {
	exists, err := provider.idStore.ledgerIDExists(ledgerID)
	require.NoError(t, err)
	require.True(t, exists)

	metadata, err := provider.idStore.getLedgerMetadata(ledgerID)
	require.NoError(t, err)
	require.Equal(t, expectedStatus, metadata.GetStatus())
}

// BenchmarkProviderStartupPass measures the pass over every ledger ID that a
// peer makes at start: Provider.List, and Provider.Open for each of the IDs it
// reports. Both check the ID against the names the ledger store carries, which
// Provider.readStoreNames reads once for the whole pass rather than once per
// ledger, so that the pass does not grow with the square of the number of
// channels.
func BenchmarkProviderStartupPass(b *testing.B) {
	for _, numLedgers := range []int{10, 100} {
		b.Run(fmt.Sprintf("ledgers-%d", numLedgers), func(b *testing.B) {
			conf := testConfig(b)
			provider := testutilNewProvider(conf, b, &mock.DeployedChaincodeInfoProvider{})
			defer provider.Close()
			for i := range numLedgers {
				genesisBlock, err := configtxtest.MakeGenesisBlock(fmt.Sprintf("ledger_%06d", i))
				require.NoError(b, err)
				lgr, err := provider.CreateFromGenesisBlock(genesisBlock)
				require.NoError(b, err)
				lgr.Close()
			}

			for b.Loop() {
				ledgerIDs, err := provider.List()
				require.NoError(b, err)
				require.Len(b, ledgerIDs, numLedgers)
				for _, ledgerID := range ledgerIDs {
					lgr, err := provider.Open(ledgerID)
					require.NoError(b, err)
					lgr.Close()
				}
			}
		})
	}
}
