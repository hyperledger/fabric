/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package smartbft

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"sync"
	"sync/atomic"

	"github.com/hyperledger/SmartBFT/pkg/types"
	"github.com/hyperledger/SmartBFT/smartbftprotos"
	"github.com/hyperledger/fabric-lib-go/common/flogging"
	cb "github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric/common/policies"
	"github.com/hyperledger/fabric/common/util"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/pkg/errors"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

//go:generate mockery -dir . -name Sequencer -case underscore -output mocks

// Sequencer returns sequences
type Sequencer interface {
	Sequence() uint64
}

//go:generate mockery -dir . -name ConsenterVerifier -case underscore -output mocks

// ConsenterVerifier is used to determine whether a signature from one of the consenters is valid
type ConsenterVerifier interface {
	// Evaluate takes a set of SignedData and evaluates whether this set of signatures satisfies the policy
	Evaluate(signatureSet []*protoutil.SignedData) error
}

//go:generate mockery -dir . -name AccessController -case underscore -output mocks

// AccessController is used to determine if a signature of a certain client is valid
type AccessController interface {
	// Evaluate takes a set of SignedData and evaluates whether this set of signatures satisfies the policy
	Evaluate(signatureSet []*protoutil.SignedData) error
}

type requestVerifier func(req []byte, isolated bool) (types.RequestInfo, error)

// NodeIdentitiesByID stores Identities by id
type NodeIdentitiesByID map[uint64][]byte

// IdentityToID looks up the Identity in NodeIdentitiesByID and returns id and flag true if found
func (nibd NodeIdentitiesByID) IdentityToID(identity []byte) (uint64, bool) {
	sID := &msp.SerializedIdentity{}
	if err := proto.Unmarshal(identity, sID); err != nil {
		return 0, false
	}
	for id, currIdentity := range nibd {
		currentID := &msp.SerializedIdentity{}
		if err := proto.Unmarshal(currIdentity, currentID); err != nil {
			return 0, false
		}
		if proto.Equal(currentID, sID) {
			return id, true
		}
	}
	return 0, false
}

// Verifier verifies proposals and signatures
type Verifier struct {
	Channel               string
	RuntimeConfig         *atomic.Value
	ReqInspector          *RequestInspector
	ConsenterVerifier     ConsenterVerifier
	AccessController      AccessController
	VerificationSequencer Sequencer
	Ledger                Ledger
	Logger                *flogging.FabricLogger
	ConfigValidator       ConfigValidator
	// BlockDataHash is a test seam for observing hash computations; production must leave it nil so
	// protoutil.BlockDataHash (including VerifyTransactionsAreWellFormed) runs. The result is used read-only.
	BlockDataHash func(blockData *cb.BlockData) ([]byte, error)

	dataHashLock        sync.Mutex
	lastDataHashPayload []byte
	lastDataHash        []byte
}

// AuxiliaryData unmarshals and returns auxiliary data from signature
func (v *Verifier) AuxiliaryData(msg []byte) []byte {
	sig := &Signature{}
	if err := sig.Unmarshal(msg); err != nil {
		v.Logger.Warnf("Failed unmarshalling signature message %s: %v", hex.EncodeToString(msg), err)
	}
	return nil
}

// VerifyProposal verifies proposal and returns []RequestInfo
func (v *Verifier) VerifyProposal(proposal types.Proposal) ([]types.RequestInfo, error) {
	rtc := v.RuntimeConfig.Load().(RuntimeConfig)
	if err := verifyBlackListLength(proposal.Metadata, rtc); err != nil {
		return nil, err
	}
	block, err := proposalToBlock(proposal, func(header *cb.BlockHeader, encoded *ByteBufferTuple) error {
		if err := verifyPreviousHash(header, rtc.LastCommittedBlockHash); err != nil {
			return err
		}
		// The block extends our last block, so the leader cut it with the limits of the config we hold.
		// Checking them on the encoded block bounds what decoding, hashing and verifying the requests costs.
		return verifyEncodedBlock(encoded, rtc.BFTConfig.RequestBatchMaxCount, rtc.BFTConfig.RequestBatchMaxBytes)
	})
	if err != nil {
		return nil, err
	}

	dataHash, err := v.verifyDataHash(block)
	if err != nil {
		return nil, err
	}

	// Seed the consenter signature cache so commit verification reuses this hash.
	v.cacheDataHash(proposal.Payload, dataHash)

	requests, err := v.verifyBlockDataAndMetadata(block, proposal.Metadata)
	if err != nil {
		return nil, err
	}

	verificationSeq := v.VerificationSequence()
	if verificationSeq != uint64(proposal.VerificationSequence) {
		return nil, errors.Errorf("expected verification sequence %d, but proposal has %d", verificationSeq, proposal.VerificationSequence)
	}

	return requests, nil
}

