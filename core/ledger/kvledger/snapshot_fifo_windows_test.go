/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package kvledger

import "testing"

// replaceWithFIFOForTest is a no-op on windows, which has no FIFOs.
func replaceWithFIFOForTest(t *testing.T, path string) {
	t.Skip("windows has no FIFOs")
}
