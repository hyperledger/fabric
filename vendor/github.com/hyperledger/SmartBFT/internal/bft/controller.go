// Copyright IBM Corp. All Rights Reserved.
//
// SPDX-License-Identifier: Apache-2.0
//

package bft

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/hyperledger/SmartBFT/pkg/api"
	"github.com/hyperledger/SmartBFT/pkg/types"
	protos "github.com/hyperledger/SmartBFT/smartbftprotos"
	"google.golang.org/protobuf/proto"
)

// Decider delivers the proposal with signatures to the application
type Decider interface {
	Decide(proposal types.Proposal, signatures []types.Signature, requests []types.RequestInfo)
}

// FailureDetector initiates a view change when there is a complaint
type FailureDetector interface {
	Complain(viewNum uint64, stopView bool)
}

// Batcher batches requests to eventually become a new proposal
type Batcher interface {
	NextBatch() [][]byte
	Close()
	Closed() bool
	Reset()
}

// RequestPool is a pool of client's requests
type RequestPool interface {
	Prune(predicate func([]byte) error)
	Submit(request []byte) error
	Size() int
	NextRequests(maxCount int, maxSizeBytes uint64, check bool) (batch [][]byte, full bool)
	RemoveRequest(request types.RequestInfo) error
	StopTimers()
	RestartTimers()
	Close()
}

// LeaderMonitor monitors the heartbeat from the current leader
type LeaderMonitor interface {
	ChangeRole(role Role, view uint64, leaderID uint64)
	ProcessMsg(sender uint64, msg *protos.Message)
	InjectArtificialHeartbeat(sender uint64, msg *protos.Message)
	HeartbeatWasSent()
	Close()
	StopLeaderSendMsg()
}

// Proposer proposes a new proposal to be agreed on
type Proposer interface {
	Propose(proposal types.Proposal)
	Start()
	Abort()
	AbortWithCancel(cancel <-chan struct{})
	Stopped() bool
	AbortChan() <-chan struct{}
	GetLeaderID() uint64
	GetMetadata() []byte
	HandleMessage(sender uint64, m *protos.Message)
}

// ProposerBuilder builds a new Proposer
type ProposerBuilder interface {
	// NewProposer builds a view. carried is the proposal that a new view carries from this or an earlier view, for the
	// view's first sequence, or nil. The view uses it in place of a pre-prepare from the leader. NewProposer returns the
	// view, its phase, and the carried proposal the view starts with: carried if the view uses it, or one that the view
	// was in the middle of when it was restored from the write ahead log, or nil.
	NewProposer(leader, proposalSequence, viewNum, decisionsInView uint64, quorumSize int, carried *types.Proposal) (Proposer, Phase, *types.Proposal)
}

// Controller controls the entire flow of the consensus
type Controller struct {
	api.Comm
	// configuration
	ID                 uint64
	N                  uint64
	NodesList          []uint64
	LeaderRotation     bool
	DecisionsPerLeader uint64
	RequestPool        RequestPool
	Batcher            Batcher
	LeaderMonitor      LeaderMonitor
	Verifier           api.Verifier
	Logger             api.Logger
	Assembler          api.Assembler
	Application        api.Application
	Deliver            api.Application
	FailureDetector    FailureDetector
	Synchronizer       api.Synchronizer
	Signer             api.Signer
	RequestInspector   api.RequestInspector
	WAL                api.WriteAheadLog
	ProposerBuilder    ProposerBuilder
	Checkpoint         *types.Checkpoint
	ViewChanger        *ViewChanger
	Collector          *StateCollector
	State              State
	InFlight           *InFlightData
	MetricsView        *api.MetricsView
	quorum             int

	currView Proposer

	currViewLock   sync.RWMutex
	currViewNumber uint64

	// viewTransitionLock serializes aborting a view with starting or stopping
	// one. A view changer can hold it from AbortViewAndHold until
	// ReleaseViewWrite, so no view appends a record while the view changer
	// writes its own. AbortView must not return while changeView is between
	// aborting the old view and starting the new one: the abort would hit the
	// already stopped old view and the new view would keep running. The lock
	// also keeps the view number and the view consistent, since changeView
	// sets them in separate steps.
	viewTransitionLock sync.Mutex

	// startSeq is the sequence the current view started at, and carried the proposal it started with there, or nil.
	// They are written and read under viewTransitionLock, or while no goroutine of the controller runs.
	startSeq uint64
	carried  *types.Proposal

	currDecisionsInViewLock sync.RWMutex
	currDecisionsInView     uint64

	viewChange chan viewInfo

	stopOnce sync.Once
	stopChan chan struct{}

	syncChan             chan struct{}
	decisionChan         chan decision
	leaderToken          chan struct{}
	verificationSequence atomic.Uint64

	controllerDone sync.WaitGroup

	ViewSequences *atomic.Value

	StartedWG *sync.WaitGroup
	syncLock  sync.Mutex

	// unsupportedVersionSenders holds the senders of messages that were ignored for their protocol version,
	// so that each is warned about once. It is bounded by the number of nodes.
	unsupportedVersionSenders sync.Map

	// minStartView is the lowest view the controller may start: the node left the views below it,
	// by sending its view data for a later view. It is kept in memory only. It is written and read either while no
	// goroutine of the controller runs, before Start or after Stop, or under viewTransitionLock.
	minStartView uint64
}

func (c *Controller) blacklist() []uint64 {
	prop, _ := c.Checkpoint.Get()
	md := &protos.ViewMetadata{}
	if err := proto.Unmarshal(prop.GetMetadata(), md); err != nil {
		c.Logger.Panicf("Failed unmarshalling metadata: %v", err)
	}

	return md.GetBlackList()
}

// certifyCheckpoint keeps in the checkpoint only the signatures of nodes that make its certificate valid, as a node it
// sends them to does (receivedCertifiedSignatures). A decision the application restarts at or syncs may have more,
// since a node that serves a decision can add signatures to it, and they would reach this node's view data and the
// previous commit signatures it proposes with. After a reconfiguration, the decision that made it can have signatures
// of nodes that were removed. A sync past a reconfiguration leaves the checkpoint as it is, since the controller still
// has the nodes and the quorum from before it, and the controller that starts next certifies it. A decision whose signatures have no view is left as it is, and so is one of another verification
// sequence, which the verifier may no longer verify.
//
// If the signatures don't make a valid certificate, the checkpoint keeps none. This happens after a reconfiguration
// that grew the quorum or removed signers, unless the application advanced the verification sequence: the leader then
// proposes with no previous commit signatures, rather than with ones the followers would refuse.
func (c *Controller) certifyCheckpoint() {
	if c.Checkpoint.WithoutCommitView() {
		return
	}
	prop, sigs := c.Checkpoint.Get()
	if len(sigs) == 0 || prop.GetVerificationSequence() != c.Verifier.VerificationSequence() {
		return
	}
	md := &protos.ViewMetadata{}
	if err := proto.Unmarshal(prop.GetMetadata(), md); err != nil {
		c.Logger.Panicf("Failed unmarshalling the metadata of the checkpoint: %v", err)
	}
	certified, _, err := certifiedSignatures(nodesSignatures(sigs, c.NodesList), proposalFromProto(prop), c.quorum, md.GetViewId(), c.Verifier)
	if err != nil {
		c.Logger.Warnf("The signatures of the decision at sequence %d are invalid, so the checkpoint keeps none: %v", md.GetLatestSequence(), err)
	}
	if len(certified) == len(sigs) {
		return
	}
	c.Logger.Infof("Keeping %d of the %d signatures of the decision at sequence %d", len(certified), len(sigs), md.GetLatestSequence())
	c.Checkpoint.Set(proposalFromProto(prop), signaturesFromProto(certified))
}

