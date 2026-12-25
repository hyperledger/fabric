/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package statecouchdb

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/hyperledger/fabric-lib-go/common/metrics/disabled"
	"github.com/hyperledger/fabric/core/ledger"
	"github.com/hyperledger/fabric/core/ledger/internal/version"
	"github.com/stretchr/testify/require"
)

// A failure to record the savepoint must not let postCommitProcessing return
// while the goroutine that updates the cache is still running.
func TestPostCommitProcessingWaitsForCacheUpdateOnSavepointError(t *testing.T) {
	// a server that rejects every request makes recordSavepoint fail
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"bad_request","reason":"savepoint rejected"}`))
	}))
	defer server.Close()

	vdb := &VersionedDB{
		chainName: "testchannel",
		cache:     newCache(32, nil),
		metadataDB: &couchDatabase{
			couchInstance: &couchInstance{
				conf:   &ledger.CouchDBConfig{Address: strings.TrimPrefix(server.URL, "http://")},
				client: server.Client(),
				stats:  newStats(&disabled.Provider{}),
			},
			dbName: "testchannel_",
		},
	}

	// enough entries that the cache update is still running when recordSavepoint fails
	kvs := cacheKVs{}
	for i := range 100000 {
		key := "key" + strconv.Itoa(i)
		require.NoError(t, vdb.cache.putState(vdb.chainName, "ns", key, &CacheValue{Value: []byte("old")}))
		kvs[key] = &CacheValue{Value: []byte("new")}
	}
	committers := []*committer{{namespace: "ns", cacheEnabled: true, cacheKVs: kvs}}

	err := vdb.postCommitProcessing(committers, []string{"ns"}, version.NewHeight(1, 1))
	require.ErrorContains(t, err, "savepoint rejected")

	stale := 0
	for key := range kvs {
		cv, err := vdb.cache.getState(vdb.chainName, "ns", key)
		require.NoError(t, err)
		require.NotNil(t, cv)
		if string(cv.GetValue()) != "new" {
			stale++
		}
	}
	require.Zero(t, stale, "cache update had not finished when postCommitProcessing returned")
}
