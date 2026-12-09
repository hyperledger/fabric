/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package protoutil_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/asn1"
	"errors"
	"math"
	"testing"

	cb "github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	configtxtest "github.com/hyperledger/fabric/common/configtx/test"
	"github.com/hyperledger/fabric/common/util"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/hyperledger/fabric/protoutil/mocks"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

var testChannelID = "myuniquetestchainid"

func TestNewBlock(t *testing.T) {
	var block *cb.Block
	require.Nil(t, block.GetHeader())
	require.Nil(t, block.GetData())
	require.Nil(t, block.GetMetadata())

	data := &cb.BlockData{
		Data: [][]byte{{0, 1, 2}},
	}
	block = protoutil.NewBlock(uint64(0), []byte("datahash"))
	require.Equal(t, []byte("datahash"), block.GetHeader().GetPreviousHash(), "Incorrect previous hash")
	require.NotNil(t, block.GetData())
	require.NotNil(t, block.GetMetadata())
	block.GetHeader().DataHash = protoutil.ComputeBlockDataHash(data)

	dataHash := protoutil.ComputeBlockDataHash(data)

	asn1Bytes, err := asn1.Marshal(struct {
		Number       int64
		PreviousHash []byte
		DataHash     []byte
	}{
		Number:       0,
		DataHash:     dataHash,
		PreviousHash: []byte("datahash"),
	})
	headerHash := sha256.Sum256(asn1Bytes)
	require.NoError(t, err)
	require.Equal(t, asn1Bytes, protoutil.BlockHeaderBytes(block.GetHeader()), "Incorrect marshaled blockheader bytes")
	require.Equal(t, headerHash[:], protoutil.BlockHeaderHash(block.GetHeader()), "Incorrect blockheader hash")
}

func TestGoodBlockHeaderBytes(t *testing.T) {
	goodBlockHeader := &cb.BlockHeader{
		Number:       1,
		PreviousHash: []byte("foo"),
		DataHash:     []byte("bar"),
	}

	_ = protoutil.BlockHeaderBytes(goodBlockHeader) // Should not panic

	goodBlockHeaderMaxNumber := &cb.BlockHeader{
		Number:       math.MaxUint64,
		PreviousHash: []byte("foo"),
		DataHash:     []byte("bar"),
	}

	_ = protoutil.BlockHeaderBytes(goodBlockHeaderMaxNumber) // Should not panic
}

func TestGetChannelIDFromBlockBytes(t *testing.T) {
	gb, err := configtxtest.MakeGenesisBlock(testChannelID)
	require.NoError(t, err, "Failed to create test configuration block")
	bytes, err := proto.Marshal(gb)
	require.NoError(t, err)
	cid, err := protoutil.GetChannelIDFromBlockBytes(bytes)
	require.NoError(t, err)
	require.Equal(t, testChannelID, cid, "Failed to return expected chain ID")

	// bad block bytes
	_, err = protoutil.GetChannelIDFromBlockBytes([]byte("bad block"))
	require.Error(t, err, "Expected error with malformed block bytes")
}

