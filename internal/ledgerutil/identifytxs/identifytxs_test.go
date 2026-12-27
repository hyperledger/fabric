/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package identifytxs

import (
	"crypto/sha256"
	"fmt"
	"hash"
	"os"
	"path/filepath"
	"testing"

	"github.com/hyperledger/fabric-lib-go/common/metrics/disabled"
	"github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/common/ledger/blkstorage"
	"github.com/hyperledger/fabric/common/ledger/testutil"
	"github.com/hyperledger/fabric/core/ledger"
	"github.com/hyperledger/fabric/core/ledger/kvledger"
	"github.com/hyperledger/fabric/core/ledger/kvledger/txmgmt/rwsetutil"
	"github.com/hyperledger/fabric/internal/ledgerutil/jsonrw"
	"github.com/hyperledger/fabric/internal/pkg/txflags"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
)

const (
	TestDataDir          = "../testdata/"
	SampleFileSystemDir  = TestDataDir + "sample_prod/"
	SampleDiffRecordsDir = TestDataDir + "sample_diffRecords/"
	SampleComparisonsDir = TestDataDir + "sample_comparisons/"
)

func TestIdentifyTxs(t *testing.T) {
	testCases := map[string]struct {
		sampleDiffRecordsPath    string
		sampleFileSystemPath     string
		expectedFirstBlock       uint64
		expectedLastBlock        uint64
		expectedResultFilesCount int
		expectedResultsPath      string
		resultsDirname           string
		expectedOutputType       string
		expectedError            string
	}{
		"two-private-one-public": {
			sampleDiffRecordsPath:    SampleDiffRecordsDir + "two_private_one_public.json",
			sampleFileSystemPath:     SampleFileSystemDir,
			expectedFirstBlock:       uint64(1),
			expectedLastBlock:        uint64(4),
			expectedResultFilesCount: 3,
			expectedResultsPath:      SampleComparisonsDir + "two_private_one_public",
			resultsDirname:           "mychannel_identified_transactions",
			expectedOutputType:       "json",
		},
		"two-private-two-public": {
			sampleDiffRecordsPath:    SampleDiffRecordsDir + "two_private_two_public.json",
			sampleFileSystemPath:     SampleFileSystemDir,
			expectedFirstBlock:       uint64(1),
			expectedLastBlock:        uint64(7),
			expectedResultFilesCount: 4,
			expectedResultsPath:      SampleComparisonsDir + "two_private_two_public",
			resultsDirname:           "mychannel_identified_transactions",
			expectedOutputType:       "json",
		},
		"one-public": {
			sampleDiffRecordsPath:    SampleDiffRecordsDir + "one_public.json",
			sampleFileSystemPath:     SampleFileSystemDir,
			expectedFirstBlock:       uint64(1),
			expectedLastBlock:        uint64(3),
			expectedResultFilesCount: 1,
			expectedResultsPath:      SampleComparisonsDir + "one_public",
			resultsDirname:           "mychannel_identified_transactions",
			expectedOutputType:       "json",
		},
		"one-private": {
			sampleDiffRecordsPath:    SampleDiffRecordsDir + "one_private.json",
			sampleFileSystemPath:     SampleFileSystemDir,
			expectedFirstBlock:       uint64(1),
			expectedLastBlock:        uint64(2),
			expectedResultFilesCount: 1,
			expectedResultsPath:      SampleComparisonsDir + "one_private",
			resultsDirname:           "mychannel_identified_transactions",
			expectedOutputType:       "json",
		},
		"two-private": {
			sampleDiffRecordsPath:    SampleDiffRecordsDir + "two_private.json",
			sampleFileSystemPath:     SampleFileSystemDir,
			expectedFirstBlock:       uint64(1),
			expectedLastBlock:        uint64(1),
			expectedResultFilesCount: 2,
			expectedResultsPath:      SampleComparisonsDir + "two_private",
			resultsDirname:           "mychannel_identified_transactions",
			expectedOutputType:       "json",
		},
		"empty-list": {
			sampleDiffRecordsPath: SampleDiffRecordsDir + "empty_list.json",
			sampleFileSystemPath:  SampleFileSystemDir,
			expectedFirstBlock:    uint64(0),
			expectedLastBlock:     uint64(0),
			expectedResultsPath:   SampleComparisonsDir + "empty_list",
			resultsDirname:        "mychannel_identified_transactions",
			expectedOutputType:    "bad-json-error",
			expectedError:         "no records were read. JSON record list is either empty or not properly formatted. Aborting identifytxs",
		},
		"already-exists": {
			sampleDiffRecordsPath:    SampleDiffRecordsDir + "two_private_one_public.json",
			sampleFileSystemPath:     SampleFileSystemDir,
			expectedFirstBlock:       uint64(1),
			expectedLastBlock:        uint64(4),
			expectedResultFilesCount: 3,
			expectedResultsPath:      SampleComparisonsDir + "two_private_one_public",
			resultsDirname:           "mychannel_identified_transactions",
			expectedOutputType:       "exists-error",
		},
		"invalid-key": {
			sampleDiffRecordsPath:    SampleDiffRecordsDir + "invalid_key.json",
			sampleFileSystemPath:     SampleFileSystemDir,
			expectedFirstBlock:       uint64(0),
			expectedLastBlock:        uint64(0),
			expectedResultFilesCount: 1,
			expectedResultsPath:      SampleComparisonsDir + "invalid_key",
			resultsDirname:           "mychannel_identified_transactions",
			expectedOutputType:       "general-error",
			expectedError:            "invalid input json. Each record entry must contain both a \"namespace\" and a \"key\" field. Aborting identifytxs",
		},
		"duplicate-records": {
			sampleDiffRecordsPath:    SampleDiffRecordsDir + "duplicate_records.json",
			sampleFileSystemPath:     SampleFileSystemDir,
			expectedFirstBlock:       uint64(0),
			expectedLastBlock:        uint64(0),
			expectedResultFilesCount: 1,
			expectedResultsPath:      SampleComparisonsDir + "duplicate_records",
			resultsDirname:           "mychannel_identified_transactions",
			expectedOutputType:       "general-error",
			expectedError:            "invalid input json. Contains duplicate record for  {\"namespace\":\"marbles\",\"key\":\"marble3\"}. Aborting identifytxs",
		},
		"empty-block-store": {
			sampleDiffRecordsPath:    SampleDiffRecordsDir + "two_private_one_public.json",
			expectedFirstBlock:       uint64(0),
			expectedLastBlock:        uint64(0),
			expectedResultFilesCount: 3,
			expectedResultsPath:      SampleComparisonsDir + "two_private_one_public",
			resultsDirname:           "mychannel_identified_transactions",
			expectedOutputType:       "empty-bs-error",
		},
	}

	for testName, testCase := range testCases {
		t.Run(testName, func(t *testing.T) {
			// Temporary directory for identifytxs results
			outputDir := t.TempDir()
			// Temporary directory for file system
			var fsDir string
			var err error
			if testCase.expectedOutputType == "empty-bs-error" {
				fsDir = t.TempDir()
				err = os.MkdirAll(filepath.Join(fsDir, "ledgersData", "chains"), 0o700)
				require.NoError(t, err)
			} else {
				fsDir = t.TempDir()
				err = testutil.CopyDir(testCase.sampleFileSystemPath, fsDir, false)
				require.NoError(t, err)
			}
			// Check identifytxs returned values
			firstBlock, lastBlock, err := IdentifyTxs(testCase.sampleDiffRecordsPath, fsDir, ledger.GoLevelDB, outputDir)
			require.Equal(t, testCase.expectedFirstBlock, firstBlock)
			require.Equal(t, testCase.expectedLastBlock, lastBlock)
			// Prepare results directory
			resultsPath := filepath.Join(outputDir, testCase.resultsDirname)
			dirEntries, readDirErr := os.ReadDir(resultsPath)
			switch testCase.expectedOutputType {
			case "bad-json-error":
				require.ErrorContains(t, err, testCase.expectedError)
				// Check identifytxs results directory
				require.ErrorContains(t, readDirErr, "no such file or directory")
			case "exists-error":
				firstBlock, lastBlock, err = IdentifyTxs(testCase.sampleDiffRecordsPath, fsDir, ledger.GoLevelDB, outputDir)
				require.Equal(t, uint64(0), firstBlock)
				require.Equal(t, uint64(0), lastBlock)
				require.ErrorContains(t, err, fmt.Sprintf("%s already exists in %s. Choose a different location or remove the existing results. Aborting identifytxs", testCase.resultsDirname, outputDir))
				// Check identifytxs results directory
				require.NoError(t, readDirErr)
				require.Len(t, dirEntries, testCase.expectedResultFilesCount)
			case "general-error":
				require.ErrorContains(t, err, testCase.expectedError)
				// Check identifytxs results directory
				require.NoError(t, readDirErr)
				require.Len(t, dirEntries, testCase.expectedResultFilesCount)
			case "empty-bs-error":
				require.ErrorContains(t, err, fmt.Sprintf("provided path %s is empty. Aborting identifytxs", fsDir))
				// Check identifytxs results directory
				require.NoError(t, readDirErr)
				require.Len(t, dirEntries, testCase.expectedResultFilesCount)
			case "json":
				require.NoError(t, err)
				// Check identifytxs results directory
				require.NoError(t, readDirErr)
				require.Len(t, dirEntries, testCase.expectedResultFilesCount)
				// Check identifytxs individual txList results files
				for i := 1; i <= testCase.expectedResultFilesCount; i++ {
					txListFilename := fmt.Sprintf("txlist%d.json", i)
					expectedTxListJSON, err := jsonrw.OutputFileToString(txListFilename, testCase.expectedResultsPath)
					require.NoError(t, err)
					actualTxListJSON, err := jsonrw.OutputFileToString(txListFilename, resultsPath)
					require.NoError(t, err)
					require.JSONEq(t, expectedTxListJSON, actualTxListJSON)
				}
			}
		})
	}
}

