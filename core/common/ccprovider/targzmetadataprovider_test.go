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
	// One block for "src", one for "src/a", and its data fill the limit exactly.
	_, err := MetadataAsTarEntries(tarGz(t, headerBlock(t, "src", tar.TypeDir, limit+1), sparseEntry(t, "src/a", limit-1024)))
	require.NoError(t, err)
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

// tarGz gzips tar entries followed by the end-of-archive marker.
func tarGz(t *testing.T, entries ...[]byte) []byte {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	for _, e := range entries {
		_, err := gw.Write(e)
		require.NoError(t, err)
	}
	_, err := gw.Write(make([]byte, 1024))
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
