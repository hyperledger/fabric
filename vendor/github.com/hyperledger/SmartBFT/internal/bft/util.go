// Copyright IBM Corp. All Rights Reserved.
//
// SPDX-License-Identifier: Apache-2.0
//

package bft

import (
	"bytes"
	"crypto/sha256"
	"encoding/asn1"
	"encoding/base64"
	"fmt"
	"math"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/hyperledger/SmartBFT/pkg/api"
	"github.com/hyperledger/SmartBFT/pkg/types"
	protos "github.com/hyperledger/SmartBFT/smartbftprotos"
	"google.golang.org/protobuf/proto"
)

type proposalInfo struct {
	digest string
	view   uint64
	seq    uint64
}

func viewNumber(m *protos.Message) uint64 {
	if pp := m.GetPrePrepare(); pp != nil {
		return pp.GetView()
	}

	if prp := m.GetPrepare(); prp != nil {
		return prp.GetView()
	}

	if cmt := m.GetCommit(); cmt != nil {
		return cmt.GetView()
	}

	return math.MaxUint64
}

func proposalSequence(m *protos.Message) uint64 {
	if pp := m.GetPrePrepare(); pp != nil {
		return pp.GetSeq()
	}

	if prp := m.GetPrepare(); prp != nil {
		return prp.GetSeq()
	}

	if cmt := m.GetCommit(); cmt != nil {
		return cmt.GetSeq()
	}

	return math.MaxUint64
}

// MarshalOrPanic marshals or panics when an error occurs
func MarshalOrPanic(msg proto.Message) []byte {
	b, err := proto.Marshal(msg)
	if err != nil {
		panic(err)
	}
	return b
}

func getLeaderID(
	view uint64,
	n uint64,
	nodes []uint64,
	leaderRotation bool,
	decisionsInView uint64,
	decisionsPerLeader uint64,
	blacklist []uint64,
) uint64 {
	blackListed := make(map[uint64]struct{})
	for _, i := range blacklist {
		blackListed[i] = struct{}{}
	}

	if !leaderRotation {
		return nodes[view%n]
	}

	for i := range nodes {
		index := (view + (decisionsInView / decisionsPerLeader)) + uint64(i)
		node := nodes[index%n]
		_, exists := blackListed[node]
		if !exists {
			return node
		}
	}

	panic(fmt.Sprintf("all %d nodes are blacklisted", len(nodes)))
}

type vote struct {
	*protos.Message
	sender uint64
}

type voteSet struct {
	validVote func(voter uint64, message *protos.Message) bool
	voted     map[uint64]struct{}
	votes     chan *vote
}

func (vs *voteSet) clear(n uint64) {
	// Drain the votes channel
	for len(vs.votes) > 0 {
		<-vs.votes
	}

	vs.voted = make(map[uint64]struct{}, n)
	vs.votes = make(chan *vote, n)
}

func (vs *voteSet) registerVote(voter uint64, message *protos.Message) {
	if !vs.validVote(voter, message) {
		return
	}

	_, hasVoted := vs.voted[voter]
	if hasVoted {
		// Received double vote
		return
	}

	vs.voted[voter] = struct{}{}
	vs.votes <- &vote{Message: message, sender: voter}
}

type nextViews struct {
	n map[uint64]uint64
}

func (nv *nextViews) clear() {
	nv.n = make(map[uint64]uint64)
}

func (nv *nextViews) registerNext(next uint64, sender uint64) {
	if next <= nv.n[sender] {
		return
	}

	nv.n[sender] = next
}

func (nv *nextViews) sendRecv(next uint64, sender uint64) bool {
	return next == nv.n[sender]
}

type incMsg struct {
	*protos.Message
	sender uint64
}

