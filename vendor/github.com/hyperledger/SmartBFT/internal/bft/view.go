// Copyright IBM Corp. All Rights Reserved.
//
// SPDX-License-Identifier: Apache-2.0
//

package bft

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hyperledger/SmartBFT/pkg/api"
	"github.com/hyperledger/SmartBFT/pkg/types"
	protos "github.com/hyperledger/SmartBFT/smartbftprotos"
	"google.golang.org/protobuf/proto"
)

// Phase indicates the status of the view
type Phase uint8

// These are the different phases
const (
	COMMITTED = iota
	PROPOSED
	PREPARED
	ABORT
)

func (p Phase) String() string {
	switch p {
	case COMMITTED:
		return "COMMITTED"
	case PROPOSED:
		return "PROPOSED"
	case PREPARED:
		return "PREPARED"
	case ABORT:
		return "ABORT"
	default:
		return "Invalid Phase"
	}
}

// State can save and restore the state
type State interface {
	// Save saves a message. truncateTo tells the WAL whether everything written
	// before the message can be dropped. The caller decides it; Save does not
	// infer the flag from the message type. A pre-prepare is normally a truncation
	// point, while a commit never is: its pre-prepare must survive next to it.
	// View records are not truncation points in this change.
	Save(message *protos.SavedMessage, truncateTo bool) error

	// Restore restores the given view to its latest state
	// before a crash, if applicable.
	Restore(*View) error
}

// Comm adds broadcast to the regular comm interface
type Comm interface {
	api.Comm
	BroadcastConsensus(m *protos.Message)
}

type CheckpointRetriever func() (*protos.Proposal, []*protos.Signature)

// View is responsible for running the view protocol
type View struct {
	// Configuration
	DecisionsPerLeader uint64
	RetrieveCheckpoint CheckpointRetriever
	// WithoutCommitView returns whether the last decision was decided before commit signatures covered the
	// view (Checkpoint.WithoutCommitView). Nil means it wasn't.
	WithoutCommitView  func() bool
	SelfID             uint64
	N                  uint64
	NodesList          []uint64
	LeaderID           uint64
	Quorum             int
	Number             uint64
	Decider            Decider
	FailureDetector    FailureDetector
	Sync               Synchronizer
	Logger             api.Logger
	Comm               Comm
	Verifier           api.Verifier
	Signer             api.Signer
	MembershipNotifier api.MembershipNotifier
	ProposalSequence   uint64
	DecisionsInView    uint64
	State              State
	InFlight           *InFlightData // shared with the view changer; if nil, every pre-prepare truncates the WAL
	Phase              Phase
	InMsgQSize         int
	// Carried is the proposal that a new view carries from this or an earlier view, for the view's first sequence. The
	// view uses it once, in place of a pre-prepare from the leader, and only if it is at that sequence when it waits
	// for its next proposal. Set it before Start.
	Carried *types.Proposal
	// Runtime
	lastVotedProposalByID map[uint64]*protos.Commit
	carriedAtStart        *types.Proposal // the carried proposal the view started with, if any
	incMsgs               chan *incMsg
	myProposalSig         *types.Signature
	inFlightProposal      *types.Proposal
	inFlightRequests      []types.RequestInfo
	lastBroadcastSent     *protos.Message
	// Current sequence sent prepare and commit
	currPrepareSent *protos.Message
	currCommitSent  *protos.Message
	// Prev sequence sent prepare and commit
	// to help lagging replicas catch up
	prevPrepareSent *protos.Message
	prevCommitSent  *protos.Message
	// Current proposal
	prePrepare chan *protos.Message
	prepares   *voteSet
	commits    *voteSet
	// Next proposal
	nextPrePrepare chan *protos.Message
	nextPrepares   *voteSet
	nextCommits    *voteSet

	beginPrePrepare    time.Time
	MetricsBlacklist   *api.MetricsBlacklist
	MetricsView        *api.MetricsView
	blacklistSupported bool
	abortChan          chan struct{}
	stopOnce           sync.Once
	viewEnded          sync.WaitGroup

	ViewSequences *atomic.Value
}

// resume puts the view in the middle of the proposal that the given view, which stopped and which this view restarts,
// was in the middle of, if the given view has the same number and sequence and the proposal was proposed in it. The
// view then goes on with the proposal as a view restored from the write ahead log does: it sends its last vote for it
// again and accepts no other proposal at that sequence. A proposal carried into the view is not resumed here, since
// the controller restarts the view with it (Controller.carriedAt). It returns whether the view resumed the proposal.
//
// The view resumes the proposal also when it is restarted to rotate the leader, so a proposal of the earlier leader,
// which it got just before the restart, keeps it from voting for one of the new leader there. Voting for both could
// decide two proposals at that sequence. An honest leader doesn't propose once its decisions rotate it, so only a faulty
// one can stall the view this way, until the nodes complain.
func (v *View) resume(stopped *View) bool {
	if stopped == nil || stopped.Number != v.Number || stopped.ProposalSequence != v.ProposalSequence || stopped.inFlightProposal == nil {
		return false
	}
	// A view that decided its proposal is at the next sequence, but still has the proposal it decided.
	md := &protos.ViewMetadata{}
	if err := proto.Unmarshal(stopped.inFlightProposal.Metadata, md); err != nil || !countsInView(md, v.Number) || md.GetLatestSequence() != v.ProposalSequence {
		return false
	}
	// The view resumes the proposal only if it counted the decisions the view starts with, which the controller counts
	// too, so that the two agree on the leader and on the metadata of the next proposals. Otherwise it starts afresh,
	// and refuses another proposal there (checkInFlight).
	if md.GetDecisionsInView() != v.DecisionsInView {
		v.Logger.Infof("View %d doesn't resume the proposal with sequence %d, which counted %d decisions in the view, since it starts with %d",
			v.Number, v.ProposalSequence, md.GetDecisionsInView(), v.DecisionsInView)
		return false
	}

	switch {
	case stopped.lastBroadcastSent.GetCommit() != nil:
		v.Phase = PREPARED
	case stopped.lastBroadcastSent.GetPrepare() != nil:
		v.Phase = PROPOSED
	default:
		return false
	}
	v.inFlightProposal = stopped.inFlightProposal
	v.inFlightRequests = stopped.inFlightRequests
	v.beginPrePrepare = time.Now() // as a view restored from the write ahead log, it measures from the restart
	v.lastBroadcastSent = stopped.lastBroadcastSent
	v.myProposalSig = stopped.myProposalSig
	v.currPrepareSent, v.currCommitSent = stopped.currPrepareSent, stopped.currCommitSent
	v.prevPrepareSent, v.prevCommitSent = stopped.prevPrepareSent, stopped.prevCommitSent

	return true
}

