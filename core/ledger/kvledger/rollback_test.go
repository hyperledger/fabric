/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package kvledger

import (
	"fmt"
	"testing"

	"github.com/hyperledger/fabric/common/ledger/testutil"
	"github.com/hyperledger/fabric/common/util"
	"github.com/hyperledger/fabric/core/ledger"
	"github.com/hyperledger/fabric/core/ledger/kvledger/msgs"
	"github.com/hyperledger/fabric/core/ledger/mock"
	"github.com/stretchr/testify/require"
)

func TestRollbackKVLedgerByLedgerStatus(t *testing.T) {
	for _, tc := range []struct {
		status msgs.Status
		err    string
	}{
		{status: msgs.Status_ACTIVE},
		{status: msgs.Status_INACTIVE},
		{status: msgs.Status_UNDER_CONSTRUCTION, err: "cannot rollback ledger [testLedger], ledger status is [UNDER_CONSTRUCTION]"},
		{status: msgs.Status_UNDER_DELETION, err: "cannot rollback ledger [testLedger], ledger status is [UNDER_DELETION]"},
	} {
		t.Run(tc.status.String(), func(t *testing.T) {
			conf := testConfig(t)
			provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
			bg, gb := testutil.NewBlockGenerator(t, "testLedger", false)
			lgr, err := provider.CreateFromGenesisBlock(gb)
			require.NoError(t, err)
			for i := range 5 {
				sim, err := lgr.NewTxSimulator(util.GenerateUUID())
				require.NoError(t, err)
				require.NoError(t, sim.SetState("ns", fmt.Sprintf("key%d", i), []byte("value")))
				sim.Done()
				res, err := sim.GetTxSimulationResults()
				require.NoError(t, err)
				pubBytes, err := res.GetPubSimulationBytes()
				require.NoError(t, err)
				require.NoError(t, lgr.CommitLegacy(&ledger.BlockAndPvtData{Block: bg.NextBlock([][]byte{pubBytes})}, &ledger.CommitOptions{}))
			}
			lgr.Close()
			provider.Close()

			idStore, err := openIDStore(LedgerProviderPath(conf.RootFSPath), ledger.GoLevelDB)
			require.NoError(t, err)
			require.NoError(t, idStore.updateLedgerStatus("testLedger", tc.status))
			idStore.db.Close()
			before := LedgerDataDigest(t, conf.RootFSPath)

			err = RollbackKVLedger(conf.RootFSPath, "testLedger", 2, ledger.GoLevelDB)
			if tc.err != "" {
				require.EqualError(t, err, tc.err)
				require.Equal(t, before, LedgerDataDigest(t, conf.RootFSPath))
				return
			}
			require.NoError(t, err)
			require.NotEqual(t, before, LedgerDataDigest(t, conf.RootFSPath))

			if tc.status == msgs.Status_INACTIVE {
				require.NoError(t, ResumeChannel(conf.RootFSPath, ledger.GoLevelDB, "testLedger"))
			}
			provider = testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
			defer provider.Close()
			lgr, err = provider.Open("testLedger")
			require.NoError(t, err)
			defer lgr.Close()
			bcInfo, err := lgr.GetBlockchainInfo()
			require.NoError(t, err)
			require.EqualValues(t, 3, bcInfo.GetHeight())
		})
	}
}