// RequestsFromProposal converts proposal to []RequestInfo
func (v *Verifier) RequestsFromProposal(proposal types.Proposal) []types.RequestInfo {
	block, err := decodeReceivedProposal(proposal, v.RuntimeConfig.Load().(RuntimeConfig))
	if err != nil {
		return []types.RequestInfo{}
	}

	if block.GetData() == nil {
		return []types.RequestInfo{}
	}

	var res []types.RequestInfo
	for _, txn := range block.GetData().GetData() {
		req := v.ReqInspector.RequestID(txn)
		res = append(res, req)
	}

	return res
}

// VerifySignature verifies signature
func (v *Verifier) VerifySignature(signature types.Signature) error {
	id2Identity := v.RuntimeConfig.Load().(RuntimeConfig).ID2Identities
	identity, exists := id2Identity[signature.ID]
	if !exists {
		return errors.Errorf("node with id of %d doesn't exist", signature.ID)
	}

	return v.ConsenterVerifier.Evaluate([]*protoutil.SignedData{
		{Identity: identity, Data: signature.Msg, Signature: signature.Value},
	})
}

// VerifyRequest verifies raw request
func (v *Verifier) VerifyRequest(rawRequest []byte) (types.RequestInfo, error) {
	return v.verifyRequest(rawRequest, false)
}

func (v *Verifier) verifyRequest(rawRequest []byte, noConfigAllowed bool) (types.RequestInfo, error) {
	req, err := v.ReqInspector.unwrapReq(rawRequest)
	if err != nil {
		return types.RequestInfo{}, err
	}

	err = v.AccessController.Evaluate([]*protoutil.SignedData{
		{Identity: req.sigHdr.GetCreator(), Data: req.envelope.GetPayload(), Signature: req.envelope.GetSignature()},
	})
	if err != nil {
		return types.RequestInfo{}, errors.Wrap(err, "access denied")
	}

	if noConfigAllowed && req.chHdr.GetType() != int32(cb.HeaderType_ENDORSER_TRANSACTION) {
		return types.RequestInfo{}, errors.Errorf("only endorser transactions can be sent with other transactions")
	}

	if req.chHdr.GetChannelId() != v.Channel {
		return types.RequestInfo{}, errors.Errorf("request is for channel %s but expected channel %s", req.chHdr.GetChannelId(), v.Channel)
	}

	switch req.chHdr.GetType() {
	case int32(cb.HeaderType_CONFIG):
	case int32(cb.HeaderType_ORDERER_TRANSACTION):
		return types.RequestInfo{}, errors.New("orderer transactions are not supported in v3")
	case int32(cb.HeaderType_ENDORSER_TRANSACTION):
	default:
		return types.RequestInfo{}, errors.Errorf("transaction of type %s is not allowed to be included in blocks", cb.HeaderType_name[req.chHdr.GetType()])
	}

	if req.chHdr.GetType() == int32(cb.HeaderType_CONFIG) {
		err = v.ConfigValidator.ValidateConfig(req.envelope)
		if err != nil {
			v.Logger.Errorf("Error verifying config update: %v", err)
			return types.RequestInfo{}, err
		}

		reqID := v.ReqInspector.RequestID(rawRequest)
		if v.ReqInspector.isEmpty(reqID) {
			return types.RequestInfo{}, errors.Errorf("request id is empty")
		}

		return reqID, nil
	}

	return v.ReqInspector.requestIDFromSigHeader(req.sigHdr)
}

