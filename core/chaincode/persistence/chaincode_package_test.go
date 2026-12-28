/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package persistence_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	pb "github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/core/chaincode/persistence"
	"github.com/hyperledger/fabric/core/chaincode/persistence/mock"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/pkg/errors"
	tm "github.com/stretchr/testify/mock"
)

var _ = Describe("FallbackPackageLocator", func() {
	var (
		cpl               *persistence.ChaincodePackageLocator
		fakeLegacyLocator *mock.LegacyCCPackageLocator
		fpl               *persistence.FallbackPackageLocator
	)

	BeforeEach(func() {
		cpl = &persistence.ChaincodePackageLocator{
			ChaincodeDir: "testdata",
		}
		fakeLegacyLocator = &mock.LegacyCCPackageLocator{}
		fpl = &persistence.FallbackPackageLocator{
			ChaincodePackageLocator: cpl,
			LegacyCCPackageLocator:  fakeLegacyLocator,
		}
	})

	Describe("GetChaincodePackage", func() {
		DescribeTable("refuses a stored package that repeats a top-level entry",
			func(duplicate, expectedErr string) {
				cpl.ChaincodeDir = GinkgoT().TempDir()
				entries := [][2]string{
					{"metadata.json", `{"type":"golang","path":"cc","label":"cc"}`},
					{"code.tar.gz", "code"},
				}
				for _, e := range entries {
					if e[0] == duplicate {
						entries = append(entries, e)
					}
				}
				var buf bytes.Buffer
				gw := gzip.NewWriter(&buf)
				tw := tar.NewWriter(gw)
				for _, e := range entries {
					Expect(tw.WriteHeader(&tar.Header{Name: e[0], Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(e[1]))})).To(Succeed())
					_, err := tw.Write([]byte(e[1]))
					Expect(err).NotTo(HaveOccurred())
				}
				Expect(tw.Close()).To(Succeed())
				Expect(gw.Close()).To(Succeed())
				// Written directly, as a peer that did not reject duplicates stored it.
				Expect(os.WriteFile(filepath.Join(cpl.ChaincodeDir, persistence.CCFileName("cc:abc")), buf.Bytes(), 0o600)).To(Succeed())

				_, _, _, err := fpl.GetChaincodePackage("cc:abc")
				Expect(err).To(MatchError(expectedErr))
				Expect(fakeLegacyLocator.GetChaincodeDepSpecCallCount()).To(Equal(0))
			},
			Entry("metadata", "metadata.json", "error retrieving chaincode package metadata 'cc:abc': could not get metadata file: chaincode package contains more than one metadata.json"),
			Entry("code package", "code.tar.gz", "error retrieving chaincode package code 'cc:abc': could not get code package: chaincode package contains more than one code.tar.gz"),
		)

		// Install and the stored-package reader must agree on the size limit,
		// whatever comes after the entries a reader asks for.
		DescribeTable("serves a stored package only if install accepts its size",
			func(overLimit int64, expectedErr string) {
				cpl.ChaincodeDir = GinkgoT().TempDir()
				metadata := []byte(`{"type":"golang","path":"cc","label":"cc"}`)
				// Metadata, code and filler headers, their padded data, and the end marker.
				filler := persistence.MaxDecompressedPackageSize - 3*512 - 512 - 512 - 1024 + overLimit
				var buf bytes.Buffer
				gw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
				Expect(err).NotTo(HaveOccurred())
				tw := tar.NewWriter(gw)
				for _, e := range []struct {
					name string
					size int64
					data io.Reader
				}{
					{"metadata.json", int64(len(metadata)), bytes.NewReader(metadata)},
					{"code.tar.gz", 4, strings.NewReader("code")},
					{"filler", filler, io.LimitReader(zeros{}, filler)},
				} {
					Expect(tw.WriteHeader(&tar.Header{Name: e.name, Typeflag: tar.TypeReg, Mode: 0o600, Size: e.size})).To(Succeed())
					_, err := io.Copy(tw, e.data)
					Expect(err).NotTo(HaveOccurred())
				}
				Expect(tw.Close()).To(Succeed())
				Expect(gw.Close()).To(Succeed())
				Expect(os.WriteFile(filepath.Join(cpl.ChaincodeDir, persistence.CCFileName("cc:abc")), buf.Bytes(), 0o600)).To(Succeed())
				_, _, installErr := persistence.ParseChaincodePackage(buf.Bytes())

				_, _, stream, err := fpl.GetChaincodePackage("cc:abc")
				if expectedErr == "" {
					Expect(installErr).NotTo(HaveOccurred())
					Expect(err).NotTo(HaveOccurred())
					Expect(io.ReadAll(stream)).To(Equal([]byte("code")))
					Expect(stream.Close()).To(Succeed())
					return
				}
				Expect(installErr).To(MatchError(ContainSubstring("exceeds the maximum decompressed")))
				Expect(err).To(MatchError(expectedErr))
			},
			Entry("at the limit", int64(0), ""),
			Entry("one block over the limit", int64(512), "error retrieving chaincode package metadata 'cc:abc': could not get metadata file: chaincode package exceeds the maximum decompressed size of 268435456 bytes"),
		)

		It("refuses a stored package whose entry declares more than the limit", func() {
			cpl.ChaincodeDir = GinkgoT().TempDir()
			metadata := []byte(`{"type":"golang","path":"cc","label":"cc"}`)
			var raw bytes.Buffer
			tw := tar.NewWriter(&raw)
			Expect(tw.WriteHeader(&tar.Header{Name: "metadata.json", Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(metadata))})).To(Succeed())
			_, err := tw.Write(metadata)
			Expect(err).NotTo(HaveOccurred())
			Expect(tw.Flush()).To(Succeed())
			// A sparse entry's holes are not in the stream, so only its declared size is over.
			raw.Write(sparseEntry("code.tar.gz", persistence.MaxDecompressedPackageSize+1))
			raw.Write(make([]byte, 1024))
			var buf bytes.Buffer
			gw := gzip.NewWriter(&buf)
			_, err = gw.Write(raw.Bytes())
			Expect(err).NotTo(HaveOccurred())
			Expect(gw.Close()).To(Succeed())
			Expect(os.WriteFile(filepath.Join(cpl.ChaincodeDir, persistence.CCFileName("cc:abc")), buf.Bytes(), 0o600)).To(Succeed())

			_, _, installErr := persistence.ParseChaincodePackage(buf.Bytes())
			Expect(installErr).To(MatchError(ContainSubstring("exceeds the maximum decompressed package size")))
			_, _, _, err = fpl.GetChaincodePackage("cc:abc")
			Expect(err).To(MatchError("error retrieving chaincode package metadata 'cc:abc': could not get metadata file: chaincode package exceeds the maximum decompressed size of 268435456 bytes"))
		})

		It("gets the chaincode package metadata and stream", func() {
			md, mdBytes, stream, err := fpl.GetChaincodePackage("good-package")
			Expect(err).NotTo(HaveOccurred())
			defer stream.Close()
			Expect(md).To(Equal(&persistence.ChaincodePackageMetadata{
				Type:  "Fake-Type",
				Path:  "Fake-Path",
				Label: "Real-Label",
			}))
			Expect(mdBytes).To(MatchJSON(`{"type":"Fake-Type","path":"Fake-Path","label":"Real-Label","extra_field":"extra-field-value"}`))
			code, err := io.ReadAll(stream)
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(Equal([]byte("package")))
			Expect(fakeLegacyLocator.GetChaincodeDepSpecCallCount()).To(Equal(0))
		})

		Context("when the package has bad metadata", func() {
			It("wraps and returns the error", func() {
				_, _, _, err := fpl.GetChaincodePackage("bad-metadata")
				Expect(err).To(MatchError(ContainSubstring("error retrieving chaincode package metadata 'bad-metadata'")))
			})
		})

		Context("when the package has bad code", func() {
			It("wraps and returns the error", func() {
				_, _, _, err := fpl.GetChaincodePackage("missing-codepackage")
				Expect(err).To(MatchError(ContainSubstring("error retrieving chaincode package code 'missing-codepackage'")))
			})
		})

		Context("when the package is not in the new package store", func() {
			BeforeEach(func() {
				fakeLegacyLocator.GetChaincodeDepSpecReturns(
					&pb.ChaincodeDeploymentSpec{
						ChaincodeSpec: &pb.ChaincodeSpec{
							ChaincodeId: &pb.ChaincodeID{
								Path: "legacy-path",
							},
							Type: pb.ChaincodeSpec_GOLANG,
						},
						CodePackage: []byte("legacy-code"),
					},
					nil,
				)
			})

			It("falls back to the legacy retriever", func() {
				md, mdBytes, stream, err := fpl.GetChaincodePackage("legacy-package")
				Expect(err).NotTo(HaveOccurred())
				defer stream.Close()
				Expect(md).To(Equal(&persistence.ChaincodePackageMetadata{
					Path: "legacy-path",
					Type: "GOLANG",
				}))
				Expect(mdBytes).To(MatchJSON(`{"type":"GOLANG","path":"legacy-path","label":""}`))
				code, err := io.ReadAll(stream)
				Expect(err).NotTo(HaveOccurred())
				Expect(code).To(Equal([]byte("legacy-code")))
			})

			Context("when the package ID escapes the chaincode directory", func() {
				BeforeEach(func() {
					cpl.ChaincodeDir = "testdata/subdir"
				})

				It("returns an error without reading the package or the legacy store", func() {
					_, _, _, err := fpl.GetChaincodePackage("../good-package")
					Expect(err).To(MatchError("invalid chaincode install package ID '../good-package'"))
					Expect(fakeLegacyLocator.GetChaincodeDepSpecCallCount()).To(Equal(0))
				})

				It("rejects the parent directory as a package ID", func() {
					_, _, _, err := fpl.GetChaincodePackage("..")
					Expect(err).To(MatchError("invalid chaincode install package ID '..'"))
					Expect(fakeLegacyLocator.GetChaincodeDepSpecCallCount()).To(Equal(0))
				})
			})

			Context("when the legacy provider returns an error", func() {
				BeforeEach(func() {
					fakeLegacyLocator.GetChaincodeDepSpecReturns(nil, errors.Errorf("fake-error"))
				})

				It("wraps and returns the error", func() {
					_, _, _, err := fpl.GetChaincodePackage("legacy-package")
					Expect(err).To(MatchError("could not get legacy chaincode package 'legacy-package': fake-error"))
				})
			})
		})
	})
})