func TestIdentifyTxsDuplicateTxID(t *testing.T) {
	rwsetBuilder := rwsetutil.NewRWSetBuilder()
	rwsetBuilder.AddToWriteSet("marbles", "marble1", []byte("value1"))
	simulationResults, err := rwsetBuilder.GetTxSimulationResults()
	require.NoError(t, err)
	pubSimulationBytes, err := simulationResults.GetPubSimulationBytes()
	require.NoError(t, err)

	// Block 2 holds a resubmission of the transaction in block 1
	blockGenerator, genesisBlock := testutil.NewBlockGenerator(t, "mychannel", false)
	block1 := blockGenerator.NextBlockWithTxid([][]byte{pubSimulationBytes}, []string{"txid1"})
	block2 := blockGenerator.NextBlockWithTxid([][]byte{pubSimulationBytes}, []string{"txid1"})
	block2.Metadata.Metadata[common.BlockMetadataIndex_TRANSACTIONS_FILTER] = txflags.NewWithValues(1, peer.TxValidationCode_DUPLICATE_TXID)

	// The divergent record was written by the duplicate transaction on the other peer
	recordsPath := filepath.Join(t.TempDir(), "records.json")
	records := `{
		"ledgerid": "mychannel",
		"diffRecords": [
			{
				"namespace": "marbles",
				"key": "marble1",
				"snapshotrecord1": {"value": "value1", "blockNum": 1, "txNum": 0},
				"snapshotrecord2": {"value": "value1", "blockNum": 2, "txNum": 0}
			}
		]
	}`
	require.NoError(t, os.WriteFile(recordsPath, []byte(records), 0o600))

	newBlockStoreProvider := func(fsDir string) *blkstorage.BlockStoreProvider {
		conf := blkstorage.NewConf(kvledger.BlockStorePath(filepath.Join(fsDir, ledgersDataDirName)), 0)
		indexConfig := &blkstorage.IndexConfig{
			AttrsToIndex: []blkstorage.IndexableAttr{
				blkstorage.IndexableAttrBlockNum,
				blkstorage.IndexableAttrBlockHash,
				blkstorage.IndexableAttrTxID,
				blkstorage.IndexableAttrBlockNumTranNum,
			},
		}
		provider, err := blkstorage.NewProvider(conf, indexConfig, &disabled.Provider{}, ledger.GoLevelDB)
		require.NoError(t, err)
		return provider
	}

	requireTxs := func(outputDir string, expectedTxs string) {
		txList, err := jsonrw.OutputFileToString("txlist1.json", filepath.Join(outputDir, "mychannel_identified_transactions"))
		require.NoError(t, err)
		expectedTxList := `{
			"namespace": "marbles",
			"key": "marble1",
			"txs": [` + expectedTxs + `],
			"blockStoreHeightSufficient": true
		}`
		require.JSONEq(t, expectedTxList, txList)
	}

	originalTx := `{"txid": "txid1", "blockNum": 1, "txNum": 0, "txValidationStatus": "VALID", "keyWrite": "value1"}`
	duplicateTx := `{"txid": "txid1", "blockNum": 2, "txNum": 0, "txValidationStatus": "DUPLICATE_TXID", "keyWrite": "value1"}`

	t.Run("duplicate-in-block-store", func(t *testing.T) {
		fsDir := t.TempDir()
		provider := newBlockStoreProvider(fsDir)
		blockStore, err := provider.Open("mychannel")
		require.NoError(t, err)
		for _, block := range []*common.Block{genesisBlock, block1, block2} {
			require.NoError(t, blockStore.AddBlock(block))
		}
		provider.Close()

		outputDir := t.TempDir()
		firstBlock, lastBlock, err := IdentifyTxs(recordsPath, fsDir, ledger.GoLevelDB, outputDir)
		require.NoError(t, err)
		require.Equal(t, uint64(1), firstBlock)
		require.Equal(t, uint64(2), lastBlock)
		requireTxs(outputDir, originalTx+","+duplicateTx)
	})

	t.Run("duplicate-of-tx-before-snapshot", func(t *testing.T) {
		fsDir := t.TempDir()
		provider := newBlockStoreProvider(fsDir)
		originalStore, err := provider.Open("original")
		require.NoError(t, err)
		for _, block := range []*common.Block{genesisBlock, block1} {
			require.NoError(t, originalStore.AddBlock(block))
		}
		snapshotDir := t.TempDir()
		_, err = originalStore.ExportTxIds(snapshotDir, func() (hash.Hash, error) { return sha256.New(), nil })
		require.NoError(t, err)

		err = provider.ImportFromSnapshot("mychannel", snapshotDir, &blkstorage.SnapshotInfo{
			LastBlockNum:      block1.GetHeader().GetNumber(),
			LastBlockHash:     protoutil.BlockHeaderHash(block1.GetHeader()),
			PreviousBlockHash: block1.GetHeader().GetPreviousHash(),
		})
		require.NoError(t, err)
		blockStore, err := provider.Open("mychannel")
		require.NoError(t, err)
		require.NoError(t, blockStore.AddBlock(block2))
		provider.Close()

		outputDir := t.TempDir()
		firstBlock, lastBlock, err := IdentifyTxs(recordsPath, fsDir, ledger.GoLevelDB, outputDir)
		require.NoError(t, err)
		require.Equal(t, uint64(2), firstBlock)
		require.Equal(t, uint64(2), lastBlock)
		requireTxs(outputDir, duplicateTx)
	})
}

