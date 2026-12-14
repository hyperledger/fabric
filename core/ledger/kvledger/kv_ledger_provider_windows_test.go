//go:build windows

/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package kvledger

import (
	"testing"

	"github.com/hyperledger/fabric/core/ledger/kvledger/msgs"
	"github.com/hyperledger/fabric/core/ledger/mock"
	"github.com/stretchr/testify/require"
)

// TestPersistedDeviceNameLedgerIDIsSkipped covers the Windows half of
// validatePersistedLedgerID on the paths that reach the per-ledger stores. Win32
// resolves "con" to the console device in every dir, so the stores of such a
// record can neither be created, opened nor dropped here, and the
// __preResetHeight of such an ID must not be read either. An earlier release
// could leave the record behind: the UNDER_CONSTRUCTION record is written before
// the stores are created, so an import that failed on the name kept it.
func TestPersistedDeviceNameLedgerIDIsSkipped(t *testing.T) {
	conf := testConfig(t)
	provider := testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})

	ledgerID := "con"
	require.NoError(
		t,
		provider.idStore.createLedgerID(ledgerID, &msgs.LedgerMetadata{
			Status: msgs.Status_ACTIVE,
		}),
	)
	provider.Close()

	provider = testutilNewProvider(conf, t, &mock.DeployedChaincodeInfoProvider{})
	defer provider.Close()

	// the peer hands List() to LoadPreResetHeight before it opens any ledger
	ledgerIDs, err := provider.List()
	require.NoError(t, err)
	require.Empty(t, ledgerIDs)
	preResetHeights, err := LoadPreResetHeight(conf.RootFSPath, ledgerIDs)
	require.NoError(t, err)
	require.Empty(t, preResetHeights)

	// peer initialization logs this error and continues with the next ledger
	_, err = provider.Open(ledgerID)
	require.EqualError(t, err, `cannot open ledger "con": ledger ID "con" is a reserved device name on Windows`)
}