func TestGetChannelIDFromBlock(t *testing.T) {
	var err error
	var gb *cb.Block
	var cid string

	// nil block
	_, err = protoutil.GetChannelIDFromBlock(gb)
	require.Error(t, err, "Expected error getting channel id from nil block")

	gb, err = configtxtest.MakeGenesisBlock(testChannelID)
	require.NoError(t, err, "Failed to create test configuration block")

	cid, err = protoutil.GetChannelIDFromBlock(gb)
	require.NoError(t, err, "Failed to get chain ID from block")
	require.Equal(t, testChannelID, cid, "Failed to return expected chain ID")

	// missing data
	badBlock := gb
	badBlock.Data = nil
	_, err = protoutil.GetChannelIDFromBlock(badBlock)
	require.Error(t, err, "Expected error with missing block data")

	// no envelope
	badBlock = &cb.Block{
		Data: &cb.BlockData{
			Data: [][]byte{[]byte("bad envelope")},
		},
	}
	_, err = protoutil.GetChannelIDFromBlock(badBlock)
	require.Error(t, err, "Expected error with no envelope in data")

	// bad payload
	env, _ := proto.Marshal(&cb.Envelope{
		Payload: []byte("bad payload"),
	})
	badBlock = &cb.Block{
		Data: &cb.BlockData{
			Data: [][]byte{env},
		},
	}
	_, err = protoutil.GetChannelIDFromBlock(badBlock)
	require.Error(t, err, "Expected error - malformed payload")

	// bad channel header
	payload, _ := proto.Marshal(&cb.Payload{
		Header: &cb.Header{
			ChannelHeader: []byte("bad header"),
		},
	})
	env, _ = proto.Marshal(&cb.Envelope{
		Payload: payload,
	})
	badBlock = &cb.Block{
		Data: &cb.BlockData{
			Data: [][]byte{env},
		},
	}
	_, err = protoutil.GetChannelIDFromBlock(badBlock)
	require.Error(t, err, "Expected error with malformed channel header")

	// nil payload header
	payload, _ = proto.Marshal(&cb.Payload{})
	env, _ = proto.Marshal(&cb.Envelope{
		Payload: payload,
	})
	badBlock = &cb.Block{
		Data: &cb.BlockData{
			Data: [][]byte{env},
		},
	}
	_, err = protoutil.GetChannelIDFromBlock(badBlock)
	require.Error(t, err, "Expected error when payload header is nil")
}

func TestGetBlockFromBlockBytes(t *testing.T) {
	testChainID := "myuniquetestchainid"
	gb, err := configtxtest.MakeGenesisBlock(testChainID)
	require.NoError(t, err, "Failed to create test configuration block")
	blockBytes, err := protoutil.Marshal(gb)
	require.NoError(t, err, "Failed to marshal block")
	_, err = protoutil.UnmarshalBlock(blockBytes)
	require.NoError(t, err, "to get block from block bytes")

	// bad block bytes
	_, err = protoutil.UnmarshalBlock([]byte("bad block"))
	require.Error(t, err, "Expected error for malformed block bytes")
}

func TestGetMetadataFromBlock(t *testing.T) {
	t.Run("new block", func(t *testing.T) {
		block := protoutil.NewBlock(0, nil)
		md, err := protoutil.GetMetadataFromBlock(block, cb.BlockMetadataIndex_ORDERER)
		require.NoError(t, err, "Unexpected error extracting metadata from new block")
		require.Nil(t, md.GetValue(), "Expected metadata field value to be nil")
		require.Empty(t, md.GetValue(), "Expected length of metadata field value to be 0")
		md = protoutil.GetMetadataFromBlockOrPanic(block, cb.BlockMetadataIndex_ORDERER)
		require.NotNil(t, md, "Expected to get metadata from block")
	})
	t.Run("no metadata", func(t *testing.T) {
		block := protoutil.NewBlock(0, nil)
		block.Metadata = nil
		_, err := protoutil.GetMetadataFromBlock(block, cb.BlockMetadataIndex_ORDERER)
		require.Error(t, err, "Expected error with nil metadata")
		require.Contains(t, err.Error(), "no metadata in block")
	})
	t.Run("no metadata at index", func(t *testing.T) {
		block := protoutil.NewBlock(0, nil)
		block.Metadata.Metadata = [][]byte{{1, 2, 3}}
		_, err := protoutil.GetMetadataFromBlock(block, cb.BlockMetadataIndex_LAST_CONFIG)
		require.Error(t, err, "Expected error with nil metadata")
		require.Contains(t, err.Error(), "no metadata at index")
	})
	t.Run("malformed metadata", func(t *testing.T) {
		block := protoutil.NewBlock(0, nil)
		block.Metadata.Metadata[cb.BlockMetadataIndex_ORDERER] = []byte("bad metadata")
		_, err := protoutil.GetMetadataFromBlock(block, cb.BlockMetadataIndex_ORDERER)
		require.Error(t, err, "Expected error with malformed metadata")
		require.Contains(t, err.Error(), "error unmarshalling metadata at index [ORDERER]")
		require.Panics(t, func() {
			_ = protoutil.GetMetadataFromBlockOrPanic(block, cb.BlockMetadataIndex_ORDERER)
		}, "Expected panic with malformed metadata")
	})
}

