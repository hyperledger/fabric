// Copyright IBM Corp. All Rights Reserved.
//
// SPDX-License-Identifier: Apache-2.0
//

package consensus

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	algorithm "github.com/hyperledger/SmartBFT/internal/bft"
	bft "github.com/hyperledger/SmartBFT/pkg/api"
	"github.com/hyperledger/SmartBFT/pkg/metrics/disabled"
	"github.com/hyperledger/SmartBFT/pkg/types"
	protos "github.com/hyperledger/SmartBFT/smartbftprotos"
	"google.golang.org/protobuf/proto"
)

// Consensus submits requests to be total ordered,
// and delivers to the application proposals by invoking Deliver() on it.
// The proposals contain batches of requests assembled together by the Assembler.
type Consensus struct {
	Config             types.Configuration
	Application        bft.Application
	Assembler          bft.Assembler
	WAL                bft.WriteAheadLog
	WALInitialContent  [][]byte
	Comm               bft.Comm
	Signer             bft.Signer
	Verifier           bft.Verifier
	MembershipNotifier bft.MembershipNotifier
	RequestInspector   bft.RequestInspector
	Synchronizer       bft.Synchronizer
	Logger             bft.Logger
	Metrics            *bft.Metrics
	Metadata           *protos.ViewMetadata
	LastProposal       types.Proposal
	LastSignatures     []types.Signature
	// LastCommitView is the view LastSignatures were made in, as in Decision.CommitView. Nil means they don't include
	// one, so SmartBFT doesn't verify them in the next proposal, and keeps the blacklist. Set it for every decision made
	// after the upgrade: a node restarted with nil at such a decision keeps the blacklist while the others update it,
	// which breaks leader rotation.
	LastCommitView    *uint64
	Scheduler         <-chan time.Time
	ViewChangerTicker <-chan time.Time

	submittedChan chan struct{}
	inFlight      *algorithm.InFlightData
	checkpoint    *types.Checkpoint
	Pool          *algorithm.Pool
	viewChanger   *algorithm.ViewChanger
	controller    *algorithm.Controller
	collector     *algorithm.StateCollector
	state         *algorithm.PersistedState
	numberOfNodes uint64
	nodes         []uint64
	nodeMap       sync.Map

	consensusDone sync.WaitGroup
	stopOnce      sync.Once
	stopChan      chan struct{}

	consensusLock sync.RWMutex

	reconfigChan chan types.Reconfig
	running      atomic.Uint64
}

func (c *Consensus) Complain(viewNum uint64, stopView bool) {
	// A reconfiguration holds the write lock while it replaces the view changer
	// and waits for the views it stopped. Waiting for the read lock here would
	// block the view that complains, and the reconfiguration would wait for
	// that view forever. The complaint is irrelevant during a reconfiguration,
	// because the view changer is replaced anyway.
	if !c.consensusLock.TryRLock() {
		return
	}
	defer c.consensusLock.RUnlock()
	c.viewChanger.StartViewChange(viewNum, stopView)
}

func (c *Consensus) Deliver(proposal types.Proposal, signatures []types.Signature) types.Reconfig {
	reconfig := c.Application.Deliver(proposal, signatures)
	if reconfig.InLatestDecision {
		c.Logger.Debugf("Detected a reconfig in deliver")
		c.reconfigChan <- reconfig
	}
	return reconfig
}

func (c *Consensus) Sync() types.SyncResponse {
	begin := time.Now()
	syncResponse := c.Synchronizer.Sync()
	c.Metrics.MetricsConsensus.LatencySync.Observe(time.Since(begin).Seconds())
	if syncResponse.Reconfig.InReplicatedDecisions {
		c.Logger.Debugf("Detected a reconfig in sync")
		c.reconfigChan <- types.Reconfig{
			InLatestDecision: true,
			CurrentNodes:     syncResponse.Reconfig.CurrentNodes,
			CurrentConfig:    syncResponse.Reconfig.CurrentConfig,
		}
	}
	return syncResponse
}

