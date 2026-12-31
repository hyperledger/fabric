/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package tests

import (
	"fmt"
	"testing"

	protopeer "github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/stretchr/testify/require"
)

// merkleMaxDegree mirrors maxDegreeQueryReadsHashing in the query executor. A
// range query consumes maxDegree+1 results per leaf-level hash, and a level
// holds at most maxDegree hashes before it is rolled up into the next one.
const merkleMaxDegree = 50

// TestRangeQueryPhantomMerkleLevelGrowth covers a range query whose merkle tree,
// rebuilt over the committed results at validation time, grows one level taller
// than the summary the transaction recorded during simulation. Both cases go
// through the real simulator and CommitLegacy so the recorded RangeQueryInfo has
// the shape an ordinary client produces.
func TestRangeQueryPhantomMerkleLevelGrowth(t *testing.T) {
	env := newEnv(t)
	defer env.cleanup()
	env.initLedgerMgmt()

	// maxDegree+1 extra results complete one leaf-level hash more than the level
	// can hold, so the tree is rolled up while the iteration is still matching
	// the recorded entries one by one
	testRangeQueryPhantomMerkleLevelGrowth(t, env, "ledger1", merkleMaxDegree+1)

	// maxDegree extra results leave the roll-up to the final compaction in Done(),
	// the boundary case just below the one above
	testRangeQueryPhantomMerkleLevelGrowth(t, env, "ledger2", merkleMaxDegree)
}

func testRangeQueryPhantomMerkleLevelGrowth(t *testing.T, env *env, lgrID string, numExtraKeys int) {
	const (
		ns       = "ns"
		startKey = "key-00000"
		endKey   = "key-99999"
		// outside [startKey, endKey), so the write does not alter the scanned range
		markerKey = "marker"
	)
	testKey := func(i int) string { return fmt.Sprintf("key-%05d", i) }

	// a scan over this many results records exactly maxDegree leaf-level hashes,
	// which is the widest summary level 1 can hold
	numInitialKeys := merkleMaxDegree * (merkleMaxDegree + 1)

	l := env.createTestLedgerFromGenesisBlk(lgrID)

	// block-1 populates the queried range
	l.simulateDataTx("tx-populate", func(s *simulator) {
		for i := range numInitialKeys {
			s.setState(ns, testKey(i), fmt.Sprintf("value-%05d", i))
		}
	})
	l.cutBlockAndCommitLegacy()

	// simulate a range query that iterates to the end of the range. The recorded
	// RangeQueryInfo therefore carries ItrExhausted and the caller's own EndKey,
	// along with a level-1 merkle summary of maxDegree hashes.
	rangeQueryTx := l.simulateDataTx("tx-rangequery", func(s *simulator) {
		itr, err := s.GetStateRangeScanIterator(ns, startKey, endKey)
		require.NoError(t, err)
		defer itr.Close()
		numResults := 0
		for {
			res, err := itr.Next()
			require.NoError(t, err)
			if res == nil {
				break
			}
			numResults++
		}
		require.Equal(t, numInitialKeys, numResults)
		s.setState(ns, markerKey, "marker-value")
	})
	// hold the range query transaction back so it is not cut into the next block
	l.discardSimulation()

	// block-2 adds keys after the last key the scan saw but still inside the range
	l.simulateDataTx("tx-extra-keys", func(s *simulator) {
		for i := numInitialKeys; i < numInitialKeys+numExtraKeys; i++ {
			s.setState(ns, testKey(i), fmt.Sprintf("value-%05d", i))
		}
	})
	l.cutBlockAndCommitLegacy()

	// block-3 commits the range query transaction. Validation rebuilds the tree
	// over all the committed results, which no longer fits the recorded summary.
	l.submitHandCraftedTx(rangeQueryTx)
	l.cutBlockAndCommitLegacy()

	l.verifyTxValidationCode("tx-rangequery", protopeer.TxValidationCode_PHANTOM_READ_CONFLICT)
	l.verifyPubState(ns, markerKey, "")
}