// saveResumed saves the proposal that the view resumed again, and its commit if it is prepared, since a restart
// restores a view in the middle of a proposal only from the records at the end of the write ahead log, and the
// controller can save a new view record before it restarts the view. Unless the view is prepared, the proposal
// truncates the write ahead log, as in processProposal. A prepared view keeps the commit it saved before, so that
// after a crash before it saves the commit again, the restored proposal is still prepared in the in-flight data.
func (v *View) saveResumed() {
	proposed := &protos.SavedMessage{
		Content: &protos.SavedMessage_ProposedRecord{
			ProposedRecord: &protos.ProposedRecord{
				PrePrepare: &protos.PrePrepare{View: v.Number, Seq: v.ProposalSequence, Proposal: proposalToProto(*v.inFlightProposal)},
				Prepare:    v.createPrepare(v.ProposalSequence, *v.inFlightProposal).GetPrepare(),
			},
		},
	}
	if err := v.State.Save(proposed, v.Phase != PREPARED); err != nil {
		v.Logger.Panicf("Failed to save message to state, error: %v", err)
	}
	if v.Phase != PREPARED {
		return
	}
	if err := v.State.Save(&protos.SavedMessage{Content: &protos.SavedMessage_Commit{Commit: v.lastBroadcastSent}}, false); err != nil {
		v.Logger.Panicf("Failed to save message to state, error: %v", err)
	}
}

// Start starts the view
func (v *View) Start() {
	v.stopOnce = sync.Once{}
	v.incMsgs = make(chan *incMsg, v.InMsgQSize)
	v.abortChan = make(chan struct{})
	v.lastVotedProposalByID = make(map[uint64]*protos.Commit)
	v.viewEnded.Add(1)

	v.prePrepare = make(chan *protos.Message, 1)
	v.nextPrePrepare = make(chan *protos.Message, 1)

	v.setupVotes()

	go func() {
		v.run()
	}()
}

func (v *View) setupVotes() {
	// Prepares
	acceptPrepares := func(_ uint64, message *protos.Message) bool {
		return message.GetPrepare() != nil
	}

	v.prepares = &voteSet{
		validVote: acceptPrepares,
	}
	v.prepares.clear(v.N)

	v.nextPrepares = &voteSet{
		validVote: acceptPrepares,
	}
	v.nextPrepares.clear(v.N)

	// Commits
	acceptCommits := func(sender uint64, message *protos.Message) bool {
		commit := message.GetCommit()
		if commit == nil {
			return false
		}
		if commit.GetSignature() == nil {
			return false
		}
		// Sender needs to match the inner signature sender
		return commit.GetSignature().GetSigner() == sender
	}

	v.commits = &voteSet{
		validVote: acceptCommits,
	}
	v.commits.clear(v.N)

	v.nextCommits = &voteSet{
		validVote: acceptCommits,
	}
	v.nextCommits.clear(v.N)
}

// HandleMessage handles incoming messages
func (v *View) HandleMessage(sender uint64, m *protos.Message) {
	msg := &incMsg{sender: sender, Message: m}
	select {
	case <-v.abortChan:
		return
	case v.incMsgs <- msg:
	}
}

func (v *View) processMsg(sender uint64, m *protos.Message) {
	if v.Stopped() {
		return
	}
	// Ensure view number is equal to our view
	msgViewNum := viewNumber(m)
	msgProposalSeq := proposalSequence(m)

	if msgViewNum != v.Number {
		v.Logger.Warnf("%d got message %v from %d of view %d, expected view %d", v.SelfID, m, sender, msgViewNum, v.Number)
		if sender != v.LeaderID {
			v.discoverIfSyncNeeded(sender, m)
			return
		}
		v.FailureDetector.Complain(v.Number, false)
		// Else, we got a message with a wrong view from the leader.
		if msgViewNum > v.Number {
			v.Sync.Sync()
		}
		v.stop()
		return
	}

	if msgProposalSeq == v.ProposalSequence-1 && v.ProposalSequence > 0 {
		v.handlePrevSeqMessage(msgProposalSeq, sender, m)
		return
	}

	v.Logger.Debugf("%d got message %s from %d with seq %d", v.SelfID, MsgToString(m), sender, msgProposalSeq)
	// This message is either for this proposal or the next one (we might be behind the rest)
	if msgProposalSeq != v.ProposalSequence && msgProposalSeq != v.ProposalSequence+1 {
		v.Logger.Infof("%d got message from %d with sequence %d but our sequence is %d", v.SelfID, sender, msgProposalSeq, v.ProposalSequence)
		v.discoverIfSyncNeeded(sender, m)
		return
	}

	msgForNextProposal := msgProposalSeq == v.ProposalSequence+1

	if pp := m.GetPrePrepare(); pp != nil {
		v.processPrePrepare(pp, m, msgForNextProposal, sender)
		return
	}

	// Else, it's a prepare or a commit.
	// Ignore votes from ourselves.
	if sender == v.SelfID {
		return
	}

	if prp := m.GetPrepare(); prp != nil {
		if msgForNextProposal {
			v.nextPrepares.registerVote(sender, m)
		} else {
			v.prepares.registerVote(sender, m)
		}
		return
	}

	if cmt := m.GetCommit(); cmt != nil {
		if msgForNextProposal {
			v.nextCommits.registerVote(sender, m)
		} else {
			v.commits.registerVote(sender, m)
		}
		return
	}
}

func (v *View) run() {
	defer v.viewEnded.Done()
	defer v.publishSequence(false)
	for {
		select {
		case <-v.abortChan:
			return
		case msg := <-v.incMsgs:
			v.processMsg(msg.sender, msg.Message)
		default:
			v.doPhase()
		}
	}
}

