/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package persistence

import (
	"archive/tar"
	"hash/maphash"
	"path"
	"strings"

	"github.com/pkg/errors"
)

// tarBlockSize is the size of a tar header block, charged for every file and
// directory that extracting a code package creates.
const tarBlockSize = 512

// ExtractionBudget charges what extracting a code package creates: each file's
// declared size plus one tar block per file and per distinct directory.
type ExtractionBudget struct {
	remaining int64
	seed      maphash.Seed
	dirs      map[dirKey]uint32
}

// dirKey names a directory by its parent and a hash of its name, keeping memory
// proportional to the number of directories charged.
type dirKey struct {
	parent uint32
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
	name := path.Clean(header.Name)
	switch {
	case header.Typeflag == tar.TypeDir:
		return b.chargeDirs(name)
	case isHeaderOnlyType(header.Typeflag):
		return nil
	default:
		if err := b.charge(header.Size); err != nil {
			return err
		}
		if err := b.chargeDirs(path.Dir(name)); err != nil {
			return err
		}
		return b.charge(tarBlockSize)
	}
}

func (b *ExtractionBudget) chargeDirs(name string) error {
	var parent uint32
	for component := range strings.SplitSeq(name, "/") {
		if component == "" || component == "." {
			continue
		}
		key := dirKey{parent: parent, name: maphash.String(b.seed, component)}
		id, ok := b.dirs[key]
		if !ok {
			if err := b.charge(tarBlockSize); err != nil {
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
		return errors.Errorf("extracting the code package exceeds the maximum decompressed size of %d bytes", MaxDecompressedPackageSize)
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
