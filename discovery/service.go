/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package discovery

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/discovery"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/common/util"
	"github.com/hyperledger/fabric/discovery/protoext"
	common2 "github.com/hyperledger/fabric/gossip/common"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/pkg/errors"
)

// minQueriesPerChannel is the work a request may do on any channel, counted in queries and chaincode
// interests: the Node SDK sends four queries, which leaves four times that.
const minQueriesPerChannel = 16

var logger = flogging.MustGetLogger("discovery")

var accessDenied = wrapError(errors.New("access denied"))

// certHashExtractor extracts the TLS certificate from a given context
// and returns its hash
type certHashExtractor func(ctx context.Context) []byte

// dispatcher defines a function that dispatches a query
type dispatcher func(q *discovery.Query) *discovery.QueryResult

// requestState is what the queries of one request share.
type requestState struct {
	// eligible holds whether the client may query each channel; the signed request is the same for all queries.
	eligible map[string]error
	limits   map[string]int // queries and chaincode interests allowed per channel
	used     map[string]int // queries and chaincode interests admitted per channel
	warned   bool
}

type Service struct {
	config             Config
	channelDispatchers map[protoext.QueryType]dispatcher
	localDispatchers   map[protoext.QueryType]dispatcher
	auth               *authCache
	Support
}

// Config defines the configuration of the discovery service
type Config struct {
	TLS                          bool
	AuthCacheEnabled             bool
	AuthCacheMaxSize             int
	AuthCachePurgeRetentionRatio float64
}

// String returns a string representation of this Config
func (c Config) String() string {
	if c.AuthCacheEnabled {
		return fmt.Sprintf("TLS: %t, authCacheMaxSize: %d, authCachePurgeRatio: %f", c.TLS, c.AuthCacheMaxSize, c.AuthCachePurgeRetentionRatio)
	}
	return fmt.Sprintf("TLS: %t, auth cache disabled", c.TLS)
}

// peerMapping maps PKI-IDs to Peers
type peerMapping map[string]*discovery.Peer

// NewService creates a new discovery service instance
func NewService(config Config, sup Support) *Service {
	s := &Service{
		auth: newAuthCache(sup, authCacheConfig{
			enabled:             config.AuthCacheEnabled,
			maxCacheSize:        config.AuthCacheMaxSize,
			purgeRetentionRatio: config.AuthCachePurgeRetentionRatio,
		}),
		Support: sup,
	}
	s.channelDispatchers = map[protoext.QueryType]dispatcher{
		protoext.ConfigQueryType:         s.configQuery,
		protoext.ChaincodeQueryType:      s.chaincodeQuery,
		protoext.PeerMembershipQueryType: s.channelMembershipResponse,
	}
	s.localDispatchers = map[protoext.QueryType]dispatcher{
		protoext.LocalMembershipQueryType: s.localMembershipResponse,
	}
	logger.Info("Created with config", config)
	return s
}

func (s *Service) Discover(ctx context.Context, request *discovery.SignedRequest) (*discovery.Response, error) {
	addr := util.ExtractRemoteAddress(ctx)
	req, err := validateStructure(ctx, request, s.config.TLS, util.ExtractCertificateHashFromContext)
	if err != nil {
		logger.Warningf("Request from %s is malformed or invalid: %v", addr, err)
		return nil, err
	}
	logger.Debugf("Processing request from %s: %v", addr, req)
	state := &requestState{eligible: map[string]error{}, limits: map[string]int{}, used: map[string]int{}}
	var res []*discovery.QueryResult
	for _, q := range req.GetQueries() {
		res = append(res, s.processQuery(q, request, req.GetAuthentication().GetClientIdentity(), addr, state))
	}
	logger.Debugf("Returning to %s a response containing: %v", addr, res)
	return &discovery.Response{
		Results: res,
	}, nil
}

func (s *Service) processQuery(query *discovery.Query, request *discovery.SignedRequest, identity []byte, addr string, state *requestState) *discovery.QueryResult {
	channel := query.GetChannel()
	if channel != "" && !s.ChannelExists(channel) {
		logger.Warning("got query for channel", channel, "from", addr, "but it doesn't exist")
		return accessDenied
	}
	err, checked := state.eligible[channel]
	if !checked {
		err = s.auth.EligibleForService(channel, protoutil.SignedData{
			Data:      request.GetPayload(),
			Signature: request.GetSignature(),
			Identity:  identity,
		})
		state.eligible[channel] = err
	}
	if err != nil {
		logger.Warning("got query for channel", channel, "from", addr, "but it isn't eligible:", err)
		return accessDenied
	}
	if err := s.admit(query, state); err != nil {
		if !state.warned {
			state.warned = true
			logger.Warningf("Request from %s: %v", addr, err)
		}
		return wrapError(err)
	}
	return s.dispatch(query)
}