func (c *Controller) latestSeq() uint64 {
	prop, _ := c.Checkpoint.Get()
	return c.sequenceOf(prop)
}

// sequenceOf returns the sequence of a decision.
func (c *Controller) sequenceOf(decision *protos.Proposal) uint64 {
	md := &protos.ViewMetadata{}
	if err := proto.Unmarshal(decision.GetMetadata(), md); err != nil {
		c.Logger.Panicf("Failed unmarshalling metadata: %v", err)
	}

	return md.GetLatestSequence()
}

func (c *Controller) currentViewStopped() bool {
	c.currViewLock.RLock()
	view := c.currView
	c.currViewLock.RUnlock()

	return view.Stopped()
}

func (c *Controller) currentViewLeader() uint64 {
	c.currViewLock.RLock()
	view := c.currView
	c.currViewLock.RUnlock()

	return view.GetLeaderID()
}

// ViewNumber returns the view the controller is in.
func (c *Controller) ViewNumber() uint64 {
	return c.getCurrentViewNumber()
}

func (c *Controller) getCurrentViewNumber() uint64 {
	c.currViewLock.RLock()
	defer c.currViewLock.RUnlock()

	return c.currViewNumber
}

func (c *Controller) setCurrentViewNumber(viewNumber uint64) {
	c.currViewLock.Lock()
	defer c.currViewLock.Unlock()

	c.currViewNumber = viewNumber
}

func (c *Controller) getCurrentDecisionsInView() uint64 {
	c.currDecisionsInViewLock.RLock()
	defer c.currDecisionsInViewLock.RUnlock()

	return c.currDecisionsInView
}

func (c *Controller) incrementCurrentDecisionsInView() {
	c.currDecisionsInViewLock.Lock()
	defer c.currDecisionsInViewLock.Unlock()

	c.currDecisionsInView++
}

func (c *Controller) setCurrentDecisionsInView(decisions uint64) {
	c.currDecisionsInViewLock.Lock()
	defer c.currDecisionsInViewLock.Unlock()

	c.currDecisionsInView = decisions
}

// thread safe
func (c *Controller) iAmTheLeader() (bool, uint64) {
	leader := c.leaderID()
	return leader == c.ID, leader
}

// thread safe
func (c *Controller) leaderID() uint64 {
	return getLeaderID(c.getCurrentViewNumber(), c.N, c.NodesList, c.LeaderRotation, c.getCurrentDecisionsInView(), c.DecisionsPerLeader, c.blacklist())
}

func (c *Controller) GetLeaderID() uint64 {
	return c.leaderID()
}

// HandleRequest handles a request from the client
func (c *Controller) HandleRequest(sender uint64, req []byte) {
	iAm, leaderID := c.iAmTheLeader()
	if !iAm {
		c.Logger.Warnf("Got request from %d but the leader is %d, dropping request", sender, leaderID)
		return
	}
	reqInfo, err := c.Verifier.VerifyRequest(req)
	if err != nil {
		c.Logger.Warnf("Got bad request from %d: %v", sender, err)
		return
	}
	c.Logger.Debugf("Got request from %d", sender)
	c.addRequest(reqInfo, req)
}

// SubmitRequest submits a request to go through consensus.
func (c *Controller) SubmitRequest(request []byte) error {
	info := c.RequestInspector.RequestID(request)
	return c.addRequest(info, request)
}

func (c *Controller) addRequest(info types.RequestInfo, request []byte) error {
	err := c.RequestPool.Submit(request)
	if err != nil {
		c.Logger.Infof("Request %s was not submitted, error: %s", info, err)
		return err
	}

	c.Logger.Debugf("Request %s was submitted", info)

	return nil
}

// OnRequestTimeout is called when request-timeout expires and forwards the request to leader.
// Called by the request-pool timeout goroutine. Upon return, the leader-forward timeout is started.
func (c *Controller) OnRequestTimeout(request []byte, info types.RequestInfo) {
	iAm, leaderID := c.iAmTheLeader()
	if iAm {
		c.Logger.Infof("Request %s timeout expired, this node is the leader, nothing to do", info)
		return
	}

	c.Logger.Infof("Request %s timeout expired, forwarding request to leader: %d", info, leaderID)
	c.SendTransaction(leaderID, request)
}

// OnLeaderFwdRequestTimeout is called when the leader-forward timeout expires, and complains about the leader.
// Called by the request-pool timeout goroutine. Upon return, the auto-remove timeout is started.
func (c *Controller) OnLeaderFwdRequestTimeout(request []byte, info types.RequestInfo) {
	iAm, leaderID := c.iAmTheLeader()
	if iAm {
		c.Logger.Infof("Request %s leader-forwarding timeout expired, this node is the leader, stop send heartbeat message", info)
		c.LeaderMonitor.StopLeaderSendMsg()
		return
	}

	c.Logger.Warnf("Request %s leader-forwarding timeout expired, complaining about leader: %d", info, leaderID)
	c.FailureDetector.Complain(c.getCurrentViewNumber(), true)
}

// OnAutoRemoveTimeout is called when the auto-remove timeout expires.
// Called by the request-pool timeout goroutine.
func (c *Controller) OnAutoRemoveTimeout(requestInfo types.RequestInfo) {
	c.Logger.Debugf("Request %s auto-remove timeout expired, removed from the request pool", requestInfo)
}

// OnHeartbeatTimeout is called when the heartbeat timeout expires.
// Called by the HeartbeatMonitor goroutine.
func (c *Controller) OnHeartbeatTimeout(view uint64, leaderID uint64) {
	c.Logger.Debugf("Heartbeat timeout expired, reported-view: %d, reported-leader: %d", view, leaderID)

	iAm, currentLeaderID := c.iAmTheLeader()
	if iAm {
		c.Logger.Debugf("Heartbeat timeout expired, this node is the leader, nothing to do; current-view: %d, current-leader: %d",
			c.getCurrentViewNumber(), currentLeaderID)
		return
	}

	if leaderID != currentLeaderID {
		c.Logger.Warnf("Heartbeat timeout expired, but current leader: %d, differs from reported leader: %d; ignoring", currentLeaderID, leaderID)
		return
	}

	// The heartbeat monitor learns of a new view only after the controller moved to it, so the timeout can be of the
	// view the controller left, whose leader can also lead the new one. The view is checked last, and the complaint is
	// about the view of the timeout. The controller can still move to another view in between. The view changer then
	// ignores the complaint, unless a sync moved the controller and the view changer doesn't know of it yet.
	if currentView := c.getCurrentViewNumber(); view != currentView {
		c.Logger.Debugf("Heartbeat timeout expired in view %d, but the current view is %d; ignoring", view, currentView)
		return
	}

	c.Logger.Warnf("Heartbeat timeout expired, complaining about leader: %d", leaderID)
	c.FailureDetector.Complain(view, true)
}

