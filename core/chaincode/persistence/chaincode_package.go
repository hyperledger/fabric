/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package persistence

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json/v2"
	"io"
	"os"
	"path/filepath"
	"regexp"

	pb "github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/pkg/errors"
)

// The chaincode package is simply a .tar.gz file.  For the time being, we
// assume that the package contains a metadata.json file which contains a
// 'type', a 'path', and a 'label'.  In the future, it would be nice if we
// move to a more buildpack type system, rather than the below presented
// JAR+manifest type system, but for expediency and incremental changes,
// moving to a tar format over the proto format for a user-inspectable
// artifact seems like a good step.

const (
	// MetadataFile is the expected location of the metadata json document
	// in the top level of the chaincode package.
	MetadataFile = "metadata.json"

	// CodePackageFile is the expected location of the code package in the
	// top level of the chaincode package
	CodePackageFile = "code.tar.gz"

	// MaxDecompressedPackageSize bounds the total bytes decompressed while
	// parsing a package (entry contents, tar headers, and padding alike), so
	// a high-expansion-ratio archive cannot exhaust peer memory. Packages
	// whose decompressed form exceeds the limit are rejected.
	MaxDecompressedPackageSize = 256 << 20 // 256 MiB
)

//go:generate counterfeiter -o mock/legacy_cc_package_locator.go --fake-name LegacyCCPackageLocator . LegacyCCPackageLocator

type LegacyCCPackageLocator interface {
	GetChaincodeDepSpec(nameVersion string) (*pb.ChaincodeDeploymentSpec, error)
}

type FallbackPackageLocator struct {
	ChaincodePackageLocator *ChaincodePackageLocator
	LegacyCCPackageLocator  LegacyCCPackageLocator
}

func (fpl *FallbackPackageLocator) GetChaincodePackage(packageID string) (*ChaincodePackageMetadata, []byte, io.ReadCloser, error) {
	// XXX, this path has too many return parameters.  We could split it into two calls,
	// or, we could deserialize the metadata where it's needed.  But, as written was the
	// fastest path to fixing a bug around the mutation of metadata.
	streamer, err := fpl.ChaincodePackageLocator.packageStreamer(packageID)
	if err != nil {
		return nil, nil, nil, err
	}
	if streamer.Exists() {
		metadata, err := streamer.Metadata()
		if err != nil {
			return nil, nil, nil, errors.WithMessagef(err, "error retrieving chaincode package metadata '%s'", packageID)
		}

		mdBytes, err := streamer.MetadataBytes()
		if err != nil {
			return nil, nil, nil, errors.WithMessagef(err, "error retrieving chaincode package metadata bytes '%s'", packageID)
		}

		tarStream, err := streamer.Code()
		if err != nil {
			return nil, nil, nil, errors.WithMessagef(err, "error retrieving chaincode package code '%s'", packageID)
		}

		return metadata, mdBytes, tarStream, nil
	}

	cds, err := fpl.LegacyCCPackageLocator.GetChaincodeDepSpec(packageID)
	if err != nil {
		return nil, nil, nil, errors.WithMessagef(err, "could not get legacy chaincode package '%s'", packageID)
	}

	md := &ChaincodePackageMetadata{
		Path:  cds.GetChaincodeSpec().GetChaincodeId().GetPath(),
		Type:  cds.GetChaincodeSpec().GetType().String(),
		Label: cds.GetChaincodeSpec().GetChaincodeId().GetName(),
	}

	mdBytes, err := json.Marshal(md)
	if err != nil {
		return nil, nil, nil, errors.WithMessagef(err, "could not marshal metadata for chaincode package '%s'", packageID)
	}

	return md,
		mdBytes,
		io.NopCloser(bytes.NewBuffer(cds.GetCodePackage())),
		nil
}

type ChaincodePackageLocator struct {
	ChaincodeDir string
}

// ChaincodePackageStreamer returns a streamer for packageID. For an invalid ID
// it returns one that finds no package; GetChaincodePackage reports the error.
func (cpl *ChaincodePackageLocator) ChaincodePackageStreamer(packageID string) *ChaincodePackageStreamer {
	streamer, err := cpl.packageStreamer(packageID)
	if err != nil {
		return &ChaincodePackageStreamer{}
	}
	return streamer
}

func (cpl *ChaincodePackageLocator) packageStreamer(packageID string) (*ChaincodePackageStreamer, error) {
	if err := ValidatePackageID(packageID); err != nil {
		return nil, err
	}
	return &ChaincodePackageStreamer{
		PackagePath: filepath.Join(cpl.ChaincodeDir, CCFileName(packageID)),
	}, nil
}

type ChaincodePackageStreamer struct {
	PackagePath string
}

func (cps *ChaincodePackageStreamer) Exists() bool {
	_, err := os.Stat(cps.PackagePath)
	return err == nil
}