var _ = Describe("ChaincodePackageParser", func() {
	var (
		mockMetaProvider *mock.MetadataProvider
		ccpp             persistence.ChaincodePackageParser
	)

	BeforeEach(func() {
		mockMetaProvider = &mock.MetadataProvider{}
		mockMetaProvider.On("GetDBArtifacts", tm.Anything).Return([]byte("DB artefacts"), nil)

		ccpp.MetadataProvider = mockMetaProvider
	})

	Describe("ParseChaincodePackage", func() {
		It("parses a chaincode package", func() {
			data, err := os.ReadFile("testdata/good-package.tar.gz")
			Expect(err).NotTo(HaveOccurred())

			ccPackage, err := ccpp.Parse(data)
			Expect(err).NotTo(HaveOccurred())
			Expect(ccPackage.Metadata).To(Equal(&persistence.ChaincodePackageMetadata{
				Type:  "Fake-Type",
				Path:  "Fake-Path",
				Label: "Real-Label",
			}))
			Expect(ccPackage.DBArtifacts).To(Equal([]byte("DB artefacts")))
		})

		Context("when the data is not gzipped", func() {
			It("fails", func() {
				_, err := ccpp.Parse([]byte("bad-data"))
				Expect(err).To(MatchError("error reading as gzip stream: unexpected EOF"))
			})
		})

		Context("when the retrieval of the DB metadata fails", func() {
			BeforeEach(func() {
				mockMetaProvider = &mock.MetadataProvider{}
				mockMetaProvider.On("GetDBArtifacts", tm.Anything).Return(nil, errors.New("not good"))

				ccpp.MetadataProvider = mockMetaProvider
			})

			It("fails", func() {
				data, err := os.ReadFile("testdata/good-package.tar.gz")
				Expect(err).NotTo(HaveOccurred())

				ccPackage, err := ccpp.Parse(data)
				Expect(ccPackage).To(BeNil())
				Expect(err).To(MatchError(ContainSubstring("error retrieving DB artifacts from code package")))
			})
		})

		Context("when the chaincode package metadata is missing", func() {
			It("fails", func() {
				data, err := os.ReadFile("testdata/missing-metadata.tar.gz")
				Expect(err).NotTo(HaveOccurred())

				_, err = ccpp.Parse(data)
				Expect(err).To(MatchError("did not find any package metadata (missing metadata.json)"))
			})
		})

		Context("when the chaincode package metadata is corrupt", func() {
			It("fails", func() {
				data, err := os.ReadFile("testdata/bad-metadata.tar.gz")
				Expect(err).NotTo(HaveOccurred())

				_, err = ccpp.Parse(data)
				Expect(err).To(MatchError(ContainSubstring("could not unmarshal metadata.json as json: jsontext: invalid character '\\n' in string")))
			})
		})

		Context("when the label is empty or missing", func() {
			It("fails", func() {
				data, err := os.ReadFile("testdata/empty-label.tar.gz")
				Expect(err).NotTo(HaveOccurred())

				_, err = ccpp.Parse(data)
				Expect(err.Error()).To(ContainSubstring("invalid label ''. Label must be non-empty, can only consist of alphanumerics, symbols from '.+-_', and can only begin with alphanumerics"))
			})
		})

		Context("when the label contains forbidden characters", func() {
			It("fails", func() {
				data, err := os.ReadFile("testdata/bad-label.tar.gz")
				Expect(err).NotTo(HaveOccurred())

				_, err = ccpp.Parse(data)
				Expect(err.Error()).To(ContainSubstring("invalid label 'Bad-Label!'. Label must be non-empty, can only consist of alphanumerics, symbols from '.+-_', and can only begin with alphanumerics"))
			})
		})

		Context("when the tar file is corrupted", func() {
			It("fails", func() {
				data, err := os.ReadFile("testdata/corrupted-package.tar.gz")
				Expect(err).NotTo(HaveOccurred())

				_, err = ccpp.Parse(data)
				Expect(err).To(MatchError("could not read Chaincode-Package-Metadata.json from tar: unexpected EOF"))
			})
		})

		Context("when the tar has non-regular files", func() {
			It("fails", func() {
				data, err := os.ReadFile("testdata/non-regular-file.tar.gz")
				Expect(err).NotTo(HaveOccurred())

				_, err = ccpp.Parse(data)
				Expect(err).To(MatchError("tar entry code.tar.gz is not a regular file, type 50"))
			})
		})

		Context("when the tar has a corrupt header entry", func() {
			It("fails", func() {
				data, err := os.ReadFile("testdata/corrupted-header.tar.gz")
				Expect(err).NotTo(HaveOccurred())

				_, err = ccpp.Parse(data)
				Expect(err).To(MatchError("error inspecting next tar header: flate: corrupt input before offset 86"))
			})
		})

		Context("when the tar has too many entries", func() {
			It("logs a warning but otherwise allows it", func() {
				data, err := os.ReadFile("testdata/too-many-files.tar.gz")
				Expect(err).NotTo(HaveOccurred())

				_, err = ccpp.Parse(data)
				Expect(err).NotTo(HaveOccurred())
			})
		})

		Context("when the tar is missing a code-package", func() {
			It("fails", func() {
				data, err := os.ReadFile("testdata/missing-codepackage.tar.gz")
				Expect(err).NotTo(HaveOccurred())

				_, err = ccpp.Parse(data)
				Expect(err).To(MatchError("did not find a code package inside the package"))
			})
		})

		Context("when an entry expands beyond the decompression limit", func() {
			It("fails fast instead of allocating the expanded contents", func() {
				var buf bytes.Buffer
				gw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
				Expect(err).NotTo(HaveOccurred())
				tw := tar.NewWriter(gw)

				metadata := []byte(`{"type":"golang","label":"bomb"}`)
				Expect(tw.WriteHeader(&tar.Header{Name: "metadata.json", Mode: 0o600, Size: int64(len(metadata))})).To(Succeed())
				_, err = tw.Write(metadata)
				Expect(err).NotTo(HaveOccurred())

				const oversizedEntry = persistence.MaxDecompressedPackageSize + 1
				Expect(tw.WriteHeader(&tar.Header{Name: "code.tar.gz", Mode: 0o600, Size: oversizedEntry})).To(Succeed())
				zeros := make([]byte, 1<<20)
				for written := int64(0); written < oversizedEntry; {
					n := int64(len(zeros))
					if remaining := oversizedEntry - written; remaining < n {
						n = remaining
					}
					w, err := tw.Write(zeros[:n])
					Expect(err).NotTo(HaveOccurred())
					written += int64(w)
				}
				Expect(tw.Close()).To(Succeed())
				Expect(gw.Close()).To(Succeed())

				_, _, err = persistence.ParseChaincodePackage(buf.Bytes())
				Expect(err).To(MatchError(ContainSubstring("exceeds the maximum decompressed package size")))
			})
		})

		Context("when many empty entries expand the stream beyond the limit", func() {
			It("fails instead of decompressing unboundedly", func() {
				var buf bytes.Buffer
				gw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
				Expect(err).NotTo(HaveOccurred())
				tw := tar.NewWriter(gw)

				metadata := []byte(`{"type":"golang","label":"bomb"}`)
				Expect(tw.WriteHeader(&tar.Header{Name: "metadata.json", Mode: 0o600, Size: int64(len(metadata))})).To(Succeed())
				_, err = tw.Write(metadata)
				Expect(err).NotTo(HaveOccurred())

				// 600K empty entries cost no payload but ~300MB of tar headers.
				header := &tar.Header{Name: "junk", Mode: 0o600}
				var writeErr error
				for range 600000 {
					if writeErr = tw.WriteHeader(header); writeErr != nil {
						break
					}
				}
				Expect(writeErr).NotTo(HaveOccurred())
				Expect(tw.Close()).To(Succeed())
				Expect(gw.Close()).To(Succeed())

				_, _, err = persistence.ParseChaincodePackage(buf.Bytes())
				Expect(err).To(MatchError(ContainSubstring("exceeds the maximum decompressed size")))
			})
		})
	})
})