// ProcessMessages dispatches the incoming message to the required component
func (c *Controller) ProcessMessages(sender uint64, m *protos.Message) {
	c.Logger.Debugf("%d got message from %d: %s", c.ID, sender, MsgToString(m))
	if !types.SupportedProtocolVersion(m.GetVersion()) {
		// another version of the protocol is not compatible with this one, so its messages are not processed
		if _, warned := c.unsupportedVersionSenders.LoadOrStore(sender, struct{}{}); !warned {
			if m.GetVersion() == 0 {
				// unlike a node of version 1, such a node doesn't ignore this node's messages
				c.Logger.Warnf("%d got message from %d without a protocol version, ignoring its messages; "+
					"the sender predates protocol versions and processes this node's messages with the old protocol, "+
					"which is not safe: it must be upgraded to v1.0.3 first, and the cluster upgraded to version %d with downtime",
					c.ID, sender, types.ProtocolVersion)
			} else {
				c.Logger.Warnf("%d got message from %d of protocol version %d, but supports versions %d to %d, ignoring its messages; "+
					"nodes of different protocol versions must not run in the same cluster",
					c.ID, sender, m.GetVersion(), types.MinSupportedProtocolVersion, types.ProtocolVersion)
			}
		} else {
			c.Logger.Debugf("%d ignored message from %d of protocol version %d", c.ID, sender, m.GetVersion())
		}
		return
	}
	switch m.GetContent().(type) {
	case *protos.Message_PrePrepare, *protos.Message_Prepare, *protos.Message_Commit:
		c.currViewLock.RLock()
		view := c.currView
		c.currViewLock.RUnlock()
		view.HandleMessage(sender, m)
		if sender == c.leaderID() {
			c.LeaderMonitor.InjectArtificialHeartbeat(sender, c.convertViewMessageToHeartbeat(m))
		}
	case *protos.Message_ViewChange, *protos.Message_ViewData, *protos.Message_NewView:
		c.ViewChanger.HandleMessage(sender, m)
	case *protos.Message_HeartBeat, *protos.Message_HeartBeatResponse:
		c.LeaderMonitor.ProcessMsg(sender, m)
	case *protos.Message_StateTransferRequest:
		c.respondToStateTransferRequest(sender)
	case *protos.Message_StateTransferResponse:
		c.Collector.HandleMessage(sender, m)
	default:
		c.Logger.Warnf("Unexpected message type, ignoring")
	}
}

func (c *Controller) respondToStateTransferRequest(sender uint64) {
	vs := c.ViewSequences.Load()
	if vs == nil {
		c.Logger.Panicf("ViewSequences is nil")
	}
	// one snapshot, so that the view, its sequence and its carried proposal match
	viewSequence := vs.(ViewSequence)
	response := &protos.StateTransferResponse{
		ViewNum:  viewSequence.ViewNum,
		Sequence: viewSequence.ProposalSeq,
	}
	// A node that syncs into this view at this sequence has to start it with the proposal the view carried there.
	if viewSequence.Carried != nil {
		response.Carried = proposalToProto(*viewSequence.Carried)
	}
	msg := &protos.Message{
		Content: &protos.Message_StateTransferResponse{StateTransferResponse: response},
	}
	c.SendConsensus(sender, msg)
}

func (c *Controller) convertViewMessageToHeartbeat(m *protos.Message) *protos.Message {
	view := viewNumber(m)
	seq := proposalSequence(m)
	return &protos.Message{
		Content: &protos.Message_HeartBeat{
			HeartBeat: &protos.HeartBeat{
				View: view,
				Seq:  seq,
			},
		},
	}
}

// startView starts the current view at the given sequence, with the given carried proposal for that sequence if it
// isn't nil. The view says which carried proposal it starts with, if any (ProposerBuilder), and then the leader doesn't
// propose there.
func (c *Controller) startView(proposalSequence uint64, carried *types.Proposal) {
	view, initPhase, startsWith := c.ProposerBuilder.NewProposer(c.leaderID(), proposalSequence, c.currViewNumber, c.currDecisionsInView, c.quorum, carried)

	if c.currViewNumber < c.minStartView {
		c.startLeftView()
		return
	}

	c.startSeq, c.carried = c.runningViewSequence().ProposalSeq, startsWith
	if startsWith != nil {
		c.Logger.Infof("Node %d starts view %d at sequence %d with a carried proposal", c.ID, c.currViewNumber, c.startSeq)
	}

	c.currViewLock.Lock()
	c.currView = view
	c.currView.Start()
	c.currViewLock.Unlock()

	role := Follower
	leader, _ := c.iAmTheLeader()
	if leader {
		switch {
		case startsWith != nil:
			c.Logger.Debugf("Not acquiring leader token when starting view with a carried proposal")
		case initPhase == COMMITTED || initPhase == ABORT:
			c.Logger.Debugf("Acquiring leader token when starting view with phase %s", initPhase.String())
			c.acquireLeaderToken()
		default:
			c.Logger.Debugf("Not acquiring leader token when starting view with phase %s", initPhase.String())
		}
		role = Leader
	}
	c.LeaderMonitor.ChangeRole(role, c.currViewNumber, c.leaderID())
	c.Logger.Infof("Starting view with number %d, sequence %d, and decisions %d", c.currViewNumber, proposalSequence, c.currDecisionsInView)
}

// startLeftView puts in place of the current view one that the controller does not run, since the node left it.
// The node takes no part in it, not even as its leader, and waits for a later view. Only Start gets here, since
// changeView doesn't start a left view. The view was still built, since building the first view restores the state
// of the node from the write ahead log, such as the in flight proposal it reports in its view data. The view stays
// published as it was built, inactive.
func (c *Controller) startLeftView() {
	leader := c.leaderID()
	viewSequence := c.runningViewSequence()
	viewSequence.ViewActive = false
	c.ViewSequences.Store(viewSequence)

	c.currViewLock.Lock()
	c.currView = newLeftView(leader)
	c.currViewLock.Unlock()

	c.LeaderMonitor.ChangeRole(Follower, c.currViewNumber, leader)
	c.Logger.Infof("Not starting view %d, which the node left, waiting for a later view", c.currViewNumber)
}

// changeView aborts the current view and starts the given view at the given sequence, with the given decisions in it
// and the given carried proposal for that sequence, if it isn't nil. A new view change, a sync and a leader rotation
// all call it. It does nothing for an earlier view or a view the node left, and it keeps the current view if that is
// already the requested one. A restart of the current view at the sequence it started at keeps the carried proposal it
// started with, and a different carried proposal there is refused, since the view may have voted for or proposed
// another proposal there.
func (c *Controller) changeView(newViewNumber uint64, newProposalSequence uint64, newDecisionsInView uint64, carried *types.Proposal) {
	c.viewTransitionLock.Lock()
	defer c.viewTransitionLock.Unlock()

	latestView := c.getCurrentViewNumber()
	if latestView > newViewNumber {
		c.Logger.Debugf("Got view change to %d but already at %d", newViewNumber, latestView)
		return
	}

	// The view data the node sent for a later view stays valid, and the new leader may use it, so acting in a view
	// the node left could contradict it. So a left view is not started again, even when a sync finds nothing newer.
	if newViewNumber < c.minStartView {
		c.Logger.Debugf("Got view change to %d but views before %d were left", newViewNumber, c.minStartView)
		return
	}

	// A node that decided the carried proposal carries it into a new view to vote for it (see decide), and keeps it in
	// the view while that view is at its sequence. It doesn't carry it if it decided past it, for example by a sync, or
	// decided another proposal there, or if the view already runs past it. It then writes the new view record that the
	// view changer left to the carried pre-prepare, and starts the view after its decisions.
	var saveNewView bool
	if seq, ok := carriedSequence(carried); ok {
		lastDecision, _ := c.Checkpoint.Get() // read once, since the view changer can deliver a decision meanwhile
		latest := c.sequenceOf(lastDecision)
		var reason string
		switch {
		case seq < latest:
			reason = "decided past it"
		case seq == latest && !isLastDecision(lastDecision, *carried):
			reason = "decided another proposal there"
		case seq == latest && newViewNumber == latestView && c.runningViewSequence().ProposalSeq > seq:
			reason = "decided it, and the view runs past it"
		}
		if reason != "" {
			c.Logger.Debugf("Got view change to %d with a carried proposal for sequence %d, but the node %s", newViewNumber, seq, reason)
			carried = nil
			saveNewView = true
			newProposalSequence = max(newProposalSequence, c.latestSeq()+1)
		}
	}

	// A view that started with a carried proposal keeps it when it is restarted at that sequence, for example after a
	// sync that found nothing newer, so that its leader doesn't propose another proposal there.
	var runningCarried *types.Proposal
	if newViewNumber == latestView {
		runningCarried = c.carriedAt(newProposalSequence)
	}
	if c.refusesCarried(newViewNumber, newProposalSequence, carried) {
		c.Logger.Warnf("Got view change to %d at sequence %d with a carried proposal, but the view started there with another one, or with none, or runs past it", newViewNumber, newProposalSequence)
		return
	}
	if carried == nil {
		carried = runningCarried
	}

	leader := c.currentViewLeader()
	stopped := c.currentViewStopped()

	// A running view moves to its next sequence, and counts its decision, before the controller delivers the decision,
	// so it can be past what a sync returns, or have more decisions than the controller counted. It is never moved
	// back: delivering its decisions counts them and rotates the leader. At the requested sequence, it keeps running if
	// it has at least the requested decisions and the requested leader.
	if !stopped && latestView == newViewNumber {
		running := c.runningViewSequence()
		if running.ProposalSeq > newProposalSequence {
			c.Logger.Debugf("Got view change to %d at sequence %d but the view is at sequence %d", newViewNumber, newProposalSequence, running.ProposalSeq)
			return
		}
		if running.ProposalSeq == newProposalSequence && running.DecisionsInView >= newDecisionsInView && c.leaderID() == leader {
			c.Logger.Debugf("Got view change to %d but view is already running", newViewNumber)
			return
		}
	}

	if !c.abortView(latestView, nil) {
		return
	}

	if saveNewView {
		newViewToSave := &protos.SavedMessage{
			Content: &protos.SavedMessage_NewView{
				NewView: &protos.ViewMetadata{ViewId: newViewNumber, LatestSequence: newProposalSequence - 1},
			},
		}
		if err := c.State.Save(newViewToSave, false); err != nil {
			c.Logger.Panicf("Failed to save message to state, error: %v", err)
		}
	}

	c.setCurrentViewNumber(newViewNumber)
	c.setCurrentDecisionsInView(newDecisionsInView)
	c.Logger.Debugf("Starting view after setting decisions in view to %d", newDecisionsInView)
	c.startView(newProposalSequence, carried)

	if iAm, _ := c.iAmTheLeader(); iAm {
		c.Batcher.Reset()
	}
}