func (cps *ChaincodePackageStreamer) Metadata() (*ChaincodePackageMetadata, error) {
	tarFileStream, err := cps.File(MetadataFile)
	if err != nil {
		return nil, errors.WithMessage(err, "could not get metadata file")
	}

	defer tarFileStream.Close()

	metadata := &ChaincodePackageMetadata{}
	err = json.UnmarshalRead(tarFileStream, metadata)
	if err != nil {
		return nil, errors.WithMessage(err, "could not parse metadata file")
	}

	return metadata, nil
}

func (cps *ChaincodePackageStreamer) MetadataBytes() ([]byte, error) {
	tarFileStream, err := cps.File(MetadataFile)
	if err != nil {
		return nil, errors.WithMessage(err, "could not get metadata file")
	}

	defer tarFileStream.Close()

	md, err := io.ReadAll(tarFileStream)
	if err != nil {
		return nil, errors.WithMessage(err, "could read metadata file")
	}

	return md, nil
}

func (cps *ChaincodePackageStreamer) Code() (*TarFileStream, error) {
	tarFileStream, err := cps.File(CodePackageFile)
	if err != nil {
		return nil, errors.WithMessage(err, "could not get code package")
	}

	return tarFileStream, nil
}

func (cps *ChaincodePackageStreamer) File(name string) (tarFileStream *TarFileStream, err error) {
	file, err := os.Open(cps.PackagePath)
	if err != nil {
		return nil, errors.WithMessagef(err, "could not open chaincode package at '%s'", cps.PackagePath)
	}

	defer func() {
		if err != nil {
			file.Close()
		}
	}()

	// Install rejects repeated entries; refuse packages stored before it did.
	if err := checkSingleEntry(file, name); err != nil {
		return nil, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, errors.Wrapf(err, "could not rewind chaincode package at '%s'", cps.PackagePath)
	}

	gzReader, err := gzip.NewReader(file)
	if err != nil {
		return nil, errors.Wrapf(err, "error reading as gzip stream")
	}

	tarReader := tar.NewReader(gzReader)

	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}

		if err != nil {
			return nil, errors.Wrapf(err, "error inspecting next tar header")
		}

		if header.Name != name {
			continue
		}

		if header.Typeflag != tar.TypeReg {
			return nil, errors.Errorf("tar entry %s is not a regular file, type %v", header.Name, header.Typeflag)
		}

		return &TarFileStream{
			TarFile:    tarReader,
			FileStream: file,
		}, nil
	}

	return nil, errors.Errorf("did not find file '%s' in package", name)
}

// checkSingleEntry returns an error if the package in r holds name more than
// once, or decompresses to more than install accepts.
func checkSingleEntry(r io.Reader, name string) error {
	gzReader, err := gzip.NewReader(r)
	if err != nil {
		return errors.Wrapf(err, "error reading as gzip stream")
	}
	// Packages stored before install bounded the stream can expand without limit.
	limitedReader := &io.LimitedReader{R: gzReader, N: MaxDecompressedPackageSize + 1}
	tarReader := tar.NewReader(limitedReader)
	found := false
	var declared int64
	for {
		header, err := tarReader.Next()
		if limitedReader.N == 0 {
			return errors.Errorf("chaincode package exceeds the maximum decompressed size of %d bytes", MaxDecompressedPackageSize)
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return errors.Wrapf(err, "error inspecting next tar header")
		}
		// A sparse entry declares more than the stream holds; install bounds that too.
		if header.Size > MaxDecompressedPackageSize-declared {
			return errors.Errorf("chaincode package exceeds the maximum decompressed size of %d bytes", MaxDecompressedPackageSize)
		}
		declared += header.Size
		if header.Name != name {
			continue
		}
		if found {
			return errors.Errorf("chaincode package contains more than one %s", name)
		}
		found = true
	}
}

type TarFileStream struct {
	TarFile    io.Reader
	FileStream io.Closer
}

func (tfs *TarFileStream) Read(p []byte) (int, error) {
	return tfs.TarFile.Read(p)
}

func (tfs *TarFileStream) Close() error {
	return tfs.FileStream.Close()
}

// ChaincodePackage represents the un-tar-ed format of the chaincode package.
type ChaincodePackage struct {
	Metadata    *ChaincodePackageMetadata
	CodePackage []byte
	DBArtifacts []byte
}

// ChaincodePackageMetadata contains the information necessary to understand
// the embedded code package.
type ChaincodePackageMetadata struct {
	Type  string `json:"type"`
	Path  string `json:"path"`
	Label string `json:"label"`
}

// MetadataProvider provides the means to retrieve metadata
// information (for instance the DB indexes) from a code package.
type MetadataProvider interface {
	GetDBArtifacts(codePackage []byte) ([]byte, error)
}

// ChaincodePackageParser provides the ability to parse chaincode packages.
type ChaincodePackageParser struct {
	MetadataProvider MetadataProvider
}

// LabelRegexp is the regular expression controlling the allowed characters
// for the package label.
var LabelRegexp = regexp.MustCompile(`^[[:alnum:]][[:alnum:]_.+-]*$`)