func TestGetConsenterMetadataFromBlock(t *testing.T) {
	cases := []struct {
		name       string
		value      []byte
		signatures []byte
		orderer    []byte
		pass       bool
	}{
		{
			name:       "empty",
			value:      nil,
			signatures: nil,
			orderer:    nil,
			pass:       true,
		},
		{
			name:  "signature only",
			value: []byte("hello"),
			signatures: protoutil.MarshalOrPanic(&cb.Metadata{
				Value: protoutil.MarshalOrPanic(&cb.OrdererBlockMetadata{
					ConsenterMetadata: protoutil.MarshalOrPanic(&cb.Metadata{Value: []byte("hello")}),
				}),
			}),
			orderer: nil,
			pass:    true,
		},
		{
			name:       "orderer only",
			value:      []byte("hello"),
			signatures: nil,
			orderer:    protoutil.MarshalOrPanic(&cb.Metadata{Value: []byte("hello")}),
			pass:       true,
		},
		{
			name:  "both signatures and orderer",
			value: []byte("hello"),
			signatures: protoutil.MarshalOrPanic(&cb.Metadata{
				Value: protoutil.MarshalOrPanic(&cb.OrdererBlockMetadata{
					ConsenterMetadata: protoutil.MarshalOrPanic(&cb.Metadata{Value: []byte("hello")}),
				}),
			}),
			orderer: protoutil.MarshalOrPanic(&cb.Metadata{Value: []byte("hello")}),
			pass:    true,
		},
		{
			name:       "malformed OrdererBlockMetadata",
			signatures: protoutil.MarshalOrPanic(&cb.Metadata{Value: []byte("malformed")}),
			orderer:    nil,
			pass:       false,
		},
	}

	for _, test := range cases {
		block := protoutil.NewBlock(0, nil)
		block.Metadata.Metadata[cb.BlockMetadataIndex_SIGNATURES] = test.signatures
		block.Metadata.Metadata[cb.BlockMetadataIndex_ORDERER] = test.orderer
		result, err := protoutil.GetConsenterMetadataFromBlock(block)

		if test.pass {
			require.NoError(t, err)
			require.Equal(t, result.GetValue(), test.value)
		} else {
			require.Error(t, err)
		}
	}
}

func TestInitBlockMeta(t *testing.T) {
	// block with no metadata
	block := &cb.Block{}
	protoutil.InitBlockMetadata(block)
	// should have 3 entries
	require.Len(t, block.GetMetadata().GetMetadata(), 5, "Expected block to have 5 metadata entries")

	// block with a single entry
	block = &cb.Block{
		Metadata: &cb.BlockMetadata{},
	}
	block.Metadata.Metadata = append(block.Metadata.Metadata, []byte{})
	protoutil.InitBlockMetadata(block)
	// should have 3 entries
	require.Len(t, block.GetMetadata().GetMetadata(), 5, "Expected block to have 5 metadata entries")
}

func TestCopyBlockMetadata(t *testing.T) {
	srcBlock := protoutil.NewBlock(0, nil)
	dstBlock := &cb.Block{}

	metadata, _ := proto.Marshal(&cb.Metadata{
		Value: []byte("orderer metadata"),
	})
	srcBlock.Metadata.Metadata[cb.BlockMetadataIndex_ORDERER] = metadata
	protoutil.CopyBlockMetadata(srcBlock, dstBlock)

	// check that the copy worked
	require.Len(t, dstBlock.GetMetadata().GetMetadata(), len(srcBlock.GetMetadata().GetMetadata()),
		"Expected target block to have same number of metadata entries after copy")
	require.Equal(t, metadata, dstBlock.GetMetadata().GetMetadata()[cb.BlockMetadataIndex_ORDERER],
		"Unexpected metadata from target block")
}

