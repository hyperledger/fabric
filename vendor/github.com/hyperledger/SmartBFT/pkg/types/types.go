// Copyright IBM Corp. All Rights Reserved.
//
// SPDX-License-Identifier: Apache-2.0
//

package types

import (
	"crypto/sha256"
	"encoding/asn1"
	"encoding/hex"
	"fmt"
	"sync"

	"github.com/hyperledger/SmartBFT/smartbftprotos"
)

type Proposal struct {
	Payload              []byte
	Header               []byte
	Metadata             []byte
	VerificationSequence int64 // int64 for asn1 marshaling
}

// ProposalInView is a proposal together with the view in which the node casts its commit signature for it, which is the
// view of the commit message. For a proposal carried into a later view, it is later than the view in the proposal's
// metadata, which is the view the proposal was originally proposed in. A carried proposal keeps its bytes, so a commit
// signature has to cover the view as well: the signatures of one decision certificate are all from one view.
type ProposalInView struct {
	Proposal   Proposal
	CommitView uint64
}

type Signature struct {
	ID    uint64
	Value []byte
	Msg   []byte
}

type Decision struct {
	Proposal Proposal
	// CommitView is the view the signatures were made in, or nil if they don't include one, as in a decision made
	// before commit signatures covered the view. Set it for every decision made after the upgrade, as
	// Consensus.LastCommitView.
	CommitView *uint64
	Signatures []Signature
}

type ViewAndSeq struct {
	View uint64
	Seq  uint64
}

type RequestInfo struct {
	ClientID string
	ID       string
}

func (r *RequestInfo) String() string {
	return r.ClientID + ":" + r.ID
}

func (p Proposal) Digest() string {
	rawBytes, err := asn1.Marshal(Proposal{
		VerificationSequence: p.VerificationSequence,
		Metadata:             p.Metadata,
		Payload:              p.Payload,
		Header:               p.Header,
	})
	if err != nil {
		panic(fmt.Sprintf("failed marshaling proposal: %v", err))
	}

	return computeDigest(rawBytes)
}

func computeDigest(rawBytes []byte) string {
	h := sha256.New()
	h.Write(rawBytes)
	digest := h.Sum(nil)
	return hex.EncodeToString(digest)
}

type Checkpoint struct {
	lock              sync.RWMutex
	proposal          Proposal
	signatures        []Signature
	withoutCommitView bool
}

func (c *Checkpoint) Get() (*smartbftprotos.Proposal, []*smartbftprotos.Signature) {
	c.lock.RLock()
	defer c.lock.RUnlock()

	p := &smartbftprotos.Proposal{
		Header:               c.proposal.Header,
		Payload:              c.proposal.Payload,
		Metadata:             c.proposal.Metadata,
		VerificationSequence: uint64(c.proposal.VerificationSequence),
	}

	signatures := make([]*smartbftprotos.Signature, 0, len(c.signatures))
	for _, sig := range c.signatures {
		signatures = append(signatures, &smartbftprotos.Signature{
			Msg:    sig.Msg,
			Value:  sig.Value,
			Signer: sig.ID,
		})
	}
	return p, signatures
}

// Set sets the last decision, which was decided in a view, so that its signatures include the view.
func (c *Checkpoint) Set(proposal Proposal, signatures []Signature) {
	c.set(proposal, signatures, false)
}

// SetDecision sets the last decision as the application reports it, on a restart or a sync. Its signatures may not
// include a view, if it was decided before commit signatures covered the view. A proposal with no metadata is the
// genesis proposal, as everywhere in SmartBFT, and isn't such a decision even if its CommitView is nil.
func (c *Checkpoint) SetDecision(decision Decision) {
	c.set(decision.Proposal, decision.Signatures, decision.CommitView == nil && len(decision.Proposal.Metadata) > 0)
}

func (c *Checkpoint) set(proposal Proposal, signatures []Signature, withoutCommitView bool) {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.proposal = proposal
	c.signatures = signatures
	c.withoutCommitView = withoutCommitView
}

// WithoutCommitView returns whether the last decision was decided before commit signatures covered the view, so that
// its signatures can't be verified. The genesis proposal has no signatures, and so isn't such a decision.
func (c *Checkpoint) WithoutCommitView() bool {
	c.lock.RLock()
	defer c.lock.RUnlock()

	return c.withoutCommitView
}

type Reconfig struct {
	InLatestDecision bool
	CurrentNodes     []uint64
	CurrentConfig    Configuration
}

type SyncResponse struct {
	Latest   Decision
	Reconfig ReconfigSync
}

type ReconfigSync struct {
	InReplicatedDecisions bool
	CurrentNodes          []uint64
	CurrentConfig         Configuration
}