// computeQuorum calculates the quorums size Q, given a cluster size N.
//
// The calculation satisfies the following:
// Given a cluster size of N nodes, which tolerates f failures according to:
//
//	f = argmax ( N >= 3f+1 )
//
// Q is the size of the quorum such that:
//
//	any two subsets q1, q2 of size Q, intersect in at least f+1 nodes.
//
// Note that this is different from N-f (the number of correct nodes), when N=3f+3. That is, we have two extra nodes
// above the minimum required to tolerate f failures.
func computeQuorum(n uint64) (q int, f int) {
	f = (int(n) - 1) / 3
	q = int(math.Ceil((float64(n) + float64(f) + 1) / 2.0))
	return
}

// InFlightData records proposals that are in-flight,
// as well as their corresponding prepares.
type InFlightData struct {
	lock sync.RWMutex
	v    *inFlightProposalData
}

type inFlightProposalData struct {
	proposal *types.Proposal
	prepared bool
	at       *types.ViewAndSeq // where the node pre-prepared the proposal, or nil if it isn't known
}

// InFlightProposal returns an in-flight proposal or nil if there is no such.
func (ifp *InFlightData) InFlightProposal() *types.Proposal {
	ifp.lock.RLock()
	defer ifp.lock.RUnlock()

	if ifp.v == nil {
		return nil
	}

	return ifp.v.proposal
}

// IsInFlightPrepared returns true if the in-flight proposal is prepared.
func (ifp *InFlightData) IsInFlightPrepared() bool {
	ifp.lock.RLock()
	defer ifp.lock.RUnlock()

	if ifp.v == nil {
		return false
	}

	return ifp.v.prepared
}

// InFlightProposalAndPrepared returns the in-flight proposal, or nil if there is no such,
// together with whether it is prepared, so that the two are never taken from different proposals.
func (ifp *InFlightData) InFlightProposalAndPrepared() (*types.Proposal, bool) {
	ifp.lock.RLock()
	defer ifp.lock.RUnlock()

	if ifp.v == nil {
		return nil, false
	}

	return ifp.v.proposal, ifp.v.prepared
}

// StoreProposal stores an in-flight proposal, as pre-prepared at the view and sequence of its metadata. If the proposal
// is the one already in flight, its prepared flag is kept: storing the same proposal again, as when its view restarts,
// doesn't undo its prepares.
func (ifp *InFlightData) StoreProposal(prop types.Proposal) {
	var at *types.ViewAndSeq
	if md := (&protos.ViewMetadata{}); proto.Unmarshal(prop.Metadata, md) == nil {
		at = &types.ViewAndSeq{View: md.GetViewId(), Seq: md.GetLatestSequence()}
	}
	ifp.store(prop, at)
}

// storePrePrepare stores the proposal of the given pre-prepare as in flight, at the pre-prepare's view and sequence. A
// proposal carried into a later view keeps the metadata of the view it was proposed in, so its metadata doesn't tell
// where it was pre-prepared.
func (ifp *InFlightData) storePrePrepare(prePrepare *protos.PrePrepare) {
	ifp.store(proposalFromProto(prePrepare.GetProposal()), &types.ViewAndSeq{View: prePrepare.GetView(), Seq: prePrepare.GetSeq()})
}

func (ifp *InFlightData) store(prop types.Proposal, at *types.ViewAndSeq) {
	p := prop

	ifp.lock.Lock()
	defer ifp.lock.Unlock()

	prepared := ifp.v != nil && ifp.v.prepared && ifp.v.proposal != nil && sameProposal(*ifp.v.proposal, p)
	ifp.v = &inFlightProposalData{proposal: &p, prepared: prepared, at: at}
}

// inFlightAt returns the proposal in flight if the node pre-prepared it at the given view and sequence, or nil.
func (ifp *InFlightData) inFlightAt(view, seq uint64) *types.Proposal {
	if ifp == nil {
		return nil
	}

	ifp.lock.RLock()
	defer ifp.lock.RUnlock()

	if ifp.v == nil || ifp.v.at == nil || ifp.v.at.View != view || ifp.v.at.Seq != seq {
		return nil
	}
	return ifp.v.proposal
}

