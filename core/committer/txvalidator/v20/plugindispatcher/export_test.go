/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package plugindispatcher

// PendingInvalidTxChannels returns the number of channels with remembered invalid-transaction signals
func PendingInvalidTxChannels(pv *PluginValidator) int {
	pv.Lock()
	defer pv.Unlock()
	return len(pv.pendingInvalidTxs)
}
