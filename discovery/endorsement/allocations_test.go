/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package endorsement

import (
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
)

// isolatedTestEnv names the test that a child process runs alone.
const isolatedTestEnv = "FABRIC_ISOLATED_TEST"

// MeasuresAllocations reruns the test in a child process and reports whether t is that child, which alone asserts
// allocation bounds: the counters are process-wide and include goroutines other tests leave running.
func MeasuresAllocations(t *testing.T) bool {
	t.Helper()
	if os.Getenv(isolatedTestEnv) == t.Name() {
		return true
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
	cmd.Env = append(os.Environ(), isolatedTestEnv+"="+t.Name())
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	return false
}

// SpentUnits returns the units charged to the work.
func SpentUnits(w *Work) uint64 { return w.budget.Spent() }