var _ = Describe("ChaincodePackageLocator", func() {
	var locator *persistence.ChaincodePackageLocator

	BeforeEach(func() {
		locator = &persistence.ChaincodePackageLocator{
			ChaincodeDir: "/fake-dir",
		}
	})

	Describe("ChaincodePackageStreamer", func() {
		It("creates a ChaincodePackageStreamer for the given packageID", func() {
			streamer := locator.ChaincodePackageStreamer("test-package")
			Expect(streamer).To(Equal(&persistence.ChaincodePackageStreamer{
				PackagePath: "/fake-dir/test-package.tar.gz",
			}))
		})

		It("returns a streamer that finds no package for a packageID that escapes the chaincode directory", func() {
			locator.ChaincodeDir = "testdata/subdir"
			streamer := locator.ChaincodePackageStreamer("../good-package")
			Expect(streamer.Exists()).To(BeFalse())
			_, err := streamer.Metadata()
			Expect(err).To(HaveOccurred())
		})
	})
})

var _ = Describe("ChaincodePackageStreamer", func() {
	var streamer *persistence.ChaincodePackageStreamer

	BeforeEach(func() {
		streamer = &persistence.ChaincodePackageStreamer{
			PackagePath: "testdata/good-package.tar.gz",
		}
	})

	Describe("Metadata", func() {
		It("reads the metadata from the package", func() {
			md, err := streamer.Metadata()
			Expect(err).NotTo(HaveOccurred())
			Expect(md).To(Equal(&persistence.ChaincodePackageMetadata{
				Type:  "Fake-Type",
				Path:  "Fake-Path",
				Label: "Real-Label",
			}))
		})

		Context("when the metadata file cannot be found", func() {
			BeforeEach(func() {
				streamer.PackagePath = "testdata/missing-metadata.tar.gz"
			})

			It("wraps and returns the error", func() {
				_, err := streamer.Metadata()
				Expect(err).To(MatchError("could not get metadata file: did not find file 'metadata.json' in package"))
			})
		})

		Context("when the metadata file cannot be parsed", func() {
			BeforeEach(func() {
				streamer.PackagePath = "testdata/bad-metadata.tar.gz"
			})

			It("wraps and returns the error", func() {
				_, err := streamer.Metadata()
				Expect(err).To(MatchError(ContainSubstring("could not parse metadata file: jsontext: invalid character '\\n' in string")))
			})
		})
	})

	Describe("Code", func() {
		It("reads a file from the package", func() {
			code, err := streamer.Code()
			Expect(err).NotTo(HaveOccurred())
			codeBytes, err := io.ReadAll(code)
			code.Close()
			Expect(err).NotTo(HaveOccurred())
			Expect(codeBytes).To(Equal([]byte("package")))
		})

		Context("when the file cannot be found because the code is not a regular file", func() {
			BeforeEach(func() {
				streamer.PackagePath = "testdata/missing-codepackage.tar.gz"
			})

			It("wraps and returns the error", func() {
				_, err := streamer.Code()
				Expect(err).To(MatchError("could not get code package: did not find file 'code.tar.gz' in package"))
			})
		})
	})

	Describe("File", func() {
		It("reads a file from the package", func() {
			code, err := streamer.File("code.tar.gz")
			Expect(err).NotTo(HaveOccurred())
			codeBytes, err := io.ReadAll(code)
			code.Close()
			Expect(err).NotTo(HaveOccurred())
			Expect(codeBytes).To(Equal([]byte("package")))
		})

		Context("when the file is not a regular file", func() {
			BeforeEach(func() {
				streamer.PackagePath = "testdata/non-regular-file.tar.gz"
			})

			It("wraps and returns the error", func() {
				_, err := streamer.File("code.tar.gz")
				Expect(err).To(MatchError("tar entry code.tar.gz is not a regular file, type 50"))
			})
		})

		Context("when the code cannot be found because the archive is corrupt", func() {
			BeforeEach(func() {
				streamer.PackagePath = "testdata/bad-archive.tar.gz"
			})

			It("wraps and returns the error", func() {
				_, err := streamer.File("code.tar.gz")
				Expect(err).To(MatchError("could not open chaincode package at 'testdata/bad-archive.tar.gz': open testdata/bad-archive.tar.gz: no such file or directory"))
			})
		})

		Context("when the code cannot be found because the header is corrupt", func() {
			BeforeEach(func() {
				streamer.PackagePath = "testdata/corrupted-header.tar.gz"
			})

			It("wraps and returns the error", func() {
				_, err := streamer.File("code.tar.gz")
				Expect(err).To(MatchError("error inspecting next tar header: flate: corrupt input before offset 86"))
			})
		})

		Context("when the code cannot be found because the gzip is corrupt", func() {
			BeforeEach(func() {
				streamer.PackagePath = "testdata/corrupted-gzip.tar.gz"
			})

			It("wraps and returns the error", func() {
				_, err := streamer.File("code.tar.gz")
				Expect(err).To(MatchError("error reading as gzip stream: unexpected EOF"))
			})
		})
	})
})