func (v *View) doPhase() {
	switch v.Phase {
	case PROPOSED:
		v.Comm.BroadcastConsensus(v.lastBroadcastSent) // broadcast here serves also recovery
		v.Phase = v.processPrepares()
	case PREPARED:
		v.Comm.BroadcastConsensus(v.lastBroadcastSent)
		v.Phase = v.prepared()
	case COMMITTED:
		v.Phase = v.processProposal()
	case ABORT:
		return
	default:
		v.Logger.Panicf("Unknown phase in view : %v", v)
	}

	v.MetricsView.Phase.Set(float64(v.Phase))
}

func (v *View) processPrePrepare(pp *protos.PrePrepare, m *protos.Message, msgForNextProposal bool, sender uint64) {
	if pp.GetProposal() == nil {
		v.Logger.Warnf("%d got pre-prepare from %d with empty proposal", v.SelfID, sender)
		return
	}
	if sender != v.LeaderID {
		v.Logger.Warnf("%d got pre-prepare from %d but the leader is %d", v.SelfID, sender, v.LeaderID)
		return
	}

	prePrepareChan := v.prePrepare
	currentOrNext := "current"

	if msgForNextProposal {
		prePrepareChan = v.nextPrePrepare
		currentOrNext = "next"
	}

	select {
	case prePrepareChan <- m:
	default:
		v.Logger.Warnf("Got a pre-prepare for %s sequence without processing previous one, dropping message", currentOrNext)
	}
}

func (v *View) prepared() Phase {
	proposal := v.inFlightProposal
	signatures, phase := v.processCommits(proposal)
	if phase == ABORT {
		return ABORT
	}

	seq := v.ProposalSequence

	v.Logger.Infof("%d processed commits for proposal with seq %d", v.SelfID, seq)

	v.MetricsView.CountBatchAll.Add(1)
	v.MetricsView.CountTxsAll.Add(float64(len(v.inFlightRequests)))
	size := 0
	size += len(proposal.Metadata) + len(proposal.Header) + len(proposal.Payload)
	for i := range signatures {
		size += len(signatures[i].Value) + len(signatures[i].Msg)
	}
	v.MetricsView.SizeOfBatch.Add(float64(size))
	v.MetricsView.LatencyBatchProcessing.Observe(time.Since(v.beginPrePrepare).Seconds())

	v.decide(proposal, signatures, v.inFlightRequests)
	return COMMITTED
}

func (v *View) processProposal() Phase {
	v.prevPrepareSent = v.currPrepareSent
	v.prevCommitSent = v.currCommitSent
	v.currPrepareSent = nil
	v.currCommitSent = nil
	v.inFlightProposal = nil
	v.inFlightRequests = nil
	v.lastBroadcastSent = nil

	var proposal types.Proposal
	var receivedProposal *protos.Message
	var prevCommits []*protos.Signature

	// A carried proposal takes the place of the leader's pre-prepare at its sequence. Every node starts with it, so
	// the leader doesn't send it. A restore or a sync may have moved the view past that sequence.
	carried := v.Carried
	v.Carried = nil
	carriedMetadata := &protos.ViewMetadata{}
	if carried != nil && (proto.Unmarshal(carried.Metadata, carriedMetadata) != nil || carriedMetadata.GetLatestSequence() != v.ProposalSequence) {
		v.Logger.Infof("Ignoring the proposal carried into view %d, which is not for sequence %d", v.Number, v.ProposalSequence)
		carried = nil
	}
	var gotPrePrepare bool
	if carried != nil {
		gotPrePrepare = true
		proposal = *carried
		receivedProposal = &protos.Message{
			Content: &protos.Message_PrePrepare{
				PrePrepare: &protos.PrePrepare{View: v.Number, Seq: v.ProposalSequence, Proposal: proposalToProto(proposal)},
			},
		}
	}
	for !gotPrePrepare {
		select {
		case <-v.abortChan:
			return ABORT
		case msg := <-v.incMsgs:
			v.processMsg(msg.sender, msg.Message)
		case msg := <-v.prePrepare:
			gotPrePrepare = true
			receivedProposal = msg
			prePrepare := msg.GetPrePrepare()
			prop := prePrepare.GetProposal()
			prevCommits = prePrepare.GetPrevCommitSignatures()
			proposal = types.Proposal{
				VerificationSequence: int64(prop.GetVerificationSequence()),
				Metadata:             prop.GetMetadata(),
				Payload:              prop.GetPayload(),
				Header:               prop.GetHeader(),
			}
		}
	}

	var requests []types.RequestInfo
	var err error
	if carried != nil {
		if requests, err = v.verifyCarriedProposal(proposal, carriedMetadata); err != nil {
			v.Logger.Warnf("%d failed to verify the carried proposal: %v", v.SelfID, err)
		}
	} else if requests, err = v.verifyProposal(proposal, prevCommits); err != nil {
		v.Logger.Warnf("%d received bad proposal from %d: %v", v.SelfID, v.LeaderID, err)
	}
	if err != nil {
		v.FailureDetector.Complain(v.Number, false)
		v.Sync.Sync()
		v.stop()
		return ABORT
	}

	v.MetricsView.CountTxsInBatch.Set(float64(len(requests)))
	v.beginPrePrepare = time.Now()

	seq := v.ProposalSequence

	prepareMessage := v.createPrepare(seq, proposal)

	// We are about to send a prepare for a pre-prepare,
	// so we record the pre-prepare. The record starts a new proposal pair,
	// hence everything written before it may be truncated, unless the proposal is the one already in flight and
	// prepared: then the commit record that proves it prepared stays, so that it stays prepared after a restart.
	// The write ahead log then keeps one more copy of the proposal each time this happens, until the pre-prepare of a
	// later proposal truncates it.
	savedMsg := &protos.SavedMessage{
		Content: &protos.SavedMessage_ProposedRecord{
			ProposedRecord: &protos.ProposedRecord{
				PrePrepare: receivedProposal.GetPrePrepare(),
				Prepare:    prepareMessage.GetPrepare(),
			},
		},
	}
	if err = v.State.Save(savedMsg, !v.InFlight.IsPreparedProposal(proposal)); err != nil {
		v.Logger.Panicf("Failed to save message to state, error: %v", err)
	}
	v.lastBroadcastSent = prepareMessage
	v.currPrepareSent = proto.Clone(prepareMessage).(*protos.Message)
	v.currPrepareSent.GetPrepare().Assist = true
	v.inFlightProposal = &proposal
	v.inFlightRequests = requests

	if v.SelfID == v.LeaderID && carried == nil {
		v.Comm.BroadcastConsensus(receivedProposal)
	}

	v.Logger.Infof("Processed proposal with seq %d", seq)
	return PROPOSED
}