// IsPreparedProposal returns whether the given proposal is the one in flight, and is prepared.
func (ifp *InFlightData) IsPreparedProposal(prop types.Proposal) bool {
	if ifp == nil {
		return false
	}

	ifp.lock.RLock()
	defer ifp.lock.RUnlock()

	return ifp.v != nil && ifp.v.prepared && ifp.v.proposal != nil && sameProposal(*ifp.v.proposal, prop)
}

// sameProposal returns whether the two proposals have the same digest, which is what prepares are for. It compares
// the metadata first, which is small and differs between proposals of different sequences, so that it rarely
// computes the digests.
func sameProposal(a, b types.Proposal) bool {
	return bytes.Equal(a.Metadata, b.Metadata) && a.Digest() == b.Digest()
}

// proposalFromProto returns the proposal in the given message. It sets every field that the proposal's digest covers.
func proposalFromProto(prop *protos.Proposal) types.Proposal {
	return types.Proposal{
		VerificationSequence: int64(prop.GetVerificationSequence()),
		Metadata:             prop.GetMetadata(),
		Payload:              prop.GetPayload(),
		Header:               prop.GetHeader(),
	}
}

// certifiedSignatures returns the signatures of a decision certificate that make it valid, and the auxiliary data of
// each of their signers: the signatures that verify, one of each signer, of the lowest view in which a quorum of the
// signers signed, and not before minView. A node that serves a decision can add signatures to it, so a signature that
// doesn't verify, as one without a view, a repeated signer and a signature of another view are dropped rather than
// reject the certificate. Every node that gets the same signatures takes the same ones.
func certifiedSignatures(signatures []*protos.Signature, proposal types.Proposal, quorum int, minView uint64, verifier api.Verifier) ([]*protos.Signature, map[uint64][]byte, error) {
	type verified struct {
		signature *protos.Signature
		aux       []byte
	}
	byView := make(map[uint64][]verified)
	signers := make(map[uint64]map[uint64]struct{})
	for _, sig := range signatures {
		view, aux, err := verifier.VerifyConsenterSig(types.Signature{ID: sig.GetSigner(), Value: sig.GetValue(), Msg: sig.GetMsg()}, proposal)
		if err != nil || view < minView {
			continue
		}
		if _, repeated := signers[view][sig.GetSigner()]; repeated {
			continue
		}
		if signers[view] == nil {
			signers[view] = make(map[uint64]struct{})
		}
		signers[view][sig.GetSigner()] = struct{}{}
		byView[view] = append(byView[view], verified{signature: sig, aux: aux})
	}

	var certificateView uint64
	found := false
	for view, verifiedInView := range byView {
		if len(verifiedInView) >= quorum && (!found || view < certificateView) {
			certificateView, found = view, true
		}
	}
	if !found {
		return nil, nil, fmt.Errorf("no view from %d has signatures of a quorum of %d signers, out of %d signatures", minView, quorum, len(signatures))
	}

	certified := make([]*protos.Signature, 0, len(byView[certificateView]))
	aux := make(map[uint64][]byte, len(byView[certificateView]))
	for _, v := range byView[certificateView] {
		certified = append(certified, v.signature)
		aux[v.signature.GetSigner()] = v.aux
	}
	return certified, aux, nil
}

// receivedCertifiedSignatures is certifiedSignatures for a certificate another node sent, which bounds how many
// signatures it verifies: signatures of signers that aren't among the given nodes are dropped without verifying them,
// and a certificate with more than two signatures for each of the nodes is rejected without verifying any. A
// certificate whose signatures are all certified has at most one of each node. One may have more only if its decision
// is of another verification sequence, such as a reconfiguration, whose signatures a node keeps as they are, and if
// more than twice the nodes are added to it, the node that it is sent to doesn't take the decision and syncs instead.
func receivedCertifiedSignatures(signatures []*protos.Signature, nodes []uint64, proposal types.Proposal, quorum int, minView uint64, verifier api.Verifier) ([]*protos.Signature, map[uint64][]byte, error) {
	if len(signatures) > 2*len(nodes) {
		return nil, nil, fmt.Errorf("there are %d signatures, more than twice the %d nodes", len(signatures), len(nodes))
	}
	return certifiedSignatures(nodesSignatures(signatures, nodes), proposal, quorum, minView, verifier)
}