// The height of a record is only reached once its block, and then its transaction
// within that block, has been reached. A later block is past the height whatever
// its transaction count is.
func TestCloseAllBlockStoreHeightSufficient(t *testing.T) {
	testCases := map[string]struct {
		searchBlockLimit uint64
		searchTxLimit    uint64
		lastBlock        uint64
		lastTx           uint64
		availableBlock   uint64
		expected         bool
	}{
		"earlier-block-with-higher-tx-number": {
			searchBlockLimit: 5, searchTxLimit: 3, lastBlock: 10, lastTx: 0, availableBlock: 10, expected: true,
		},
		"earlier-block-with-lower-tx-number": {
			searchBlockLimit: 5, searchTxLimit: 0, lastBlock: 10, lastTx: 3, availableBlock: 10, expected: true,
		},
		"same-block-and-tx": {
			searchBlockLimit: 10, searchTxLimit: 3, lastBlock: 10, lastTx: 3, availableBlock: 10, expected: true,
		},
		"same-block-tx-not-reached": {
			searchBlockLimit: 10, searchTxLimit: 3, lastBlock: 10, lastTx: 2, availableBlock: 10, expected: false,
		},
		"later-block-with-lower-tx-number": {
			searchBlockLimit: 11, searchTxLimit: 0, lastBlock: 10, lastTx: 3, availableBlock: 10, expected: false,
		},
		"search-stopped-before-last-available-block": {
			searchBlockLimit: 5, searchTxLimit: 3, lastBlock: 5, lastTx: 3, availableBlock: 10, expected: true,
		},
	}

	for testName, testCase := range testCases {
		t.Run(testName, func(t *testing.T) {
			outputDir := t.TempDir()
			writer, err := jsonrw.NewJSONFileWriter(filepath.Join(outputDir, "txlist1.json"))
			require.NoError(t, err)
			require.NoError(t, writer.OpenObject())
			require.NoError(t, writer.AddField("txs", []any{}))

			m := compKeyMap{
				{namespace: "marbles", key: "marble1"}: {
					searchBlockLimit: testCase.searchBlockLimit,
					searchTxLimit:    testCase.searchTxLimit,
					writer:           writer,
				},
			}
			require.NoError(t, m.closeAll(testCase.lastBlock, testCase.lastTx, testCase.availableBlock))

			txList, err := jsonrw.OutputFileToString("txlist1.json", outputDir)
			require.NoError(t, err)
			require.JSONEq(t, fmt.Sprintf(`{"txs": [], "blockStoreHeightSufficient": %t}`, testCase.expected), txList)
		})
	}
}

func TestDecodeHashedNs(t *testing.T) {
	sampleUndecoded := "_lifecycle$$h_implicit_org_Org1MSP"
	sampleDecodedNs, sampleDecodedColl, err := decodeHashedNs(sampleUndecoded)
	require.NoError(t, err)
	require.Equal(t, "_lifecycle", sampleDecodedNs)
	require.Equal(t, "_implicit_org_Org1MSP", sampleDecodedColl)
}