func (v *View) createPrepare(seq uint64, proposal types.Proposal) *protos.Message {
	return &protos.Message{
		Content: &protos.Message_Prepare{
			Prepare: &protos.Prepare{
				Seq:    seq,
				View:   v.Number,
				Digest: proposal.Digest(),
			},
		},
	}
}

func (v *View) processPrepares() Phase {
	proposal := v.inFlightProposal
	expectedDigest := proposal.Digest()

	var voterIDs []uint64
	for len(voterIDs) < v.Quorum-1 {
		select {
		case <-v.abortChan:
			return ABORT
		case msg := <-v.incMsgs:
			v.processMsg(msg.sender, msg.Message)
		case vote := <-v.prepares.votes:
			prepare := vote.GetPrepare()
			if prepare.GetDigest() != expectedDigest {
				seq := v.ProposalSequence
				v.Logger.Warnf("Got wrong digest at processPrepares for prepare with seq %d, expecting %v but got %v, we are in seq %d", prepare.GetSeq(), expectedDigest, prepare.GetDigest(), seq)
				continue
			}
			voterIDs = append(voterIDs, vote.sender)
		}
	}

	v.Logger.Infof("%d collected %d prepares from %v", v.SelfID, len(voterIDs), voterIDs)

	// SignProposal returns a types.Signature with the following 3 fields:
	// ID: The integer that represents this node.
	// Value: The signature, encoded according to the specific signature specification. It covers the commit view.
	// Msg: A succinct representation of the proposal that binds this proposal unequivocally.

	// The block proof consists of the aggregation of all these signatures from 2f+1 commits of different nodes.

	prpFrom := &protos.PreparesFrom{
		Ids: voterIDs,
	}

	prpFromRaw, err := proto.Marshal(prpFrom)
	if err != nil {
		v.Logger.Panicf("Failed marshaling prepares from: %v", err)
	}

	seq := v.ProposalSequence

	commitMsg := &protos.Message{
		Content: &protos.Message_Commit{
			Commit: &protos.Commit{
				View:      v.Number,
				Digest:    expectedDigest,
				Seq:       seq,
				Signature: v.signCommit(*proposal, prpFromRaw),
			},
		},
	}

	preparedProof := &protos.SavedMessage{
		Content: &protos.SavedMessage_Commit{
			Commit: commitMsg,
		},
	}

	// We received enough prepares to send a commit.
	// Save the commit message we are about to send. A commit must not be a
	// truncation point: its pre-prepare has to survive next to it.
	if err = v.State.Save(preparedProof, false); err != nil {
		v.Logger.Panicf("Failed to save message to state, error: %v", err)
	}
	v.currCommitSent = proto.Clone(commitMsg).(*protos.Message)
	v.currCommitSent.GetCommit().Assist = true
	v.lastBroadcastSent = commitMsg

	v.Logger.Infof("Processed prepares for proposal with seq %d", seq)
	return PREPARED
}

func (v *View) processCommits(proposal *types.Proposal) ([]types.Signature, Phase) {
	var signatures []types.Signature

	signatureCollector := &voteVerifier{
		validVotes:     make(chan types.Signature, cap(v.commits.votes)),
		expectedDigest: proposal.Digest(),
		proposal:       proposal,
		v:              v,
	}

	var voterIDs []uint64

	for len(signatures) < v.Quorum-1 {
		select {
		case <-v.abortChan:
			return nil, ABORT
		case msg := <-v.incMsgs:
			v.processMsg(msg.sender, msg.Message)
		case vote := <-v.commits.votes:
			// Valid votes end up written into the 'validVotes' channel.
			go func(vote *protos.Message) {
				signatureCollector.verifyVote(vote)
			}(vote.Message)
		case signature := <-signatureCollector.validVotes:
			signatures = append(signatures, signature)
			voterIDs = append(voterIDs, signature.ID)
		}
	}

	v.Logger.Infof("%d collected %d commits from %v", v.SelfID, len(signatures), voterIDs)

	return signatures, COMMITTED
}

func (v *View) verifyProposal(proposal types.Proposal, prevCommits []*protos.Signature) ([]types.RequestInfo, error) {
	// Verify proposal has correct structure and contains authorized requests.
	requests, err := v.Verifier.VerifyProposal(proposal)
	if err != nil {
		v.Logger.Warnf("Received bad proposal: %v", err)
		return nil, err
	}

	// Verify proposal's metadata is valid.
	md := &protos.ViewMetadata{}
	if err = proto.Unmarshal(proposal.Metadata, md); err != nil {
		return nil, err
	}

	if md.GetViewId() != v.Number {
		v.Logger.Warnf("Expected view number %d but got %d", v.Number, md.GetViewId())
		return nil, errors.New("invalid view number")
	}

	if md.GetLatestSequence() != v.ProposalSequence {
		v.Logger.Warnf("Expected proposal sequence %d but got %d", v.ProposalSequence, md.GetLatestSequence())
		return nil, errors.New("invalid proposal sequence")
	}

	if md.GetDecisionsInView() != v.DecisionsInView {
		v.Logger.Warnf("Expected decisions in view %d but got %d", v.DecisionsInView, md.GetDecisionsInView())
		return nil, errors.New("invalid decisions in view")
	}

	expectedSeq := v.Verifier.VerificationSequence()
	if uint64(proposal.VerificationSequence) != expectedSeq {
		v.Logger.Warnf("Expected verification sequence %d but got %d", expectedSeq, proposal.VerificationSequence)
		return nil, errors.New("verification sequence mismatch")
	}

	if err := v.checkInFlight(proposal, expectedSeq); err != nil {
		return nil, err
	}

	prepareAcknowledgements, err := v.verifyPrevCommitSignatures(prevCommits, expectedSeq)
	if err != nil {
		return nil, err
	}

	if err = v.verifyBlacklist(expectedSeq, md.GetBlackList(), prepareAcknowledgements); err != nil {
		return nil, err
	}

	// Check that the metadata contains a digest of the previous commit signatures
	prevCommitDigest := CommitSignaturesDigest(prevCommits)
	if !bytes.Equal(prevCommitDigest, md.GetPrevCommitSignatureDigest()) && v.DecisionsPerLeader > 0 {
		return nil, errors.New("prev commit signatures received from leader mismatches the metadata digest")
	}

	return requests, nil
}