// nodesSignatures returns the signatures whose signers are among the given nodes.
func nodesSignatures(signatures []*protos.Signature, nodes []uint64) []*protos.Signature {
	members := make([]*protos.Signature, 0, len(signatures))
	for _, sig := range signatures {
		if slices.Contains(nodes, sig.GetSigner()) {
			members = append(members, sig)
		}
	}
	return members
}

// signaturesFromProto returns the signatures in the given messages.
func signaturesFromProto(sigs []*protos.Signature) []types.Signature {
	signatures := make([]types.Signature, 0, len(sigs))
	for _, sig := range sigs {
		signatures = append(signatures, types.Signature{ID: sig.GetSigner(), Value: sig.GetValue(), Msg: sig.GetMsg()})
	}
	return signatures
}

// countsInView returns whether deciding a proposal with the given metadata counts as a decision in the given view. A
// proposal carried from an earlier view keeps the metadata of that view, so it doesn't. Any other proposal counts, as it
// did before proposals were carried.
func countsInView(md *protos.ViewMetadata, view uint64) bool {
	return md.GetViewId() >= view
}

// proposalToProto returns the given proposal as a message.
func proposalToProto(proposal types.Proposal) *protos.Proposal {
	return &protos.Proposal{
		Header:               proposal.Header,
		Payload:              proposal.Payload,
		Metadata:             proposal.Metadata,
		VerificationSequence: uint64(proposal.VerificationSequence),
	}
}

// StorePrepares stores alongside the already stored in-flight proposal that it is prepared.
func (ifp *InFlightData) StorePrepares(view, seq uint64) {
	prop := ifp.InFlightProposal()
	if prop == nil {
		panic("stored prepares but proposal is not initialized")
	}
	p := prop

	ifp.lock.Lock()
	defer ifp.lock.Unlock()

	var at *types.ViewAndSeq
	if ifp.v != nil {
		at = ifp.v.at
	}
	ifp.v = &inFlightProposalData{proposal: p, prepared: true, at: at}
}

func (ifp *InFlightData) clear() {
	ifp.lock.Lock()
	defer ifp.lock.Unlock()

	ifp.v = nil
}

// ProposalMaker implements ProposerBuilder
type ProposalMaker struct {
	DecisionsPerLeader uint64
	N                  uint64
	NodesList          []uint64
	SelfID             uint64
	Decider            Decider
	FailureDetector    FailureDetector
	Sync               Synchronizer
	Logger             api.Logger
	MetricsBlacklist   *api.MetricsBlacklist
	MetricsView        *api.MetricsView
	Comm               Comm
	Verifier           api.Verifier
	Signer             api.Signer
	MembershipNotifier api.MembershipNotifier
	State              State
	InFlight           *InFlightData
	InMsqQSize         int
	ViewSequences      *atomic.Value
	restoreOnceFromWAL sync.Once
	Checkpoint         *types.Checkpoint
	lastView           *View // the view built last, which has stopped when the next one is built
}