// carriedAt returns the proposal that the current view started with at the given sequence, or nil if it started with
// none there.
func (c *Controller) carriedAt(seq uint64) *types.Proposal {
	if seq != c.startSeq {
		return nil
	}
	return c.carried
}

// votesForDecidedCarried returns whether the running view is at the sequence it started at with a carried proposal,
// which the node already decided, and so votes for it again.
func (c *Controller) votesForDecidedCarried() bool {
	running := c.runningViewSequence()
	return c.carried != nil && running.ViewActive && running.ProposalSeq == c.startSeq && c.decided(c.carried)
}

// decided returns whether the given proposal is the last decision of the node.
func (c *Controller) decided(proposal *types.Proposal) bool {
	lastDecision, _ := c.Checkpoint.Get()
	return isLastDecision(lastDecision, *proposal)
}

// refusesCarried returns whether the controller refuses to start the given view at the given sequence with the given
// carried proposal: the view keeps what it started with at a sequence, since it may have voted for another proposal
// there, or proposed one, and it doesn't move back from a later sequence. The caller must hold viewTransitionLock.
func (c *Controller) refusesCarried(view, seq uint64, carried *types.Proposal) bool {
	if carried == nil || view != c.getCurrentViewNumber() {
		return false
	}
	return seq == c.startSeq && !sameCarried(carried, c.carriedAt(seq)) || c.runningViewSequence().ProposalSeq > seq
}

// sameCarried returns whether the two carried proposals, which can be nil, are the same.
func sameCarried(a, b *types.Proposal) bool {
	if a == nil || b == nil {
		return a == b
	}
	return sameProposal(*a, *b)
}

// runningViewSequence returns the sequence that the current view is at and the decisions it counted, or zeros if no
// view stored them, which makes changeView restart the view.
func (c *Controller) runningViewSequence() ViewSequence {
	if c.ViewSequences == nil {
		return ViewSequence{}
	}
	viewSequence, _ := c.ViewSequences.Load().(ViewSequence)
	return viewSequence
}

// abortView stops the current view. The caller must hold viewTransitionLock.
// If cancel is closed before the view stops, abortView stops waiting for it.
func (c *Controller) abortView(view uint64, cancel <-chan struct{}) bool {
	currViewNum := c.getCurrentViewNumber()
	c.Logger.Debugf("view for abort %d, current view %d", view, currViewNum)

	if view < currViewNum {
		c.Logger.Debugf("Was asked to abort view %d but the current view with number %d", view, currViewNum)
		return false
	}

	c.currViewLock.RLock()
	currView := c.currView
	c.currViewLock.RUnlock()

	if currView == nil {
		c.Logger.Debugf("Was asked to abort view %d but no view was started", view)
		return false
	}

	// Drain the leader token in case we held it,
	// so we won't start proposing after view change.
	c.relinquishLeaderToken()

	// Kill current view
	c.Logger.Debugf("Aborting current view with number %d", currViewNum)
	currView.AbortWithCancel(cancel)

	return true
}

// abortCurrentView stops the current view and waits for it to finish. The
// caller must hold viewTransitionLock, which keeps the stop and the following
// record write from being overtaken by a new view.
func (c *Controller) abortCurrentView() {
	c.abortView(c.getCurrentViewNumber(), nil)
}

// Sync initiates a synchronization
func (c *Controller) Sync() {
	if iAmLeader, _ := c.iAmTheLeader(); iAmLeader {
		c.Batcher.Close()
	}
	c.grabSyncToken()
}

// AbortView aborts the current view, unless the given view is older than it,
// and waits until the view has stopped. Waiting is what makes it safe to
// persist state that must not be overtaken by a record written by the view,
// such as a new view record. It does not wait for the controller loop, which
// may be busy with a long sync or an application delivery, but it does wait
// for a changeView that already started.
//
// If cancel is closed before the view stops, AbortView stops waiting for it.
// The view changer passes its stop channel, so that stopping the view changer
// does not hang on a view that waits for a lock held by a reconfiguration.
func (c *Controller) AbortView(view uint64, cancel <-chan struct{}) {
	if !c.AbortViewAndHold(view, nil, cancel) {
		return
	}

	c.ReleaseViewWrite()
}

// AbortViewAndHold aborts the current view like AbortView and, on success,
// keeps viewTransitionLock held, so no other view can be started or stopped
// until ReleaseViewWrite. The sync path restarts views, so without the lock it
// could restart the view between the abort and the record the view changer
// writes next.
//
// The caller must call ReleaseViewWrite after writing the record that had to
// follow the abort.
//
// If carried isn't nil, the caller will ask for the view with it. If the
// controller would refuse it, since the view already runs at that sequence
// without it or with another one (see changeView), or already runs past that
// sequence, the running view is not aborted, and it returns false.
func (c *Controller) AbortViewAndHold(view uint64, carried *types.Proposal, cancel <-chan struct{}) bool {
	c.Logger.Debugf("AbortViewAndHold, the current view num is %d", c.getCurrentViewNumber())

	c.Batcher.Close()

	c.viewTransitionLock.Lock()

	if c.stopped() {
		c.viewTransitionLock.Unlock()

		return false
	}

	if seq, ok := carriedSequence(carried); ok && c.refusesCarried(view, seq, carried) {
		c.Logger.Warnf("Not aborting view %d for a carried proposal at sequence %d, since the view started there with another one, or with none, or is past it", view, seq)
		// the view keeps running, so its leader goes on proposing
		if iAm, _ := c.iAmTheLeader(); iAm {
			c.Batcher.Reset()
		}
		c.viewTransitionLock.Unlock()

		return false
	}

	if !c.abortView(view, cancel) {
		c.viewTransitionLock.Unlock()

		return false
	}

	return true
}