// verifyCarriedProposal verifies a carried proposal, whose sequence is already checked, and returns its requests. The
// proposal keeps the metadata of the view it was proposed in, which can't be a later one, and has no previous commit
// signatures, so the checks of verifyProposal that depend on them don't apply.
//
// The application doesn't verify a carried proposal again. A new view carries it only if more than f nodes reported it
// in flight in their view data, and a sync takes it only from more than f nodes whose view started with it. So an
// honest node verified it when it was proposed, after the same previous decision. That is one honest node, where a
// proposal decided in its own view was verified by more than f of them. If the verification gives the same result on
// every node, as PBFT assumes, this makes no difference. The application may no longer accept the proposal: its
// verification may depend on the time, or the node may have already appended it. If the nodes refused it, they would
// complain about the new view and carry it into the next one, so it might never be decided.
func (v *View) verifyCarriedProposal(proposal types.Proposal, md *protos.ViewMetadata) ([]types.RequestInfo, error) {
	if md.GetViewId() > v.Number {
		return nil, fmt.Errorf("proposed in view %d, which is after view %d", md.GetViewId(), v.Number)
	}

	expectedSeq := v.Verifier.VerificationSequence()
	if uint64(proposal.VerificationSequence) != expectedSeq {
		return nil, fmt.Errorf("verification sequence %d, expected %d", proposal.VerificationSequence, expectedSeq)
	}

	if err := v.checkInFlight(proposal, expectedSeq); err != nil {
		return nil, err
	}

	return v.Verifier.RequestsFromProposal(proposal), nil
}

// checkInFlight returns an error if the node has another proposal in flight that it pre-prepared at the view's number
// and sequence. The node may have voted for it, so it doesn't vote for another one there, unless the proposal in flight
// is of an earlier configuration, which a reconfiguration ended.
func (v *View) checkInFlight(proposal types.Proposal, verificationSeq uint64) error {
	inFlight := v.InFlight.inFlightAt(v.Number, v.ProposalSequence)
	if inFlight == nil || uint64(inFlight.VerificationSequence) != verificationSeq || inFlight.Digest() == proposal.Digest() {
		return nil
	}
	v.Logger.Warnf("Already has another proposal in flight at view %d and sequence %d", v.Number, v.ProposalSequence)
	return errors.New("another proposal is in flight at this view and sequence")
}

func (v *View) verifyPrevCommitSignatures(prevCommitSignatures []*protos.Signature, currVerificationSeq uint64) (map[uint64]*protos.PreparesFrom, error) {
	prevPropRaw, _ := v.RetrieveCheckpoint()
	prevProposalMetadata := &protos.ViewMetadata{}
	if err := proto.Unmarshal(prevPropRaw.GetMetadata(), prevProposalMetadata); err != nil {
		v.Logger.Panicf("Couldn't unmarshal the previous persisted proposal metadata: %v", err)
	}

	v.Logger.Debugf("Previous proposal verification sequence: %d, current verification sequence: %d", prevPropRaw.GetVerificationSequence(), currVerificationSeq)
	if reason := v.prevCommitsUnverifiable(prevPropRaw.GetVerificationSequence(), currVerificationSeq); reason != "" {
		v.Logger.Infof("Skipping verifying prev commit signatures, since %s", reason)
		return nil, nil
	}

	prepareAcknowledgements := make(map[uint64]*protos.PreparesFrom)

	prevProp := types.Proposal{
		VerificationSequence: int64(prevPropRaw.GetVerificationSequence()),
		Metadata:             prevPropRaw.GetMetadata(),
		Payload:              prevPropRaw.GetPayload(),
		Header:               prevPropRaw.GetHeader(),
	}

	if len(prevCommitSignatures) == 0 {
		return prepareAcknowledgements, nil
	}

	// The prepare acknowledgements, and so the blacklist, are of the signatures that make the previous decision's
	// certificate valid (receivedCertifiedSignatures). They are of a view in which the previous proposal could be committed:
	// not before the view it was proposed in. It may be after this view, if the leader's view is behind the view its
	// decision was committed in.
	_, aux, err := receivedCertifiedSignatures(prevCommitSignatures, v.NodesList, prevProp, v.Quorum, prevProposalMetadata.GetViewId(), v.Verifier)
	if err != nil {
		return nil, fmt.Errorf("the previous commit signatures are invalid: %w", err)
	}
	for signer, signerAux := range aux {
		prpf := &protos.PreparesFrom{}
		if err = proto.Unmarshal(signerAux, prpf); err != nil {
			return nil, fmt.Errorf("failed unmarshaling auxiliary input from %d: %w", signer, err)
		}
		prepareAcknowledgements[signer] = prpf
	}

	return prepareAcknowledgements, nil
}

