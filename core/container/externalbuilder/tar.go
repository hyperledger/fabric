/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package externalbuilder

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/hyperledger/fabric/core/chaincode/persistence"
	"github.com/pkg/errors"
)

var errArchiveTooLarge = fmt.Errorf("archive exceeds the maximum decompressed size of %d bytes", persistence.MaxDecompressedPackageSize)

// Untar takes a gzip-ed tar archive, and extracts it to dst, an existing directory.
// It returns an error if the tar contains any files which would escape to a
// parent of dst, or if the archive contains any files whose type is not
// a regular file or directory, or if the archive, or what it extracts,
// exceeds persistence.MaxDecompressedPackageSize.
func Untar(buffer io.Reader, dst string) error {
	// MkdirAll would follow a symlink at dst or create a missing dst.
	if info, err := os.Lstat(dst); err != nil || !info.IsDir() {
		return errors.Errorf("extraction destination '%s' is not a directory", dst)
	}

	gzr, err := gzip.NewReader(buffer)
	if err != nil {
		return err
	}
	defer gzr.Close()

	// The stream limit bounds what is read; the budget bounds what is created,
	// as sparse entries and deep paths create more than they read.
	limitedReader := &io.LimitedReader{R: gzr, N: persistence.MaxDecompressedPackageSize + 1}
	err = untar(tar.NewReader(limitedReader), dst, persistence.NewExtractionBudget())
	// A stream that exhausted the limit was truncated, even if it ended cleanly.
	if limitedReader.N == 0 {
		return errArchiveTooLarge
	}
	return err
}

func untar(tr *tar.Reader, dst string, budget *persistence.ExtractionBudget) error {
	for {
		header, err := tr.Next()

		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return errors.WithMessage(err, "could not get next tar element")
		}

		if !ValidPath(header.Name) {
			return errors.Errorf("tar contains the absolute or escaping path '%s'", header.Name)
		}

		if header.Typeflag != tar.TypeDir && header.Typeflag != tar.TypeReg {
			return errors.Errorf("invalid file type '%v' contained in archive for file '%s'", header.Typeflag, header.Name)
		}

		if err := budget.Charge(header); err != nil {
			if errors.Is(err, persistence.ErrDecompressedSizeExceeded) {
				return errArchiveTooLarge
			}
			return err
		}

		target := filepath.Join(dst, header.Name)
		if header.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(target, 0o700); err != nil {
				return errors.WithMessagef(err, "could not create directory '%s'", header.Name)
			}
			continue
		}

		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return errors.WithMessagef(err, "could not create directory '%s'", filepath.Dir(header.Name))
		}

		f, err := os.OpenFile(target, os.O_CREATE|os.O_RDWR, os.FileMode(header.Mode))
		if err != nil {
			return errors.WithMessagef(err, "could not create file '%s'", header.Name)
		}

		// copy over contents
		_, err = io.Copy(f, tr)
		f.Close()
		if err != nil {
			return err
		}
	}
}

// ValidPath checks to see if the path is absolute, or if it is a
// relative path higher in the tree.  In these cases it returns false.
func ValidPath(uncleanPath string) bool {
	// sanitizedPath will eliminate non-prefix instances of '..', as well
	// as strip './'
	sanitizedPath := filepath.Clean(uncleanPath)

	switch {
	case filepath.IsAbs(sanitizedPath):
		return false
	case strings.HasPrefix(sanitizedPath, ".."+string(filepath.Separator)) || sanitizedPath == "..":
		// Path refers either to the parent, or a directory relative to the parent (but allows ..foo or ... for instance)
		return false
	default:
		// Path appears to be relative without escaping higher
		return true
	}
}