// GetLeaderID returns the current leader ID or zero if Consensus is not running
func (c *Consensus) GetLeaderID() uint64 {
	if c.running.Load() == 0 {
		return 0
	}
	return c.controller.GetLeaderID()
}

func (c *Consensus) Start() error {
	if err := c.ValidateConfiguration(c.Comm.Nodes()); err != nil {
		return fmt.Errorf("configuration is invalid: %w", err)
	}

	if c.Metrics == nil {
		c.Metrics = bft.NewMetrics(&disabled.Provider{})
	}

	c.consensusDone.Add(1)
	c.stopOnce = sync.Once{}
	c.stopChan = make(chan struct{})
	c.reconfigChan = make(chan types.Reconfig)
	c.consensusLock.Lock()
	defer c.consensusLock.Unlock()

	c.setNodes(c.Comm.Nodes())
	c.Metrics.Initialize(c.nodes)

	c.inFlight = &algorithm.InFlightData{}

	c.state = &algorithm.PersistedState{
		InFlightProposal: c.inFlight,
		Entries:          c.WALInitialContent,
		Logger:           c.Logger,
		WAL:              c.WAL,
	}

	c.checkpoint = &types.Checkpoint{}
	c.checkpoint.SetDecision(types.Decision{Proposal: c.LastProposal, CommitView: c.LastCommitView, Signatures: c.LastSignatures})

	c.createComponents()
	opts := algorithm.PoolOptions{
		QueueSize:         int64(c.Config.RequestPoolSize),
		ForwardTimeout:    c.Config.RequestForwardTimeout,
		ComplainTimeout:   c.Config.RequestComplainTimeout,
		AutoRemoveTimeout: c.Config.RequestAutoRemoveTimeout,
		RequestMaxBytes:   c.Config.RequestMaxBytes,
		SubmitTimeout:     c.Config.RequestPoolSubmitTimeout,
		Metrics:           c.Metrics.MetricsRequestPool,
	}
	c.submittedChan = make(chan struct{}, 1)
	c.Pool = algorithm.NewPool(c.Logger, c.RequestInspector, c.controller, opts, c.submittedChan)
	c.continueCreateComponents()

	c.Logger.Debugf("Application started with view %d, seq %d, and decisions %d", c.Metadata.GetViewId(), c.Metadata.GetLatestSequence(), c.Metadata.GetDecisionsInView())
	view, seq, dec, restore := c.setViewAndSeq(c.Metadata.GetViewId(), c.Metadata.GetLatestSequence(), c.Metadata.GetDecisionsInView())
	if restore {
		c.restoreViewChange()
	}
	seq = c.restartSequence(seq)

	c.waitForEachOther()

	go c.run()

	c.startComponents(view, seq, dec, c.Verifier.VerificationSequence(), true)

	c.running.Store(1)

	return nil
}

func (c *Consensus) run() {
	defer func() {
		c.Logger.Infof("Exiting consensus run; ID: %d", c.Config.SelfID)
		c.running.Store(0)
		c.Stop()
	}()

	defer c.consensusDone.Done()

	for {
		select {
		case reconfig := <-c.reconfigChan:
			c.reconfig(reconfig)
		case <-c.stopChan:
			return
		}
	}
}

