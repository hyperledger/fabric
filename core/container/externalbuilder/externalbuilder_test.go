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
	"strconv"
	"strings"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/hyperledger/fabric/core/chaincode/persistence"
	"github.com/hyperledger/fabric/core/container/ccintf"
	"github.com/hyperledger/fabric/core/container/externalbuilder"
	"github.com/hyperledger/fabric/core/peer"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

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
	raw.Write(ustarHeaderBlock("PaxHeaders/"+name, tar.TypeXHeader, int64(records.Len())))
	raw.WriteString(records.String())
	raw.Write(make([]byte, (512-records.Len()%512)%512))
	raw.Write(ustarHeaderBlock(name, tar.TypeReg, 0))
	return raw.Bytes()
}

// ustarHeaderBlock encodes a header block with a typeflag tar.Writer refuses.
func ustarHeaderBlock(name string, typeflag byte, size int64) []byte {
	var buf bytes.Buffer
	err := tar.NewWriter(&buf).WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: size, Format: tar.FormatUSTAR})
	Expect(err).NotTo(HaveOccurred())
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

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// dirEntry returns the tar header of a directory.
func dirEntry(name string) []byte {
	var buf bytes.Buffer
	Expect(tar.NewWriter(&buf).WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o700})).To(Succeed())
	return buf.Bytes()
}

// tarGz gzips tar entries followed by the end-of-archive marker.
func tarGz(entries ...[]byte) []byte {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	for _, e := range entries {
		_, err := gw.Write(e)
		Expect(err).NotTo(HaveOccurred())
	}
	_, err := gw.Write(make([]byte, 1024))
	Expect(err).NotTo(HaveOccurred())
	Expect(gw.Close()).To(Succeed())
	return buf.Bytes()
}