func TestGetLastConfigIndexFromBlock(t *testing.T) {
	index := uint64(2)
	block := protoutil.NewBlock(0, nil)

	t.Run("block with last config metadata in signatures field", func(t *testing.T) {
		block.Metadata.Metadata[cb.BlockMetadataIndex_SIGNATURES] = protoutil.MarshalOrPanic(&cb.Metadata{
			Value: protoutil.MarshalOrPanic(&cb.OrdererBlockMetadata{
				LastConfig: &cb.LastConfig{Index: 2},
			}),
		})
		result, err := protoutil.GetLastConfigIndexFromBlock(block)
		require.NoError(t, err, "Unexpected error returning last config index")
		require.Equal(t, index, result, "Unexpected last config index returned from block")
		result = protoutil.GetLastConfigIndexFromBlockOrPanic(block)
		require.Equal(t, index, result, "Unexpected last config index returned from block")
	})

	t.Run("block with malformed signatures", func(t *testing.T) {
		block.Metadata.Metadata[cb.BlockMetadataIndex_SIGNATURES] = []byte("apple")
		_, err := protoutil.GetLastConfigIndexFromBlock(block)
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to retrieve metadata: error unmarshalling metadata at index [SIGNATURES]")
	})

	t.Run("block with malformed orderer block metadata", func(t *testing.T) {
		block.Metadata.Metadata[cb.BlockMetadataIndex_SIGNATURES] = protoutil.MarshalOrPanic(&cb.Metadata{Value: []byte("banana")})
		_, err := protoutil.GetLastConfigIndexFromBlock(block)
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to unmarshal orderer block metadata")
	})

	// TODO: FAB-15864 remove the tests below when we stop supporting upgrade from
	//       pre-1.4.1 orderer
	t.Run("block with deprecated (pre-1.4.1) last config", func(t *testing.T) {
		block = protoutil.NewBlock(0, nil)
		block.Metadata.Metadata[cb.BlockMetadataIndex_LAST_CONFIG] = protoutil.MarshalOrPanic(&cb.Metadata{
			Value: protoutil.MarshalOrPanic(&cb.LastConfig{
				Index: index,
			}),
		})
		result, err := protoutil.GetLastConfigIndexFromBlock(block)
		require.NoError(t, err, "Unexpected error returning last config index")
		require.Equal(t, index, result, "Unexpected last config index returned from block")
		result = protoutil.GetLastConfigIndexFromBlockOrPanic(block)
		require.Equal(t, index, result, "Unexpected last config index returned from block")
	})

	t.Run("malformed metadata", func(t *testing.T) {
		block.Metadata.Metadata[cb.BlockMetadataIndex_LAST_CONFIG] = []byte("bad metadata")
		_, err := protoutil.GetLastConfigIndexFromBlock(block)
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to retrieve metadata: error unmarshalling metadata at index [LAST_CONFIG]")
	})

	t.Run("malformed last config", func(t *testing.T) {
		block.Metadata.Metadata[cb.BlockMetadataIndex_LAST_CONFIG] = protoutil.MarshalOrPanic(&cb.Metadata{
			Value: []byte("bad last config"),
		})
		_, err := protoutil.GetLastConfigIndexFromBlock(block)
		require.Error(t, err, "Expected error with malformed last config metadata")
		require.Contains(t, err.Error(), "error unmarshalling LastConfig")
		require.Panics(t, func() {
			_ = protoutil.GetLastConfigIndexFromBlockOrPanic(block)
		}, "Expected panic with malformed last config metadata")
	})
}

