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

const org1 = `
  - Name: Org1
    Domain: org1.example.com
    Template:
      Count: 1
`

const ordererOrg = `
  - Name: Orderer
    Domain: example.com
    Specs:
      - Hostname: orderer
`

func writeConfig(t *testing.T, dir, peerOrgs, ordererOrgs string) string {
	body := "PeerOrgs:\n" + peerOrgs
	if ordererOrgs != "" {
		body += "OrdererOrgs:\n" + ordererOrgs
	}
	config := filepath.Join(dir, "crypto-config.yaml")
	require.NoError(t, os.WriteFile(config, []byte(body), 0o600))
	return config
}

func TestExtendWithUnusableCA(t *testing.T) {
	peerCA := filepath.Join("peerOrganizations", "org1.example.com", "ca")
	peerTLSCA := filepath.Join("peerOrganizations", "org1.example.com", "tlsca")
	ordererCA := filepath.Join("ordererOrganizations", "example.com", "ca")
	removeKey := func(t *testing.T, caDir string) { require.NoError(t, os.Remove(filepath.Join(caDir, "priv_sk"))) }
	tests := []struct {
		name     string
		org      string
		caDir    string
		breakCA  func(t *testing.T, caDir string)
		expected string
	}{
		{"missing key", "org1.example.com", peerCA, removeKey, "no CA private key found in "},
		{"malformed key", "org1.example.com", peerCA, func(t *testing.T, caDir string) {
			require.NoError(t, os.WriteFile(filepath.Join(caDir, "priv_sk"), []byte("not a key"), 0o600))
		}, "could not load CA private key from "},
		{"missing certificate", "org1.example.com", peerCA, func(t *testing.T, caDir string) {
			certs, err := filepath.Glob(filepath.Join(caDir, "*.pem"))
			require.NoError(t, err)
			require.NotEmpty(t, certs)
			for _, cert := range certs {
				require.NoError(t, os.Remove(cert))
			}
		}, "no CA certificate found in "},
		{"malformed certificate", "org1.example.com", peerCA, func(t *testing.T, caDir string) {
			certs, err := filepath.Glob(filepath.Join(caDir, "*.pem"))
			require.NoError(t, err)
			require.Len(t, certs, 1)
			require.NoError(t, os.WriteFile(certs[0], []byte("not a certificate"), 0o600))
		}, "could not load CA certificate from "},
		{"missing TLS CA key", "org1.example.com", peerTLSCA, removeKey, "no CA private key found in "},
		{"orderer org missing key", "example.com", ordererCA, removeKey, "no CA private key found in "},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			config := writeConfig(t, dir, org1, ordererOrg)
			output := filepath.Join(dir, "crypto-config")
			out, code := runCryptogen(t, "generate", "--config="+config, "--output="+output)
			require.Equal(t, 0, code, out)

			caDir := filepath.Join(output, tt.caDir)
			tt.breakCA(t, caDir)

			out, code = runCryptogen(t, "extend", "--config="+config, "--input="+output)
			require.NotZero(t, code, out)
			require.Contains(t, out, "Error loading CAs for org "+tt.org+":\n"+tt.expected+caDir)
		})
	}
}

// The separator payloads resolve outside --output if joined unchecked; the
// other names are not a directory of their own under it.
func TestNamesThatEscapeOutputAreRejected(t *testing.T) {
	const reason = "': must not contain path separators or consist only of dots and spaces"
	tests := []struct {
		name       string
		peerOrg    string
		ordererOrg string
		expected   string
	}{
		{
			name:     "domain",
			peerOrg:  "  - Name: Org2\n    Domain: ../../escaped\n",
			expected: "Error processing peer configuration: invalid domain '../../escaped" + reason,
		},
		{
			name:     "domain is the parent directory",
			peerOrg:  "  - Name: Org2\n    Domain: ..\n",
			expected: "Error processing peer configuration: invalid domain '.." + reason,
		},
		{
			name:     "domain with backslashes",
			peerOrg:  "  - Name: Org2\n    Domain: '..\\..\\escaped'\n",
			expected: `Error processing peer configuration: invalid domain '..\..\escaped` + reason,
		},
		{
			name:     "domain with a trailing space",
			peerOrg:  "  - Name: Org2\n    Domain: '.. '\n",
			expected: "Error processing peer configuration: invalid domain '.. " + reason,
		},
		{
			name:     "node common name",
			peerOrg:  "  - Name: Org2\n    Domain: org2.example.com\n    Specs:\n      - Hostname: peer0\n        CommonName: ../../../../escaped\n",
			expected: "Error processing peer configuration: invalid common name '../../../../escaped" + reason,
		},
		{
			name:     "template common name",
			peerOrg:  "  - Name: Org2\n    Domain: org2.example.com\n    Template:\n      Count: 1\n      Hostname: ../../../../escaped\n",
			expected: "Error processing peer configuration: invalid common name '../../../../escaped.org2.example.com" + reason,
		},
		{
			name:     "CA common name",
			peerOrg:  "  - Name: Org2\n    Domain: org2.example.com\n    CA:\n      CommonName: ../../../../escaped\n",
			expected: "Error processing peer configuration: invalid common name '../../../../escaped" + reason,
		},
		{
			name:       "orderer domain",
			ordererOrg: "  - Name: Orderer\n    Domain: ../../escaped\n",
			expected:   "Error processing orderer configuration: invalid domain '../../escaped" + reason,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Run("generate", func(t *testing.T) {
				dir := t.TempDir()
				config := writeConfig(t, dir, org1+tt.peerOrg, tt.ordererOrg)
				output := filepath.Join(dir, "work", "crypto-config")

				out, code := runCryptogen(t, "generate", "--config="+config, "--output="+output)
				require.NotZero(t, code, out)
				require.Contains(t, out, tt.expected)
				require.NoDirExists(t, filepath.Join(dir, "work"), "nothing is written for any organization")
			})

			t.Run("extend", func(t *testing.T) {
				dir := t.TempDir()
				output := filepath.Join(dir, "work", "crypto-config")
				out, code := runCryptogen(t, "generate", "--config="+writeConfig(t, dir, org1, ""), "--output="+output)
				require.Equal(t, 0, code, out)

				config := writeConfig(t, dir, org1+tt.peerOrg, tt.ordererOrg)
				out, code = runCryptogen(t, "extend", "--config="+config, "--input="+output)
				require.NotZero(t, code, out)
				require.Contains(t, out, tt.expected)
				entries, err := os.ReadDir(filepath.Join(dir, "work"))
				require.NoError(t, err)
				require.Len(t, entries, 1, "nothing is written outside the output directory")
			})
		})
	}
}
