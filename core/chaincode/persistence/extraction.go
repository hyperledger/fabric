/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package persistence

import (
	"archive/tar"
	"hash/maphash"
	"strings"

	"github.com/pkg/errors"
)

// allocationUnit is the least disk space a created file or directory takes: the
// default block size of ext4, xfs, overlayfs on those, and APFS.
const allocationUnit = 4096

// maxEntryNameLength is PATH_MAX on Linux, an upper bound on what any platform
// extracts; it bounds the path components each entry costs to walk.
const maxEntryNameLength = 4096

// ErrDecompressedSizeExceeded is returned when extracting a code package would
// exceed MaxDecompressedPackageSize.
var ErrDecompressedSizeExceeded = errors.New("code package exceeds the maximum decompressed size")

// ExtractionBudget charges what extracting a code package allocates on disk:
// each file's size rounded up to allocationUnit (at least one), and one per directory.
type ExtractionBudget struct {
	remaining int64
	seed      maphash.Seed
	dirs      map[dirKey]uint32
}

// dirKey names a directory by its parent, the separator before it and a hash of
// its name, so keys tell apart every raw name prefix at a separator.
type dirKey struct {
	parent uint32
	sep    byte
	name   uint64
}

// NewExtractionBudget returns a budget of MaxDecompressedPackageSize.
func NewExtractionBudget() *ExtractionBudget {
	return &ExtractionBudget{
		remaining: MaxDecompressedPackageSize,
		seed:      maphash.MakeSeed(),
		dirs:      map[dirKey]uint32{},
	}
}

// Charge charges the tar entry described by header, before it is extracted;
// header-only entries other than directories cost nothing.
func (b *ExtractionBudget) Charge(header *tar.Header) error {
	if len(header.Name) > maxEntryNameLength {
		return errors.Errorf("code package entry name of %d bytes exceeds the maximum of %d", len(header.Name), maxEntryNameLength)
	}
	switch {
	case header.Typeflag == tar.TypeDir:
		return b.chargeDirs(header.Name, true)
	case isHeaderOnlyType(header.Typeflag):
		return nil
	default:
		// Reject before rounding up, which could overflow.
		if header.Size < 0 || header.Size > b.remaining {
			return b.charge(header.Size)
		}
		size := max(allocationUnit, (header.Size+allocationUnit-1)/allocationUnit*allocationUnit)
		if err := b.charge(size); err != nil {
			return err
		}
		return b.chargeDirs(header.Name, false)
	}
}

// chargeDirs charges each raw prefix of name that ends at a "/" or "\", and name
// itself if it is a directory. Every directory a platform creates is its own
// cleaning of one such prefix, "/"-only on Unix and both on Windows, so charging
// each distinct prefix once never charges less than either platform creates.
func (b *ExtractionBudget) chargeDirs(name string, isDir bool) error {
	var parent uint32
	var sep byte
	// A trailing "\" still ends a distinct prefix: off Windows "x\" is not "x".
	for name != "" || sep == '\\' {
		component, next, nextSep := name, "", byte(0)
		if i := strings.IndexAny(name, `/\`); i >= 0 {
			component, next, nextSep = name[:i], name[i+1:], name[i]
		} else if !isDir {
			return nil
		}
		name = next
		// "" and "." between "/" separators are no-ops on every platform.
		if (component == "" || component == ".") && sep != '\\' && nextSep != '\\' {
			continue
		}
		key := dirKey{parent: parent, sep: sep, name: maphash.String(b.seed, component)}
		sep = nextSep
		id, ok := b.dirs[key]
		if !ok {
			if err := b.charge(allocationUnit); err != nil {
				return err
			}
			id = uint32(len(b.dirs) + 1)
			b.dirs[key] = id
		}
		parent = id
	}
	return nil
}

func (b *ExtractionBudget) charge(n int64) error {
	if n < 0 || n > b.remaining {
		return ErrDecompressedSizeExceeded
	}
	b.remaining -= n
	return nil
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