func TestBlockSignatureVerifierEmptyMetadata(t *testing.T) {
	policies := mocks.Policy{}

	verify := protoutil.BlockSignatureVerifier(true, nil, &policies)

	header := &cb.BlockHeader{}
	md := &cb.BlockMetadata{}

	err := verify(header, md)
	require.ErrorContains(t, err, "no signatures in block metadata")
}

func TestBlockSignatureVerifierByIdentifier(t *testing.T) {
	consenters := []*cb.Consenter{
		{
			Id:       1,
			Host:     "host1",
			Port:     8001,
			MspId:    "msp1",
			Identity: []byte("identity1"),
		},
		{
			Id:       2,
			Host:     "host2",
			Port:     8002,
			MspId:    "msp2",
			Identity: []byte("identity2"),
		},
		{
			Id:       3,
			Host:     "host3",
			Port:     8003,
			MspId:    "msp3",
			Identity: []byte("identity3"),
		},
	}

	policies := mocks.Policy{}

	verify := protoutil.BlockSignatureVerifier(true, consenters, &policies)

	header := &cb.BlockHeader{}
	md := &cb.BlockMetadata{
		Metadata: [][]byte{
			protoutil.MarshalOrPanic(&cb.Metadata{Signatures: []*cb.MetadataSignature{
				{
					Signature:        []byte{},
					IdentifierHeader: protoutil.MarshalOrPanic(&cb.IdentifierHeader{Identifier: 1}),
				},
				{
					Signature:        []byte{},
					IdentifierHeader: protoutil.MarshalOrPanic(&cb.IdentifierHeader{Identifier: 3}),
				},
			}}),
		},
	}

	err := verify(header, md)
	require.NoError(t, err)
	signatureSet := policies.EvaluateSignedDataArgsForCall(0)
	require.Len(t, signatureSet, 2)
	require.Equal(t, protoutil.MarshalOrPanic(&msp.SerializedIdentity{Mspid: "msp1", IdBytes: []byte("identity1")}), signatureSet[0].Identity)
	require.Equal(t, protoutil.MarshalOrPanic(&msp.SerializedIdentity{Mspid: "msp3", IdBytes: []byte("identity3")}), signatureSet[1].Identity)
}

func TestBlockSignatureVerifierByCreator(t *testing.T) {
	consenters := []*cb.Consenter{
		{
			Id:       1,
			Host:     "host1",
			Port:     8001,
			MspId:    "msp1",
			Identity: []byte("identity1"),
		},
		{
			Id:       2,
			Host:     "host2",
			Port:     8002,
			MspId:    "msp2",
			Identity: []byte("identity2"),
		},
		{
			Id:       3,
			Host:     "host3",
			Port:     8003,
			MspId:    "msp3",
			Identity: []byte("identity3"),
		},
	}

	policies := mocks.Policy{}

	verify := protoutil.BlockSignatureVerifier(true, consenters, &policies)

	header := &cb.BlockHeader{}
	md := &cb.BlockMetadata{
		Metadata: [][]byte{
			protoutil.MarshalOrPanic(&cb.Metadata{Signatures: []*cb.MetadataSignature{
				{
					Signature:       []byte{},
					SignatureHeader: protoutil.MarshalOrPanic(&cb.SignatureHeader{Creator: []byte("creator1")}),
				},
			}}),
		},
	}

	err := verify(header, md)
	require.NoError(t, err)
	signatureSet := policies.EvaluateSignedDataArgsForCall(0)
	require.Len(t, signatureSet, 1)
	require.Equal(t, []byte("creator1"), signatureSet[0].Identity)
}