// NewProposer returns a new view, its phase, and the carried proposal it starts with (ProposerBuilder).
func (pm *ProposalMaker) NewProposer(leader, proposalSequence, viewNum, decisionsInView uint64, quorumSize int, carried *types.Proposal) (proposer Proposer, phase Phase, startsWith *types.Proposal) {
	view := &View{
		RetrieveCheckpoint: pm.Checkpoint.Get,
		WithoutCommitView:  pm.Checkpoint.WithoutCommitView,
		DecisionsPerLeader: pm.DecisionsPerLeader,
		N:                  pm.N,
		NodesList:          pm.NodesList,
		LeaderID:           leader,
		SelfID:             pm.SelfID,
		Quorum:             quorumSize,
		Number:             viewNum,
		Decider:            pm.Decider,
		FailureDetector:    pm.FailureDetector,
		Sync:               pm.Sync,
		Logger:             pm.Logger,
		Comm:               pm.Comm,
		Verifier:           pm.Verifier,
		Signer:             pm.Signer,
		MembershipNotifier: pm.MembershipNotifier,
		ProposalSequence:   proposalSequence,
		DecisionsInView:    decisionsInView,
		State:              pm.State,
		InFlight:           pm.InFlight,
		InMsgQSize:         pm.InMsqQSize,
		ViewSequences:      pm.ViewSequences,
		MetricsBlacklist:   pm.MetricsBlacklist,
		MetricsView:        pm.MetricsView,
	}

	var restoredCarried *types.Proposal
	pm.restoreOnceFromWAL.Do(func() {
		err := pm.State.Restore(view)
		if err != nil {
			pm.Logger.Panicf("Failed restoring view from WAL: %v", err)
		}
		restoredCarried = carriedInto(view)
	})

	if proposalSequence > view.ProposalSequence {
		view.ProposalSequence = proposalSequence
		view.DecisionsInView = decisionsInView
	}

	// The restore can put the view in the middle of a proposal of an earlier view, which the node left for this one, so
	// this view starts afresh at that sequence, and can start with a carried proposal there.
	if viewNum > view.Number {
		view.Number = viewNum
		view.DecisionsInView = decisionsInView
		view.Phase = COMMITTED
		restoredCarried = nil
	}

	// A view restarted where the view it replaces was in the middle of a proposal goes on with it, as a view restored
	// from the write ahead log does, since the node may have voted for it there. The write ahead log is restored only
	// once, so the view replaced is where the proposal is.
	if view.Phase == COMMITTED && view.resume(pm.lastView) {
		pm.Logger.Infof("View %d is restarted in the middle of the proposal with sequence %d", view.Number, view.ProposalSequence)
		view.saveResumed()
	}
	pm.lastView = view

	// A view restored in the middle of a carried proposal starts with it. Otherwise it uses carried only if it isn't in
	// the middle of a proposal and starts at carried's sequence, which the restore can have moved it past.
	// The restore puts a view in the middle of a proposal only at the sequence it starts at, so the check of the
	// restored proposal's sequence is only defensive.
	switch {
	case restoredCarried != nil && carriedFor(restoredCarried, view.ProposalSequence):
		if carried != nil && !sameProposal(*carried, *restoredCarried) {
			pm.Logger.Warnf("View %d is in the middle of a carried proposal at sequence %d, so it doesn't use another one", view.Number, view.ProposalSequence)
		}
		startsWith = restoredCarried
	case carried != nil && view.Phase != COMMITTED:
		pm.Logger.Warnf("View %d is in the middle of a proposal at sequence %d, so it doesn't use the carried proposal", view.Number, view.ProposalSequence)
	case carried != nil && !carriedFor(carried, view.ProposalSequence):
		pm.Logger.Warnf("View %d starts at sequence %d, which the carried proposal isn't for, so it doesn't use it", view.Number, view.ProposalSequence)
	case carried != nil:
		view.Carried = carried
		startsWith = carried
	}

	// Published after the restore, which can move the view to a later sequence
	view.carriedAtStart = startsWith
	view.publishSequence(true)

	view.MetricsView.ViewNumber.Set(float64(view.Number))
	view.MetricsView.LeaderID.Set(float64(view.LeaderID))
	view.MetricsView.ProposalSequence.Set(float64(view.ProposalSequence))
	view.MetricsView.DecisionsInView.Set(float64(view.DecisionsInView))
	view.MetricsView.Phase.Set(float64(view.Phase))

	return view, view.Phase, startsWith
}