// admit counts a query, or each chaincode interest of a chaincode query, against its channel's limit.
// It runs after the eligibility check, as the limit reveals how many chaincodes the channel has.
func (s *Service) admit(query *discovery.Query, state *requestState) error {
	channel := query.GetChannel()
	limit, exists := state.limits[channel]
	if !exists {
		limit = s.queryLimit(channel)
		state.limits[channel] = limit
	}
	units := max(1, len(query.GetCcQuery().GetInterests()))
	if state.used[channel]+units > limit {
		return errors.Errorf("request exceeds the limit of %d queries and chaincode interests for channel '%s'", limit, channel)
	}
	state.used[channel] += units
	return nil
}

// queryLimit allows twice the chaincodes the channel's peers advertise, as the Java SDK sends a query
// for each of them in one request and membership may lag, plus minQueriesPerChannel.
func (s *Service) queryLimit(channel string) int {
	if channel == "" {
		return minQueriesPerChannel
	}
	chaincodes := make(map[string]struct{})
	for _, member := range s.PeersOfChannel(common2.ChannelID(channel)) {
		for _, cc := range member.Properties.GetChaincodes() {
			chaincodes[cc.GetName()] = struct{}{}
		}
	}
	return minQueriesPerChannel + 2*len(chaincodes)
}

func (s *Service) dispatch(q *discovery.Query) *discovery.QueryResult {
	dispatchers := s.channelDispatchers
	// Ensure local queries are routed only to channel-less dispatchers
	if q.GetChannel() == "" {
		dispatchers = s.localDispatchers
	}
	dispatchQuery, exists := dispatchers[protoext.GetQueryType(q)]
	if !exists {
		return wrapError(errors.New("unknown or missing request type"))
	}
	return dispatchQuery(q)
}

func (s *Service) chaincodeQuery(q *discovery.Query) *discovery.QueryResult {
	if err := validateCCQuery(q.GetCcQuery()); err != nil {
		return wrapError(err)
	}
	var descriptors []*discovery.EndorsementDescriptor
	for _, interest := range q.GetCcQuery().GetInterests() {
		desc, err := s.PeersForEndorsement(common2.ChannelID(q.GetChannel()), interest)
		if err != nil {
			logger.Errorf("Failed constructing descriptor for chaincode %s: %v", interest, err)
			return wrapError(errors.Errorf("failed constructing descriptor for %v", interest))
		}
		descriptors = append(descriptors, desc)
	}

	return &discovery.QueryResult{
		Result: &discovery.QueryResult_CcQueryRes{
			CcQueryRes: &discovery.ChaincodeQueryResult{
				Content: descriptors,
			},
		},
	}
}

func (s *Service) configQuery(q *discovery.Query) *discovery.QueryResult {
	conf, err := s.Config(q.GetChannel())
	if err != nil {
		logger.Errorf("Failed fetching config for channel %s: %v", q.GetChannel(), err)
		return wrapError(errors.Errorf("failed fetching config for channel %s", q.GetChannel()))
	}
	return &discovery.QueryResult{
		Result: &discovery.QueryResult_ConfigResult{
			ConfigResult: conf,
		},
	}
}

func wrapPeerResponse(peersByOrg map[string]*discovery.Peers) *discovery.QueryResult {
	return &discovery.QueryResult{
		Result: &discovery.QueryResult_Members{
			Members: &discovery.PeerMembershipResult{
				PeersByOrg: peersByOrg,
			},
		},
	}
}

func (s *Service) channelMembershipResponse(q *discovery.Query) *discovery.QueryResult {
	chanPeers, err := s.PeersAuthorizedByCriteria(common2.ChannelID(q.GetChannel()), q.GetPeerQuery().GetFilter())
	if err != nil {
		return wrapError(err)
	}
	membersByOrgs := make(map[string]*discovery.Peers)
	chanPeerByID := chanPeers.ByID()
	for org, ids2Peers := range s.computeMembership(q) {
		membersByOrgs[org] = &discovery.Peers{}
		for id, peer := range ids2Peers {
			// Check if the peer is in the channel view
			stateInfoMsg, exists := chanPeerByID[id]
			// If the peer isn't in the channel view, skip it and don't include it in the response
			if !exists {
				continue
			}
			peer.StateInfo = stateInfoMsg.Envelope
			membersByOrgs[org].Peers = append(membersByOrgs[org].Peers, peer)
		}
	}
	return wrapPeerResponse(membersByOrgs)
}

func (s *Service) localMembershipResponse(q *discovery.Query) *discovery.QueryResult {
	membersByOrgs := make(map[string]*discovery.Peers)
	for org, ids2Peers := range s.computeMembership(q) {
		membersByOrgs[org] = &discovery.Peers{}
		for _, peer := range ids2Peers {
			membersByOrgs[org].Peers = append(membersByOrgs[org].Peers, peer)
		}
	}
	return wrapPeerResponse(membersByOrgs)
}