// LeaveView makes sure the given view, and any view before it, is never started again.
// The view changer calls it while it holds the view, right before it sends its view data for the next view,
// so that no view can be started in between. See minStartView for when it may be called.
func (c *Controller) LeaveView(view uint64) {
	c.LeaveViewsBelow(view + 1)
}

// LeaveViewsBelow makes sure no view below the given one is ever started again.
// It never lowers the views that were already left. See minStartView for when it may be called.
func (c *Controller) LeaveViewsBelow(minStartView uint64) {
	c.minStartView = max(c.minStartView, minStartView)
}

// MinStartView returns the lowest view the controller may start, for the controller that replaces it after a
// reconfiguration. Call it after Stop.
func (c *Controller) MinStartView() uint64 {
	return c.minStartView
}

// ReleaseViewWrite lets the controller start or stop views again, once the view
// changer has written the record that had to follow AbortViewAndHold. The
// caller must have called AbortViewAndHold successfully.
func (c *Controller) ReleaseViewWrite() {
	c.viewTransitionLock.Unlock()
}

// ViewChanged makes the controller abort the current view and start a new one with the given numbers, and with the
// given carried proposal for the given sequence, if it isn't nil. The rules of changeView apply: for example, a
// different carried proposal for the sequence the current view started at is refused.
func (c *Controller) ViewChanged(newViewNumber uint64, newProposalSequence uint64, carried *types.Proposal) {
	c.Logger.Debugf("ViewChanged, the new view is %d", newViewNumber)
	amILeader, _ := c.iAmTheLeader()
	if amILeader {
		c.Batcher.Close()
	}
	c.viewChange <- viewInfo{proposalSeq: newProposalSequence, viewNumber: newViewNumber, carried: carried}
}

func (c *Controller) propose() {
	if c.stopped() || c.Batcher.Closed() {
		return
	}
	nextBatch := c.Batcher.NextBatch()
	if len(nextBatch) == 0 { // no requests in this batch
		c.acquireLeaderToken() // try again later
		return
	}
	metadata := c.currView.GetMetadata()
	proposal := c.Assembler.AssembleProposal(metadata, nextBatch)
	c.currView.Propose(proposal)
}

func (c *Controller) run() {
	// At exit, always make sure to kill current view
	// and wait for it to finish.
	defer func() {
		c.Logger.Infof("Exiting controller run; ID: %d", c.ID)
		c.currView.Abort()
	}()

	for {
		select {
		case d := <-c.decisionChan:
			c.decide(d)
		case newView := <-c.viewChange:
			c.Logger.Debugf("get newView from viewChange")
			c.changeView(newView.viewNumber, newView.proposalSeq, 0, newView.carried)
		case <-c.stopChan:
			return
		case <-c.leaderToken:
			c.propose()
		case <-c.syncChan:
			c.Logger.Debugf("get msg from syncChan")
			view, seq, dec, carried := c.sync()
			c.MaybePruneRevokedRequests()
			// a reconfiguration closed the controller, and it restarts in the node's view, not the synced one
			if c.stopped() {
				return
			}
			if view > 0 || seq > 0 {
				c.changeView(view, seq, dec, carried)
			} else {
				c.Logger.Debugf("view and seq is zero")
				vs := c.ViewSequences.Load()
				if vs == nil {
					c.Logger.Panicf("ViewSequences is nil")
				}
				c.changeView(c.getCurrentViewNumber(), vs.(ViewSequence).ProposalSeq, c.getCurrentDecisionsInView(), nil)
			}
		}
	}
}

func (c *Controller) decide(d decision) {
	md := &protos.ViewMetadata{}
	if err := proto.Unmarshal(d.proposal.Metadata, md); err != nil {
		c.Logger.Panicf("Failed to unmarshal proposal metadata, error: %v", err)
	}

	// A node that already decided a carried proposal, in the view it was proposed in or by a sync, votes for it again in
	// the view it was carried into, but doesn't deliver it twice.
	if c.decided(&d.proposal) {
		c.Logger.Debugf("Node %d already has the decision at sequence %d, not delivering it again", c.ID, md.GetLatestSequence())
	} else {
		c.Logger.Debugf("Delivering to app from Controller decide the last decision proposal")
		reconfig := c.Deliver.Deliver(d.proposal, d.signatures)
		if reconfig.InLatestDecision {
			c.close()
		}
		c.Logger.Debugf("Node %d delivered proposal", c.ID)
	}
	c.removeDeliveredFromPool(d) // a decision brought by a sync didn't remove them
	close(d.delivered)
	if c.stopped() {
		return
	}

	c.currViewLock.RLock()
	currView := c.currView
	c.currViewLock.RUnlock()

	if d.view != currView {
		// The view that decided was replaced while the decision was waiting to be delivered,
		// and the decisions in the view were set when the current view started,
		// so the decision must not be accounted to the current view.
		c.Logger.Debugf("Node %d delivered a decision from a view that was replaced, skipping view bookkeeping", c.ID)
		c.MaybePruneRevokedRequests()
		return
	}

	// A proposal carried from an earlier view doesn't count as a decision in this view, so the leader doesn't rotate
	// because of it. The decision is of the current view (d.view is c.currView), which startView built with the
	// current view number, so the view counts it the same way.
	counted := countsInView(md, c.getCurrentViewNumber())
	if counted {
		c.incrementCurrentDecisionsInView()
	}

	if d.view.Stopped() {
		// The view that decided was aborted but not replaced, so a decision that counts in this view still counts,
		// in case the view is restarted with the same number after a sync.
		// However, rotating the leader would restart the aborted view, and an aborted view cannot propose,
		// so do not rotate and do not acquire the leader token.
		// Whichever view starts next acquires the leader token in startView if this node leads it.
		c.Logger.Debugf("Node %d delivered a decision from a view that was aborted, skipping leader rotation", c.ID)
		c.MaybePruneRevokedRequests()
		return
	}

	rotate := counted && c.checkIfRotate(md.GetBlackList())
	if !counted {
		// The carried proposal is now the checkpoint, and its blacklist, which comes from the view it was proposed in,
		// can make another node the leader of this view. That is the leader a node that restarts, or that decided the
		// proposal before the view change, follows.
		rotate = c.leaderID() != d.view.GetLeaderID()
	}
	if rotate {
		c.Logger.Debugf("Restarting view to rotate the leader")
		c.changeView(c.getCurrentViewNumber(), md.GetLatestSequence()+1, c.getCurrentDecisionsInView(), nil)
		c.Logger.Debugf("Restarting timers in request pool due to leader rotation")
		c.RequestPool.RestartTimers()
	}
	c.MaybePruneRevokedRequests()
	if iAm, _ := c.iAmTheLeader(); iAm {
		c.acquireLeaderToken()
	}
}

func (c *Controller) checkIfRotate(blacklist []uint64) bool {
	view := c.getCurrentViewNumber()
	decisionsInView := c.getCurrentDecisionsInView()
	c.Logger.Debugf("view(%d) + (decisionsInView(%d) / decisionsPerLeader(%d)), N(%d), blacklist(%v)",
		view, decisionsInView, c.DecisionsPerLeader, c.N, blacklist)
	// called after increment
	currLeader := getLeaderID(view, c.N, c.NodesList, c.LeaderRotation, decisionsInView-1, c.DecisionsPerLeader, blacklist)
	nextLeader := getLeaderID(view, c.N, c.NodesList, c.LeaderRotation, decisionsInView, c.DecisionsPerLeader, blacklist)
	shouldWeRotate := currLeader != nextLeader
	if shouldWeRotate {
		c.Logger.Infof("Rotating leader from %d to %d", currLeader, nextLeader)
	}

	return shouldWeRotate
}

