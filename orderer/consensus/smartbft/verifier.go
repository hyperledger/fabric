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
	block, err := ProposalToBlock(proposal)
	if err != nil {
		return nil, err
	}

	rtc := v.RuntimeConfig.Load().(RuntimeConfig)
	if err := verifyPreviousHash(block, rtc.LastCommittedBlockHash); err != nil {
		return nil, err
	}

	// The block extends our last block, so the leader cut it with the limits of the config we hold.
	// Checking them before the data hash bounds the per-request work.
	if err := verifyBatchSize(block.GetData().GetData(), rtc.BFTConfig.RequestBatchMaxCount, rtc.BFTConfig.RequestBatchMaxBytes); err != nil {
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
	block, err := ProposalToBlock(proposal)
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
func (v *Verifier) VerifyConsenterSig(signature types.Signature, prop types.Proposal) ([]byte, error) {
	id2Identity := v.RuntimeConfig.Load().(RuntimeConfig).ID2Identities

	identity, exists := id2Identity[signature.ID]
	if !exists {
		return nil, errors.Errorf("node with id of %d doesn't exist", signature.ID)
	}

	sig := &Signature{}
	if err := sig.Unmarshal(signature.Msg); err != nil {
		v.Logger.Errorf("Failed unmarshaling signature from %d: %v", signature.ID, err)
		v.Logger.Errorf("Offending signature Msg: %s", base64.StdEncoding.EncodeToString(signature.Msg))
		v.Logger.Errorf("Offending signature Value: %s", base64.StdEncoding.EncodeToString(signature.Value))
		return nil, errors.Wrap(err, "malformed signature format")
	}

	block, err := v.verifySignatureIsBoundToProposal(sig, signature.ID, prop)
	if err != nil {
		return nil, err
	}

	expectedMsgToBeSigned := util.ConcatenateBytes(sig.OrdererBlockMetadata, sig.IdentifierHeader, sig.BlockHeader, nil)
	signedData := &protoutil.SignedData{
		Signature: signature.Value,
		Data:      expectedMsgToBeSigned,
		Identity:  identity,
	}

	if err := v.ConsenterVerifier.Evaluate([]*protoutil.SignedData{signedData}); err != nil {
		return nil, err
	}

	// The signature binds only to the header, so the payload must match the header's data hash;
	// checked after Evaluate so unauthenticated input does not trigger well-formedness parsing and hashing.
	if err := v.verifyConsenterDataHash(block, prop.Payload); err != nil {
		return nil, err
	}

	return nil, nil
}

// VerificationSequence returns verification sequence
func (v *Verifier) VerificationSequence() uint64 {
	return v.VerificationSequencer.Sequence()
}

func verifyPreviousHash(block *cb.Block, prevHeaderHash string) error {
	thisHdrHashOfPrevHdr := hex.EncodeToString(block.GetHeader().GetPreviousHash())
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

	// Ensure the view metadata in the block signature and in the proposal are the same

	metadataInBlock := &smartbftprotos.ViewMetadata{}
	if err := proto.Unmarshal(ordererMetadataFromSignature.GetConsenterMetadata(), metadataInBlock); err != nil {
		return nil, errors.Wrap(err, "failed unmarshaling smartbft metadata from block")
	}

	metadataFromProposal := &smartbftprotos.ViewMetadata{}
	if err := proto.Unmarshal(metadata, metadataFromProposal); err != nil {
		return nil, errors.Wrap(err, "failed unmarshaling smartbft metadata from proposal")
	}

	if !proto.Equal(metadataInBlock, metadataFromProposal) {
		return nil, errors.Errorf(
			"expected metadata in block to be [view_id:%d latest_sequence:%d] but got [view_id:%d latest_sequence:%d]",
			metadataFromProposal.GetViewId(), metadataFromProposal.GetLatestSequence(),
			metadataInBlock.GetViewId(), metadataInBlock.GetLatestSequence(),
		)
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
		return nil, errors.Errorf("last config in block metadata points to %d but our persisted last config is %d", ordererMetadataFromSignature.GetLastConfig().GetIndex(), lastConfig)
	}

	return validateTransactions(block.GetData().GetData(), v.verifyRequest)
}

// verifyBatchSize rejects a batch larger than the request batch limits the leader cuts batches with.
func verifyBatchSize(blockData [][]byte, maxCount, maxBytes uint64) error {
	if count := uint64(len(blockData)); count > maxCount {
		return errors.Errorf("proposal contains %d requests but the batch limit is %d", count, maxCount)
	}
	var size uint64
	for _, req := range blockData {
		size += uint64(len(req))
	}
	if size > maxBytes {
		return errors.Errorf("proposal requests total %d bytes but the batch limit is %d bytes", size, maxBytes)
	}
	return nil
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

func (v *Verifier) verifySignatureIsBoundToProposal(sig *Signature, identityID uint64, prop types.Proposal) (*cb.Block, error) {
	// We verify the following fields:
	// ConsenterMetadata    []byte
	// SignatureHeader      []byte
	// BlockHeader          []byte
	// OrdererBlockMetadata []byte

	// Ensure block header is equal
	if !bytes.Equal(prop.Header, sig.BlockHeader) {
		v.Logger.Errorf("Expected block header %s but got %s", base64.StdEncoding.EncodeToString(prop.Header),
			base64.StdEncoding.EncodeToString(sig.BlockHeader))
		return nil, errors.Errorf("mismatched block header")
	}

	// Ensure signature header matches the identity
	sigHdr := &cb.IdentifierHeader{}
	if err := proto.Unmarshal(sig.IdentifierHeader, sigHdr); err != nil {
		return nil, errors.Wrap(err, "malformed signature header")
	}
	if identityID != uint64(sigHdr.GetIdentifier()) {
		v.Logger.Warnf("Expected identity %d but got %d", identityID,
			sigHdr.GetIdentifier())
		return nil, errors.Errorf("identity in signature header does not match expected identity")
	}

	// Ensure orderer block metadata's consenter MD matches the proposal
	ordererMD := &cb.OrdererBlockMetadata{}
	if err := proto.Unmarshal(sig.OrdererBlockMetadata, ordererMD); err != nil {
		return nil, errors.Wrap(err, "malformed orderer metadata in signature")
	}

	if !bytes.Equal(ordererMD.GetConsenterMetadata(), prop.Metadata) {
		v.Logger.Warnf("Expected consenter metadata %s but got %s in proposal",
			base64.StdEncoding.EncodeToString(ordererMD.GetConsenterMetadata()), base64.StdEncoding.EncodeToString(prop.Metadata))
		return nil, errors.Errorf("consenter metadata in OrdererBlockMetadata doesn't match proposal")
	}

	block, err := ProposalToBlock(prop)
	if err != nil {
		v.Logger.Warnf("got malformed proposal: %v", err)
		return nil, err
	}

	// Ensure Metadata slice is of the right size
	if len(block.GetMetadata().GetMetadata()) != len(cb.BlockMetadataIndex_name) {
		return nil, errors.Errorf("block metadata is of size %d but should be of size %d",
			len(block.GetMetadata().GetMetadata()), len(cb.BlockMetadataIndex_name))
	}

	signatureMetadata := &cb.Metadata{}
	if err := proto.Unmarshal(block.GetMetadata().GetMetadata()[cb.BlockMetadataIndex_SIGNATURES], signatureMetadata); err != nil {
		return nil, errors.Wrap(err, "malformed signature metadata")
	}

	ordererMDFromBlock := &cb.OrdererBlockMetadata{}
	if err := proto.Unmarshal(signatureMetadata.GetValue(), ordererMDFromBlock); err != nil {
		return nil, errors.Wrap(err, "malformed orderer metadata in block")
	}

	// Ensure the block's OrdererBlockMetadata matches the signature.
	if !proto.Equal(ordererMDFromBlock, ordererMD) {
		return nil, errors.Errorf("signature's OrdererBlockMetadata and OrdererBlockMetadata extracted from block do not match")
	}

	return block, nil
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