// isLastDecision returns whether the proposal is the given last decision, which a node at genesis has none of.
func isLastDecision(lastDecision *protos.Proposal, proposal types.Proposal) bool {
	return lastDecision.GetMetadata() != nil && sameProposal(proposalFromProto(lastDecision), proposal)
}

// carriedFor returns whether the carried proposal is for the given sequence.
func carriedFor(carried *types.Proposal, seq uint64) bool {
	carriedSeq, ok := carriedSequence(carried)
	return ok && carriedSeq == seq
}

// carriedSequence returns the sequence that the carried proposal is for, or false if there is none or its metadata
// can't be read.
func carriedSequence(carried *types.Proposal) (uint64, bool) {
	if carried == nil {
		return 0, false
	}
	md := &protos.ViewMetadata{}
	if proto.Unmarshal(carried.Metadata, md) != nil {
		return 0, false
	}
	return md.GetLatestSequence(), true
}

// carriedInto returns the proposal that the view, just restored from the write ahead log, is in the middle of, if it
// was carried into the view from an earlier one, or nil.
func carriedInto(view *View) *types.Proposal {
	if view.inFlightProposal == nil || (view.Phase != PROPOSED && view.Phase != PREPARED) {
		return nil
	}
	md := &protos.ViewMetadata{}
	if err := proto.Unmarshal(view.inFlightProposal.Metadata, md); err != nil || countsInView(md, view.Number) {
		return nil
	}
	return view.inFlightProposal
}

// ViewSequence indicates if a view is currently active and its current proposal sequence
type ViewSequence struct {
	ViewActive      bool
	ViewNum         uint64
	ProposalSeq     uint64
	DecisionsInView uint64          // the decisions the view counted before ProposalSeq
	Carried         *types.Proposal // the proposal carried into the view at ProposalSeq, if it is still there
}

// MsgToString converts a given message to a printable string
func MsgToString(m *protos.Message) string {
	if m == nil {
		return "empty message"
	}
	switch m.GetContent().(type) {
	case *protos.Message_PrePrepare:
		return prePrepareToString(m.GetPrePrepare())
	case *protos.Message_NewView:
		return newViewToString(m.GetNewView())
	case *protos.Message_ViewData:
		return signedViewDataToString(m.GetViewData())
	case *protos.Message_HeartBeat:
		return heartBeatToString(m.GetHeartBeat())
	case *protos.Message_HeartBeatResponse:
		return heartBeatResponseToString(m.GetHeartBeatResponse())
	case *protos.Message_StateTransferResponse:
		return stateTransferResponseToString(m.GetStateTransferResponse())
	default:
		return m.String()
	}
}

func prePrepareToString(prp *protos.PrePrepare) string {
	if prp == nil {
		return "<empty PrePrepare>"
	}
	if prp.GetProposal() == nil {
		return fmt.Sprintf("<PrePrepare with view: %d, seq: %d, empty proposal>", prp.GetView(), prp.GetSeq())
	}
	return fmt.Sprintf("<PrePrepare with view: %d, seq: %d, payload of %d bytes, header: %s>",
		prp.GetView(), prp.GetSeq(), len(prp.GetProposal().GetPayload()), base64.StdEncoding.EncodeToString(prp.GetProposal().GetHeader()))
}

func newViewToString(nv *protos.NewView) string {
	if nv == nil || nv.SignedViewData == nil {
		return "<empty NewView>"
	}
	buff := bytes.Buffer{}
	buff.WriteString("< NewView with ")
	for i, svd := range nv.GetSignedViewData() {
		buff.WriteString(signedViewDataToString(svd))
		if i == len(nv.GetSignedViewData())-1 {
			break
		}
		buff.WriteString(", ")
	}
	buff.WriteString(">")
	return buff.String()
}

func signedViewDataToString(svd *protos.SignedViewData) string {
	if svd == nil {
		return "empty ViewData"
	}
	vd := &protos.ViewData{}
	if err := proto.Unmarshal(svd.GetRawViewData(), vd); err != nil {
		return fmt.Sprintf("<malformed viewdata from %d>", svd.GetSigner())
	}

	return fmt.Sprintf("<ViewData signed by %d with NextView: %d>",
		svd.GetSigner(), vd.GetNextView())
}