// VerifyConsenterSig verifies consenter signature
func (v *Verifier) VerifyConsenterSig(signature types.Signature, prop types.Proposal) (uint64, []byte, error) {
	rtc := v.RuntimeConfig.Load().(RuntimeConfig)

	identity, exists := rtc.ID2Identities[signature.ID]
	if !exists {
		return 0, nil, errors.Errorf("node with id of %d doesn't exist", signature.ID)
	}

	sig := &Signature{}
	if err := sig.Unmarshal(signature.Msg); err != nil {
		v.Logger.Errorf("Failed unmarshaling signature from %d: %v", signature.ID, err)
		v.Logger.Errorf("Offending signature Msg: %s", base64.StdEncoding.EncodeToString(signature.Msg))
		v.Logger.Errorf("Offending signature Value: %s", base64.StdEncoding.EncodeToString(signature.Value))
		return 0, nil, errors.Wrap(err, "malformed signature format")
	}

	block, commitView, err := v.verifySignatureIsBoundToProposal(sig, signature.ID, prop, rtc)
	if err != nil {
		return 0, nil, err
	}

	expectedMsgToBeSigned := util.ConcatenateBytes(sig.OrdererBlockMetadata, sig.IdentifierHeader, sig.BlockHeader, nil)
	signedData := &protoutil.SignedData{
		Signature: signature.Value,
		Data:      expectedMsgToBeSigned,
		Identity:  identity,
	}

	if err := v.ConsenterVerifier.Evaluate([]*protoutil.SignedData{signedData}); err != nil {
		return 0, nil, err
	}

	// The signature binds only to the header, so the payload must match the header's data hash;
	// checked after Evaluate so unauthenticated input does not trigger well-formedness parsing and hashing.
	if err := v.verifyConsenterDataHash(block, prop.Payload); err != nil {
		return 0, nil, err
	}

	return commitView, nil, nil
}

// VerificationSequence returns verification sequence
func (v *Verifier) VerificationSequence() uint64 {
	return v.VerificationSequencer.Sequence()
}

func verifyPreviousHash(header *cb.BlockHeader, prevHeaderHash string) error {
	thisHdrHashOfPrevHdr := hex.EncodeToString(header.GetPreviousHash())
	if prevHeaderHash != thisHdrHashOfPrevHdr {
		return errors.Errorf("previous header hash is %s but expected %s", thisHdrHashOfPrevHdr, prevHeaderHash)
	}
	return nil
}

func (v *Verifier) verifyDataHash(block *cb.Block) ([]byte, error) {
	dataHash, err := v.blockDataHash(block.GetData())
	if err != nil {
		return nil, err
	}
	if err := checkDataHash(block, dataHash); err != nil {
		return nil, err
	}
	return dataHash, nil
}

// verifyConsenterDataHash memoizes checkDataHash on the payload (cost: one payload-sized clone and one
// retained block per channel verifier) because VerifyConsenterSig runs once per consenter signature over the
// same proposal; the locked full-payload bytes.Equal is the binding check itself, and the lock spans blockDataHash
// for exactly-once. Revisit when SmartBFT is bumped past hyperledger/SmartBFT#774 (VerifyProposal in
// ValidateLastDecision), which binds the catch-up path upstream without this check.
func (v *Verifier) verifyConsenterDataHash(block *cb.Block, payload []byte) error {
	v.dataHashLock.Lock()
	defer v.dataHashLock.Unlock()

	if bytes.Equal(v.lastDataHashPayload, payload) {
		return checkDataHash(block, v.lastDataHash)
	}

	dataHash, err := v.blockDataHash(block.GetData())
	if err != nil {
		return err
	}
	if err := checkDataHash(block, dataHash); err != nil {
		return err
	}
	v.cacheDataHashLocked(payload, dataHash)
	return nil
}

func (v *Verifier) cacheDataHash(payload, dataHash []byte) {
	v.dataHashLock.Lock()
	defer v.dataHashLock.Unlock()
	v.cacheDataHashLocked(payload, dataHash)
}

// cacheDataHashLocked records the hash of a payload whose data hash matched the header; both are
// cloned because the caller retains the payload backing array and BlockDataHash owns its result.
func (v *Verifier) cacheDataHashLocked(payload, dataHash []byte) {
	v.lastDataHashPayload = bytes.Clone(payload)
	v.lastDataHash = bytes.Clone(dataHash)
}

func (v *Verifier) blockDataHash(blockData *cb.BlockData) ([]byte, error) {
	if v.BlockDataHash != nil {
		return v.BlockDataHash(blockData)
	}
	return protoutil.BlockDataHash(blockData)
}

