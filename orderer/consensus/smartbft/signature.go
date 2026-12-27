/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package smartbft

import (
	"encoding/asn1"
	"math/big"

	"github.com/hyperledger/SmartBFT/pkg/types"
	cb "github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric/common/util"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/proto"
)

// Signature implementation
type Signature struct {
	IdentifierHeader     []byte
	BlockHeader          []byte
	OrdererBlockMetadata []byte
}

// Unmarshal the signature
func (sig *Signature) Unmarshal(bytes []byte) error {
	_, err := asn1.Unmarshal(bytes, sig)
	return err
}

// Marshal the signature
func (sig *Signature) Marshal() []byte {
	bytes, err := asn1.Marshal(*sig)
	if err != nil {
		panic(err)
	}
	return bytes
}

// AsBytes returns the message to sign
func (sig *Signature) AsBytes() []byte {
	msg2Sign := util.ConcatenateBytes(sig.OrdererBlockMetadata, sig.IdentifierHeader, sig.BlockHeader)
	return msg2Sign
}

// ProposalToBlock marshals the proposal the block
func ProposalToBlock(proposal types.Proposal) (*cb.Block, error) {
	return proposalToBlock(proposal, nil)
}

// proposalToBlock is ProposalToBlock with an optional check of the block header and the still encoded
// block data and metadata, which runs before either of them is unmarshalled.
func proposalToBlock(proposal types.Proposal, checkEncoded func(*cb.BlockHeader, *ByteBufferTuple) error) (*cb.Block, error) {
	header, tuple, err := decodeProposalHeader(proposal)
	if err != nil {
		return nil, err
	}

	if checkEncoded != nil {
		if err := checkEncoded(header, tuple); err != nil {
			return nil, err
		}
	}

	block := &cb.Block{
		Header:   header,
		Data:     &cb.BlockData{},
		Metadata: &cb.BlockMetadata{},
	}
	if err := proto.Unmarshal(tuple.A, block.GetData()); err != nil {
		return nil, errors.Wrap(err, "bad payload")
	}

	if err := proto.Unmarshal(tuple.B, block.GetMetadata()); err != nil {
		return nil, errors.Wrap(err, "bad metadata")
	}
	return block, nil
}

// decodeProposalHeader decodes the block header of a proposal and splits its payload into the still
// encoded block data and metadata.
func decodeProposalHeader(proposal types.Proposal) (*cb.BlockHeader, *ByteBufferTuple, error) {
	if len(proposal.Header) == 0 {
		return nil, nil, errors.New("proposal header cannot be nil")
	}

	hdr := &asn1Header{}
	if _, err := asn1.Unmarshal(proposal.Header, hdr); err != nil {
		return nil, nil, errors.Wrap(err, "bad header")
	}

	if len(proposal.Payload) == 0 {
		return nil, nil, errors.New("proposal payload cannot be nil")
	}

	tuple := &ByteBufferTuple{}
	if err := tuple.FromBytes(proposal.Payload); err != nil {
		return nil, nil, errors.Wrap(err, "bad payload and metadata tuple")
	}

	return &cb.BlockHeader{
		Number:       hdr.Number.Uint64(),
		PreviousHash: hdr.PreviousHash,
		DataHash:     hdr.DataHash,
	}, tuple, nil
}

type asn1Header struct {
	Number       *big.Int
	PreviousHash []byte
	DataHash     []byte
}
