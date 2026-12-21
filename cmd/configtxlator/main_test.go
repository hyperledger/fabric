/*
Copyright the Hyperledger Fabric contributors. All rights reserved.

SPDX-License-Identifier: Apache-2.0
*/

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestComputeUpdateRequiresInputs(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config.pb")
	require.NoError(t, os.WriteFile(config, nil, 0o600))
	output := filepath.Join(dir, "update.pb")

	tests := []struct {
		name        string
		args        []string
		expectedErr string
	}{
		{
			name:        "missing original",
			args:        []string{"compute_update", "--channel_id", "testchan", "--updated", config, "--output", output},
			expectedErr: "required flag --original not provided",
		},
		{
			name:        "missing updated",
			args:        []string{"compute_update", "--channel_id", "testchan", "--original", config, "--output", output},
			expectedErr: "required flag --updated not provided",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := app.Parse(tt.args)
			require.EqualError(t, err, tt.expectedErr)
		})
	}
}
