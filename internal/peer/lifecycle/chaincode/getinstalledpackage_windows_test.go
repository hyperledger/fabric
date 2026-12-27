/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package chaincode_test

import (
	"os"
	"path/filepath"
	"testing"

	pb "github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/internal/peer/lifecycle/chaincode"
	"github.com/hyperledger/fabric/internal/peer/lifecycle/chaincode/mock"
	"github.com/stretchr/testify/require"
)

// On Windows a colon in a file name selects a drive or a stream, so the
// package is written under the name the peer stores it under.
func TestGetInstalledPackageWritesInsideOutputDirectoryOnWindows(t *testing.T) {
	for _, packageID := range []string{"D:pkgFile", "a:0123456789abcdef"} {
		for _, outputDir := range []string{"", t.TempDir()} {
			endorser := &mock.EndorserClient{}
			endorser.ProcessProposalReturns(&pb.ProposalResponse{Response: &pb.Response{Status: 200}}, nil)
			writer := &mock.Writer{}
			getter := &chaincode.InstalledPackageGetter{
				Input:          &chaincode.GetInstalledPackageInput{PackageID: packageID, OutputDirectory: outputDir},
				EndorserClient: endorser,
				Writer:         writer,
				Signer:         &mock.Signer{},
			}
			require.NoError(t, getter.Get())

			dir, name, _ := writer.WriteFileArgsForCall(0)
			expectedDir := outputDir
			if expectedDir == "" {
				wd, err := os.Getwd()
				require.NoError(t, err)
				expectedDir = wd
			}
			require.Equal(t, expectedDir, dir)
			require.Equal(t, filepath.Base(name), name)
			require.NotContains(t, name, ":")
		}
	}
}

// On Windows 10 and older a device name stays reserved after the colon is
// replaced, even with an extension.
func TestGetInstalledPackageRejectsReservedNameOnWindows(t *testing.T) {
	endorser := &mock.EndorserClient{}
	endorser.ProcessProposalReturns(&pb.ProposalResponse{Response: &pb.Response{Status: 200}}, nil)
	writer := &mock.Writer{}
	getter := &chaincode.InstalledPackageGetter{
		Input:          &chaincode.GetInstalledPackageInput{PackageID: "nul:0123", OutputDirectory: t.TempDir()},
		EndorserClient: endorser,
		Writer:         writer,
		Signer:         &mock.Signer{},
	}
	err := getter.Get()
	if filepath.IsLocal("nul.0123.tar.gz") {
		// Windows 11 and later no longer reserve a device name that has an extension.
		require.NoError(t, err)
		return
	}
	require.EqualError(t, err, "package ID 'nul:0123' cannot be used as a file name on this platform")
	require.Zero(t, writer.WriteFileCallCount())
}