// sync returns the view, sequence, decisions in view and carried proposal to continue with, or zeros if there is
// nothing new. The carried proposal is set only when the node enters a view from the state of the other nodes.
func (c *Controller) sync() (viewNum uint64, seq uint64, decisions uint64, carried *types.Proposal) {
	// Block any concurrent sync attempt.
	c.grabSyncToken()
	// At exit, enable sync once more, but ignore
	// all synchronization attempts done while
	// we were syncing.
	defer c.relinquishSyncToken()

	c.syncLock.Lock()
	defer c.syncLock.Unlock()

	syncResponse := c.Synchronizer.Sync()
	if syncResponse.Reconfig.InReplicatedDecisions {
		c.close()
		c.ViewChanger.close()
	}

	// The synchronizer returns a response which includes the latest decision with its proposal metadata.
	// This proposal may be empty (its metadata is empty), meaning the synchronizer is not aware of any decisions made.
	// Otherwise, the latest proposal sequence returned may be higher than our latest sequence, meaning we should
	// update the checkpoint.
	// In other cases we should not update the checkpoint.
	// However, we always must fetch the latest state from other nodes,
	// since the view may have advanced without this node and with no decisions.

	var newViewNum, newProposalSequence, newDecisionsInView uint64

	latestDecision := syncResponse.Latest
	var latestDecisionSeq, latestDecisionViewNum, latestDecisionDecisions uint64
	var latestDecisionMetadata *protos.ViewMetadata
	if len(latestDecision.Proposal.Metadata) == 0 {
		c.Logger.Infof("Synchronizer returned with an empty proposal metadata")
		latestDecisionMetadata = nil
	} else {
		md := &protos.ViewMetadata{}
		if err := proto.Unmarshal(latestDecision.Proposal.Metadata, md); err != nil {
			c.Logger.Panicf("Controller was unable to unmarshal the proposal metadata returned by the Synchronizer")
		}
		latestDecisionSeq = md.GetLatestSequence()
		latestDecisionViewNum = md.GetViewId()
		latestDecisionDecisions = md.GetDecisionsInView()
		latestDecisionMetadata = md
	}

	controllerSequence := c.latestSeq()
	newProposalSequence = controllerSequence + 1
	advanced := latestDecisionSeq > controllerSequence

	controllerViewNum := c.currViewNumber
	newViewNum = controllerViewNum

	newDecisionsInView = c.getCurrentDecisionsInView()

	if advanced {
		c.Logger.Infof("Synchronizer returned with sequence %d while the controller is at sequence %d", latestDecisionSeq, controllerSequence)
		c.Logger.Debugf("Node %d is setting the checkpoint after sync returned with view %d and seq %d", c.ID, latestDecisionViewNum, latestDecisionSeq)
		c.Checkpoint.SetDecision(latestDecision)
		// After a reconfiguration, the controller that starts next certifies it with the new nodes and quorum.
		if !syncResponse.Reconfig.InReplicatedDecisions {
			c.certifyCheckpoint()
		}
		c.verificationSequence.Store(uint64(latestDecision.Proposal.VerificationSequence))
		newProposalSequence = latestDecisionSeq + 1
		// A decision of an earlier view than the controller's, made before the view changed or carried into it,
		// doesn't count in the controller's view (countsInView), so that view keeps its decisions.
		if countsInView(latestDecisionMetadata, controllerViewNum) {
			newDecisionsInView = latestDecisionDecisions + 1
		}
	}

	if latestDecisionViewNum > controllerViewNum {
		c.Logger.Infof("Synchronizer returned with view number %d while the controller is at view number %d", latestDecisionViewNum, controllerViewNum)
		newViewNum = latestDecisionViewNum
	}

	// A decision of an earlier view than the controller's is still news if the controller didn't have it.
	response := c.fetchState()
	var nothingNew bool
	if response == nil {
		c.Logger.Infof("Fetching state failed")
		// And the synchronizer did not return a new view or a new decision
		nothingNew = latestDecisionMetadata == nil || (latestDecisionViewNum < controllerViewNum && !advanced)
	} else {
		nothingNew = response.View <= controllerViewNum && latestDecisionViewNum < controllerViewNum && !advanced
	}
	// A view that votes for its carried proposal, which the node already decided, keeps running while the others are
	// still at its sequence in this view with that proposal: they may need its vote. Its last decision is then the
	// carried proposal, so the synchronizer has nothing newer. Once the others moved on, or don't have the proposal
	// there, the node moves on to the next sequence, since it can't decide the proposal there again.
	if response != nil && response.View == controllerViewNum && c.votesForDecidedCarried() {
		nothingNew = response.Seq == c.startSeq && sameCarried(response.Carried, c.carried)
		if nothingNew {
			c.Logger.Debugf("Node %d still votes for the carried proposal at sequence %d", c.ID, c.startSeq)
		}
	}
	if nothingNew {
		// Like every sync, it decides whether the in-flight proposal is stale.
		if latestDecisionMetadata != nil {
			c.maybePruneInFlight(latestDecisionMetadata)
		}
		return 0, 0, 0, nil
	}

	// A sync that brings a reconfiguration closed the controller, which restarts in the node's view (see run), so the
	// sync doesn't save a new view.
	saveNewView := !syncResponse.Reconfig.InReplicatedDecisions && response != nil && response.View > newViewNum && response.Seq == latestDecisionSeq+1
	if saveNewView {
		c.viewTransitionLock.Lock()
		// Like changeView, sync doesn't move to a view the node left (see minStartView), whose record would also hide
		// the view change record from a restart.
		if response.View < c.minStartView {
			c.viewTransitionLock.Unlock()
			c.Logger.Infof("Node %d collected state with view %d, which it left, so it doesn't move to it", c.ID, response.View)
			saveNewView = false
		}
	}
	if saveNewView {
		c.Logger.Infof("Node %d collected state with view %d and sequence %d", c.ID, response.View, response.Seq)

		// The record of the new view replaces the state of the current view, so the
		// view has to be stopped first, and no other view may start until the record
		// is written (viewTransitionLock is held). Otherwise a view could append a
		// commit after that record and leave a sequence that recovery rejects.
		c.abortCurrentView()

		// The fate of the in-flight proposal has to be decided before the record of the
		// new view is written: the checkpoint alone does not say the in-flight proposal is
		// no longer needed, maybePruneInFlight does.
		if latestDecisionMetadata != nil {
			c.maybePruneInFlight(latestDecisionMetadata)
		}

		// The other nodes may have carried a proposal into the view at this sequence, and the view must start with it.
		// It is returned only with its sequence, which the node continues at unless it already decided it.
		if response.Seq == newProposalSequence {
			carried = response.Carried
		} else if response.Carried != nil {
			c.Logger.Infof("Node %d doesn't start view %d with the carried proposal for sequence %d, since its next sequence is %d",
				c.ID, response.View, response.Seq, newProposalSequence)
		}

		// A node that starts the view with a carried proposal writes no new view record, since the record doesn't hold
		// the proposal: the pre-prepare that the view saves for it is the record of the new view. Until then, a restart
		// is in the earlier view, and a sync brings the node back with the carried proposal. If the view never saves
		// that pre-prepare, as when the proposal fails verification, it runs without a record of it, but it also sends
		// nothing in it before it saves a record, so a restart in the earlier view costs only a sync.
		if carried == nil {
			newViewToSave := &protos.SavedMessage{
				Content: &protos.SavedMessage_NewView{
					NewView: &protos.ViewMetadata{
						ViewId:          response.View,
						LatestSequence:  latestDecisionSeq,
						DecisionsInView: 0,
					},
				},
			}
			// A sync new view record is not a truncation point: the in-flight
			// proposal, if there is one, must stay recoverable.
			if err := c.State.Save(newViewToSave, false); err != nil {
				c.Logger.Panicf("Failed to save message to state, error: %v", err)
			}
		}
		c.viewTransitionLock.Unlock()

		newViewNum = response.View
		newDecisionsInView = 0
	} else if latestDecisionMetadata != nil {
		// It has to be decided on every sync, not only when a new view record is saved,
		// otherwise a stale proposal stays in flight and makes the node's view data
		// invalid for the rest of the cluster.
		c.maybePruneInFlight(latestDecisionMetadata)
	}

	if newViewNum > controllerViewNum {
		c.Logger.Debugf("Node %d is informing the view changer of view %d after sync of view %d and seq %d", c.ID, newViewNum, latestDecisionViewNum, latestDecisionSeq)
		c.ViewChanger.InformNewView(newViewNum)
	}

	return newViewNum, newProposalSequence, newDecisionsInView, carried
}