// ValidateLabel return an error if the provided label contains any invalid
// characters, as determined by LabelRegexp.
func ValidateLabel(label string) error {
	if !LabelRegexp.MatchString(label) {
		return errors.Errorf("invalid label '%s'. Label must be non-empty, can only consist of alphanumerics, symbols from '.+-_', and can only begin with alphanumerics", label)
	}

	return nil
}

// Parse parses a set of bytes as a chaincode package
// and returns the parsed package as a struct
func (ccpp ChaincodePackageParser) Parse(source []byte) (*ChaincodePackage, error) {
	ccPackageMetadata, codePackage, err := ParseChaincodePackage(source)
	if err != nil {
		return nil, err
	}

	dbArtifacts, err := ccpp.MetadataProvider.GetDBArtifacts(codePackage)
	if err != nil {
		return nil, errors.WithMessage(err, "error retrieving DB artifacts from code package")
	}

	return &ChaincodePackage{
		Metadata:    ccPackageMetadata,
		CodePackage: codePackage,
		DBArtifacts: dbArtifacts,
	}, nil
}

// ParseChaincodePackage parses a set of bytes as a chaincode package
// and returns the parsed package as a metadata struct and a code package
func ParseChaincodePackage(source []byte) (*ChaincodePackageMetadata, []byte, error) {
	gzReader, err := gzip.NewReader(bytes.NewBuffer(source))
	if err != nil {
		return &ChaincodePackageMetadata{}, nil, errors.Wrapf(err, "error reading as gzip stream")
	}

	// Bound the whole decompressed stream so that decompression work is
	// capped too, not only the retained entry contents.
	limitedReader := &io.LimitedReader{R: gzReader, N: MaxDecompressedPackageSize + 1}
	tarReader := tar.NewReader(limitedReader)

	var codePackage []byte
	var ccPackageMetadata *ChaincodePackageMetadata
	var decompressedSize int64
	var unexpectedEntries int
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			if limitedReader.N == 0 {
				return ccPackageMetadata, nil, errors.Errorf("chaincode package exceeds the maximum decompressed size of %d bytes", MaxDecompressedPackageSize)
			}
			return ccPackageMetadata, nil, errors.Wrapf(err, "error inspecting next tar header")
		}

		if header.Typeflag != tar.TypeReg {
			return ccPackageMetadata, nil, errors.Errorf("tar entry %s is not a regular file, type %v", header.Name, header.Typeflag)
		}

		// tar.Reader reads exactly the declared size, so checking it against
		// the remaining budget before reading caps total allocation.
		if header.Size > MaxDecompressedPackageSize-decompressedSize {
			return ccPackageMetadata, nil, errors.Errorf("tar entry %s of size %d exceeds the maximum decompressed package size", header.Name, header.Size)
		}

		// Readers of the stored package take the first entry with a given
		// name, so a repeated entry would let them see bytes never parsed here.
		if (header.Name == MetadataFile && ccPackageMetadata != nil) || (header.Name == CodePackageFile && codePackage != nil) {
			return ccPackageMetadata, nil, errors.Errorf("chaincode package contains more than one %s", header.Name)
		}

		fileBytes, err := io.ReadAll(tarReader)
		if err != nil {
			return ccPackageMetadata, nil, errors.Wrapf(err, "could not read %s from tar", header.Name)
		}
		decompressedSize += int64(len(fileBytes))

		switch header.Name {
		case MetadataFile:
			ccPackageMetadata = &ChaincodePackageMetadata{}
			err = json.Unmarshal(fileBytes, ccPackageMetadata)
			if err != nil {
				return ccPackageMetadata, nil, errors.Wrapf(err, "could not unmarshal %s as json", MetadataFile)
			}

		case CodePackageFile:
			codePackage = fileBytes
		default:
			// Rate-limit: a bomb of unexpected entries must not flood the log.
			if unexpectedEntries < 3 {
				logger.Warningf("Encountered unexpected file '%s' in top level of chaincode package", header.Name)
			}
			unexpectedEntries++
		}
	}

	// A cleanly terminated stream that exhausted the limit was truncated.
	if limitedReader.N == 0 {
		return ccPackageMetadata, nil, errors.Errorf("chaincode package exceeds the maximum decompressed size of %d bytes", MaxDecompressedPackageSize)
	}

	if unexpectedEntries > 3 {
		logger.Warningf("Encountered %d unexpected files in top level of chaincode package", unexpectedEntries)
	}

	if codePackage == nil {
		return ccPackageMetadata, nil, errors.Errorf("did not find a code package inside the package")
	}

	if ccPackageMetadata == nil {
		return ccPackageMetadata, nil, errors.Errorf("did not find any package metadata (missing %s)", MetadataFile)
	}

	if err = ValidateLabel(ccPackageMetadata.Label); err != nil {
		return ccPackageMetadata, nil, err
	}

	return ccPackageMetadata, codePackage, nil
}