func TestBlockSignatureVerifierAndMixedCommitViews(t *testing.T) {
	consenters := []*cb.Consenter{
		{
			Id:       1,
			Host:     "host1",
			Port:     8001,
			MspId:    "msp1",
			Identity: []byte("identity1"),
		},
		{
			Id:       2,
			Host:     "host2",
			Port:     8002,
			MspId:    "msp2",
			Identity: []byte("identity2"),
		},
		{
			Id:       3,
			Host:     "host3",
			Port:     8003,
			MspId:    "msp3",
			Identity: []byte("identity3"),
		},
		{
			Id:       4,
			Host:     "host4",
			Port:     8004,
			MspId:    "msp4",
			Identity: []byte("identity4"),
		},
	}

	const quorum = 3

	policies := &mocks.Policy{}
	policies.EvaluateSignedDataStub = func(signatureSet []*protoutil.SignedData) error {
		// Like SignatureSetToValidIdentities followed by an NOutOf(3 of 4) policy:
		// signatures that don't verify against the data are dropped, and the rest
		// must satisfy the quorum.
		var valid int
		for _, signedData := range signatureSet {
			sum := sha256.Sum256(signedData.Data)
			if bytes.Equal(sum[:], signedData.Signature) {
				valid++
			}
		}
		if valid < quorum {
			return errors.New("not enough valid signatures")
		}
		return nil
	}

	verify := protoutil.BlockSignatureVerifier(true, consenters, policies)

	header := &cb.BlockHeader{Number: 1}
	sign := func(ordererBlockMetadata []byte, identifier uint32) *cb.MetadataSignature {
		identifierHeader := protoutil.MarshalOrPanic(&cb.IdentifierHeader{Identifier: identifier})
		sum := sha256.Sum256(util.ConcatenateBytes(ordererBlockMetadata, identifierHeader, protoutil.BlockHeaderBytes(header)))
		return &cb.MetadataSignature{
			Signature:        sum[:],
			IdentifierHeader: identifierHeader,
		}
	}

	view0 := protoutil.MarshalOrPanic(&cb.OrdererBlockMetadata{CommitView: proto.Uint64(0)})
	view42 := protoutil.MarshalOrPanic(&cb.OrdererBlockMetadata{CommitView: proto.Uint64(42)})

	t.Run("quorum over the same view", func(t *testing.T) {
		md := &cb.BlockMetadata{
			Metadata: [][]byte{
				protoutil.MarshalOrPanic(&cb.Metadata{
					Value: view0,
					Signatures: []*cb.MetadataSignature{
						sign(view0, 1),
						sign(view0, 2),
						sign(view0, 3),
					},
				}),
			},
		}
		require.NoError(t, verify(header, md))
	})

	t.Run("quorum over one view and an extra signature over another", func(t *testing.T) {
		md := &cb.BlockMetadata{
			Metadata: [][]byte{
				protoutil.MarshalOrPanic(&cb.Metadata{
					Value: view0,
					Signatures: []*cb.MetadataSignature{
						sign(view0, 1),
						sign(view0, 2),
						sign(view0, 3),
						sign(view42, 4),
					},
				}),
			},
		}
		// The extra signature is dropped by the policy, so the block is still a valid
		// view-0 decision. BlockSignatureVerifier alone does not reject extra signatures
		// over another view.
		require.NoError(t, verify(header, md))
	})

	t.Run("no quorum over one view", func(t *testing.T) {
		md := &cb.BlockMetadata{
			Metadata: [][]byte{
				protoutil.MarshalOrPanic(&cb.Metadata{
					Value: view0,
					Signatures: []*cb.MetadataSignature{
						sign(view0, 1),
						sign(view0, 2),
						sign(view42, 3),
						sign(view42, 4),
					},
				}),
			},
		}
		require.ErrorContains(t, verify(header, md), "not enough valid signatures")
	})
}