func (c *Controller) maybePruneInFlight(syncResultViewMD *protos.ViewMetadata) {
	inFlight := c.InFlight.InFlightProposal()
	if inFlight == nil {
		c.Logger.Debugf("No in-flight proposal to prune")
		return
	}
	inFlightMD := &protos.ViewMetadata{}
	if err := proto.Unmarshal(inFlight.Metadata, inFlightMD); err != nil {
		c.Logger.Panicf("In-flight proposal was malformed: %v", err)
	}
	c.Logger.Debugf("In-flight proposal: view: %d, seq: %d", inFlightMD.GetViewId(), inFlightMD.GetLatestSequence())
	c.Logger.Debugf("Sync result: view: %d, seq: %d", syncResultViewMD.GetViewId(), syncResultViewMD.GetLatestSequence())

	// If in-flight sequence is higher than latest committed sequence then in-flight might still be relevant
	if syncResultViewMD.GetLatestSequence() < inFlightMD.GetLatestSequence() {
		c.Logger.Infof("In-flight sequence is %d but latest committed sequence is %d, will not delete in-flight", inFlightMD.GetLatestSequence(), syncResultViewMD.GetLatestSequence())
		return
	}
	// The running view still votes for the in-flight proposal, which it carries, and saves its votes for it.
	if c.votesForDecidedCarried() && sameProposal(*inFlight, *c.carried) {
		c.Logger.Debugf("The view still votes for the in-flight proposal, will not delete it")
		return
	}
	// Else we have replicated the in-flight proposal from another node or have committed it in the past,
	// so we whenever we participate in a view change there will be no need to present this in-flight
	// as we have corresponding signatures on the proposal.
	c.Logger.Infof("Synced to sequence %d, deleting in-flight as it is stale", syncResultViewMD.GetLatestSequence())
	c.InFlight.clear()
}

func (c *Controller) fetchState() *CollectedState {
	msg := &protos.Message{
		Content: &protos.Message_StateTransferRequest{
			StateTransferRequest: &protos.StateTransferRequest{},
		},
	}
	c.Collector.ClearCollected()
	c.BroadcastConsensus(msg)
	return c.Collector.CollectStateResponses()
}

func (c *Controller) grabSyncToken() {
	select {
	case c.syncChan <- struct{}{}:
	default:
	}
}

func (c *Controller) relinquishSyncToken() {
	select {
	case <-c.syncChan:
	default:
	}
}

// MaybePruneRevokedRequests prunes requests with different verification sequence
func (c *Controller) MaybePruneRevokedRequests() {
	oldVerSqn := c.verificationSequence.Load()
	newVerSqn := c.Verifier.VerificationSequence()
	if newVerSqn == oldVerSqn {
		return
	}
	c.verificationSequence.Store(newVerSqn)

	c.Logger.Infof("Verification sequence changed: %d --> %d", oldVerSqn, newVerSqn)
	c.RequestPool.Prune(func(req []byte) error {
		_, err := c.Verifier.VerifyRequest(req)
		return err
	})
}

func (c *Controller) acquireLeaderToken() {
	select {
	case c.leaderToken <- struct{}{}:
	default:
		// No room, seems we're already a leader.
	}
}

func (c *Controller) relinquishLeaderToken() {
	select {
	case <-c.leaderToken:
	default:
	}
}

func (c *Controller) syncOnStart(startViewNumber uint64, startProposalSequence uint64, startDecisionsInView uint64) (viewNum uint64, seq uint64, decisions uint64, carried *types.Proposal) {
	// sync compares what it finds with the view and the decisions of the controller, so they must be the ones it
	// starts with. For example, a decision of an earlier view than the start view doesn't count in the start view.
	// No other goroutine reads them yet: Start calls this before it runs the controller, and the view changer waits
	// until Start is done, so they are written directly, as Start does.
	c.currViewNumber = startViewNumber
	c.currDecisionsInView = startDecisionsInView
	syncView, syncSeq, syncDecsions, syncCarried := c.sync()
	c.MaybePruneRevokedRequests()
	viewNum = startViewNumber
	seq = startProposalSequence
	decisions = startDecisionsInView
	if syncView > startViewNumber {
		viewNum = syncView
		decisions = syncDecsions
	}
	if syncSeq > startProposalSequence {
		seq = syncSeq
		decisions = syncDecsions
	}
	// The carried proposal is for the view and sequence sync returned, so the view starts with it only if it is that one.
	// It is whenever sync finds something new: it then returns at least the sequence after the checkpoint. Start starts
	// there, or at the checkpoint's sequence to vote for the decided carried proposal again.
	if viewNum == syncView && seq == syncSeq {
		carried = syncCarried
	}
	return viewNum, seq, decisions, carried
}

// Start the controller.
// The verificationSequence is the one the requests in the pool were last pruned against,
// so that a later change of the Verifier's sequence prunes the pool again.
// If the node left the view it starts in, by LeaveView before Start, the controller doesn't run it.
func (c *Controller) Start(startViewNumber uint64, startProposalSequence uint64, startDecisionsInView uint64, verificationSequence uint64, syncOnStart bool) {
	c.Logger.Debugf("Starting controller with view %d, sequence %d, and decisions %d", startViewNumber, startProposalSequence, startDecisionsInView)
	c.controllerDone.Add(1)
	c.stopOnce = sync.Once{}
	c.syncChan = make(chan struct{}, 1)
	c.stopChan = make(chan struct{})
	c.leaderToken = make(chan struct{}, 1)
	c.decisionChan = make(chan decision, 1)
	c.viewChange = make(chan viewInfo, 1)

	Q, F := computeQuorum(c.N)
	c.Logger.Debugf("The number of nodes (N) is %d, F is %d, and the quorum size is %d", c.N, F, Q)
	c.Logger.Infof("Node %d runs protocol version %d, and accepts messages of versions %d to %d",
		c.ID, types.ProtocolVersion, types.MinSupportedProtocolVersion, types.ProtocolVersion)
	c.quorum = Q
	c.certifyCheckpoint()

	c.verificationSequence.Store(verificationSequence)

	var carried *types.Proposal
	if syncOnStart {
		startViewNumber, startProposalSequence, startDecisionsInView, carried = c.syncOnStart(startViewNumber, startProposalSequence, startDecisionsInView)
		c.Logger.Debugf("After sync starting controller with view %d, sequence %d, and decisions %d", startViewNumber, startProposalSequence, startDecisionsInView)
	}

	c.currViewNumber = startViewNumber
	c.currDecisionsInView = startDecisionsInView
	c.startView(startProposalSequence, carried)
	// A view restored with a carried proposal that the node already decided votes for it again, but the others may have
	// moved on, and then a leader, which doesn't sync on heartbeats, would wait there. A sync moves it on in that case
	// (see sync). It doesn't close the batcher, as Sync does for a leader, since the view may keep running.
	if c.carried != nil && c.decided(c.carried) {
		c.grabSyncToken()
	}

	go func() {
		defer c.controllerDone.Done()
		c.run()
	}()

	c.StartedWG.Done()
}