func (c *Consensus) reconfig(reconfig types.Reconfig) {
	c.Logger.Debugf("Starting reconfig")
	c.consensusLock.Lock()
	defer c.consensusLock.Unlock()

	// make sure all components are stopped
	c.viewChanger.Stop()
	c.controller.StopWithPoolPause()
	c.collector.Stop()

	var exist bool
	if slices.Contains(reconfig.CurrentNodes, c.Config.SelfID) {
		exist = true
	}

	if !exist {
		c.Logger.Infof("Evicted in reconfiguration, shutting down")
		c.close()
		return
	}

	c.Config = reconfig.CurrentConfig
	if err := c.ValidateConfiguration(reconfig.CurrentNodes); err != nil {
		if strings.Contains(err.Error(), "nodes does not contain the SelfID") {
			c.close()
			c.Logger.Infof("Closing consensus since this node is not in the current set of nodes")
			return
		}
		c.Logger.Panicf("Configuration is invalid, error: %v", err)
	}

	old := c.nodes
	c.setNodes(reconfig.CurrentNodes)
	c.initMetricsBlacklistReconfigure(old)

	// The new controller must not start the views the old one left. Neither of them runs now.
	minStartView := c.controller.MinStartView()
	controllerView := c.controller.ViewNumber() // can be later than the checkpoint's view

	c.createComponents()
	c.controller.LeaveViewsBelow(minStartView)
	opts := algorithm.PoolOptions{
		ForwardTimeout:    c.Config.RequestForwardTimeout,
		ComplainTimeout:   c.Config.RequestComplainTimeout,
		AutoRemoveTimeout: c.Config.RequestAutoRemoveTimeout,
		RequestMaxBytes:   c.Config.RequestMaxBytes,
		SubmitTimeout:     c.Config.RequestPoolSubmitTimeout,
	}
	c.Pool.ChangeOptions(c.controller, opts) // TODO handle reconfiguration of queue size in the pool
	c.continueCreateComponents()

	// Prune requests that are invalid under the new configuration now, while all components are stopped.
	// The application may install the new configuration asynchronously, so read the verification sequence
	// before pruning and start the controller with it; if the sequence changes during or after the prune,
	// the controller then sees the change and prunes again.
	verificationSeq := c.Verifier.VerificationSequence()
	c.Logger.Infof("Pruning the request pool after reconfig with verification sequence %d", verificationSeq)
	c.Pool.Prune(func(req []byte) error {
		if uint64(len(req)) > c.Config.RequestMaxBytes {
			return fmt.Errorf("request (%d) is bigger than request max bytes (%d)", len(req), c.Config.RequestMaxBytes)
		}
		_, err := c.Verifier.VerifyRequest(req)
		return err
	})

	proposal, _ := c.checkpoint.Get()
	md := &protos.ViewMetadata{}
	if err := proto.Unmarshal(proposal.GetMetadata(), md); err != nil {
		c.Logger.Panicf("Couldn't unmarshal the checkpoint metadata, error: %v", err)
	}
	c.Logger.Debugf("Checkpoint with view %d and seq %d", md.GetViewId(), md.GetLatestSequence())

	view, seq, dec, restore := c.setViewAndSeq(md.GetViewId(), md.GetLatestSequence(), md.GetDecisionsInView())
	view, dec, restore = viewAfterReconfig(view, dec, restore, controllerView, minStartView)
	if restore {
		c.restoreViewChange()
	}

	c.waitForEachOther()

	c.startComponents(view, seq, dec, verificationSeq, false)

	c.Pool.RestartTimers()

	c.Metrics.MetricsConsensus.CountConsensusReconfig.Add(1)

	c.Logger.Debugf("Reconfig is done")
}

// restoreViewChange makes the view changer restore its view change once it starts.
func (c *Consensus) restoreViewChange() {
	restoreChan := make(chan struct{}, 1)
	restoreChan <- struct{}{}
	c.viewChanger.Restore = restoreChan
}

// viewAfterReconfig returns the view, decisions in view and restore that the components start with after a
// reconfiguration, given what setViewAndSeq found. The node continues in the old controller's view if it is later, as
// when a sync brings the reconfiguration or it was carried into that view, since a carried proposal keeps the metadata
// of the view it was proposed in. setViewAndSeq reads the write ahead log as it was at start, so a view change it
// restores is then older. If the node left the view, it restores its view change, as after a restart in the middle of
// one, so that it doesn't act in a view it left. A later view than the one setViewAndSeq found has no decisions yet.
func viewAfterReconfig(view, decisions uint64, restore bool, controllerView, minStartView uint64) (uint64, uint64, bool) {
	next := view
	if controllerView > view {
		next, restore = controllerView, false
	}
	if next < minStartView {
		next, restore = minStartView-1, true
	}
	if next > view {
		decisions = 0
	}
	return next, decisions, restore
}

