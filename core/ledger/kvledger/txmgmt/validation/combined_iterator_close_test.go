/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package validation

import (
	"errors"
	"testing"

	"github.com/hyperledger/fabric/core/ledger/kvledger/txmgmt/statedb"
	"github.com/stretchr/testify/require"
)

type failingIterator struct {
	closed bool
}

func (itr *failingIterator) Next() (*statedb.VersionedKV, error) {
	return nil, errors.New("next failed")
}

func (itr *failingIterator) Close() {
	itr.closed = true
}

type failingIteratorDB struct {
	statedb.VersionedDB
	itr *failingIterator
}

func (db *failingIteratorDB) GetStateRangeScanIterator(namespace, startKey, endKey string) (statedb.ResultsIterator, error) {
	return db.itr, nil
}

func TestCombinedIteratorClosesDBIteratorOnPrimingError(t *testing.T) {
	db := &failingIteratorDB{itr: &failingIterator{}}

	itr, err := newCombinedIterator(db, statedb.NewUpdateBatch(), "ns", "key1", "key2", false)
	require.EqualError(t, err, "next failed")
	require.Nil(t, itr)
	require.True(t, db.itr.closed, "db iterator was not closed")
}