func (c *Controller) close() {
	c.stopOnce.Do(
		func() {
			select {
			case <-c.stopChan:
				return
			default:
				close(c.stopChan)
			}
		},
	)
}

// Stop the controller
func (c *Controller) Stop() {
	c.close()
	c.Batcher.Close()
	c.RequestPool.Close()
	c.LeaderMonitor.Close()

	// Drain the leader token if we hold it.
	select {
	case <-c.leaderToken:
	default:
		// Do nothing
	}

	c.controllerDone.Wait()
}

// StopWithPoolPause the controller but only stop the requests pool timers
func (c *Controller) StopWithPoolPause() {
	c.close()
	c.Batcher.Close()
	c.RequestPool.StopTimers()
	c.LeaderMonitor.Close()

	// Drain the leader token if we hold it.
	select {
	case <-c.leaderToken:
	default:
		// Do nothing
	}

	c.controllerDone.Wait()
}

func (c *Controller) stopped() bool {
	select {
	case <-c.stopChan:
		return true
	default:
		return false
	}
}

// Decide delivers the decision to the application
func (c *Controller) Decide(proposal types.Proposal, signatures []types.Signature, requests []types.RequestInfo) {
	c.currViewLock.RLock()
	view := c.currView
	c.currViewLock.RUnlock()

	delivered := make(chan struct{})
	d := decision{
		proposal:   proposal,
		requests:   requests,
		signatures: signatures,
		view:       view,
		delivered:  delivered,
	}
	select {
	case c.decisionChan <- d:
	case <-c.stopChan:
		// In case we are in the middle of shutting down,
		// abort deciding.
		return
	case <-view.AbortChan():
		// The controller loop is aborting this view and waits for it to stop. Do
		// not block the view, or the abort and the decision would wait for each
		// other, but do not drop the decision either: hand it to the controller
		// in the background.
		go c.enqueueDecision(d)
		return
	}

	select {
	case <-delivered: // wait for the delivery of the decision to the application
	case <-c.stopChan: // If we stopped the controller, abort delivery
	case <-view.AbortChan(): // If we stopped the view, abort delivery
	}
}

// enqueueDecision hands a decision to the controller when the view that decided it is
// already stopping. The decision was accepted by a quorum, so it must not be lost:
// the controller delivers it once it is no longer busy. If the node already has the
// decision, for example because the view changer delivered it, decide doesn't deliver
// it again, so the application does not receive it twice.
func (c *Controller) enqueueDecision(d decision) {
	select {
	case c.decisionChan <- d:
	case <-c.stopChan:
	}
}

func (c *Controller) removeDeliveredFromPool(d decision) {
	for _, reqInfo := range d.requests {
		if err := c.RequestPool.RemoveRequest(reqInfo); err != nil {
			c.Logger.Debugf("Request %s wasn't found in the pool : %s", reqInfo, err)
		}
	}
}

type viewInfo struct {
	viewNumber  uint64
	proposalSeq uint64
	carried     *types.Proposal
}

type decision struct {
	proposal   types.Proposal
	signatures []types.Signature
	requests   []types.RequestInfo
	view       Proposer      // the view that decided
	delivered  chan struct{} // closed once the decision was delivered to the application
}

// SendConsensus sends a consensus message to the given node, with this node's protocol version.
func (c *Controller) SendConsensus(targetID uint64, m *protos.Message) {
	c.Comm.SendConsensus(targetID, withProtocolVersion(m))
}

// BroadcastConsensus broadcasts the message and informs the heartbeat monitor if necessary
func (c *Controller) BroadcastConsensus(m *protos.Message) {
	versioned := withProtocolVersion(m) // once for all the nodes
	for _, node := range c.NodesList {
		// Do not send to yourself
		if c.ID == node {
			continue
		}
		c.Comm.SendConsensus(node, versioned)
	}

	if m.GetPrePrepare() != nil || m.GetPrepare() != nil || m.GetCommit() != nil {
		if leader, _ := c.iAmTheLeader(); leader {
			c.LeaderMonitor.HeartbeatWasSent()
		}
	}
}

// withProtocolVersion returns the message with this node's protocol version.
// Only the envelope is new, the content is shared with the given message, which is not modified.
func withProtocolVersion(m *protos.Message) *protos.Message {
	return &protos.Message{Content: m.GetContent(), Version: types.ProtocolVersion}
}

type MutuallyExclusiveDeliver struct {
	C *Controller
}

func (med *MutuallyExclusiveDeliver) Deliver(proposal types.Proposal, signature []types.Signature) types.Reconfig {
	pendingProposalMetadata := &protos.ViewMetadata{}
	if err := proto.Unmarshal(proposal.Metadata, pendingProposalMetadata); err != nil {
		med.C.Logger.Panicf("Failed unmarshalling metadata of pending proposal: %v", err)
	}
	med.C.syncLock.Lock()
	defer med.C.syncLock.Unlock()

	// Fetch latest sequence from the latest checkpoint and compare it to the proposal that is about to be committed (pending).
	// If the pending proposal's sequence has already been committed in the past,
	// do not proceed to commit the proposal, but instead invoke a sync and update the checkpoint once more
	// to match the sync result.
	latest := med.C.latestSeq()
	if latest != 0 && latest >= pendingProposalMetadata.GetLatestSequence() {
		med.C.Logger.Infof("Attempted to deliver block %d via view change but meanwhile view change already synced to seq %d, "+
			"returning result from sync", pendingProposalMetadata.GetLatestSequence(), latest)
		syncResult := med.C.Synchronizer.Sync()
		med.C.Checkpoint.SetDecision(syncResult.Latest)
		// After a reconfiguration, the controller that starts next certifies it with the new nodes and quorum.
		if !syncResult.Reconfig.InReplicatedDecisions {
			med.C.certifyCheckpoint()
		}
		return types.Reconfig{
			CurrentNodes:     syncResult.Reconfig.CurrentNodes,
			InLatestDecision: syncResult.Reconfig.InReplicatedDecisions,
			CurrentConfig:    syncResult.Reconfig.CurrentConfig,
		}
	}

	begin := time.Now()
	result := med.C.Application.Deliver(proposal, signature)
	med.C.MetricsView.LatencyBatchSave.Observe(time.Since(begin).Seconds())

	// Only set the proposal in case it is later than the already known checkpoint.
	med.C.Checkpoint.Set(proposal, signature)

	return result
}

// leftView stands for a view the node left. The controller does not run it: it is stopped, and drops its messages.
type leftView struct {
	leader    uint64
	abortChan chan struct{}
}

func newLeftView(leader uint64) *leftView {
	abortChan := make(chan struct{})
	close(abortChan)

	return &leftView{leader: leader, abortChan: abortChan}
}

func (*leftView) Propose(types.Proposal)                {}
func (*leftView) Start()                                {}
func (*leftView) Abort()                                {}
func (*leftView) AbortWithCancel(<-chan struct{})       {}
func (*leftView) Stopped() bool                         { return true }
func (v *leftView) AbortChan() <-chan struct{}          { return v.abortChan }
func (v *leftView) GetLeaderID() uint64                 { return v.leader }
func (*leftView) GetMetadata() []byte                   { return nil }
func (*leftView) HandleMessage(uint64, *protos.Message) {}