var _ = Describe("externalbuilder", func() {
	var (
		codePackage *os.File
		logger      *flogging.FabricLogger
		md          []byte
	)

	BeforeEach(func() {
		var err error
		codePackage, err = os.Open("testdata/normal_archive.tar.gz")
		Expect(err).NotTo(HaveOccurred())

		md = []byte(`{"some":"fake-metadata"}`)

		enc := zapcore.NewConsoleEncoder(zapcore.EncoderConfig{MessageKey: "msg"})
		core := zapcore.NewCore(enc, zapcore.AddSync(GinkgoWriter), zap.NewAtomicLevel())
		logger = flogging.NewFabricLogger(zap.New(core).Named("logger"))
	})

	AfterEach(func() {
		if codePackage != nil {
			codePackage.Close()
		}
	})

	Describe("NewBuildContext", func() {
		It("creates a new context, including temporary locations", func() {
			buildContext, err := externalbuilder.NewBuildContext("fake-package-id", md, codePackage)
			Expect(err).NotTo(HaveOccurred())
			defer buildContext.Cleanup()

			Expect(buildContext.ScratchDir).NotTo(BeEmpty())
			Expect(buildContext.ScratchDir).To(BeADirectory())

			Expect(buildContext.SourceDir).NotTo(BeEmpty())
			Expect(buildContext.SourceDir).To(BeADirectory())

			Expect(buildContext.ReleaseDir).NotTo(BeEmpty())
			Expect(buildContext.ReleaseDir).To(BeADirectory())

			Expect(buildContext.BldDir).NotTo(BeEmpty())
			Expect(buildContext.BldDir).To(BeADirectory())

			Expect(filepath.Join(buildContext.SourceDir, "a/test.file")).To(BeARegularFile())
		})

		Context("when the archive cannot be extracted", func() {
			It("returns an error", func() {
				codePackage, err := os.Open("testdata/archive_with_absolute.tar.gz")
				Expect(err).NotTo(HaveOccurred())
				defer codePackage.Close()
				_, err = externalbuilder.NewBuildContext("fake-package-id", md, codePackage)
				Expect(err).To(MatchError(ContainSubstring("could not untar source package")))
			})
		})

		Context("when package id contains inappropriate chars", func() {
			It("replaces them with dash", func() {
				buildContext, err := externalbuilder.NewBuildContext("i&am/pkg:id", md, codePackage)
				Expect(err).NotTo(HaveOccurred())
				Expect(buildContext.ScratchDir).To(ContainSubstring("fabric-i-am-pkg-id"))
			})
		})
	})

	Describe("Detector", func() {
		var (
			durablePath string
			detector    *externalbuilder.Detector
		)

		BeforeEach(func() {
			var err error
			durablePath, err = os.MkdirTemp("", "detect-test")
			Expect(err).NotTo(HaveOccurred())

			detector = &externalbuilder.Detector{
				Builders: externalbuilder.CreateBuilders([]peer.ExternalBuilder{
					{Path: "bad1", Name: "bad1"},
					{Path: "testdata/goodbuilder", Name: "goodbuilder"},
					{Path: "bad2", Name: "bad2"},
				}, "mspid"),
				DurablePath: durablePath,
			}
		})

		AfterEach(func() {
			if durablePath != "" {
				err := os.RemoveAll(durablePath)
				Expect(err).NotTo(HaveOccurred())
			}
		})

		Describe("Build", func() {
			It("iterates over all detectors and chooses the one that matches", func() {
				instance, err := detector.Build("fake-package-id", md, codePackage)
				Expect(err).NotTo(HaveOccurred())
				Expect(instance.Builder.Name).To(Equal("goodbuilder"))
			})

			Context("when no builder can be found", func() {
				BeforeEach(func() {
					detector.Builders = externalbuilder.CreateBuilders([]peer.ExternalBuilder{
						{Path: "bad1", Name: "bad1"},
					}, "mspid")
				})

				It("returns a nil instance", func() {
					i, err := detector.Build("fake-package-id", md, codePackage)
					Expect(err).NotTo(HaveOccurred())
					Expect(i).To(BeNil())
				})
			})

			It("persists the build output", func() {
				_, err := detector.Build("fake-package-id", md, codePackage)
				Expect(err).NotTo(HaveOccurred())

				Expect(filepath.Join(durablePath, "fake-package-id", "bld")).To(BeADirectory())
				Expect(filepath.Join(durablePath, "fake-package-id", "release")).To(BeADirectory())
				Expect(filepath.Join(durablePath, "fake-package-id", "build-info.json")).To(BeARegularFile())

				// The staging directory the build was copied into has been moved into place
				entries, err := os.ReadDir(durablePath)
				Expect(err).NotTo(HaveOccurred())
				Expect(entries).To(HaveLen(1))
				Expect(entries[0].Name()).To(Equal("fake-package-id"))
			})

			Context("when the code package exceeds the decompressed size limit", func() {
				var tmpDir string

				BeforeEach(func() {
					tmpDir = GinkgoT().TempDir()
					GinkgoT().Setenv("TMPDIR", tmpDir)
				})

				expectRejected := func(codePackage []byte) {
					instance, err := detector.Build("fake-package-id", md, bytes.NewReader(codePackage))
					Expect(err).To(MatchError(fmt.Sprintf("could not create build context: could not untar source package: archive exceeds the maximum decompressed size of %d bytes", persistence.MaxDecompressedPackageSize)))
					Expect(instance).To(BeNil())
					Expect(os.ReadDir(tmpDir)).To(BeEmpty())
					Expect(filepath.Join(durablePath, "fake-package-id")).NotTo(BeADirectory())
				}

				It("rejects a sparse file larger than the limit", func() {
					expectRejected(tarGz(sparseEntry("src/big", persistence.MaxDecompressedPackageSize+1)))
				})

				// 120 directories at 4 KiB each and a file filling the rest: each fits
				// on its own, and together they fill the limit exactly.
				const depth = 120
				exactFit := int64(persistence.MaxDecompressedPackageSize - depth*4096)

				It("charges every created directory and file against the same limit", func() {
					expectRejected(tarGz(dirEntry(strings.Repeat("d/", depth)), sparseEntry("big", exactFit+1)))
				})

				It("rejects an archive cut by the limit at the end of a file's data", func() {
					// "big" fits the budget and its data ends exactly at the stream limit,
					// so the reader sees a clean end of archive and "tail" is never reached.
					var buf bytes.Buffer
					gw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
					Expect(err).NotTo(HaveOccurred())
					tw := tar.NewWriter(gw)
					size := int64(persistence.MaxDecompressedPackageSize - 511)
					Expect(tw.WriteHeader(&tar.Header{Name: "big", Typeflag: tar.TypeReg, Mode: 0o600, Size: size})).To(Succeed())
					_, err = io.CopyN(tw, zeroReader{}, size)
					Expect(err).NotTo(HaveOccurred())
					Expect(tw.WriteHeader(&tar.Header{Name: "tail", Typeflag: tar.TypeReg, Mode: 0o600, Size: 4})).To(Succeed())
					_, err = tw.Write([]byte("tail"))
					Expect(err).NotTo(HaveOccurred())
					Expect(tw.Close()).To(Succeed())
					Expect(gw.Close()).To(Succeed())
					expectRejected(buf.Bytes())
				})

				It("does not charge directories that already exist", func() {
					deep := dirEntry(strings.Repeat("d/", depth))
					instance, err := detector.Build("fake-package-id", md, bytes.NewReader(tarGz(deep, deep, sparseEntry("big", exactFit))))
					Expect(err).NotTo(HaveOccurred())
					Expect(instance.Builder.Name).To(Equal("goodbuilder"))
				})

				It("extracts an archive that fills the limit exactly", func() {
					instance, err := detector.Build("fake-package-id", md, bytes.NewReader(tarGz(dirEntry(strings.Repeat("d/", depth)), sparseEntry("big", exactFit))))
					Expect(err).NotTo(HaveOccurred())
					Expect(instance.Builder.Name).To(Equal("goodbuilder"))
					Expect(os.ReadDir(tmpDir)).To(BeEmpty())
				})

				It("rejects an archive whose headers alone exceed the limit", func() {
					var buf bytes.Buffer
					gw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
					Expect(err).NotTo(HaveOccurred())
					header := dirEntry("d/")
					for range persistence.MaxDecompressedPackageSize/512 + 1 {
						_, err := gw.Write(header)
						Expect(err).NotTo(HaveOccurred())
					}
					Expect(gw.Close()).To(Succeed())
					expectRejected(buf.Bytes())
				})
			})

			It("rejects a ccid that resolves outside the durable path", func() {
				_, err := detector.Build("..", md, codePackage)
				Expect(err).To(MatchError("existing build could not be restored: invalid chaincode install package ID '..'"))
			})

			Context("when the durable path cannot be created", func() {
				BeforeEach(func() {
					detector.DurablePath = "path/to/nowhere"
				})

				It("wraps and returns the error", func() {
					_, err := detector.Build("fake-package-id", md, codePackage)
					Expect(err).To(MatchError(ContainSubstring("could not create dir for 'path/to/nowhere/fake-package-id' to persist build output")))
					Expect(err).To(MatchError(ContainSubstring("no such file or directory")))
				})
			})

			for _, tc := range []struct{ builder, dir string }{
				{builder: "symlinkbuilder", dir: "bld"},
				{builder: "symlinkreleasebuilder", dir: "release"},
			} {
				Context(fmt.Sprintf("when the %s output cannot be copied to the durable path", tc.dir), func() {
					BeforeEach(func() {
						detector.Builders = externalbuilder.CreateBuilders([]peer.ExternalBuilder{
							{Path: filepath.Join("testdata", tc.builder), Name: tc.builder},
						}, "mspid")
					})

					It("removes the partial build output", func() {
						_, err := detector.Build("fake-package-id", md, codePackage)
						Expect(err).To(MatchError(ContainSubstring("could not move or copy build context " + tc.dir + " to persistent location")))
						Expect(filepath.Join(durablePath, "fake-package-id")).NotTo(BeAnExistingFile())

						// Neither the build nor its staging directory is left behind
						entries, err := os.ReadDir(durablePath)
						Expect(err).NotTo(HaveOccurred())
						Expect(entries).To(BeEmpty())

						Expect(codePackage.Close()).To(Succeed())
						codePackage, err = os.Open("testdata/normal_archive.tar.gz")
						Expect(err).NotTo(HaveOccurred())
						instance, err := detector.Build("fake-package-id", md, codePackage)
						Expect(err).To(MatchError(ContainSubstring("could not move or copy build context " + tc.dir + " to persistent location")))
						Expect(instance).To(BeNil())
					})
				})
			}

			Context("when an earlier version left a partial build", func() {
				BeforeEach(func() {
					// An earlier version persisted build-info.json and the release directory in place
					// and failed before it copied the bld directory.
					partialPath := filepath.Join(durablePath, "fake-package-id")
					Expect(os.MkdirAll(filepath.Join(partialPath, "release"), 0o700)).To(Succeed())
					Expect(os.WriteFile(filepath.Join(partialPath, "build-info.json"), []byte(`{"builder_name":"goodbuilder"}`), 0o600)).To(Succeed())
				})

				It("builds the chaincode again", func() {
					instance, err := detector.Build("fake-package-id", md, codePackage)
					Expect(err).NotTo(HaveOccurred())
					Expect(instance).NotTo(BeNil())

					Expect(filepath.Join(durablePath, "fake-package-id", "bld")).To(BeADirectory())
					Expect(filepath.Join(durablePath, "fake-package-id", "release")).To(BeADirectory())
					Expect(filepath.Join(durablePath, "fake-package-id", "build-info.json")).To(BeARegularFile())
				})
			})
		})

		Describe("CachedBuild", func() {
			var existingInstance *externalbuilder.Instance

			BeforeEach(func() {
				var err error
				existingInstance, err = detector.Build("fake-package-id", md, codePackage)
				Expect(err).NotTo(HaveOccurred())

				// ensure the builder will fail if invoked
				detector.Builders[0].Location = "bad-path"
			})

			It("returns the existing built instance", func() {
				newInstance, err := detector.Build("fake-package-id", md, codePackage)
				Expect(err).NotTo(HaveOccurred())
				Expect(existingInstance).To(Equal(newInstance))
			})

			for _, missing := range [][]string{
				{"bld"},
				{"release"},
				{"bld", "release", "build-info.json"},
			} {
				When(strings.Join(missing, ", ")+" is missing", func() {
					BeforeEach(func() {
						for _, name := range missing {
							Expect(os.RemoveAll(filepath.Join(durablePath, "fake-package-id", name))).To(Succeed())
						}
					})

					It("removes the incomplete build and returns no instance", func() {
						instance, err := detector.CachedBuild("fake-package-id")
						Expect(err).NotTo(HaveOccurred())
						Expect(instance).To(BeNil())
						Expect(filepath.Join(durablePath, "fake-package-id")).NotTo(BeAnExistingFile())
					})
				})
			}

			When("the build-info is missing", func() {
				BeforeEach(func() {
					err := os.RemoveAll(filepath.Join(durablePath, "fake-package-id", "build-info.json"))
					Expect(err).NotTo(HaveOccurred())
				})

				It("returns an error", func() {
					_, err := detector.Build("fake-package-id", md, codePackage)
					Expect(err).To(MatchError(ContainSubstring("existing build could not be restored: could not read '")))
				})
			})

			When("the build-info is corrupted", func() {
				BeforeEach(func() {
					err := os.WriteFile(filepath.Join(durablePath, "fake-package-id", "build-info.json"), []byte("{corrupted"), 0o600)
					Expect(err).NotTo(HaveOccurred())
				})

				It("returns an error", func() {
					_, err := detector.Build("fake-package-id", md, codePackage)
					Expect(err).To(MatchError(ContainSubstring("invalid character 'c'")))
				})
			})

			When("the builder is no longer available", func() {
				BeforeEach(func() {
					detector.Builders = detector.Builders[:1]
				})

				It("returns an error", func() {
					_, err := detector.Build("fake-package-id", md, codePackage)
					Expect(err).To(MatchError("existing build could not be restored: chaincode 'fake-package-id' was already built with builder 'goodbuilder', but that builder is no longer available"))
				})
			})
		})
	})

	Describe("Builders", func() {
		var (
			builder      *externalbuilder.Builder
			buildContext *externalbuilder.BuildContext
		)

		BeforeEach(func() {
			builder = &externalbuilder.Builder{
				Location: "testdata/goodbuilder",
				Name:     "goodbuilder",
				Logger:   logger,
				MSPID:    "mspid",
			}

			var err error
			buildContext, err = externalbuilder.NewBuildContext("fake-package-id", md, codePackage)
			Expect(err).NotTo(HaveOccurred())
		})

		AfterEach(func() {
			buildContext.Cleanup()
		})

		Describe("Detect", func() {
			It("detects when the package is handled by the external builder", func() {
				result := builder.Detect(buildContext)
				Expect(result).To(BeTrue())
			})

			Context("when the detector exits with a non-zero status", func() {
				BeforeEach(func() {
					builder.Location = "testdata/failbuilder"
				})

				It("returns false", func() {
					result := builder.Detect(buildContext)
					Expect(result).To(BeFalse())
				})
			})
		})

		Describe("Build", func() {
			It("builds the package by invoking external builder", func() {
				err := builder.Build(buildContext)
				Expect(err).NotTo(HaveOccurred())
			})

			Context("when the builder exits with a non-zero status", func() {
				BeforeEach(func() {
					builder.Location = "testdata/failbuilder"
					builder.Name = "failbuilder"
				})

				It("returns an error", func() {
					err := builder.Build(buildContext)
					Expect(err).To(MatchError("external builder 'failbuilder' failed: exit status 1"))
				})
			})
		})

		Describe("Release", func() {
			It("releases the package by invoking external builder", func() {
				err := builder.Release(buildContext)
				Expect(err).NotTo(HaveOccurred())
			})

			When("the release binary is not in the builder", func() {
				BeforeEach(func() {
					builder.Location = "bad-builder-location"
				})

				It("returns no error as release is optional", func() {
					err := builder.Release(buildContext)
					Expect(err).NotTo(HaveOccurred())
				})
			})

			When("the builder exits with a non-zero status", func() {
				BeforeEach(func() {
					builder.Location = "testdata/failbuilder"
					builder.Name = "failbuilder"
				})

				It("returns an error", func() {
					err := builder.Release(buildContext)
					Expect(err).To(MatchError("builder 'failbuilder' release failed: exit status 1"))
				})
			})
		})

		Describe("Run", func() {
			var (
				fakeConnection *ccintf.PeerConnection
				bldDir         string
			)

			BeforeEach(func() {
				var err error
				bldDir, err = os.MkdirTemp("", "run-test")
				Expect(err).NotTo(HaveOccurred())

				fakeConnection = &ccintf.PeerConnection{
					Address: "fake-peer-address",
					TLSConfig: &ccintf.TLSConfig{
						ClientCert: []byte("fake-client-cert"),
						ClientKey:  []byte("fake-client-key"),
						RootCert:   []byte("fake-root-cert"),
					},
				}
			})

			AfterEach(func() {
				if bldDir != "" {
					err := os.RemoveAll(bldDir)
					Expect(err).NotTo(HaveOccurred())
				}
			})

			It("runs the package by invoking external builder", func() {
				sess, err := builder.Run("test-ccid", bldDir, fakeConnection)
				Expect(err).NotTo(HaveOccurred())

				errCh := make(chan error)
				go func() { errCh <- sess.Wait() }()
				Eventually(errCh).Should(Receive(BeNil()))
			})
		})

		Describe("NewCommand", func() {
			It("only propagates expected variables", func() {
				var expectedEnv []string
				for _, key := range externalbuilder.DefaultPropagateEnvironment {
					if val, ok := os.LookupEnv(key); ok {
						expectedEnv = append(expectedEnv, fmt.Sprintf("%s=%s", key, val))
					}
				}

				cmd := builder.NewCommand("/usr/bin/env")
				Expect(cmd.Env).To(ConsistOf(expectedEnv))

				output, err := cmd.CombinedOutput()
				Expect(err).NotTo(HaveOccurred())
				env := strings.Split(strings.TrimSuffix(string(output), "\n"), "\n")
				Expect(env).To(ConsistOf(expectedEnv))
			})
		})
	})

	Describe("SanitizeCCIDPath", func() {
		It("forbids the set of forbidden windows characters", func() {
			sanitizedPath := externalbuilder.SanitizeCCIDPath(`<>:"/\|?*&`)
			Expect(sanitizedPath).To(Equal("----------"))
		})
	})
})
