/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package endorsement

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/stretchr/testify/require"
)

// A visit of a call allocates at most an eighth of the units it charges, like the rest of the work.
func TestCallChargesWhatItAllocates(t *testing.T) {
	names := make([]string, 2000000)
	for i := range names {
		names[i] = fmt.Sprintf("c%d", i)
	}
	for _, tc := range []struct {
		name  string
		names []string
	}{
		{name: "distinct names", names: names},
		{name: "repeated name", names: make([]string, 2000000)},
		{name: "no names"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := NewWork(RequestWorkLimit)
			call := &peer.ChaincodeCall{Name: "cc", CollectionNames: tc.names}
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			first, err := work.call("mychannel", call)
			require.NoError(t, err)
			again, err := work.call("mychannel", call)
			require.NoError(t, err)
			runtime.ReadMemStats(&after)
			require.Same(t, first, again)
			allocated := after.TotalAlloc - before.TotalAlloc
			require.LessOrEqual(t, allocated*8, work.budget.Spent(), "allocated %d bytes, spent %d units", allocated, work.budget.Spent())
		})
	}
}