func heartBeatToString(hb *protos.HeartBeat) string {
	if hb == nil {
		return "empty HeartBeat"
	}

	return fmt.Sprintf("<HeartBeat with view: %d, seq: %d", hb.GetView(), hb.GetSeq())
}

func heartBeatResponseToString(hbr *protos.HeartBeatResponse) string {
	if hbr == nil {
		return "empty HeartBeatResponse"
	}

	return fmt.Sprintf("<HeartBeatResponse with view: %d", hbr.GetView())
}

func stateTransferResponseToString(response *protos.StateTransferResponse) string {
	if response == nil {
		return "empty StateTransferResponse"
	}
	if response.GetCarried() == nil {
		return fmt.Sprintf("<StateTransferResponse with view: %d, seq: %d>", response.GetViewNum(), response.GetSequence())
	}

	return fmt.Sprintf("<StateTransferResponse with view: %d, seq: %d, carried payload of %d bytes>",
		response.GetViewNum(), response.GetSequence(), len(response.GetCarried().GetPayload()))
}

type blacklist struct {
	currentLeader      uint64
	leaderRotation     bool
	prevMD             *protos.ViewMetadata
	n                  uint64
	nodes              []uint64
	currView           uint64
	preparesFrom       map[uint64]*protos.PreparesFrom
	logger             api.Logger
	metricsBlacklist   *api.MetricsBlacklist
	f                  int
	decisionsPerLeader uint64
}

func (bl blacklist) computeUpdate() []uint64 {
	newBlacklist := bl.prevMD.GetBlackList()
	viewBeforeViewChanges := bl.prevMD.GetViewId()

	bl.logger.Debugf("view before: %d, current view: %d", viewBeforeViewChanges, bl.currView)

	// In case the previous view is different from this view, then we had a view change.
	// Thus, we need to add some nodes to the blacklist.
	if viewBeforeViewChanges != bl.currView {
		// If we are in the first proposal, then the leader ID of the previous view is not computed with an offset.
		// However, if we are in any subsequent proposal, then the previous leader's ID was computed by adding 1 to the
		// latest decisions in view that was committed.
		offset := uint64(1)
		if bl.prevMD.GetLatestSequence() == 0 {
			offset = 0
		}

		// Locate every leader of all views previous to this views.
		for viewPreviousToThisView := viewBeforeViewChanges; viewPreviousToThisView < bl.currView; viewPreviousToThisView++ {
			bl.logger.Debugf("viewPreviousToThisView: %d, N: %d, Nodes: %v, rotation: %v, decisions in view: %d, decisions per leader: %d, blacklist: %v",
				viewPreviousToThisView, bl.n, bl.nodes, bl.leaderRotation, bl.prevMD.GetDecisionsInView(), bl.decisionsPerLeader, bl.prevMD.GetBlackList())
			leaderID := getLeaderID(viewPreviousToThisView, bl.n, bl.nodes, bl.leaderRotation, bl.prevMD.GetDecisionsInView()+offset, bl.decisionsPerLeader, bl.prevMD.GetBlackList())
			if leaderID == bl.currentLeader {
				bl.logger.Debugf("Skipping blacklisting current node (%d)", leaderID)
				continue
			}
			// Add that leader to the blacklist, because it did not drive any proposal, hence we skipped it because of view changes.
			newBlacklist = append(newBlacklist, leaderID)
			bl.logger.Infof("Blacklisting %d", leaderID)
		}
	} else {
		// We are in the same view, hence we can remove some nodes from the blacklist, if applicable,
		// because they helped us drive from the previous sequence to this sequence.
		// Compute the new blacklist according to your collected attestations on prepares sent
		// in previous round.
		newBlacklist = pruneBlacklist(newBlacklist, bl.preparesFrom, bl.f, bl.nodes, bl.logger)
	}

	// If blacklist is too big, remove items from its beginning
	for len(newBlacklist) > bl.f {
		bl.logger.Infof("Removing %d from %d sized blacklist due to size constraint", newBlacklist[0], len(newBlacklist))
		newBlacklist = newBlacklist[1:]
	}

	if len(bl.prevMD.GetBlackList()) != len(newBlacklist) {
		bl.logger.Infof("Blacklist changed: %v --> %v", bl.prevMD.GetBlackList(), newBlacklist)
	}

	newBlacklistMap := make(map[uint64]bool, len(newBlacklist))
	for _, node := range newBlacklist {
		newBlacklistMap[node] = true
	}
	for _, node := range bl.nodes {
		inBlacklist := newBlacklistMap[node]
		bl.metricsBlacklist.NodesInBlackList.With(
			bl.metricsBlacklist.LabelsForWith("blackid", strconv.FormatUint(node, 10))...,
		).Set(btoi(inBlacklist))
	}
	bl.metricsBlacklist.CountBlackList.Set(float64(len(newBlacklist)))

	return newBlacklist
}