func (c *Consensus) initMetricsBlacklistReconfigure(old []uint64) {
	var newNodes []uint64

OuterLoop:
	for _, i := range c.nodes {
		for _, j := range old {
			if i == j {
				continue OuterLoop
			}
		}
		newNodes = append(newNodes, i)
	}
	c.Metrics.MetricsBlacklist.Initialize(newNodes)
}

func (c *Consensus) close() {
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

func (c *Consensus) Stop() {
	c.consensusLock.RLock()
	c.viewChanger.Stop()
	c.controller.Stop()
	c.collector.Stop()
	c.consensusLock.RUnlock()
	c.close()
	c.consensusDone.Wait()
}

func (c *Consensus) HandleMessage(sender uint64, m *protos.Message) {
	if _, exists := c.nodeMap.Load(sender); !exists {
		c.Logger.Warnf("Received message from unexpected node %d", sender)
		return
	}
	c.consensusLock.RLock()
	defer c.consensusLock.RUnlock()
	c.controller.ProcessMessages(sender, m)
}

func (c *Consensus) HandleRequest(sender uint64, req []byte) {
	c.consensusLock.RLock()
	defer c.consensusLock.RUnlock()
	c.controller.HandleRequest(sender, req)
}

func (c *Consensus) SubmitRequest(req []byte) error {
	c.consensusLock.RLock()
	defer c.consensusLock.RUnlock()
	if c.GetLeaderID() == 0 {
		return errors.New("no leader")
	}
	c.Logger.Debugf("Submit Request: %s", c.RequestInspector.RequestID(req))
	return c.controller.SubmitRequest(req)
}

func (c *Consensus) proposalMaker() *algorithm.ProposalMaker {
	return &algorithm.ProposalMaker{
		DecisionsPerLeader: c.Config.DecisionsPerLeader,
		Checkpoint:         c.checkpoint,
		State:              c.state,
		InFlight:           c.inFlight,
		Comm:               c.controller,
		Decider:            c.controller,
		Logger:             c.Logger,
		MetricsBlacklist:   c.Metrics.MetricsBlacklist,
		MetricsView:        c.Metrics.MetricsView,
		Signer:             c.Signer,
		MembershipNotifier: c.MembershipNotifier,
		SelfID:             c.Config.SelfID,
		Sync:               c.controller,
		FailureDetector:    c,
		Verifier:           c.Verifier,
		N:                  c.numberOfNodes,
		NodesList:          c.nodes,
		InMsqQSize:         int(c.Config.IncomingMessageBufferSize),
		ViewSequences:      c.controller.ViewSequences,
	}
}

func (c *Consensus) ValidateConfiguration(nodes []uint64) error {
	if err := c.Config.Validate(); err != nil {
		return fmt.Errorf("bad configuration: %w", err)
	}

	nodeSet := make(map[uint64]bool)
	for _, val := range nodes {
		if val == 0 {
			return fmt.Errorf("nodes contains node id 0 which is not permitted, nodes: %v", nodes)
		}
		nodeSet[val] = true
	}

	if !nodeSet[c.Config.SelfID] {
		return fmt.Errorf("nodes does not contain the SelfID: %d, nodes: %v", c.Config.SelfID, nodes)
	}

	if len(nodeSet) != len(nodes) {
		return fmt.Errorf("nodes contains duplicate IDs, nodes: %v", nodes)
	}

	return nil
}

func (c *Consensus) setNodes(nodes []uint64) {
	for _, n := range c.nodes {
		c.nodeMap.Delete(n)
	}

	c.numberOfNodes = uint64(len(nodes))
	c.nodes = sortNodes(nodes)
	for _, n := range nodes {
		c.nodeMap.Store(n, struct{}{})
	}
}

func sortNodes(nodes []uint64) []uint64 {
	sorted := make([]uint64, len(nodes))
	copy(sorted, nodes)
	slices.Sort(sorted)
	return sorted
}

func (c *Consensus) createComponents() {
	c.viewChanger = &algorithm.ViewChanger{
		SelfID:             c.Config.SelfID,
		N:                  c.numberOfNodes,
		NodesList:          c.nodes,
		LeaderRotation:     c.Config.LeaderRotation,
		DecisionsPerLeader: c.Config.DecisionsPerLeader,
		Logger:             c.Logger,
		Signer:             c.Signer,
		Verifier:           c.Verifier,
		Checkpoint:         c.checkpoint,
		InFlight:           c.inFlight,
		State:              c.state,
		// Controller later
		// RequestsTimer later
		Ticker:            c.ViewChangerTicker,
		ResendTimeout:     c.Config.ViewChangeResendInterval,
		ViewChangeTimeout: c.Config.ViewChangeTimeout,
		InMsqQSize:        int(c.Config.IncomingMessageBufferSize),
		MetricsViewChange: c.Metrics.MetricsViewChange,
	}

	c.collector = &algorithm.StateCollector{
		SelfID:         c.Config.SelfID,
		N:              c.numberOfNodes,
		Logger:         c.Logger,
		CollectTimeout: c.Config.CollectTimeout,
	}

	c.controller = &algorithm.Controller{
		Checkpoint:         c.checkpoint,
		WAL:                c.WAL,
		ID:                 c.Config.SelfID,
		N:                  c.numberOfNodes,
		NodesList:          c.nodes,
		LeaderRotation:     c.Config.LeaderRotation,
		DecisionsPerLeader: c.Config.DecisionsPerLeader,
		Verifier:           c.Verifier,
		Logger:             c.Logger,
		Assembler:          c.Assembler,
		Application:        c,
		FailureDetector:    c,
		Synchronizer:       c,
		Comm:               c.Comm,
		Signer:             c.Signer,
		RequestInspector:   c.RequestInspector,
		ViewChanger:        c.viewChanger,
		ViewSequences:      &atomic.Value{},
		Collector:          c.collector,
		State:              c.state,
		InFlight:           c.inFlight,
		MetricsView:        c.Metrics.MetricsView,
	}
	c.controller.Deliver = &algorithm.MutuallyExclusiveDeliver{C: c.controller}

	c.viewChanger.Application = &algorithm.MutuallyExclusiveDeliver{C: c.controller}
	c.viewChanger.Comm = c.controller
	c.viewChanger.Synchronizer = c.controller

	c.controller.ProposerBuilder = c.proposalMaker()
}

func (c *Consensus) continueCreateComponents() {
	batchBuilder := algorithm.NewBatchBuilder(c.Pool, c.submittedChan, c.Config.RequestBatchMaxCount, c.Config.RequestBatchMaxBytes, c.Config.RequestBatchMaxInterval)
	leaderMonitor := algorithm.NewHeartbeatMonitor(c.Scheduler, c.Logger, c.Config.LeaderHeartbeatTimeout, c.Config.LeaderHeartbeatCount, c.controller, c.numberOfNodes, c.controller, c.controller.ViewSequences, c.Config.NumOfTicksBehindBeforeSyncing)
	c.controller.RequestPool = c.Pool
	c.controller.Batcher = batchBuilder
	c.controller.LeaderMonitor = leaderMonitor

	c.viewChanger.Controller = c.controller
	c.viewChanger.Pruner = c.controller
	c.viewChanger.RequestsTimer = c.Pool
}

// setViewAndSeq returns the view, sequence and decisions in view to start with, given the ones of the last decision and
// the write ahead log, and whether the view changer restores its view change.
func (c *Consensus) setViewAndSeq(view, seq, dec uint64) (newView, newSeq, newDec uint64, restore bool) {
	newView = view
	newSeq = seq
	// decisions in view is incremented after delivery,
	// so if we delivered to the application proposal with decisions i,
	// then we are expecting to be proposed a proposal with decisions i+1,
	// unless this is the genesis block, or after a view change
	newDec = dec + 1
	if seq == 0 {
		newDec = 0
	}
	viewChange, err := c.state.LoadViewChangeIfApplicable()
	if err != nil {
		c.Logger.Panicf("Failed loading view change, error: %v", err)
	}
	if viewChange == nil {
		c.Logger.Debugf("No view change to restore")
	} else if viewChange.GetNextView() >= view {
		// Check if the view change has a newer view
		c.Logger.Debugf("Restoring from view change with view %d", viewChange.GetNextView())
		newView = viewChange.GetNextView()
		// The node may have sent its view data for the next view, so it must not run this view again.
		c.controller.LeaveView(newView)
		restore = true
	}

	viewSeq, err := c.state.LoadNewViewIfApplicable()
	if err != nil {
		c.Logger.Panicf("Failed loading new view, error: %v", err)
	}
	switch {
	case viewSeq == nil:
		c.Logger.Debugf("No new view to restore")
	case viewSeq.Seq >= seq:
		// Check if metadata should be taken from the restored new view
		c.Logger.Debugf("Restoring from new view with view %d and seq %d", viewSeq.View, viewSeq.Seq)
		newView = viewSeq.View
		newSeq = viewSeq.Seq
		newDec = 0
	case viewSeq.View > newView:
		// The application's last decision was made before the record's view, or was carried into it (countsInView),
		// and it is the latest one, so that view has no decisions yet. Only the view comes from the record: its
		// sequence is older than the application's.
		c.Logger.Debugf("Restoring view %d from the new view record, after the decision at seq %d", viewSeq.View, seq)
		newView = viewSeq.View
		newDec = 0
	}

	// The built-in WAL truncates a NewView record when the next pre-prepare
	// is saved. In that case the trailing proposal still defines the view
	// and the decision count the node was in before the restart. So does a
	// proposal carried into a later view, which keeps the metadata of the
	// view it was proposed in, also once it is decided: it doesn't count as
	// a decision in the view it was carried into. A proposal of its own
	// view that the application decided doesn't get here, since the
	// application's view is then the proposal's.
	lastProposal, err := c.state.LoadLastProposalView()
	if err != nil {
		c.Logger.Panicf("Failed loading the last proposal view, error: %v", err)
	}
	if lastProposal != nil && lastProposal.GetViewId() > newView {
		c.Logger.Debugf("Restoring start view %d from the last proposal record", lastProposal.GetViewId())
		newView = lastProposal.GetViewId()
		newDec = lastProposal.GetDecisionsInView()
	}
	return newView, newSeq, newDec, restore
}

// restartSequence returns the sequence before the one the node restarts at. That is the given one, which setViewAndSeq
// returned, unless the last record is the node's last decision, carried into a later view. The node then restarts at
// that decision's sequence, so that the view restores the proposal and votes for it again (see Controller.Start). Only
// Start calls it: the write ahead log content that a reconfiguration has is from the start.
func (c *Consensus) restartSequence(seq uint64) uint64 {
	lastDecision, _ := c.checkpoint.Get()
	carriesDecision, err := c.state.CarriesDecision(lastDecision)
	if err != nil {
		c.Logger.Panicf("Failed loading the last proposal record, error: %v", err)
	}
	if !carriesDecision {
		return seq
	}
	md := &protos.ViewMetadata{}
	if err := proto.Unmarshal(lastDecision.GetMetadata(), md); err != nil {
		c.Logger.Panicf("Couldn't unmarshal the checkpoint metadata, error: %v", err)
	}
	c.Logger.Debugf("Restarting at sequence %d, which the node decided and carried into a later view", md.GetLatestSequence())
	return md.GetLatestSequence() - 1
}

func (c *Consensus) waitForEachOther() {
	c.viewChanger.ControllerStartedWG = sync.WaitGroup{}
	c.viewChanger.ControllerStartedWG.Add(1)
	c.controller.StartedWG = &c.viewChanger.ControllerStartedWG
}

func (c *Consensus) startComponents(view, seq, dec, verificationSeq uint64, configSync bool) {
	// If we delivered to the application proposal with sequence i,
	// then we are expecting to be proposed a proposal with sequence i+1,
	// unless the node votes for i again after a restart (restartSequence).
	c.collector.Start()
	c.viewChanger.Start(view)
	if configSync {
		c.controller.Start(view, seq+1, dec, verificationSeq, c.Config.SyncOnStart)
	} else {
		c.controller.Start(view, seq+1, dec, verificationSeq, false)
	}
}
