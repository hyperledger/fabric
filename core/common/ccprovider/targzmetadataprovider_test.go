/*
Copyright State Street Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package ccprovider

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hyperledger/fabric/core/chaincode/persistence"
	"github.com/stretchr/testify/require"
)

type tarEntry struct {
	name    string
	content []byte
}

func getCodePackage(code []byte, entries []tarEntry) []byte {
	codePackage := bytes.NewBuffer(nil)
	gw := gzip.NewWriter(codePackage)
	tw := tar.NewWriter(gw)

	var zeroTime time.Time
	for _, e := range entries {
		tw.WriteHeader(&tar.Header{Name: e.name, Size: int64(len(e.content)), ModTime: zeroTime, AccessTime: zeroTime, ChangeTime: zeroTime})
		tw.Write(e.content)
	}

	tw.WriteHeader(&tar.Header{Name: "fake-path", Size: int64(len(code)), ModTime: zeroTime, AccessTime: zeroTime, ChangeTime: zeroTime})
	tw.Write(code)

	tw.Close()
	gw.Close()

	return codePackage.Bytes()
}

func getNumEntries(tarbytes []byte) (int, error) {
	b := bytes.NewReader(tarbytes)
	tr := tar.NewReader(b)

	count := 0
	// For each file in the code package tar,
	// add it to the statedb artifact tar if it has "statedb" in the path
	for {
		_, err := tr.Next()
		if err == io.EOF {
			// We only get here if there are no more entries to scan
			break
		}

		if err != nil {
			return -1, err
		}

		count = count + 1
	}

	return count, nil
}

func TestNoMetadata(t *testing.T) {
	entries := []tarEntry{{"path/to/a/file", []byte("somdata")}}
	cds := getCodePackage([]byte("cc code"), entries)
	metadata, err := MetadataAsTarEntries(cds)
	require.NoError(t, err)
	require.NotNil(t, metadata)
	count, err := getNumEntries(metadata)
	require.NoError(t, err)
	require.Equal(t, 0, count)
}

func TestMetadata(t *testing.T) {
	entries := []tarEntry{{"path/to/a/file", []byte("somdata")}, {ccPackageStatedbDir + "/m1", []byte("m1data")}, {ccPackageStatedbDir + "/m2", []byte("m2data")}}
	cds := getCodePackage([]byte("cc code"), entries)
	metadata, err := MetadataAsTarEntries(cds)
	require.NoError(t, err)
	require.NotNil(t, metadata)
	count, err := getNumEntries(metadata)
	require.NoError(t, err)
	require.Equal(t, 2, count)
}

// A statedb entry whose decompressed size exceeds the cap must be rejected
// before its contents are copied into the artifacts buffer.
func TestMetadataEntryExceedingDecompressionLimit(t *testing.T) {
	entries := []tarEntry{{ccPackageStatedbDir + "/m1", make([]byte, persistence.MaxDecompressedPackageSize+1)}}
	cds := getCodePackage([]byte("cc code"), entries)
	_, err := MetadataAsTarEntries(cds)
	require.ErrorContains(t, err, "exceeds the maximum decompressed size")
}

// Every entry that carries data counts against the cap, including sparse
// entries, which declare more bytes than the stream holds.
func TestEntrySizesAgainstDecompressionLimit(t *testing.T) {
	const limit = persistence.MaxDecompressedPackageSize
	tests := []struct {
		name    string
		entries [][]byte
	}{
		{
			name:    "sparse entry over the limit",
			entries: [][]byte{sparseEntry(t, "src/big", limit+1)},
		},
		{
			name:    "two sparse entries that fit alone but not together",
			entries: [][]byte{sparseEntry(t, "src/a", limit/2+1), sparseEntry(t, "src/b", limit/2)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := MetadataAsTarEntries(tarGz(t, tt.entries...))
			require.EqualError(t, err, "code package exceeds the maximum decompressed size")
		})
	}
}

// Header-only entries carry no data, so their declared size is not charged;
// this held before entry sizes were charged and must keep holding.
func TestHeaderOnlyEntrySizeNotCharged(t *testing.T) {
	const limit = persistence.MaxDecompressedPackageSize
	// 4 KiB for "src" and the data of "src/a" fill the limit exactly.
	_, err := MetadataAsTarEntries(tarGz(t, headerBlock(t, "src", tar.TypeDir, limit+1), sparseEntry(t, "src/a", limit-4096)))
	require.NoError(t, err)
}

// Each created entry costs at least 4 KiB on disk, so the cap allows 65,536
// empty directories, however small their headers are in the stream.
func TestCreatedEntriesAgainstDecompressionLimit(t *testing.T) {
	const maxEntries = persistence.MaxDecompressedPackageSize / 4096
	block := headerBlock(t, "d000000", tar.TypeDir, 0)
	for _, n := range []int{maxEntries, maxEntries + 1} {
		entries := make([][]byte, n)
		for i := range entries {
			entries[i] = renamed(block, fmt.Sprintf("d%06d", i))
		}
		_, err := MetadataAsTarEntries(tarGz(t, entries...))
		if n <= maxEntries {
			require.NoErrorf(t, err, "%d directories", n)
		} else {
			require.EqualErrorf(t, err, "code package exceeds the maximum decompressed size", "%d directories", n)
		}
	}
}

// An entry name longer than PATH_MAX cannot be extracted, and walking its
// components must not cost the scan time out of proportion to the archive.
func TestEntryNameLongerThanPathMax(t *testing.T) {
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	name := strings.Repeat("a/", 100000)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o700}))
	require.NoError(t, tw.Flush())

	_, err := MetadataAsTarEntries(tarGz(t, raw.Bytes()))
	require.EqualError(t, err, "code package entry name of 200000 bytes exceeds the maximum of 4096")
}

// Windows extracts "\" as a separator, so each component of a backslash name
// is charged as a directory on every platform.
func TestBackslashComponentsAgainstDecompressionLimit(t *testing.T) {
	const depth = 49 // fits a USTAR name field
	dirs := headerBlock(t, strings.Repeat(`d\`, depth-1)+"d", tar.TypeDir, 0)
	for _, tt := range []struct {
		size int64
		fits bool
	}{
		{persistence.MaxDecompressedPackageSize - depth*4096, true},
		{persistence.MaxDecompressedPackageSize - depth*4096 + 1, false},
	} {
		_, err := MetadataAsTarEntries(tarGz(t, dirs, sparseEntry(t, "f", tt.size)))
		if tt.fits {
			require.NoError(t, err)
		} else {
			require.EqualError(t, err, "code package exceeds the maximum decompressed size")
		}
	}
}

// Off Windows "x/dN" and "x\dN" are different directories, so treating "\" as
// "/" must not charge them once.
func TestSeparatorVariantsChargedSeparately(t *testing.T) {
	const pairs = 40000
	slash := headerBlock(t, "x/d00000", tar.TypeDir, 0)
	backslash := headerBlock(t, `x\d00000`, tar.TypeDir, 0)
	entries := make([][]byte, 0, 2*pairs)
	for i := range pairs {
		entries = append(entries, renamed(slash, fmt.Sprintf("x/d%05d", i)), renamed(backslash, fmt.Sprintf(`x\d%05d`, i)))
	}
	_, err := MetadataAsTarEntries(tarGz(t, entries...))
	require.EqualError(t, err, "code package exceeds the maximum decompressed size")
}

// Off Windows "dN\" is a directory of its own next to "dN".
func TestTrailingBackslashChargedSeparately(t *testing.T) {
	const pairs = 40000
	plain := headerBlock(t, "d00000", tar.TypeDir, 0)
	trailing := headerBlock(t, `d00000\`, tar.TypeDir, 0)
	entries := make([][]byte, 0, 2*pairs)
	for i := range pairs {
		entries = append(entries, renamed(plain, fmt.Sprintf("d%05d", i)), renamed(trailing, fmt.Sprintf(`d%05d\`, i)))
	}
	_, err := MetadataAsTarEntries(tarGz(t, entries...))
	require.EqualError(t, err, "code package exceeds the maximum decompressed size")
}

// sparseEntry returns the tar blocks of a PAX sparse file of the given size
// made only of holes; archive/tar reads such files but cannot write them.
func sparseEntry(t *testing.T, name string, size int64) []byte {
	var records strings.Builder
	for _, kv := range [][2]string{
		{"GNU.sparse.major", "0"},
		{"GNU.sparse.minor", "1"},
		{"GNU.sparse.size", strconv.FormatInt(size, 10)},
		{"GNU.sparse.numblocks", "1"},
		{"GNU.sparse.map", "0,0"},
	} {
		record := " " + kv[0] + "=" + kv[1] + "\n"
		n := len(record) + 1
		for len(strconv.Itoa(n))+len(record) != n {
			n = len(strconv.Itoa(n)) + len(record)
		}
		records.WriteString(strconv.Itoa(n) + record)
	}

	var raw bytes.Buffer
	raw.Write(headerBlock(t, "PaxHeaders/"+name, tar.TypeXHeader, int64(records.Len())))
	raw.WriteString(records.String())
	raw.Write(make([]byte, (512-records.Len()%512)%512))
	raw.Write(headerBlock(t, name, tar.TypeReg, 0))
	return raw.Bytes()
}

// headerBlock encodes a tar header block with any type flag, including those
// tar.Writer refuses.
func headerBlock(t *testing.T, name string, typeflag byte, size int64) []byte {
	var buf bytes.Buffer
	err := tar.NewWriter(&buf).WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: size, Format: tar.FormatUSTAR})
	require.NoError(t, err)
	block := buf.Bytes()[:512]
	block[156] = typeflag
	copy(block[148:156], "        ")
	var sum int
	for _, c := range block {
		sum += int(c)
	}
	copy(block[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return block
}

// renamed returns a copy of a header block with a name of the same length.
func renamed(block []byte, name string) []byte {
	b := bytes.Clone(block)
	copy(b, name)
	var sum int
	copy(b[148:156], "        ")
	for _, c := range b {
		sum += int(c)
	}
	copy(b[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return b
}

// tarGz gzips tar entries followed by the end-of-archive marker; the tests
// depend on sizes, not on the compression ratio.
func tarGz(t *testing.T, entries ...[]byte) []byte {
	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	require.NoError(t, err)
	for _, e := range entries {
		_, err := gw.Write(e)
		require.NoError(t, err)
	}
	_, err = gw.Write(make([]byte, 1024))
	require.NoError(t, err)
	require.NoError(t, gw.Close())
	return buf.Bytes()
}

// Many empty statedb entries must not bypass the cap: each one still costs a
// tar header in the artifacts buffer, so the decompressed stream as a whole
// is bounded.
func TestEmptyMetadataEntriesExceedingDecompressionLimit(t *testing.T) {
	entries := make([]tarEntry, 0, 600000)
	for range 600000 {
		entries = append(entries, tarEntry{ccPackageStatedbDir + "/empty", nil})
	}
	cds := getCodePackage([]byte("cc code"), entries)
	_, err := MetadataAsTarEntries(cds)
	require.ErrorContains(t, err, "exceeds the maximum decompressed size")
}
