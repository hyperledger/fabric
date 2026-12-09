/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package smartbft

import (
	"testing"

	"github.com/hyperledger/SmartBFT/smartbftprotos"
	cb "github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestGetViewMetadataFromBlockIgnoresCommitView(t *testing.T) {
	block := protoutil.NewBlock(1, nil)
	block.Metadata.Metadata[cb.BlockMetadataIndex_SIGNATURES] = protoutil.MarshalOrPanic(&cb.Metadata{
		Value: protoutil.MarshalOrPanic(&cb.OrdererBlockMetadata{
			ConsenterMetadata: protoutil.MarshalOrPanic(&smartbftprotos.ViewMetadata{
				ViewId:         7,
				LatestSequence: 3,
			}),
			CommitView: proto.Uint64(42),
		}),
	})

	viewMetadata, err := getViewMetadataFromBlock(block)
	require.NoError(t, err)
	require.Equal(t, uint64(7), viewMetadata.GetViewId())
	require.Equal(t, uint64(3), viewMetadata.GetLatestSequence())
}