func (v *View) verifyBlacklist(currVerificationSeq uint64, pendingBlacklist []uint64, prepareAcknowledgements map[uint64]*protos.PreparesFrom) error {
	if v.DecisionsPerLeader == 0 {
		v.Logger.Debugf("DecisionsPerLeader is 0, hence leader rotation is inactive")
		if len(pendingBlacklist) > 0 {
			v.Logger.Warnf("Blacklist cannot be non-empty (%v) if rotation is inactive", pendingBlacklist)
			return fmt.Errorf("rotation is inactive but blacklist is not empty: %v", pendingBlacklist)
		}
		return nil
	}

	prevPropRaw, myLastCommitSignatures := v.RetrieveCheckpoint()
	prevProposalMetadata := &protos.ViewMetadata{}
	if err := proto.Unmarshal(prevPropRaw.GetMetadata(), prevProposalMetadata); err != nil {
		v.Logger.Panicf("Couldn't unmarshal the previous persisted proposal metadata: %v", err)
	}

	v.Logger.Debugf("Previous proposal verification sequence: %d, current verification sequence: %d", prevPropRaw.GetVerificationSequence(), currVerificationSeq)
	if reason := v.prevCommitsUnverifiable(prevPropRaw.GetVerificationSequence(), currVerificationSeq); reason != "" {
		if !slices.Equal(prevProposalMetadata.GetBlackList(), pendingBlacklist) {
			return fmt.Errorf("blacklist changed (%v --> %v), but it stays the same since %s", prevProposalMetadata.GetBlackList(), pendingBlacklist, reason)
		}
		v.Logger.Infof("Skipping verifying prev commits, since %s", reason)
		return nil
	}

	_, f := computeQuorum(v.N)

	// There is an acknowledgement of each signer of the previous commit signatures that make the certificate valid,
	// which are of the nodes (receivedCertifiedSignatures), so only the signatures of the nodes in the checkpoint count.
	// After a reconfiguration, the checkpoint can have a signature of a node that was removed. A certificate the node
	// collected has a quorum of signatures, but one it synced can have more, so no more than a quorum is required.
	myNodesSignatures := 0
	for _, sig := range myLastCommitSignatures {
		if slices.Contains(v.NodesList, sig.GetSigner()) {
			myNodesSignatures++
		}
	}
	required := min(myNodesSignatures, v.Quorum)
	if v.blacklistingSupported(f, myLastCommitSignatures) && len(prepareAcknowledgements) < required {
		return fmt.Errorf("only %d out of %d required previous commits is included in pre-prepare",
			len(prepareAcknowledgements), required)
	}

	// We previously verified the previous commit signatures, now we need to ensure that the blacklist
	// of this proposal is obtained by applying the deterministic blacklist maintenance algorithm
	// on the blacklist of the previous proposal which has been committed.

	blacklist := &blacklist{
		currentLeader:      v.LeaderID,
		leaderRotation:     v.DecisionsPerLeader > 0,
		n:                  v.N,
		prevMD:             prevProposalMetadata,
		decisionsPerLeader: v.DecisionsPerLeader,
		preparesFrom:       prepareAcknowledgements,
		f:                  f,
		logger:             v.Logger,
		metricsBlacklist:   v.MetricsBlacklist,
		nodes:              v.NodesList,
		currView:           v.Number,
	}

	expectedBlacklist := blacklist.computeUpdate()
	if !slices.Equal(pendingBlacklist, expectedBlacklist) {
		return fmt.Errorf("proposed blacklist %v differs from expected %v blacklist", pendingBlacklist, expectedBlacklist)
	}

	return nil
}

func (v *View) handlePrevSeqMessage(msgProposalSeq, sender uint64, m *protos.Message) {
	if m.GetPrePrepare() != nil {
		v.Logger.Warnf("Got pre-prepare for sequence %d but we're in sequence %d", msgProposalSeq, v.ProposalSequence)
		return
	}
	msgType := "prepare"
	if m.GetCommit() != nil {
		msgType = "commit"
	}

	var found bool

	switch msgType {
	case "prepare":
		// This is an assist message, we don't need to reply to it.
		if m.GetPrepare().GetAssist() {
			return
		}
		if v.prevPrepareSent != nil {
			v.Comm.SendConsensus(sender, v.prevPrepareSent)
			found = true
		}
	case "commit":
		// This is an assist message, we don't need to reply to it.
		if m.GetCommit().GetAssist() {
			return
		}
		if v.prevCommitSent != nil {
			v.Comm.SendConsensus(sender, v.prevCommitSent)
			found = true
		}
	}

	prevMsgFound := fmt.Sprintf("but didn't have a previous %s to send back.", msgType)
	if found {
		prevMsgFound = fmt.Sprintf("sent back previous %s.", msgType)
	}
	v.Logger.Debugf("Got %s for previous sequence (%d) from %d, %s", msgType, msgProposalSeq, sender, prevMsgFound)
}

func (v *View) discoverIfSyncNeeded(sender uint64, m *protos.Message) {
	// We're only interested in commit messages.
	commit := m.GetCommit()
	if commit == nil {
		return
	}

	// To commit a block we need 2f + 1 votes.
	// at least f+1 of them are honest and will broadcast
	// their commits to votes to everyone including us.
	// In each such a threshold of f+1 votes there is at least
	// a single honest node that prepared for a proposal
	// which we apparently missed.
	_, f := computeQuorum(v.N)
	threshold := f + 1

	v.lastVotedProposalByID[sender] = commit

	v.Logger.Debugf("Got commit of seq %d in view %d from %d while being in seq %d in view %d",
		commit.GetSeq(), commit.GetView(), sender, v.ProposalSequence, v.Number)

	// If we haven't reached a threshold of proposals yet, abort.
	if len(v.lastVotedProposalByID) < threshold {
		return
	}

	// Make a histogram out of all current seen votes.
	countsByVotes := make(map[proposalInfo]int)
	for _, vote := range v.lastVotedProposalByID {
		info := proposalInfo{
			digest: vote.GetDigest(),
			view:   vote.GetView(),
			seq:    vote.GetSeq(),
		}
		countsByVotes[info]++
	}

	// Check if there is a <digest, view, seq> that collected a threshold of votes,
	// and that sequence is higher than our current sequence, or our view is different.
	for vote, count := range countsByVotes {
		if count < threshold {
			continue
		}

		// Disregard votes for past views.
		if vote.view < v.Number {
			continue
		}

		// Disregard votes for past sequences for this view.
		if vote.seq <= v.ProposalSequence && vote.view == v.Number {
			continue
		}

		v.Logger.Warnf("Seen %d votes for digest %s in view %d, sequence %d but I am in view %d and seq %d",
			count, vote.digest, vote.view, vote.seq, v.Number, v.ProposalSequence)
		v.stop()
		v.Sync.Sync()
		return
	}
}

type voteVerifier struct {
	v              *View
	proposal       *types.Proposal
	expectedDigest string
	validVotes     chan types.Signature
}

func (vv *voteVerifier) verifyVote(vote *protos.Message) {
	commit := vote.GetCommit()
	if commit.GetDigest() != vv.expectedDigest {
		vv.v.Logger.Warnf("Got wrong digest at processCommits for seq %d", commit.GetSeq())
		return
	}

	commitView, _, err := vv.v.Verifier.VerifyConsenterSig(types.Signature{
		ID:    commit.GetSignature().GetSigner(),
		Value: commit.GetSignature().GetValue(),
		Msg:   commit.GetSignature().GetMsg(),
	}, *vv.proposal)
	if err != nil {
		vv.v.Logger.Warnf("Couldn't verify %d's signature: %v", commit.GetSignature().GetSigner(), err)
		return
	}
	// The signatures of a decision are all of the view that decides it.
	if commitView != vv.v.Number {
		vv.v.Logger.Warnf("%d's signature is of view %d, but this is view %d", commit.GetSignature().GetSigner(), commitView, vv.v.Number)
		return
	}

	vv.validVotes <- types.Signature{
		ID:    commit.GetSignature().GetSigner(),
		Value: commit.GetSignature().GetValue(),
		Msg:   commit.GetSignature().GetMsg(),
	}
}