func checkDataHash(block *cb.Block, dataHash []byte) error {
	if !bytes.Equal(block.GetHeader().GetDataHash(), dataHash) {
		return errors.Errorf("data hash is %s but expected %s",
			hex.EncodeToString(block.GetHeader().GetDataHash()), hex.EncodeToString(dataHash))
	}
	return nil
}

func (v *Verifier) verifyBlockDataAndMetadata(block *cb.Block, metadata []byte) ([]types.RequestInfo, error) {
	if block.GetData() == nil || len(block.GetData().GetData()) == 0 {
		return nil, errors.New("empty block data")
	}

	if block.GetMetadata() == nil || len(block.GetMetadata().GetMetadata()) < len(cb.BlockMetadataIndex_name) {
		return nil, errors.New("block metadata is either missing or contains too few entries")
	}

	signatureMetadata, err := protoutil.GetMetadataFromBlock(block, cb.BlockMetadataIndex_SIGNATURES)
	if err != nil {
		return nil, err
	}
	ordererMetadataFromSignature := &cb.OrdererBlockMetadata{}
	if err := proto.Unmarshal(signatureMetadata.GetValue(), ordererMetadataFromSignature); err != nil {
		return nil, errors.Wrap(err, "failed unmarshaling OrdererBlockMetadata")
	}

	// The commit view belongs to the certificate, not the proposal, so a proposal's block
	// metadata must not carry it.
	if ordererMetadataFromSignature.CommitView != nil {
		return nil, errors.Errorf("commit view is set in the proposal's block metadata")
	}

	// The assembler puts the same view metadata bytes in the block and in the proposal, and commit signatures
	// bind them byte for byte (verifySignatureIsBoundToProposal), so compare bytes instead of decoding both.
	if !bytes.Equal(ordererMetadataFromSignature.GetConsenterMetadata(), metadata) {
		return nil, errors.New("view metadata in block does not match the proposal metadata")
	}

	rtc := v.RuntimeConfig.Load().(RuntimeConfig)
	lastConfig := rtc.LastConfigBlock.GetHeader().GetNumber()

	if protoutil.IsConfigBlock(block) {
		lastConfig = block.GetHeader().GetNumber()
	}

	// Verify last config
	if ordererMetadataFromSignature.GetLastConfig() == nil {
		return nil, errors.Errorf("last config is nil")
	}

	if ordererMetadataFromSignature.GetLastConfig().GetIndex() != lastConfig {
		return nil, errors.Errorf("last config in block orderer metadata points to %d but our persisted last config is %d", ordererMetadataFromSignature.GetLastConfig().GetIndex(), lastConfig)
	}

	rawLastConfig, err := protoutil.GetMetadataFromBlock(block, cb.BlockMetadataIndex_LAST_CONFIG)
	if err != nil {
		return nil, err
	}
	lastConf := &cb.LastConfig{}
	if err := proto.Unmarshal(rawLastConfig.GetValue(), lastConf); err != nil {
		return nil, err
	}
	if lastConf.GetIndex() != lastConfig {
		return nil, errors.Errorf("last config in block metadata points to %d but our persisted last config is %d", lastConf.GetIndex(), lastConfig)
	}

	return validateTransactions(block.GetData().GetData(), v.verifyRequest)
}

var (
	blockDataEntriesField      = (&cb.BlockData{}).ProtoReflect().Descriptor().Fields().ByName("data").Number()
	blockMetadataEntriesField  = (&cb.BlockMetadata{}).ProtoReflect().Descriptor().Fields().ByName("metadata").Number()
	metadataSignaturesField    = (&cb.Metadata{}).ProtoReflect().Descriptor().Fields().ByName("signatures").Number()
	viewMetadataBlackListField = (&smartbftprotos.ViewMetadata{}).ProtoReflect().Descriptor().Fields().ByName("black_list").Number()
)

