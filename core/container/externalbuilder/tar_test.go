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
	"path/filepath"
	"strings"

	"github.com/hyperledger/fabric/core/chaincode/persistence"
	"github.com/hyperledger/fabric/core/container/externalbuilder"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Tar", func() {
	Describe("Untar", func() {
		var dst string

		BeforeEach(func() {
			var err error
			dst, err = os.MkdirTemp("", "untar-test")
			Expect(err).NotTo(HaveOccurred())
		})

		AfterEach(func() {
			os.RemoveAll(dst)
		})

		It("extracts a tar.gz to a destination", func() {
			file, err := os.Open("testdata/normal_archive.tar.gz")
			Expect(err).NotTo(HaveOccurred())
			defer file.Close()
			err = externalbuilder.Untar(file, dst)
			Expect(err).NotTo(HaveOccurred())
		})

		Context("when the archive contains an odd file type", func() {
			It("returns an error", func() {
				file, err := os.Open("testdata/archive_with_symlink.tar.gz")
				Expect(err).NotTo(HaveOccurred())
				defer file.Close()
				err = externalbuilder.Untar(file, dst)
				Expect(err).To(MatchError("invalid file type '50' contained in archive for file 'c.file'"))
			})
		})

		Context("when the archive contains absolute paths", func() {
			It("returns an error", func() {
				file, err := os.Open("testdata/archive_with_absolute.tar.gz")
				Expect(err).NotTo(HaveOccurred())
				defer file.Close()
				err = externalbuilder.Untar(file, dst)
				Expect(err).To(MatchError("tar contains the absolute or escaping path '/home/yellickj/go/src/github.com/hyperledger/fabric/core/chaincode/externalbuilders/testdata/a/test.file'"))
			})
		})

		Context("when the file's directory cannot be created", func() {
			BeforeEach(func() {
				os.WriteFile(dst+"/a", []byte("test"), 0o700)
			})

			It("returns an error", func() {
				file, err := os.Open("testdata/normal_archive.tar.gz")
				Expect(err).NotTo(HaveOccurred())
				defer file.Close()
				err = externalbuilder.Untar(file, dst)
				Expect(err).To(MatchError(ContainSubstring("could not create directory 'a'")))
			})
		})

		Context("when the empty directory cannot be created", func() {
			BeforeEach(func() {
				os.WriteFile(dst+"/d", []byte("test"), 0o700)
			})

			It("returns an error", func() {
				file, err := os.Open("testdata/normal_archive.tar.gz")
				Expect(err).NotTo(HaveOccurred())
				defer file.Close()
				err = externalbuilder.Untar(file, dst)
				Expect(err).To(MatchError(ContainSubstring("could not create directory 'd/'")))
			})
		})
	})

	Describe("Untar budget", func() {
		var dst string

		BeforeEach(func() {
			dst = GinkgoT().TempDir()
		})

		// emptyDirs streams an archive of n empty directories with distinct names,
		// so headers past the point where Untar stops reading are never generated.
		emptyDirs := func(n int) io.Reader {
			pr, pw := io.Pipe()
			DeferCleanup(pr.Close)
			go func() {
				gw, err := gzip.NewWriterLevel(pw, gzip.BestSpeed)
				tw := tar.NewWriter(gw)
				for i := 0; i < n && err == nil; i++ {
					err = tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("d%06d/", i), Typeflag: tar.TypeDir, Mode: 0o700})
				}
				if err == nil {
					err = tw.Close()
				}
				if err == nil {
					err = gw.Close()
				}
				pw.CloseWithError(err)
			}()
			return pr
		}

		// At 4 KiB per created entry, the budget allows 65,536 of them.
		const maxEntries = persistence.MaxDecompressedPackageSize / 4096

		It("rejects an entry name longer than PATH_MAX before creating it", func() {
			var buf bytes.Buffer
			gw := gzip.NewWriter(&buf)
			tw := tar.NewWriter(gw)
			Expect(tw.WriteHeader(&tar.Header{Name: strings.Repeat("a/", 100000) + "f", Typeflag: tar.TypeReg, Mode: 0o600})).To(Succeed())
			Expect(tw.Close()).To(Succeed())
			Expect(gw.Close()).To(Succeed())

			err := externalbuilder.Untar(&buf, dst)
			Expect(err).To(MatchError("code package entry name of 200001 bytes exceeds the maximum of 4096"))
			Expect(os.ReadDir(dst)).To(BeEmpty())
		})

		It("charges every backslash-separated component, as Windows creates them", func() {
			// 127 directories and a file that fits only if they are charged as one.
			archive := tarGz(dirEntry(strings.Repeat(`d\`, 127)), sparseEntry("big", persistence.MaxDecompressedPackageSize-4096))
			Expect(externalbuilder.Untar(bytes.NewReader(archive), dst)).To(MatchError(fmt.Sprintf("archive exceeds the maximum decompressed size of %d bytes", persistence.MaxDecompressedPackageSize)))
			Expect(filepath.Join(dst, "big")).NotTo(BeAnExistingFile())
		})

		It("charges names that differ only in their separators as different directories", func() {
			// The file leaves room for 1,000 directories; off Windows the pairs create 1,201.
			entries := [][]byte{sparseEntry("big", persistence.MaxDecompressedPackageSize-1000*4096)}
			for i := range 600 {
				entries = append(entries, dirEntry(fmt.Sprintf("x/d%03d/", i)), dirEntry(fmt.Sprintf(`x\d%03d/`, i)))
			}
			err := externalbuilder.Untar(bytes.NewReader(tarGz(entries...)), dst)
			Expect(err).To(MatchError(fmt.Sprintf("archive exceeds the maximum decompressed size of %d bytes", persistence.MaxDecompressedPackageSize)))
			top, err := os.ReadDir(dst)
			Expect(err).NotTo(HaveOccurred())
			nested, err := os.ReadDir(filepath.Join(dst, "x"))
			Expect(err).NotTo(HaveOccurred())
			Expect(len(top) - 1 + len(nested)).To(BeNumerically("<=", 1000))
		})

		It("charges a directory with a trailing backslash apart from the same name without it", func() {
			// The file leaves room for 1,000 directories; off Windows the pairs create 1,200.
			entries := [][]byte{sparseEntry("big", persistence.MaxDecompressedPackageSize-1000*4096)}
			for i := range 600 {
				entries = append(entries, dirEntry(fmt.Sprintf("d%03d/", i)), dirEntry(fmt.Sprintf(`d%03d\`, i)))
			}
			err := externalbuilder.Untar(bytes.NewReader(tarGz(entries...)), dst)
			Expect(err).To(MatchError(fmt.Sprintf("archive exceeds the maximum decompressed size of %d bytes", persistence.MaxDecompressedPackageSize)))
			created, err := os.ReadDir(dst)
			Expect(err).NotTo(HaveOccurred())
			Expect(len(created) - 1).To(BeNumerically("<=", 1000))
		})

		It("refuses a destination that is not a directory", func() {
			link := filepath.Join(GinkgoT().TempDir(), "link")
			Expect(os.Symlink(dst, link)).To(Succeed())
			Expect(externalbuilder.Untar(emptyDirs(1), link)).To(MatchError(fmt.Sprintf("extraction destination '%s' is not a directory", link)))
			Expect(externalbuilder.Untar(emptyDirs(1), filepath.Join(dst, "missing"))).To(MatchError(fmt.Sprintf("extraction destination '%s' is not a directory", filepath.Join(dst, "missing"))))
			Expect(os.ReadDir(dst)).To(BeEmpty())
		})

		It("creates no more entries than the bound, within the stream limit", func() {
			// 524,286 headers and the end-of-archive marker fill the stream limit exactly.
			err := externalbuilder.Untar(emptyDirs(524286), dst)
			Expect(err).To(MatchError(fmt.Sprintf("archive exceeds the maximum decompressed size of %d bytes", persistence.MaxDecompressedPackageSize)))
			Expect(os.ReadDir(dst)).To(HaveLen(maxEntries))
		})
	})

	Describe("ValidPath()", func() {
		It("validates that a path is relative and a child", func() {
			Expect(externalbuilder.ValidPath("a/simple/path")).To(BeTrue())
			Expect(externalbuilder.ValidPath("../path/to/parent")).To(BeFalse())
			Expect(externalbuilder.ValidPath("a/path/../with/intermediates")).To(BeTrue())
			Expect(externalbuilder.ValidPath("a/path/../../../with/toomanyintermediates")).To(BeFalse())
			Expect(externalbuilder.ValidPath("a/path/with/trailing/../..")).To(BeTrue())
			Expect(externalbuilder.ValidPath("a/path/with/toomanytrailing/../../../../..")).To(BeFalse())
			Expect(externalbuilder.ValidPath("..")).To(BeFalse())
			Expect(externalbuilder.ValidPath("../other")).To(BeFalse())
			Expect(externalbuilder.ValidPath("...")).To(BeTrue())
			Expect(externalbuilder.ValidPath("..foo")).To(BeTrue())
			Expect(externalbuilder.ValidPath("/an/absolute/path")).To(BeFalse())
		})
	})
})
