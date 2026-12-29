/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package smartbft

import (
	"encoding/hex"
	"sync/atomic"
	"testing"

	"github.com/hyperledger/SmartBFT/pkg/types"
	"github.com/hyperledger/SmartBFT/smartbftprotos"
	"github.com/hyperledger/fabric-lib-go/common/flogging"
	cb "github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
)

func TestValidateTransactionsRejectsConfigTransactionWithOthers(t *testing.T) {
	verifyReq := func([]byte, bool) (types.RequestInfo, error) {
		return types.RequestInfo{}, nil
	}

	_, err := validateTransactions([][]byte{
		makeTestEnvelope(cb.HeaderType_ENDORSER_TRANSACTION),
		makeTestEnvelope(cb.HeaderType_CONFIG),
	}, verifyReq)
	require.EqualError(t, err, "transaction 1 is a config transaction but the block contains 2 transactions")
}

func TestValidateTransactionsAcceptsSoleConfigTransaction(t *testing.T) {
	verifyReq := func([]byte, bool) (types.RequestInfo, error) {
		return types.RequestInfo{}, nil
	}

	reqInfo, err := validateTransactions([][]byte{
		makeTestEnvelope(cb.HeaderType_CONFIG),
	}, verifyReq)
	require.NoError(t, err)
	require.Len(t, reqInfo, 1)
}

func makeTestEnvelope(headerType cb.HeaderType) []byte {
	return protoutil.MarshalOrPanic(&cb.Envelope{
		Signature: []byte{1, 2, 3},
		Payload: protoutil.MarshalOrPanic(&cb.Payload{
			Header: &cb.Header{
				ChannelHeader: protoutil.MarshalOrPanic(&cb.ChannelHeader{
					Type: int32(headerType),
				}),
			},
		}),
	})
}

type acceptingVerifier struct{}

func (acceptingVerifier) Evaluate([]*protoutil.SignedData) error { return nil }

type fixedSequence uint64

func (s fixedSequence) Sequence() uint64 { return uint64(s) }

type fakeSignerSerializer struct{}

func (fakeSignerSerializer) Sign([]byte) ([]byte, error) { return []byte{1, 2, 3}, nil }

func (fakeSignerSerializer) Serialize() ([]byte, error) { return []byte{4, 5, 6}, nil }

// Commit signatures are verified against the in-flight proposal before it is delivered, and against the
// decision the chain rebuilds from the committed block after it is: the last decision of a view change.
func TestVerifyConsenterSigOnDeliveredDecision(t *testing.T) {
	logger := flogging.MustGetLogger("test")
	request := makeTestEnvelope(cb.HeaderType_ENDORSER_TRANSACTION)

	lastBlock := protoutil.NewBlock(19, []byte{1})
	lastBlock.Data = &cb.BlockData{Data: [][]byte{request}}
	lastBlock.Header.DataHash = protoutil.ComputeBlockDataHash(lastBlock.GetData())
	rtc := RuntimeConfig{
		BFTConfig:              types.Configuration{RequestBatchMaxCount: 2, RequestBatchMaxBytes: uint64(2 * len(request))},
		ID2Identities:          NodeIdentitiesByID{1: {1}, 2: {2}},
		LastBlock:              lastBlock,
		LastCommittedBlockHash: hex.EncodeToString(protoutil.BlockHeaderHash(lastBlock.GetHeader())),
		LastConfigBlock:        lastBlock,
	}
	runtimeConfig := &atomic.Value{}
	runtimeConfig.Store(rtc)
	v := &Verifier{
		RuntimeConfig:         runtimeConfig,
		ConsenterVerifier:     acceptingVerifier{},
		VerificationSequencer: fixedSequence(1),
		Logger:                logger,
		ReqInspector:          &RequestInspector{ValidateIdentityStructure: func(*msp.SerializedIdentity) error { return nil }, Logger: logger},
	}

	assembler := &Assembler{RuntimeConfig: runtimeConfig, VerificationSeq: func() uint64 { return 1 }, Logger: logger}
	proposal := assembler.AssembleProposal(protoutil.MarshalOrPanic(&smartbftprotos.ViewMetadata{ViewId: 1, LatestSequence: 20}), [][]byte{request, request})
	var signatures []types.Signature
	for _, id := range []uint64{1, 2} {
		signer := &Signer{ID: id, SignerSerializer: fakeSignerSerializer{}, Logger: logger, LastConfigBlockNum: func(*cb.Block) uint64 { return 19 }}
		signatures = append(signatures, *signer.SignProposal(types.ProposalInView{Proposal: proposal, CommitView: 1}, nil))
	}
	for _, signature := range signatures {
		_, _, err := v.VerifyConsenterSig(signature, proposal)
		require.NoError(t, err)
	}

	// Deliver puts the commit signatures in the block and the block writer sets LAST_CONFIG.
	block, err := ProposalToBlock(proposal)
	require.NoError(t, err)
	signatureMetadata := &cb.Metadata{}
	for _, signature := range signatures {
		sig := &Signature{}
		require.NoError(t, sig.Unmarshal(signature.Msg))
		signatureMetadata.Value = sig.OrdererBlockMetadata
		signatureMetadata.Signatures = append(signatureMetadata.Signatures, &cb.MetadataSignature{Signature: signature.Value, IdentifierHeader: sig.IdentifierHeader})
	}
	block.Metadata.Metadata[cb.BlockMetadataIndex_SIGNATURES] = protoutil.MarshalOrPanic(signatureMetadata)
	block.Metadata.Metadata[cb.BlockMetadataIndex_LAST_CONFIG] = protoutil.MarshalOrPanic(&cb.Metadata{Value: protoutil.MarshalOrPanic(&cb.LastConfig{Index: 19})})
	rtc.LastBlock = block
	rtc.LastCommittedBlockHash = hex.EncodeToString(protoutil.BlockHeaderHash(block.GetHeader()))
	// A later config may lower the limits below the delivered block; they apply to the blocks after it.
	rtc.BFTConfig.RequestBatchMaxCount = 1
	runtimeConfig.Store(rtc)

	decision := (&BFTChain{verifier: v, Logger: logger}).BlockToDecision(block)
	require.Len(t, decision.Signatures, 2)
	for _, signature := range decision.Signatures {
		_, _, err := v.VerifyConsenterSig(signature, decision.Proposal)
		require.NoError(t, err)
	}
	require.Len(t, v.RequestsFromProposal(decision.Proposal), 2)
}