// decodeReceivedProposal decodes a proposal that reaches the verifier through a view change or a commit
// signature, so VerifyProposal may not have checked it. Its limits depend on which block it is: a block
// extending our last block was cut under the config we hold, and our last block bounds a proposal of itself,
// whatever config it was cut under. Any other proposal cannot carry a valid signature and is not decoded.
func decodeReceivedProposal(proposal types.Proposal, rtc RuntimeConfig) (*cb.Block, error) {
	return proposalToBlock(proposal, func(header *cb.BlockHeader, encoded *ByteBufferTuple) error {
		if verifyPreviousHash(header, rtc.LastCommittedBlockHash) == nil {
			return verifyEncodedBlock(encoded, rtc.BFTConfig.RequestBatchMaxCount, rtc.BFTConfig.RequestBatchMaxBytes)
		}
		lastBlock := rtc.LastBlock
		if !proto.Equal(header, lastBlock.GetHeader()) {
			return errors.Errorf("proposal of block %d is neither our last block %d nor the one after it",
				header.GetNumber(), lastBlock.GetHeader().GetNumber())
		}
		var lastBlockBytes uint64
		for _, request := range lastBlock.GetData().GetData() {
			lastBlockBytes += uint64(len(request))
		}
		return verifyEncodedBlock(encoded, uint64(len(lastBlock.GetData().GetData())), lastBlockBytes)
	})
}

// verifyBlackListLength bounds the black list of the view metadata, which the library decodes once the
// proposal is verified. The library requires it empty when leader rotation is off. With rotation on, the
// leader trims it to the number of faulty nodes the cluster tolerates, except on the first proposal after a
// reconfiguration, which carries the list of our last block unchanged.
func verifyBlackListLength(viewMetadata []byte, rtc RuntimeConfig) error {
	length, err := blackListLength(viewMetadata)
	if err != nil {
		return errors.Wrap(err, "failed unmarshaling smartbft metadata from proposal")
	}
	if length == 0 {
		return nil
	}

	var maxLength uint64
	if rtc.BFTConfig.DecisionsPerLeader > 0 {
		if len(rtc.Nodes) > 0 {
			maxLength = uint64(len(rtc.Nodes)-1) / 3
		}
		maxLength = max(maxLength, committedBlackListLength(rtc.LastBlock))
	}
	if length > maxLength {
		return errors.Errorf("view metadata black list has more than %d nodes", maxLength)
	}
	return nil
}

// committedBlackListLength returns the length of the black list in the view metadata of a committed block,
// or 0 if the block has none.
func committedBlackListLength(block *cb.Block) uint64 {
	signatures, err := protoutil.GetMetadataFromBlock(block, cb.BlockMetadataIndex_SIGNATURES)
	if err != nil {
		return 0
	}
	ordererMetadata := &cb.OrdererBlockMetadata{}
	if err := proto.Unmarshal(signatures.GetValue(), ordererMetadata); err != nil {
		return 0
	}
	length, err := blackListLength(ordererMetadata.GetConsenterMetadata())
	if err != nil {
		return 0
	}
	return length
}

// blackListLength counts the black list entries of encoded view metadata, packed or not, without decoding them.
func blackListLength(viewMetadata []byte) (uint64, error) {
	var length uint64
	for b := viewMetadata; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return 0, protowire.ParseError(n)
		}
		b = b[n:]
		n = protowire.ConsumeFieldValue(num, typ, b)
		if n < 0 {
			return 0, protowire.ParseError(n)
		}
		if num == viewMetadataBlackListField {
			switch typ {
			case protowire.VarintType:
				length++
			case protowire.BytesType:
				// A packed list: every varint ends with the one byte that has the high bit clear.
				packed, _ := protowire.ConsumeBytes(b)
				for _, c := range packed {
					if c < 0x80 {
						length++
					}
				}
			}
		}
		b = b[n:]
	}
	return length, nil
}

// verifyEncodedBlock rejects an encoded block whose requests exceed maxCount or maxBytes, that has more
// metadata entries than a block has, or whose SIGNATURES or LAST_CONFIG entry carries signatures, which the
// assembler leaves out and the ledger strips from a committed block's proposal. It reads the wire format,
// so it allocates nothing per entry.
func verifyEncodedBlock(encoded *ByteBufferTuple, maxCount, maxBytes uint64) error {
	count, size, err := scanBytesField(encoded.A, blockDataEntriesField, maxCount, nil)
	if err != nil {
		return errors.Wrap(err, "bad payload")
	}
	if count > maxCount {
		return errors.Errorf("proposal has more requests than the batch limit of %d", maxCount)
	}
	if size > maxBytes {
		return errors.Errorf("proposal requests total %d bytes, more than the batch limit of %d bytes", size, maxBytes)
	}

	maxMetadata := uint64(len(cb.BlockMetadataIndex_name))
	var entries [][]byte
	count, _, err = scanBytesField(encoded.B, blockMetadataEntriesField, maxMetadata, func(entry []byte) { entries = append(entries, entry) })
	if err != nil {
		return errors.Wrap(err, "bad metadata")
	}
	if count > maxMetadata {
		return errors.Errorf("block metadata has more than %d entries", maxMetadata)
	}

	for _, index := range []cb.BlockMetadataIndex{cb.BlockMetadataIndex_SIGNATURES, cb.BlockMetadataIndex_LAST_CONFIG} {
		if int(index) >= len(entries) {
			continue
		}
		signatures, _, err := scanBytesField(entries[index], metadataSignaturesField, 0, nil)
		if err != nil {
			return errors.Wrapf(err, "bad %s metadata", index)
		}
		if signatures > 0 {
			return errors.Errorf("%s metadata of a proposal must not carry signatures", index)
		}
	}
	return nil
}