func (v *View) decide(proposal *types.Proposal, signatures []types.Signature, requests []types.RequestInfo) {
	v.Logger.Infof("Deciding on seq %d", v.ProposalSequence)
	// The metadata was validated when the proposal was verified, before it was saved, so it parses here also in a
	// view restored from the write ahead log.
	md := &protos.ViewMetadata{}
	if err := proto.Unmarshal(proposal.Metadata, md); err != nil {
		v.Logger.Panicf("Failed to unmarshal the metadata of the decided proposal, error: %v", err)
	}
	// first make preparations for the next sequence so that the view will be ready to continue right after delivery
	v.startNextSeq(countsInView(md, v.Number))
	signatures = append(signatures, *v.myProposalSig)
	v.Decider.Decide(*proposal, signatures, requests)
}

// publishSequence publishes the view's sequence, and the carried proposal the view started with while the view is at
// its sequence, also once the view stops, since the controller restarts the view there with it.
func (v *View) publishSequence(active bool) {
	viewSequence := ViewSequence{ViewActive: active, ViewNum: v.Number, ProposalSeq: v.ProposalSequence, DecisionsInView: v.DecisionsInView}
	if v.carriedAtStart != nil && carriedFor(v.carriedAtStart, v.ProposalSequence) {
		viewSequence.Carried = v.carriedAtStart
	}
	v.ViewSequences.Store(viewSequence)
}

// startNextSeq moves the view to its next sequence, and counts the decision in the view if it should (countsInView).
func (v *View) startNextSeq(countDecision bool) {
	prevSeq := v.ProposalSequence

	v.ProposalSequence++
	if countDecision {
		v.DecisionsInView++
	}
	nextSeq := v.ProposalSequence

	// Publish the sequence this view is about to propose next. Without this the stored
	// sequence stays at the one that was just decided, and every reader of it - the
	// heartbeat a leader broadcasts, the state a node collects from its peers, and the
	// follower that compares its own sequence against it - ends up comparing a decided
	// sequence against a proposal sequence, which hides a follower that is behind by
	// exactly the sequence in flight.
	v.publishSequence(true)

	v.MetricsView.ProposalSequence.Set(float64(v.ProposalSequence))
	v.MetricsView.DecisionsInView.Set(float64(v.DecisionsInView))

	v.Logger.Infof("Sequence: %d-->%d", prevSeq, nextSeq)

	// swap next prePrepare
	tmp := v.prePrepare
	v.prePrepare = v.nextPrePrepare
	// clear tmp
	for len(tmp) > 0 {
		<-tmp
	}
	tmp = make(chan *protos.Message, 1)
	v.nextPrePrepare = tmp

	// swap next prepares
	tmpVotes := v.prepares
	v.prepares = v.nextPrepares
	tmpVotes.clear(v.N)
	v.nextPrepares = tmpVotes

	// swap next commits
	tmpVotes = v.commits
	v.commits = v.nextCommits
	tmpVotes.clear(v.N)
	v.nextCommits = tmpVotes
}

// GetMetadata returns the current sequence and view number (in a marshaled ViewMetadata protobuf message)
func (v *View) GetMetadata() []byte {
	metadata := &protos.ViewMetadata{
		ViewId:          v.Number,
		LatestSequence:  v.ProposalSequence,
		DecisionsInView: v.DecisionsInView,
	}

	v.Logger.Debugf("GetMetadata with view %d, seq %d, dec %d", metadata.GetViewId(), metadata.GetLatestSequence(), metadata.GetDecisionsInView())

	var (
		prevSigs []*protos.Signature
		prevProp *protos.Proposal
	)
	verificationSeq := v.Verifier.VerificationSequence()

	prevProp, prevSigs = v.RetrieveCheckpoint()

	prevMD := &protos.ViewMetadata{}
	if err := proto.Unmarshal(prevProp.GetMetadata(), prevMD); err != nil {
		v.Logger.Panicf("Attempted to propose a proposal with invalid unchanged previous proposal view metadata: %v", err)
	}

	metadata.BlackList = prevMD.GetBlackList()

	metadata = v.metadataWithUpdatedBlacklist(metadata, verificationSeq, prevProp, prevSigs)
	metadata = v.bindCommitSignaturesToProposalMetadata(metadata, prevSigs)

	return MarshalOrPanic(metadata)
}

func (v *View) metadataWithUpdatedBlacklist(metadata *protos.ViewMetadata, verificationSeq uint64, prevProp *protos.Proposal, prevSigs []*protos.Signature) *protos.ViewMetadata {
	// Without rotation the blacklist is empty, which updateBlacklistMetadata sets.
	reason := v.prevCommitsUnverifiable(prevProp.GetVerificationSequence(), verificationSeq)
	if v.DecisionsPerLeader == 0 || reason == "" {
		v.Logger.Debugf("Proposing proposal %d with verification sequence of %d and %d commit signatures",
			v.ProposalSequence, verificationSeq, len(prevSigs))
		return v.updateBlacklistMetadata(metadata, prevSigs, prevProp.GetMetadata())
	}
	v.Logger.Infof("Skipping updating blacklist, since %s", reason)
	return metadata
}

// prevCommitsUnverifiable returns why the previous commit signatures in a proposal can't be verified, or "" if they
// can. The leader and the followers both keep the blacklist then, since it is updated from those signatures. After a
// membership change they would be verified with the nodes and the quorum of the new configuration, rather than the ones
// that made the decision.
func (v *View) prevCommitsUnverifiable(prevVerificationSeq, verificationSeq uint64) string {
	if prevVerificationSeq != verificationSeq {
		return fmt.Sprintf("the verification sequence advanced from %d to %d", prevVerificationSeq, verificationSeq)
	}
	if v.lastDecisionWithoutCommitView() {
		return "the previous decision was made before commit signatures covered the view"
	}
	if v.MembershipNotifier != nil && v.MembershipNotifier.MembershipChange() {
		return "there was a membership change"
	}
	return ""
}

