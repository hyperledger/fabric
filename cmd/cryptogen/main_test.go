/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/
package main

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

func TestDefaultConfigParsing(t *testing.T) {
	config := &Config{}
	err := yaml.Unmarshal([]byte(defaultConfig), &config)
	require.NoError(t, err)
}

func TestGenerateOnlyMLDSA(t *testing.T) {
	const alg = "mldsa65"
	newSpec := func(name string) OrgSpec {
		return OrgSpec{
			Name:   name,
			Domain: name + ".example.com",
			CA:     NodeSpec{PublicKeyAlgorithm: alg},
			Template: NodeTemplate{
				Count:              1,
				PublicKeyAlgorithm: alg,
			},
			Users: UsersSpec{Count: 1, PublicKeyAlgorithm: alg},
		}
	}

	for name, gen := range map[string]func(string, OrgSpec){
		"peer":    generatePeerOrg,
		"orderer": generateOrdererOrg,
	} {
		for _, nodeOUs := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s nodeOUs=%t", name, nodeOUs), func(t *testing.T) {
				dir := t.TempDir()
				spec := newSpec(name)
				spec.EnableNodeOUs = nodeOUs
				require.NoError(t, renderOrgSpec(&spec, name))
				gen(dir, spec)

				certs := 0
				err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
					if err != nil || d.IsDir() {
						return err
					}
					raw, err := os.ReadFile(path)
					if err != nil {
						return err
					}
					block, _ := pem.Decode(raw)
					if block == nil || block.Type != "CERTIFICATE" {
						return nil
					}
					cert, err := x509.ParseCertificate(block.Bytes)
					if err != nil {
						return err
					}
					certs++
					require.Equal(t, x509.MLDSA, cert.PublicKeyAlgorithm, path)
					require.Equal(t, x509.MLDSA65, cert.SignatureAlgorithm, path)
					return nil
				})
				require.NoError(t, err)
				require.NotZero(t, certs)
			})
		}
	}
}