// Orderers and peers verify blocks they pull with BlockSignatureVerifier. A node
// that joins after the upgrade pulls blocks from both sides of the upgrade:
// legacy blocks without a commit view and new blocks with one. The old SmartBFT
// binary is not available to produce legacy blocks, so build the legacy metadata
// by hand.
func TestBlockSignatureVerifierAcceptsBlocksAcrossUpgradeBoundary(t *testing.T) {
	consenters := []*cb.Consenter{
		{Id: 1, Host: "host1", Port: 8001, MspId: "msp1", Identity: []byte("identity1")},
		{Id: 2, Host: "host2", Port: 8002, MspId: "msp2", Identity: []byte("identity2")},
		{Id: 3, Host: "host3", Port: 8003, MspId: "msp3", Identity: []byte("identity3")},
		{Id: 4, Host: "host4", Port: 8004, MspId: "msp4", Identity: []byte("identity4")},
	}

	policies := &mocks.Policy{}
	policies.EvaluateSignedDataStub = func(signatureSet []*protoutil.SignedData) error {
		var valid int
		for _, signedData := range signatureSet {
			sum := sha256.Sum256(signedData.Data)
			if bytes.Equal(sum[:], signedData.Signature) {
				valid++
			}
		}
		if valid < 3 {
			return errors.New("not enough valid signatures")
		}
		return nil
	}

	verify := protoutil.BlockSignatureVerifier(true, consenters, policies)

	sign := func(header *cb.BlockHeader, ordererBlockMetadata []byte, identifier uint32) *cb.MetadataSignature {
		identifierHeader := protoutil.MarshalOrPanic(&cb.IdentifierHeader{Identifier: identifier})
		sum := sha256.Sum256(util.ConcatenateBytes(ordererBlockMetadata, identifierHeader, protoutil.BlockHeaderBytes(header)))
		return &cb.MetadataSignature{
			Signature:        sum[:],
			IdentifierHeader: identifierHeader,
		}
	}

	legacyHeader := &cb.BlockHeader{Number: 1}
	upgradedHeader := &cb.BlockHeader{Number: 2, PreviousHash: protoutil.BlockHeaderHash(legacyHeader)}
	consenterMetadata := []byte{1, 2, 3}

	legacyMetadata := protoutil.MarshalOrPanic(&cb.OrdererBlockMetadata{
		LastConfig:        &cb.LastConfig{Index: 0},
		ConsenterMetadata: consenterMetadata,
	})
	upgradedMetadata := protoutil.MarshalOrPanic(&cb.OrdererBlockMetadata{
		LastConfig:        &cb.LastConfig{Index: 0},
		ConsenterMetadata: consenterMetadata,
		CommitView:        proto.Uint64(0),
	})

	for _, testCase := range []struct {
		name     string
		header   *cb.BlockHeader
		metadata []byte
	}{
		{name: "legacy block without commit view", header: legacyHeader, metadata: legacyMetadata},
		{name: "block with commit view", header: upgradedHeader, metadata: upgradedMetadata},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			md := &cb.BlockMetadata{
				Metadata: [][]byte{
					protoutil.MarshalOrPanic(&cb.Metadata{
						Value: testCase.metadata,
						Signatures: []*cb.MetadataSignature{
							sign(testCase.header, testCase.metadata, 1),
							sign(testCase.header, testCase.metadata, 2),
							sign(testCase.header, testCase.metadata, 3),
						},
					}),
				},
			}
			require.NoError(t, verify(testCase.header, md))
		})
	}
}