// Propose broadcasts a prePrepare message with the given proposal
func (v *View) Propose(proposal types.Proposal) {
	var prevSigs []*protos.Signature
	if v.DecisionsPerLeader > 0 {
		_, prevSigs = v.RetrieveCheckpoint()
	}

	seq := v.ProposalSequence
	msg := &protos.Message{
		Content: &protos.Message_PrePrepare{
			PrePrepare: &protos.PrePrepare{
				View: v.Number,
				Seq:  seq,
				Proposal: &protos.Proposal{
					Header:               proposal.Header,
					Payload:              proposal.Payload,
					Metadata:             proposal.Metadata,
					VerificationSequence: uint64(proposal.VerificationSequence),
				},
				PrevCommitSignatures: prevSigs,
			},
		},
	}
	// Send the proposal to yourself in order to pre-prepare yourself and record
	// it in the WAL before sending it to other nodes.
	v.HandleMessage(v.LeaderID, msg)
	v.Logger.Debugf("Proposing proposal sequence %d in view %d", seq, v.Number)
}

func (v *View) bindCommitSignaturesToProposalMetadata(metadata *protos.ViewMetadata, prevSigs []*protos.Signature) *protos.ViewMetadata {
	if v.DecisionsPerLeader == 0 {
		v.Logger.Debugf("Leader rotation is disabled, will not bind signatures to proposals")
		return metadata
	}
	metadata.PrevCommitSignatureDigest = CommitSignaturesDigest(prevSigs)

	if len(metadata.GetPrevCommitSignatureDigest()) == 0 {
		v.Logger.Debugf("No previous commit signatures detected")
	} else {
		v.Logger.Debugf("Bound %d commit signatures to proposal", len(prevSigs))
	}
	return metadata
}

func (v *View) stop() {
	v.stopOnce.Do(func() {
		if v.abortChan == nil {
			return
		}
		close(v.abortChan)
	})
}

// Abort forces the view to end
func (v *View) Abort() {
	v.AbortWithCancel(nil)
}

// AbortWithCancel forces the view to end like Abort, but stops waiting for the
// view to finish when cancel is closed. The view is still aborted; the caller
// only stops waiting for it. A nil cancel waits like Abort.
func (v *View) AbortWithCancel(cancel <-chan struct{}) {
	v.stop()

	if cancel == nil {
		v.viewEnded.Wait()
		return
	}

	ended := make(chan struct{})
	go func() {
		v.viewEnded.Wait()
		close(ended)
	}()

	select {
	case <-ended:
	case <-cancel:
	}
}

func (v *View) Stopped() bool {
	select {
	case <-v.abortChan:
		return true
	default:
		return false
	}
}

func (v *View) AbortChan() <-chan struct{} {
	return v.abortChan
}

func (v *View) GetLeaderID() uint64 {
	return v.LeaderID
}

func (v *View) updateBlacklistMetadata(metadata *protos.ViewMetadata, prevSigs []*protos.Signature, prevMetadata []byte) *protos.ViewMetadata {
	if v.DecisionsPerLeader == 0 {
		v.Logger.Debugf("Rotation is disabled, setting blacklist to be empty")
		metadata.BlackList = nil
		return metadata
	}

	preparesFrom := make(map[uint64]*protos.PreparesFrom)

	for _, sig := range prevSigs {
		aux := v.Verifier.AuxiliaryData(sig.GetMsg())
		prpf := &protos.PreparesFrom{}
		if err := proto.Unmarshal(aux, prpf); err != nil {
			v.Logger.Panicf("Failed unmarshalling auxiliary data from previously persisted signatures: %v", err)
		}
		preparesFrom[sig.GetSigner()] = prpf
	}

	prevMD := &protos.ViewMetadata{}
	if err := proto.Unmarshal(prevMetadata, prevMD); err != nil {
		v.Logger.Panicf("Attempted to propose a proposal with invalid previous proposal view metadata: %v", err)
	}

	_, f := computeQuorum(v.N)

	blacklist := &blacklist{
		currentLeader:      v.LeaderID,
		leaderRotation:     v.DecisionsPerLeader > 0,
		currView:           metadata.GetViewId(),
		prevMD:             prevMD,
		nodes:              v.NodesList,
		f:                  f,
		n:                  v.N,
		logger:             v.Logger,
		metricsBlacklist:   v.MetricsBlacklist,
		preparesFrom:       preparesFrom,
		decisionsPerLeader: v.DecisionsPerLeader,
	}
	metadata.BlackList = blacklist.computeUpdate()
	return metadata
}

// signCommit signs the commit of the given proposal in this view, and returns the signature for the commit message.
func (v *View) signCommit(proposal types.Proposal, auxiliaryInput []byte) *protos.Signature {
	v.myProposalSig = v.Signer.SignProposal(types.ProposalInView{Proposal: proposal, CommitView: v.Number}, auxiliaryInput)
	return &protos.Signature{
		Signer: v.myProposalSig.ID,
		Value:  v.myProposalSig.Value,
		Msg:    v.myProposalSig.Msg,
	}
}

func (v *View) lastDecisionWithoutCommitView() bool {
	return v.WithoutCommitView != nil && v.WithoutCommitView()
}

func (v *View) blacklistingSupported(f int, myLastCommitSignatures []*protos.Signature) bool {
	// Once we blacklist, there is no way back. This is a one way trip, unless we downgrade the version
	// in all nodes and view change.
	if v.blacklistSupported {
		return true
	}
	// We wish to find whether there are f+1 witnesses for blacklisting being
	// activated among the signed commits of the previous proposal.
	var count int
	for _, commitSig := range myLastCommitSignatures {
		aux := v.Verifier.AuxiliaryData(commitSig.GetMsg())
		if len(aux) > 0 {
			count++
		}
	}

	v.Logger.Debugf("Found %d out of %d required witnesses for auxiliary data", count, f+1)

	blacklistSupported := count > f

	// We cache the result in case it is 'true'.
	// Subsequent invocations will skip the parsing.
	v.blacklistSupported = v.blacklistSupported || blacklistSupported
	return blacklistSupported
}