// scanBytesField counts the occurrences of a bytes field in an encoded message, sums their lengths and passes
// each of the first maxCount values to visit, if set. It stops as soon as the count exceeds maxCount.
func scanBytesField(b []byte, field protowire.Number, maxCount uint64, visit func([]byte)) (count, size uint64, err error) {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return 0, 0, protowire.ParseError(n)
		}
		b = b[n:]
		if num == field && typ == protowire.BytesType {
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return 0, 0, protowire.ParseError(n)
			}
			count++
			size += uint64(len(v))
			if count > maxCount {
				return count, size, nil
			}
			if visit != nil {
				visit(v)
			}
			b = b[n:]
			continue
		}
		n = protowire.ConsumeFieldValue(num, typ, b)
		if n < 0 {
			return 0, 0, protowire.ParseError(n)
		}
		b = b[n:]
	}
	return count, size, nil
}

func validateTransactions(blockData [][]byte, verifyReq requestVerifier) ([]types.RequestInfo, error) {
	if err := ensureConfigTxIsAlone(blockData); err != nil {
		return nil, err
	}

	var validationFinished sync.WaitGroup
	validationFinished.Add(len(blockData))

	type txnValidation struct {
		indexInBlock  int
		extractedInfo types.RequestInfo
		validationErr error
	}

	noConfigAllowed := len(blockData) > 1

	validations := make(chan txnValidation, len(blockData))
	for i, payload := range blockData {
		go func(indexInBlock int, payload []byte) {
			defer validationFinished.Done()
			reqInfo, err := verifyReq(payload, noConfigAllowed)
			validations <- txnValidation{
				indexInBlock:  indexInBlock,
				extractedInfo: reqInfo,
				validationErr: err,
			}
		}(i, payload)
	}

	validationFinished.Wait()
	close(validations)

	indexToRequestInfo := make(map[int]types.RequestInfo)
	for validationResult := range validations {
		indexToRequestInfo[validationResult.indexInBlock] = validationResult.extractedInfo
		if validationResult.validationErr != nil {
			return nil, validationResult.validationErr
		}
	}

	var res []types.RequestInfo
	for indexInBlock := range blockData {
		res = append(res, indexToRequestInfo[indexInBlock])
	}

	return res, nil
}

func ensureConfigTxIsAlone(blockData [][]byte) error {
	if len(blockData) <= 1 {
		return nil
	}

	for i, payload := range blockData {
		env, err := protoutil.UnmarshalEnvelope(payload)
		if err != nil {
			return errors.Wrapf(err, "transaction %d is invalid", i)
		}
		if protoutil.IsConfigTransaction(env) {
			return errors.Errorf("transaction %d is a config transaction but the block contains %d transactions", i, len(blockData))
		}
	}

	return nil
}

