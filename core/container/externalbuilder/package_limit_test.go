/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package externalbuilder_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/hyperledger/fabric/core/chaincode/persistence"
	"github.com/hyperledger/fabric/core/common/ccprovider"
	"github.com/hyperledger/fabric/core/container/externalbuilder"
	"github.com/hyperledger/fabric/internal/peer/lifecycle/chaincode"
	"github.com/hyperledger/fabric/internal/peer/packaging"
	"github.com/stretchr/testify/require"
)

// Node and Java packagers write no directory headers, so extraction creates more
// than the stream holds; install must still accept exactly what Untar extracts.
func TestInstallAcceptsWhatUntarExtracts(t *testing.T) {
	tests := []struct {
		name   string
		ccType string
		src    func(t *testing.T) string
	}{
		{
			name:   "java, layout of the fabric-samples java chaincode",
			ccType: "java",
			src: func(t *testing.T) string {
				dir := t.TempDir()
				for _, file := range []string{
					"build.gradle",
					"settings.gradle",
					"src/main/java/org/hyperledger/fabric/samples/assettransfer/Asset.java",
					"src/main/java/org/hyperledger/fabric/samples/assettransfer/AssetTransfer.java",
					"src/test/java/org/hyperledger/fabric/samples/assettransfer/AssetTransferTest.java",
				} {
					require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(file)), 0o700))
					require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte("// "+file+"\n"), 0o600))
				}
				return dir
			},
		},
		{
			name:   "node, one file per directory",
			ccType: "node",
			src: func(t *testing.T) string {
				dir := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"cc","version":"1.0.0","main":"index.js"}`), 0o600))
				for i := range 2000 {
					module := filepath.Join(dir, "lib", fmt.Sprintf("m%04d", i))
					require.NoError(t, os.MkdirAll(module, 0o700))
					require.NoError(t, os.WriteFile(filepath.Join(module, "index.js"), []byte("module.exports = {};\n"), 0o600))
				}
				return dir
			},
		},
	}

	parser := persistence.ChaincodePackageParser{MetadataProvider: ccprovider.PersistenceAdapter(ccprovider.MetadataAsTarEntries)}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := tt.src(t)
			filler := filepath.Join(src, "filler.bin")
			setFileSize(t, filler, 0)
			code := codePackage(t, packageChaincode(t, tt.ccType, src))
			// The largest filler each limit allows. The empty filler already costs 4 KiB,
			// and the stream pads data to 512 bytes.
			byCost := persistence.MaxDecompressedPackageSize - extractionCost(t, code) + 4096
			byStream := (persistence.MaxDecompressedPackageSize - streamSize(t, code)) / 512 * 512
			// Implied directories make extraction, not the stream, the binding limit.
			require.Less(t, byCost, byStream)

			for _, size := range []int64{byCost, byCost + 1} {
				setFileSize(t, filler, size)
				pkg := packageChaincode(t, tt.ccType, src)

				_, installErr := parser.Parse(pkg)
				untarErr := externalbuilder.Untar(bytes.NewReader(codePackage(t, pkg)), t.TempDir())
				require.Equal(t, size <= byCost, installErr == nil, "filler %d: install error %v", size, installErr)
				require.Equal(t, size <= byCost, untarErr == nil, "filler %d: untar error %v", size, untarErr)
			}
		})
	}
}

func packageChaincode(t *testing.T, ccType, src string) []byte {
	out := filepath.Join(t.TempDir(), "cc.tar.gz")
	packager := &chaincode.Packager{
		Input:            &chaincode.PackageInput{OutputFile: out, Path: src, Type: ccType, Label: "cc"},
		PlatformRegistry: packaging.NewRegistry(packaging.SupportedPlatforms...),
		Writer:           &persistence.FilesystemIO{},
	}
	require.NoError(t, packager.Package())
	pkg, err := os.ReadFile(out)
	require.NoError(t, err)
	return pkg
}

func codePackage(t *testing.T, pkg []byte) []byte {
	_, code, err := persistence.ParseChaincodePackage(pkg)
	require.NoError(t, err)
	return code
}

// extractionCost is what extracting code allocates: each file's size rounded up
// to 4 KiB (at least 4 KiB), and 4 KiB per directory, explicit or implied.
func extractionCost(t *testing.T, code []byte) int64 {
	gr, err := gzip.NewReader(bytes.NewReader(code))
	require.NoError(t, err)
	tr := tar.NewReader(gr)
	dirs := map[string]bool{}
	addDirs := func(dir string) {
		for ; dir != "." && dir != "/" && !dirs[dir]; dir = path.Dir(dir) {
			dirs[dir] = true
		}
	}
	var cost int64
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return cost + 4096*int64(len(dirs))
		}
		require.NoError(t, err)
		switch header.Typeflag {
		case tar.TypeDir:
			addDirs(path.Clean(header.Name))
		case tar.TypeReg:
			cost += max(4096, (header.Size+4095)/4096*4096)
			addDirs(path.Dir(path.Clean(header.Name)))
		}
	}
}

// streamSize is the decompressed size of code, as the limits read it.
func streamSize(t *testing.T, code []byte) int64 {
	gr, err := gzip.NewReader(bytes.NewReader(code))
	require.NoError(t, err)
	n, err := io.Copy(io.Discard, gr)
	require.NoError(t, err)
	return n
}

func setFileSize(t *testing.T, file string, size int64) {
	f, err := os.Create(file)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(size))
	require.NoError(t, f.Close())
}

// Packagers that join names with filepath on Windows write "\" separators;
// install must keep accepting such packages, and Untar must extract them.
func TestInstallAndUntarAcceptBackslashNames(t *testing.T) {
	files := map[string]string{`src\go.mod`: "module cc\n", `src\cmd\main.go`: "package main\n"}
	var code bytes.Buffer
	gw := gzip.NewWriter(&code)
	tw := tar.NewWriter(gw)
	for _, name := range []string{`src\go.mod`, `src\cmd\main.go`} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(files[name]))}))
		_, err := tw.Write([]byte(files[name]))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gw.Close())

	var pkg bytes.Buffer
	gw = gzip.NewWriter(&pkg)
	tw = tar.NewWriter(gw)
	metadata := []byte(`{"type":"golang","path":"cc","label":"cc"}`)
	for _, e := range []struct {
		name string
		data []byte
	}{{"metadata.json", metadata}, {"code.tar.gz", code.Bytes()}} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: e.name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(e.data))}))
		_, err := tw.Write(e.data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gw.Close())

	parser := persistence.ChaincodePackageParser{MetadataProvider: ccprovider.PersistenceAdapter(ccprovider.MetadataAsTarEntries)}
	_, err := parser.Parse(pkg.Bytes())
	require.NoError(t, err)

	dst := t.TempDir()
	require.NoError(t, externalbuilder.Untar(bytes.NewReader(code.Bytes()), dst))
	for name, content := range files {
		// filepath.Join splits on "\" only where the platform does.
		got, err := os.ReadFile(filepath.Join(dst, name))
		require.NoError(t, err)
		require.Equal(t, content, string(got))
	}
}
