/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/
package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

const cryptogenArgsEnv = "CRYPTOGEN_TEST_ARGS"

// TestMain runs the cryptogen CLI instead of the tests when re-executed by
// runCryptogen, so that tests can observe its exit status and output.
func TestMain(m *testing.M) {
	if args := os.Getenv(cryptogenArgsEnv); args != "" {
		if err := json.Unmarshal([]byte(args), &os.Args); err != nil {
			panic(err)
		}
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runCryptogen(t *testing.T, args ...string) (string, int) {
	encoded, err := json.Marshal(append([]string{"cryptogen"}, args...))
	require.NoError(t, err)
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), cryptogenArgsEnv+"="+string(encoded))
	out, err := cmd.CombinedOutput()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return string(out), exitErr.ExitCode()
	}
	require.NoError(t, err)
	return string(out), 0
}

func TestDefaultConfigParsing(t *testing.T) {
	config := &Config{}
	err := yaml.Unmarshal([]byte(defaultConfig), &config)
	require.NoError(t, err)
}

func TestExtendWithoutCAKey(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "crypto-config.yaml")
	require.NoError(t, os.WriteFile(config, []byte(`
PeerOrgs:
  - Name: Org1
    Domain: org1.example.com
    Template:
      Count: 1
`), 0o600))
	output := filepath.Join(dir, "crypto-config")

	out, code := runCryptogen(t, "generate", "--config="+config, "--output="+output)
	require.Equal(t, 0, code, out)

	caDir := filepath.Join(output, "peerOrganizations", "org1.example.com", "ca")
	require.NoError(t, os.Remove(filepath.Join(caDir, "priv_sk")))

	out, code = runCryptogen(t, "extend", "--config="+config, "--input="+output)
	require.Equal(t, 1, code, out)
	require.Contains(t, out, "Error loading CAs for org org1.example.com:\nno CA private key found in "+caDir)
}

func TestGenerateRejectsNamesThatEscapeOutput(t *testing.T) {
	tests := []struct {
		name     string
		org2     string
		expected string
	}{
		{
			name: "domain",
			org2: `
  - Name: Org2
    Domain: ../escaped
`,
			expected: "Error processing peer configuration: invalid domain '../escaped': must not contain path separators or be '..'",
		},
		{
			name: "common name",
			org2: `
  - Name: Org2
    Domain: org2.example.com
    Specs:
      - Hostname: peer0
        CommonName: ../../../escaped
`,
			expected: "Error processing peer configuration: invalid common name '../../../escaped': must not contain path separators or be '..'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			config := filepath.Join(dir, "crypto-config.yaml")
			require.NoError(t, os.WriteFile(config, []byte(`
PeerOrgs:
  - Name: Org1
    Domain: org1.example.com
    Template:
      Count: 1
`+tt.org2), 0o600))
			output := filepath.Join(dir, "work", "crypto-config")

			out, code := runCryptogen(t, "generate", "--config="+config, "--output="+output)
			require.Equal(t, 255, code, out)
			require.Contains(t, out, tt.expected)
			require.NoDirExists(t, filepath.Join(dir, "work"), "nothing is written for any organization")
		})
	}
}