func (s *Service) computeMembership(_ *discovery.Query) map[string]peerMapping {
	peersByOrg := make(map[string]peerMapping)
	peerAliveInfo := s.Peers().ByID()
	for org, peerIdentities := range s.IdentityInfo().ByOrg() {
		peersForCurrentOrg := make(peerMapping)
		peersByOrg[org] = peersForCurrentOrg
		for _, id := range peerIdentities {
			// Check peer exists in alive membership view
			aliveInfo, exists := peerAliveInfo[string(id.PKIId)]
			if !exists {
				continue
			}
			peersForCurrentOrg[string(id.PKIId)] = &discovery.Peer{
				Identity:       id.Identity,
				MembershipInfo: aliveInfo.Envelope,
			}
		}
	}
	return peersByOrg
}

// validateStructure validates that the request contains all the needed fields and that they are computed correctly
func validateStructure(ctx context.Context, request *discovery.SignedRequest, tlsEnabled bool, certHashFromContext certHashExtractor) (*discovery.Request, error) {
	if request == nil {
		return nil, errors.New("nil request")
	}
	req, err := protoext.SignedRequestToRequest(request)
	if err != nil {
		return nil, errors.Wrap(err, "failed parsing request")
	}
	if req.GetAuthentication() == nil {
		return nil, errors.New("access denied, no authentication info in request")
	}
	if len(req.GetAuthentication().GetClientIdentity()) == 0 {
		return nil, errors.New("access denied, client identity wasn't supplied")
	}
	if !tlsEnabled {
		return req, nil
	}
	computedHash := certHashFromContext(ctx)
	if len(computedHash) == 0 {
		return nil, errors.New("client didn't send a TLS certificate")
	}
	if !bytes.Equal(computedHash, req.GetAuthentication().GetClientTlsCertHash()) {
		claimed := hex.EncodeToString(req.GetAuthentication().GetClientTlsCertHash())
		logger.Warningf("client claimed TLS hash %s doesn't match computed TLS hash from gRPC stream %s", claimed, hex.EncodeToString(computedHash))
		return nil, errors.New("client claimed TLS hash doesn't match computed TLS hash from gRPC stream")
	}
	return req, nil
}

func validateCCQuery(ccQuery *discovery.ChaincodeQuery) error {
	if len(ccQuery.GetInterests()) == 0 {
		return errors.New("chaincode query must have at least one chaincode interest")
	}
	for _, interest := range ccQuery.GetInterests() {
		if interest == nil {
			return errors.New("chaincode interest is nil")
		}
		if len(interest.GetChaincodes()) == 0 {
			return errors.New("chaincode interest must contain at least one chaincode")
		}
		for _, cc := range interest.GetChaincodes() {
			if cc.GetName() == "" {
				return errors.New("chaincode name in interest cannot be empty")
			}
		}
		if err := validateKeyPolicies(interest.GetChaincodes()); err != nil {
			return err
		}
	}
	return nil
}

func validateKeyPolicies(chaincodes []*peer.ChaincodeCall) error {
	for _, cc := range chaincodes {
		for i, keyPolicy := range cc.GetKeyPolicies() {
			if err := validateSignaturePolicy(keyPolicy.GetRule(), len(keyPolicy.GetIdentities())); err != nil {
				return errors.Wrapf(err, "invalid key policy %d of chaincode %s", i, cc.GetName())
			}
		}
	}
	return nil
}

// Client-supplied raw protobuf policies bypass the DSL parser's guards; a
// negative threshold hangs policy inquiry and an out-of-range principal index
// panics it.
func validateSignaturePolicy(policy *common.SignaturePolicy, numIdentities int) error {
	switch t := policy.GetType().(type) {
	case *common.SignaturePolicy_NOutOf_:
		if t.NOutOf.GetN() < 0 {
			return errors.Errorf("NOutOf threshold %d is negative", t.NOutOf.GetN())
		}
		for _, rule := range t.NOutOf.GetRules() {
			if err := validateSignaturePolicy(rule, numIdentities); err != nil {
				return err
			}
		}
	case *common.SignaturePolicy_SignedBy:
		if t.SignedBy < 0 || int(t.SignedBy) >= numIdentities {
			return errors.Errorf("SignedBy index %d out of range of %d principals", t.SignedBy, numIdentities)
		}
	default:
		return errors.New("policy rule is empty or of an unknown type")
	}
	return nil
}

func wrapError(err error) *discovery.QueryResult {
	return &discovery.QueryResult{
		Result: &discovery.QueryResult_Error{
			Error: &discovery.Error{
				Content: err.Error(),
			},
		},
	}
}
