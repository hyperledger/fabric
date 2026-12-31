//go:build !windows

/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package kvledger

import (
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// replaceWithFIFOForTest replaces the file at path with a FIFO.
func replaceWithFIFOForTest(t *testing.T, path string) {
	require.NoError(t, os.Remove(path))
	require.NoError(t, syscall.Mkfifo(path, 0o600))
}
