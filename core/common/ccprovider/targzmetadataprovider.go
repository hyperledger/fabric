/*
# Copyright State Street Corp. All Rights Reserved.
#
# SPDX-License-Identifier: Apache-2.0
*/
package ccprovider

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"strings"

	"github.com/hyperledger/fabric/core/chaincode/persistence"
)

// The targz metadata provider is reference for other providers (such as what CAR would
// implement). Currently it treats only statedb metadata but will be generalized in future
// to allow for arbitrary metadata to be packaged with the chaincode.
const (
	ccPackageStatedbDir = "META-INF/statedb/"
)

type PersistenceAdapter func([]byte) ([]byte, error)

func (pa PersistenceAdapter) GetDBArtifacts(codePackage []byte) ([]byte, error) {
	return pa(codePackage)
}

// isHeaderOnlyType reports whether archive/tar reads no data for an entry of
// type flag, whatever size its header declares.
func isHeaderOnlyType(flag byte) bool {
	switch flag {
	case tar.TypeLink, tar.TypeSymlink, tar.TypeChar, tar.TypeBlock, tar.TypeDir, tar.TypeFifo:
		return true
	default:
		return false
	}
}

// MetadataAsTarEntries extracts metadata from a chaincode package
func MetadataAsTarEntries(code []byte) ([]byte, error) {
	is := bytes.NewReader(code)
	gr, err := gzip.NewReader(is)
	if err != nil {
		ccproviderLogger.Errorf("Failure opening codepackage gzip stream: %s", err)
		return nil, err
	}

	statedbTarBuffer := bytes.NewBuffer(nil)
	tw := tar.NewWriter(statedbTarBuffer)

	// Bound the whole decompressed stream, not just copied payloads: empty
	// entries still cost tar headers in the output buffer.
	limitedReader := &io.LimitedReader{R: gr, N: persistence.MaxDecompressedPackageSize + 1}
	tr := tar.NewReader(limitedReader)

	var entriesSize int64

	// For each file in the code package tar,
	// add it to the statedb artifact tar if it has "statedb" in the path
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			// We only get here if there are no more entries to scan
			break
		}
		if err != nil {
			if limitedReader.N == 0 {
				ccproviderLogger.Errorf("Code package exceeds the maximum decompressed metadata size of %d bytes", persistence.MaxDecompressedPackageSize)
				return nil, errors.New("statedb metadata exceeds the maximum decompressed size")
			}
			return nil, err
		}

		// Charge every entry that carries data, copied or not: a sparse entry
		// declares more bytes than the stream holds, and extraction writes them all.
		if !isHeaderOnlyType(header.Typeflag) {
			if header.Size > persistence.MaxDecompressedPackageSize-entriesSize {
				ccproviderLogger.Errorf("Code package entry of size %d exceeds the maximum decompressed size", header.Size)
				return nil, errors.New("code package exceeds the maximum decompressed size")
			}
			entriesSize += header.Size
		}

		if !strings.HasPrefix(header.Name, ccPackageStatedbDir) {
			continue
		}

		if err = tw.WriteHeader(header); err != nil {
			ccproviderLogger.Error("Error adding header to statedb tar:", err, header.Name)
			return nil, err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			ccproviderLogger.Error("Error copying file to statedb tar:", err, header.Name)
			return nil, err
		}
		ccproviderLogger.Debug("Wrote file to statedb tar:", header.Name)
	}

	// A cleanly terminated stream that exhausted the limit was truncated.
	if limitedReader.N == 0 {
		ccproviderLogger.Errorf("Code package exceeds the maximum decompressed metadata size of %d bytes", persistence.MaxDecompressedPackageSize)
		return nil, errors.New("statedb metadata exceeds the maximum decompressed size")
	}

	if err = tw.Close(); err != nil {
		return nil, err
	}

	ccproviderLogger.Debug("Created metadata tar")

	return statedbTarBuffer.Bytes(), nil
}