func TestVerifyTransactionsAreWellFormed(t *testing.T) {
	originalBlock := &cb.Block{
		Data: &cb.BlockData{
			Data: [][]byte{
				marshalOrPanic(&cb.Envelope{
					Payload:   []byte{1, 2, 3},
					Signature: []byte{4, 5, 6},
				}),
				marshalOrPanic(&cb.Envelope{
					Payload:   []byte{7, 8, 9},
					Signature: []byte{10, 11, 12},
				}),
			},
		},
	}

	forgedBlock := proto.Clone(originalBlock).(*cb.Block)
	tmp := make([]byte, len(forgedBlock.GetData().GetData()[0])+len(forgedBlock.GetData().GetData()[1]))
	copy(tmp, forgedBlock.GetData().GetData()[0])
	copy(tmp[len(forgedBlock.GetData().GetData()[0]):], forgedBlock.GetData().GetData()[1])
	forgedBlock.Data.Data = [][]byte{tmp} // Replace transactions {0,1} with transaction {0 || 1}

	configTx := protoutil.MarshalOrPanic(&cb.Envelope{
		Payload: protoutil.MarshalOrPanic(&cb.Payload{
			Header: &cb.Header{
				ChannelHeader: protoutil.MarshalOrPanic(&cb.ChannelHeader{
					Type: int32(cb.HeaderType_CONFIG),
				}),
			},
		}),
		Signature: []byte{1, 2, 3},
	})
	endorserTx := protoutil.MarshalOrPanic(&cb.Envelope{
		Payload: protoutil.MarshalOrPanic(&cb.Payload{
			Header: &cb.Header{
				ChannelHeader: protoutil.MarshalOrPanic(&cb.ChannelHeader{
					Type: int32(cb.HeaderType_ENDORSER_TRANSACTION),
				}),
			},
		}),
		Signature: []byte{4, 5, 6},
	})
	concatenatedConfigTx := append(append([]byte{}, endorserTx...), configTx...)

	for _, tst := range []struct {
		name          string
		expectedError string
		block         *cb.Block
	}{
		{
			name: "config block",
			block: &cb.Block{Data: &cb.BlockData{
				Data: [][]byte{
					protoutil.MarshalOrPanic(
						&cb.Envelope{
							Payload: protoutil.MarshalOrPanic(&cb.Payload{
								Header: &cb.Header{
									ChannelHeader: protoutil.MarshalOrPanic(&cb.ChannelHeader{
										Type: int32(cb.HeaderType_CONFIG),
									}),
								},
							}),
						},
					),
				},
			}},
		},
		{
			name:          "config block with concatenated transaction",
			block:         &cb.Block{Data: &cb.BlockData{Data: [][]byte{concatenatedConfigTx}}},
			expectedError: "trailing bytes",
		},
		{
			name:          "no block data",
			block:         &cb.Block{},
			expectedError: "empty block",
		},
		{
			name:          "no transactions",
			block:         &cb.Block{Data: &cb.BlockData{}},
			expectedError: "empty block",
		},
		{
			name: "single transaction",
			block: &cb.Block{Data: &cb.BlockData{Data: [][]byte{marshalOrPanic(&cb.Envelope{
				Payload:   []byte{1, 2, 3},
				Signature: []byte{4, 5, 6},
			})}}},
		},
		{
			name:  "good block",
			block: originalBlock,
		},
		{
			name:          "forged block",
			block:         forgedBlock,
			expectedError: "transaction 0 has 10 trailing bytes",
		},
		{
			name:          "no signature",
			expectedError: "transaction 0 has no signature",
			block: &cb.Block{
				Data: &cb.BlockData{
					Data: [][]byte{
						marshalOrPanic(&cb.Envelope{
							Payload: []byte{1, 2, 3},
						}),
					},
				},
			},
		},
		{
			name:          "no payload",
			expectedError: "transaction 0 has no payload",
			block: &cb.Block{
				Data: &cb.BlockData{
					Data: [][]byte{
						marshalOrPanic(&cb.Envelope{
							Signature: []byte{4, 5, 6},
						}),
					},
				},
			},
		},
		{
			name:          "transaction invalid",
			expectedError: "cannot parse invalid wire-format data",
			block: &cb.Block{
				Data: &cb.BlockData{
					Data: [][]byte{
						marshalOrPanic(&cb.Envelope{
							Payload:   []byte{1, 2, 3},
							Signature: []byte{4, 5, 6},
						})[9:],
					},
				},
			},
		},
	} {
		t.Run(tst.name, func(t *testing.T) {
			if tst.block == nil || tst.block.GetData() == nil {
				err := protoutil.VerifyTransactionsAreWellFormed(tst.block.GetData())
				require.EqualError(t, err, "empty block")
			} else {
				err := protoutil.VerifyTransactionsAreWellFormed(tst.block.GetData())
				if tst.expectedError == "" {
					require.NoError(t, err)
				} else {
					require.Contains(t, err.Error(), tst.expectedError)
				}
			}
		})
	}
}
