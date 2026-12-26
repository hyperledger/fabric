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
	"syscall"

	"github.com/hyperledger/fabric/core/chaincode/persistence"
	"github.com/pkg/errors"
)

var errArchiveTooLarge = fmt.Errorf("archive exceeds the maximum decompressed size of %d bytes", persistence.MaxDecompressedPackageSize)

// tarBlockSize is the size of a tar header block, charged for every file and
// directory an extraction creates.
const tarBlockSize = 512

// Untar takes a gzip-ed tar archive, and extracts it to dst, which must exist.
// It returns an error if the tar contains any files which would escape to a
// parent of dst, or if the archive contains any files whose type is not
// a regular file or directory, or if the archive, or what it extracts,
// exceeds persistence.MaxDecompressedPackageSize.
func Untar(buffer io.Reader, dst string) error {
	gzr, err := gzip.NewReader(buffer)
	if err != nil {
		return err
	}
	defer gzr.Close()

	// The stream limit bounds what is read; the extraction budget bounds what
	// is created, as sparse entries and deep paths create more than they read.
	limitedReader := &io.LimitedReader{R: gzr, N: persistence.MaxDecompressedPackageSize + 1}
	x := &extraction{dst: dst, remaining: persistence.MaxDecompressedPackageSize}
	err = x.untar(tar.NewReader(limitedReader))
	// A stream that exhausted the limit was truncated, even if it ended cleanly.
	if limitedReader.N == 0 {
		return errArchiveTooLarge
	}
	return err
}

// extraction charges file bytes, plus one tar block per created file or
// directory, against a single budget.
type extraction struct {
	dst       string
	remaining int64
}

func (x *extraction) charge(n int64) error {
	if n < 0 || n > x.remaining {
		return errArchiveTooLarge
	}
	x.remaining -= n
	return nil
}

func (x *extraction) untar(tr *tar.Reader) error {
	for {
		header, err := tr.Next()

		if err == io.EOF {
			return nil
		}

		if err != nil {
			return errors.WithMessage(err, "could not get next tar element")
		}

		if !ValidPath(header.Name) {
			return errors.Errorf("tar contains the absolute or escaping path '%s'", header.Name)
		}

		switch header.Typeflag {
		case tar.TypeDir:
			if err := x.mkdirAll(header.Name); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := x.charge(header.Size); err != nil {
				return err
			}
			target := filepath.Join(x.dst, header.Name)
			if err := x.mkdir(filepath.Dir(target), filepath.Dir(header.Name)); err != nil {
				return err
			}
			if err := x.charge(tarBlockSize); err != nil {
				return err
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
		default:
			return errors.Errorf("invalid file type '%v' contained in archive for file '%s'", header.Typeflag, header.Name)
		}
	}
}

// mkdirAll creates the missing directories of the relative path name under
// dst, charging each one it creates.
func (x *extraction) mkdirAll(name string) error {
	return x.mkdir(filepath.Join(x.dst, name), name)
}

// mkdir checks dir before its parents, like os.MkdirAll, so an existing
// directory costs one Lstat however deep it is.
func (x *extraction) mkdir(dir, name string) error {
	if dir == filepath.Clean(x.dst) {
		return nil
	}
	info, err := os.Lstat(dir)
	if err == nil && info.IsDir() {
		return nil
	}
	if err == nil {
		err = &os.PathError{Op: "mkdir", Path: dir, Err: syscall.ENOTDIR}
	}
	if !os.IsNotExist(err) {
		return errors.WithMessagef(err, "could not create directory '%s'", name)
	}
	if err := x.mkdir(filepath.Dir(dir), name); err != nil {
		return err
	}
	if err := x.charge(tarBlockSize); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return errors.WithMessagef(err, "could not create directory '%s'", name)
	}
	return nil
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