func btoi(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// pruneBlacklist receives the previous blacklist, prepare acknowledgements from nodes, and returns
// the new blacklist such that a node that was observed by more than f observers is removed from the blacklist,
// and all nodes that no longer exist are also removed from the blacklist.
func pruneBlacklist(prevBlacklist []uint64, preparesFrom map[uint64]*protos.PreparesFrom, f int, nodes []uint64, logger api.Logger) []uint64 {
	if len(prevBlacklist) == 0 {
		logger.Debugf("Blacklist empty, nothing to prune")
		return prevBlacklist
	}
	logger.Debugf("Pruning blacklist %v with %d acknowledgements, f=%d, n=%d", prevBlacklist, len(preparesFrom), f, len(nodes))
	// Build a set of all nodes
	currentNodeIDs := make(map[uint64]struct{})
	for _, n := range nodes {
		currentNodeIDs[n] = struct{}{}
	}

	// For each sender of a prepare, count the number of commit signatures which acknowledge receiving a prepare from it.
	nodeID2Acks := make(map[uint64]int)
	for from, gotPrepareFrom := range preparesFrom {
		logger.Debugf("%d observed prepares from %v", from, gotPrepareFrom)
		for _, prepareSender := range gotPrepareFrom.GetIds() {
			nodeID2Acks[prepareSender]++
		}
	}

	var newBlackList []uint64
	for _, blackListedNode := range prevBlacklist {
		// Purge nodes that were removed by a reconfiguration
		if _, exists := currentNodeIDs[blackListedNode]; !exists {
			logger.Infof("Node %d no longer exists, removing it from the blacklist", blackListedNode)
			continue
		}

		// Purge nodes that have enough attestations of being alive
		observers := nodeID2Acks[blackListedNode]
		if observers > f {
			logger.Infof("Node %d was observed sending a prepare by %d nodes, removing it from blacklist", blackListedNode, observers)
			continue
		}
		newBlackList = append(newBlackList, blackListedNode)
	}

	return newBlackList
}

func CommitSignaturesDigest(sigs []*protos.Signature) []byte {
	if len(sigs) == 0 {
		return nil
	}
	idb := IntDoubleBytes{}
	for _, sig := range sigs {
		s := IntDoubleByte{
			A: int64(sig.GetSigner()),
			B: sig.GetValue(),
			C: sig.GetMsg(),
		}
		idb.A = append(idb.A, s)
	}

	serializedSignatures, err := asn1.Marshal(idb)
	if err != nil {
		panic(fmt.Sprintf("failed serializing signatures: %v", err))
	}

	h := sha256.New()
	h.Write(serializedSignatures)
	return h.Sum(nil)
}

type IntDoubleByte struct {
	A    int64
	B, C []byte
}

type IntDoubleBytes struct {
	A []IntDoubleByte
}
