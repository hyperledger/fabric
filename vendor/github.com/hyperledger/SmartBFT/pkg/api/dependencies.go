// Copyright IBM Corp. All Rights Reserved.
//
// SPDX-License-Identifier: Apache-2.0
//

package api

import (
	bft "github.com/hyperledger/SmartBFT/pkg/types"
	protos "github.com/hyperledger/SmartBFT/smartbftprotos"
)

// Application delivers the consented proposal and corresponding signatures.
type Application interface {
	// Deliver delivers the given proposal and signatures.
	// After the call returns we assume that this proposal is stored in persistent memory.
	// It returns whether this proposal was a reconfiguration and the current config.
	// The application reads the view the signatures were made in from them and stores it with the proposal, but keeps
	// it out of the data it hashes: nodes that commit a carried proposal in different views store the same block.
	Deliver(proposal bft.Proposal, signature []bft.Signature) bft.Reconfig
}

// Comm enables the communications between the nodes.
type Comm interface {
	// SendConsensus sends the consensus protocol related message m to the node with id targetID.
	SendConsensus(targetID uint64, m *protos.Message)
	// SendTransaction sends the given client's request to the node with id targetID.
	SendTransaction(targetID uint64, request []byte)
	// Nodes returns a set of ids of participating nodes.
	// In case you need to change or keep this slice, create a copy.
	Nodes() []uint64
}

// Assembler creates proposals.
type Assembler interface {
	// AssembleProposal creates a proposal which includes
	// the given requests (when permitting) and metadata.
	AssembleProposal(metadata []byte, requests [][]byte) bft.Proposal
}

// WriteAheadLog is write ahead log.
type WriteAheadLog interface {
	// Append appends a data item to the end of the WAL
	// and indicate whether this entry is a truncation point.
	Append(entry []byte, truncateTo bool) error
}

// Signer signs on the given data.
type Signer interface {
	// Sign signs on the given data and returns the signature.
	Sign([]byte) []byte
	// SignProposal signs on the given proposal and the view in which the node casts its commit signature, and returns a
	// composite Signature. The signature must cover that view, not the view in the proposal's metadata, which is the view
	// the proposal was originally proposed in and is earlier for a carried proposal. The view must be readable from it.
	SignProposal(proposal bft.ProposalInView, auxiliaryInput []byte) *bft.Signature
}

// Verifier validates data and verifies signatures.
type Verifier interface {
	// VerifyProposal verifies the given proposal and returns the included requests' info.
	// It isn't called for a proposal that a view change carries into the next view: RequestsFromProposal is. A carried
	// proposal can be decided once a single honest node accepted it, where any other proposal needs more than f honest
	// nodes. If VerifyProposal can give different results on different nodes, for example because it checks the time,
	// a carried proposal may be decided that most honest nodes would reject.
	VerifyProposal(proposal bft.Proposal) ([]bft.RequestInfo, error)
	// VerifyRequest verifies the given request and returns its info.
	VerifyRequest(val []byte) (bft.RequestInfo, error)
	// VerifyConsenterSig verifies the signature for the given proposal.
	// It returns the view the signature was made in, and the auxiliary data in the signature.
	// A signature that doesn't include a view is invalid.
	VerifyConsenterSig(signature bft.Signature, prop bft.Proposal) (commitView uint64, auxiliaryInput []byte, err error)
	// VerifySignature verifies the signature.
	VerifySignature(signature bft.Signature) error
	// VerificationSequence returns the current verification sequence.
	VerificationSequence() uint64
	// RequestsFromProposal returns from the given proposal the included requests' info. The proposal may be one that
	// VerifyProposal wasn't called with on this node, such as a carried proposal, which Application.Deliver then gets.
	RequestsFromProposal(proposal bft.Proposal) []bft.RequestInfo
	// AuxiliaryData extracts the auxiliary data from a signature's message. It must also extract it from the message of
	// a signature made before commit signatures covered the view: a node that restarts after it sent such a commit
	// signs it again with the auxiliary data of the old message.
	AuxiliaryData([]byte) []byte
}

// MembershipNotifier notifies if there was a membership change in the last proposal. After a membership change, the
// previous commit signatures in the next proposal aren't verified and the blacklist stays the same, as they would be
// verified with the new nodes and quorum. An application without a MembershipNotifier advances the verification
// sequence in a decision that changes the membership instead.
type MembershipNotifier interface {
	// MembershipChange returns true if there was a membership change in the last proposal.
	MembershipChange() bool
}

// RequestInspector extracts info (i.e. request id and client id) from a given request.
type RequestInspector interface {
	// RequestID returns info about the given request.
	RequestID(req []byte) bft.RequestInfo
}

// Synchronizer reaches the cluster nodes and fetches blocks in order to sync the replica's state.
type Synchronizer interface {
	// Sync blocks indefinitely until the replica's state is synchronized to the latest decision,
	// and returns it with info about reconfiguration.
	// A decision the application fetches from other nodes is valid only if a quorum of its signers signed it in one
	// view. SmartBFT keeps only the signatures of that view, one of each signer. A decision made before commit
	// signatures covered the view has no view in any of its signatures, and the application verifies it as before. A
	// node that was behind the others when the cluster was upgraded syncs such a decision.
	Sync() bft.SyncResponse
}

// Logger defines the contract for logging.
type Logger interface {
	Debugf(template string, args ...any)
	Infof(template string, args ...any)
	Errorf(template string, args ...any)
	Warnf(template string, args ...any)
	Panicf(template string, args ...any)
}