func (v *Verifier) verifySignatureIsBoundToProposal(sig *Signature, identityID uint64, prop types.Proposal, rtc RuntimeConfig) (*cb.Block, uint64, error) {
	// We verify the following fields:
	// ConsenterMetadata    []byte
	// SignatureHeader      []byte
	// BlockHeader          []byte
	// OrdererBlockMetadata []byte

	// Ensure block header is equal
	if !bytes.Equal(prop.Header, sig.BlockHeader) {
		v.Logger.Errorf("Expected block header %s but got %s", base64.StdEncoding.EncodeToString(prop.Header),
			base64.StdEncoding.EncodeToString(sig.BlockHeader))
		return nil, 0, errors.Errorf("mismatched block header")
	}

	// Ensure signature header matches the identity
	sigHdr := &cb.IdentifierHeader{}
	if err := proto.Unmarshal(sig.IdentifierHeader, sigHdr); err != nil {
		return nil, 0, errors.Wrap(err, "malformed signature header")
	}
	if identityID != uint64(sigHdr.GetIdentifier()) {
		v.Logger.Warnf("Expected identity %d but got %d", identityID,
			sigHdr.GetIdentifier())
		return nil, 0, errors.Errorf("identity in signature header does not match expected identity")
	}

	// Ensure orderer block metadata's consenter MD matches the proposal
	ordererMD := &cb.OrdererBlockMetadata{}
	if err := proto.Unmarshal(sig.OrdererBlockMetadata, ordererMD); err != nil {
		return nil, 0, errors.Wrap(err, "malformed orderer metadata in signature")
	}

	if !bytes.Equal(ordererMD.GetConsenterMetadata(), prop.Metadata) {
		v.Logger.Warnf("Expected consenter metadata %s but got %s in proposal",
			base64.StdEncoding.EncodeToString(ordererMD.GetConsenterMetadata()), base64.StdEncoding.EncodeToString(prop.Metadata))
		return nil, 0, errors.Errorf("consenter metadata in OrdererBlockMetadata doesn't match proposal")
	}

	// Every signature made since the commit view was introduced carries it, view zero included.
	if ordererMD.CommitView == nil {
		return nil, 0, errors.Errorf("commit view is missing from the signature's OrdererBlockMetadata")
	}

	block, err := decodeReceivedProposal(prop, rtc)
	if err != nil {
		v.Logger.Warnf("got malformed proposal: %v", err)
		return nil, 0, err
	}

	// Ensure Metadata slice is of the right size
	if len(block.GetMetadata().GetMetadata()) != len(cb.BlockMetadataIndex_name) {
		return nil, 0, errors.Errorf("block metadata is of size %d but should be of size %d",
			len(block.GetMetadata().GetMetadata()), len(cb.BlockMetadataIndex_name))
	}

	signatureMetadata := &cb.Metadata{}
	if err := proto.Unmarshal(block.GetMetadata().GetMetadata()[cb.BlockMetadataIndex_SIGNATURES], signatureMetadata); err != nil {
		return nil, 0, errors.Wrap(err, "malformed signature metadata")
	}

	ordererMDFromBlock := &cb.OrdererBlockMetadata{}
	if err := proto.Unmarshal(signatureMetadata.GetValue(), ordererMDFromBlock); err != nil {
		return nil, 0, errors.Wrap(err, "malformed orderer metadata in block")
	}

	// Ensure the block's OrdererBlockMetadata matches the signature. The commit view is part of
	// the certificate only, so it is cleared on a clone of the signature's metadata before the
	// comparison with the copy in the proposal payload.
	ordererMDWithoutCommitView := proto.Clone(ordererMD).(*cb.OrdererBlockMetadata)
	ordererMDWithoutCommitView.CommitView = nil
	if !proto.Equal(ordererMDFromBlock, ordererMDWithoutCommitView) {
		return nil, 0, errors.Errorf("signature's OrdererBlockMetadata and OrdererBlockMetadata extracted from block do not match")
	}

	return block, ordererMD.GetCommitView(), nil
}

type consenterVerifier struct {
	logger        *flogging.FabricLogger
	channel       string
	policyManager policies.Manager
}

// Evaluate evaluates signed data and returns no error if signature is valid and satisfies the policy
func (cv *consenterVerifier) Evaluate(signatureSet []*protoutil.SignedData) error {
	policy, ok := cv.policyManager.GetPolicy(policies.ChannelOrdererWriters)
	if !ok {
		cv.logger.Errorf("[%s] Error: could not find policy %s in policy manager %v", cv.channel, policies.ChannelOrdererWriters, cv.policyManager)
		return errors.Errorf("could not find policy %s", policies.ChannelOrdererWriters)
	}

	if cv.logger.IsEnabledFor(zapcore.DebugLevel) {
		cv.logger.Debugf("== Evaluating %T Policy %s ==", policy, policies.ChannelOrdererWriters)
		defer cv.logger.Debugf("== Done Evaluating %T Policy %s", policy, policies.ChannelOrdererWriters)
	}

	return policy.EvaluateSignedData(signatureSet)
}