// metadata.json is unmarshaled with encoding/json/v2. Struct field matching is
// case-sensitive (v1 was case-insensitive) and duplicate member names are
// rejected, unlike v1 last-wins behavior.
var _ = Describe("ChaincodePackageMetadata JSON", func() {
	It("matches field names case-sensitively", func() {
		md := &persistence.ChaincodePackageMetadata{}
		err := json.Unmarshal([]byte(`{"Type":"Fake-Type","Path":"Fake-Path","Label":"Real-Label"}`), md)
		Expect(err).NotTo(HaveOccurred())
		Expect(md).To(Equal(&persistence.ChaincodePackageMetadata{}))
	})

	It("rejects duplicate member names", func() {
		md := &persistence.ChaincodePackageMetadata{}
		err := json.Unmarshal([]byte(`{"label":"a","label":"b"}`), md)
		Expect(err).To(MatchError(ContainSubstring("duplicate object member name")))
	})
})

// sparseEntry returns the tar blocks of a PAX sparse file of the given size
// made only of holes; archive/tar reads such files but cannot write them.
func sparseEntry(name string, size int64) []byte {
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
	raw.Write(headerBlock("PaxHeaders/"+name, tar.TypeXHeader, int64(records.Len())))
	raw.WriteString(records.String())
	raw.Write(make([]byte, (512-records.Len()%512)%512))
	raw.Write(headerBlock(name, tar.TypeReg, 0))
	return raw.Bytes()
}

// headerBlock encodes a tar header block with any type flag, including those
// tar.Writer refuses.
func headerBlock(name string, typeflag byte, size int64) []byte {
	var buf bytes.Buffer
	Expect(tar.NewWriter(&buf).WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: size, Format: tar.FormatUSTAR})).To(Succeed())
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

// zeros reads as an endless run of zero bytes.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}
