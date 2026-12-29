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
	"math"
	"math/bits"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/discovery"
	"github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/common/util"
	"github.com/hyperledger/fabric/discovery/endorsement"
	"github.com/hyperledger/fabric/discovery/protoext"
	"github.com/hyperledger/fabric/gossip/api"
	common2 "github.com/hyperledger/fabric/gossip/common"
	gossipdiscovery "github.com/hyperledger/fabric/gossip/discovery"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/pkg/errors"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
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
type dispatcher func(q *discovery.Query, state *requestState) *discovery.QueryResult

// requestState is what the queries of one request share.
type requestState struct {
	// eligible holds whether the client may query each channel; the signed request is the same for all queries.
	eligible map[string]error
	limits   map[string]int // queries and chaincode interests allowed per channel
	used     map[string]int // queries and chaincode interests admitted per channel
	warned   bool
	// work is what the chaincode and membership queries of the request may compute, all channels together.
	work *endorsement.Work
	ctx  context.Context
	// The views and the config results of the request, which its queries share.
	aliveByID  map[string]gossipdiscovery.NetworkMember
	identities api.PeerIdentitySet
	byPKIID    map[string]api.PeerIdentityInfo
	orgs       []string
	configs    map[string]*configResult
	// The sizes of the memberships of channels without a filter, and of the local membership.
	memberships map[string]membershipSize
}

// membershipSize is the size of a membership result, and the peers it lists.
type membershipSize struct {
	size, listed uint64
}

// localMembership keys the local membership among those of channels, whose names cannot be empty.
const localMembership = "\x00"

// configResult is the result of the config query of a channel, and its size in the response.
type configResult struct {
	result *discovery.QueryResult
	size   uint64
}

// Work and sizes of the queries of a request, in the units of endorsement.Work and in bytes.
const (
	queryWork  = 1024 // a query, besides what it computes
	entryWork  = 2048 // a member or an identity that a query indexes or lists
	scanWork   = 512  // a peer that a membership query looks at: 99 to 108 ns measured, at 0.25 ns a unit
	configWork = 256  // a byte of a config result: reading the config allocated 15 bytes per byte of result, 8 units a byte, twice
	entryBytes = 32   // the encoding of a listed peer or an organization, besides its contents
	// The eligibility check of a channel: a signature check, and a byte of the signed request, which the
	// cache key copies and hashes in 0.5 to 0.7 ns measured, and the signature check hashes again.
	authWork     = 1 << 17
	authByteWork = 8
)

func satAdd(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

// warnOncef logs the first failed query of a request as a warning and the others at debug level,
// so that the lines a request writes do not grow with its queries.
func (st *requestState) warnOncef(format string, args ...any) {
	if st.warned {
		logger.Debugf(format, args...)
		return
	}
	st.warned = true
	logger.WithOptions(zap.AddCallerSkip(1)).Warningf(format, args...)
}

type Service struct {
	config             Config
	responseLimit      uint64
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
	// MaxSendMsgSize is the most bytes the peer sends in a message, which bounds the response of a request.
	MaxSendMsgSize int
}

// String returns a string representation of this Config
func (c Config) String() string {
	if c.AuthCacheEnabled {
		return fmt.Sprintf("TLS: %t, authCacheMaxSize: %d, authCachePurgeRatio: %f", c.TLS, c.AuthCacheMaxSize, c.AuthCachePurgeRetentionRatio)
	}
	return fmt.Sprintf("TLS: %t, auth cache disabled", c.TLS)
}

// NewService creates a new discovery service instance
func NewService(config Config, sup Support) *Service {
	s := &Service{
		auth: newAuthCache(sup, authCacheConfig{
			enabled:             config.AuthCacheEnabled,
			maxCacheSize:        config.AuthCacheMaxSize,
			purgeRetentionRatio: config.AuthCachePurgeRetentionRatio,
		}),
		Support:       sup,
		responseLimit: endorsement.ResponseLimit(config.MaxSendMsgSize),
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
	logger.Debugf("Processing a request of %d queries from %s", len(req.GetQueries()), addr)
	state := &requestState{
		eligible:    map[string]error{},
		limits:      map[string]int{},
		used:        map[string]int{},
		configs:     map[string]*configResult{},
		memberships: map[string]membershipSize{},
		work:        endorsement.NewWork(endorsement.RequestWorkLimit),
		ctx:         ctx,
	}
	state.work.LimitResponse(s.responseLimit)
	state.work.StopOn(ctx.Done())
	var res []*discovery.QueryResult
	for _, q := range req.GetQueries() {
		// A client that is gone has no use for the rest of the answer.
		if err := ctx.Err(); err != nil {
			return nil, errors.WithStack(err)
		}
		var result *discovery.QueryResult
		mark := state.work.ResponseMark()
		if err := state.work.Charge(queryWork); err != nil {
			state.warnOncef("Request from %s: %v", addr, err)
			result = failedQuery(q, err)
		} else {
			result = s.processQuery(q, request, req.GetAuthentication().GetClientIdentity(), addr, state)
		}
		result, err := s.respond(result, addr, state, mark)
		if err != nil {
			return nil, err
		}
		res = append(res, result)
	}
	logger.Debugf("Returning to %s a response of %d results", addr, len(res))
	return &discovery.Response{
		Results: res,
	}, nil
}

// respond counts the result in the response, or an error in its place if the result does not fit.
// A query whose result is an error sends nothing it counted since mark, as an interest after others may
// fail, so that is given back. It returns an error if not even the error fits, which takes a request of
// very many queries.
func (s *Service) respond(result *discovery.QueryResult, addr string, state *requestState, mark uint64) (*discovery.QueryResult, error) {
	if result.GetError() == nil {
		err := state.work.Respond(resultSize(result))
		if err == nil {
			return result, nil
		}
		state.warnOncef("Request from %s: %v", addr, err)
		result = wrapError(err)
	}
	state.work.RewindResponse(mark)
	if err := state.work.RespondWithError(resultSize(result)); err != nil {
		state.warnOncef("Request from %s: %v", addr, err)
		return nil, errors.WithStack(err)
	}
	return result, nil
}

// resultFraming is the most the encoding of a result takes besides its contents: two nested fields with a
// length of up to five bytes, or for an error, whose text is short, three with a length of up to three.
const resultFraming = 12

// resultSize is the size of a result that the response has not counted yet. The queries count what they
// return before they build it, so only an error, which they do not count, takes more than its framing.
func resultSize(result *discovery.QueryResult) uint64 {
	if r, isError := result.GetResult().(*discovery.QueryResult_Error); isError {
		// Requests share some errors, so the size of one is counted from its text without encoding it.
		return uint64(len(r.Error.GetContent())) + resultFraming
	}
	return resultFraming
}

func (s *Service) processQuery(query *discovery.Query, request *discovery.SignedRequest, identity []byte, addr string, state *requestState) *discovery.QueryResult {
	channel := query.GetChannel()
	if channel != "" && !s.ChannelExists(channel) {
		state.warnOncef("got query for channel %.256q from %s but it doesn't exist", channel, addr)
		return accessDenied
	}
	err, checked := state.eligible[channel]
	if !checked {
		// The check hashes the whole signed request, and verifies its signature unless cached.
		signed := uint64(len(request.GetPayload()) + len(request.GetSignature()) + len(identity))
		if err := state.work.Charge(satAdd(authWork, satMul(signed, authByteWork))); err != nil {
			state.warnOncef("Request from %s: %v", addr, err)
			return failedQuery(query, err)
		}
		err = s.auth.EligibleForService(channel, protoutil.SignedData{
			Data:      request.GetPayload(),
			Signature: request.GetSignature(),
			Identity:  identity,
		})
		state.eligible[channel] = err
	}
	if err != nil {
		state.warnOncef("got query for channel %s from %s but it isn't eligible: %.256s", channel, addr, err.Error())
		return accessDenied
	}
	limit, err := s.channelLimit(channel, state)
	if err != nil {
		state.warnOncef("Request from %s: %v", addr, err)
		return failedQuery(query, err)
	}
	if err := admit(query, limit, state); err != nil {
		state.warnOncef("Request from %s: %v", addr, err)
		return wrapError(err)
	}
	return s.dispatch(query, state)
}

// failedQuery is the result of a query that the work of the request cannot pay for. A chaincode query
// fails with the text of a chaincode query whose descriptor fails, which clients match.
func failedQuery(q *discovery.Query, err error) *discovery.QueryResult {
	content := err.Error()
	if interests := q.GetCcQuery().GetInterests(); len(interests) > 0 && len(interests[0].GetChaincodes()) > 0 {
		content = "failed constructing descriptor for " + interestPreview(interests[0])
	}
	return &discovery.QueryResult{Result: &discovery.QueryResult_Error{Error: &discovery.Error{Content: content}}}
}

// admit counts a query, or each chaincode interest of a chaincode query, against its channel's limit.
// It runs after the eligibility check, as the limit reveals how many chaincodes the channel has.
func admit(query *discovery.Query, limit int, state *requestState) error {
	channel := query.GetChannel()
	units := max(1, len(query.GetCcQuery().GetInterests()))
	if state.used[channel]+units > limit {
		return errors.Errorf("request exceeds the limit of %d queries and chaincode interests for channel '%s'", limit, channel)
	}
	state.used[channel] += units
	return nil
}

// channelLimit returns the query limit of the channel, computing it once per request.
func (s *Service) channelLimit(channel string, state *requestState) (int, error) {
	limit, exists := state.limits[channel]
	if !exists {
		var err error
		if limit, err = s.queryLimit(channel, state); err != nil {
			return 0, err
		}
		state.limits[channel] = limit
	}
	return limit, nil
}

// queryLimit allows twice the chaincodes the channel's peers advertise, as the Java SDK sends a query
// for each of them in one request and membership may lag, plus minQueriesPerChannel.
// Peers advertise their chaincodes through gossip, so every query the limit admits is charged to the work.
func (s *Service) queryLimit(channel string, state *requestState) (int, error) {
	if channel == "" {
		return minQueriesPerChannel, nil
	}
	peers, err := state.work.PeersOfChannel(common2.ChannelID(channel), s.PeersOfChannel)
	if err != nil {
		return 0, err
	}
	var advertised uint64
	for _, member := range peers {
		advertised += uint64(len(member.Properties.GetChaincodes()))
	}
	if err := state.work.Charge(satMul(advertised, entryWork)); err != nil {
		return 0, err
	}
	chaincodes, err := distinctChaincodes(state.work, peers)
	return minQueriesPerChannel + 2*chaincodes, err
}

// distinctChaincodes returns how many chaincodes the peers advertise. The caller has paid for looking at them.
func distinctChaincodes(work *endorsement.Work, peers gossipdiscovery.Members) (int, error) {
	chaincodes := make(map[string]struct{})
	for _, member := range peers {
		if err := work.Charge(0); err != nil {
			return 0, err
		}
		for _, cc := range member.Properties.GetChaincodes() {
			chaincodes[cc.GetName()] = struct{}{}
		}
	}
	return len(chaincodes), nil
}

func (s *Service) dispatch(q *discovery.Query, state *requestState) *discovery.QueryResult {
	dispatchers := s.channelDispatchers
	// Ensure local queries are routed only to channel-less dispatchers
	if q.GetChannel() == "" {
		dispatchers = s.localDispatchers
	}
	dispatchQuery, exists := dispatchers[protoext.GetQueryType(q)]
	if !exists {
		return wrapError(errors.New("unknown or missing request type"))
	}
	return dispatchQuery(q, state)
}

// PeersForEndorsement returns an EndorsementDescriptor for the interest, as a request of its own.
func (s *Service) PeersForEndorsement(channel common2.ChannelID, interest *peer.ChaincodeInterest) (*discovery.EndorsementDescriptor, error) {
	work := endorsement.NewWork(endorsement.RequestWorkLimit)
	work.LimitResponse(s.responseLimit)
	return s.PeersForEndorsementWithin(work, channel, interest)
}

func (s *Service) chaincodeQuery(q *discovery.Query, state *requestState) *discovery.QueryResult {
	if err := validateCCQuery(q.GetCcQuery()); err != nil {
		return wrapError(err)
	}
	var descriptors []*discovery.EndorsementDescriptor
	for _, interest := range q.GetCcQuery().GetInterests() {
		if err := state.ctx.Err(); err != nil {
			return wrapError(err)
		}
		desc, err := s.PeersForEndorsementWithin(state.work, common2.ChannelID(q.GetChannel()), interest)
		if err != nil {
			state.warnOncef("Failed constructing descriptor for an invocation of %d chaincode(s) starting with %.256q: %.256s",
				len(interest.GetChaincodes()), interest.GetChaincodes()[0].GetName(), err.Error())
			return wrapError(errors.Errorf("failed constructing descriptor for %s", interestPreview(interest)))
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

// interestPreview names an interest by at most 256 bytes of its first chaincode and the number of its
// other calls, without formatting the whole interest, which the client chose the size of.
func interestPreview(interest *peer.ChaincodeInterest) string {
	calls := interest.GetChaincodes()
	preview := fmt.Sprintf("chaincodes:{name:%.256q}", calls[0].GetName())
	if len(calls) > 1 {
		preview += fmt.Sprintf(" and %d more chaincode calls", len(calls)-1)
	}
	return preview
}

// configQuery builds the config result of a channel once per request, as reading and encoding the config
// grows with the channel's organizations, and counts it in the response at each query.
func (s *Service) configQuery(q *discovery.Query, state *requestState) *discovery.QueryResult {
	conf, built := state.configs[q.GetChannel()]
	if !built {
		config, err := s.Config(q.GetChannel())
		if err != nil {
			logger.Errorf("Failed fetching config for channel %s: %v", q.GetChannel(), err)
			conf = &configResult{result: wrapError(errors.Errorf("failed fetching config for channel %s", q.GetChannel()))}
		} else {
			conf = &configResult{result: &discovery.QueryResult{Result: &discovery.QueryResult_ConfigResult{ConfigResult: config}}}
			conf.size = uint64(proto.Size(conf.result))
		}
		state.configs[q.GetChannel()] = conf
		// The config's size is known once it is read; a request reads it once per channel.
		if err := state.work.Charge(satMul(conf.size, configWork)); err != nil {
			return wrapError(err)
		}
	}
	if conf.result.GetError() != nil {
		return conf.result
	}
	if err := state.work.Respond(conf.size); err != nil {
		return wrapError(err)
	}
	return conf.result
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

func (s *Service) channelMembershipResponse(q *discovery.Query, state *requestState) *discovery.QueryResult {
	if filter := q.GetPeerQuery().GetFilter(); len(filter.GetChaincodes()) > 0 {
		if err := validateInterest(filter); err != nil {
			return wrapError(errors.WithMessage(err, "invalid filter"))
		}
	}
	chanPeers, err := s.PeersAuthorizedByCriteriaWithin(state.work, common2.ChannelID(q.GetChannel()), q.GetPeerQuery().GetFilter())
	if err != nil {
		return wrapError(err)
	}
	// The membership of a channel without a filter is the same for every query of the request.
	key := ""
	if len(q.GetPeerQuery().GetFilter().GetChaincodes()) == 0 {
		key = q.GetChannel()
	}
	return s.membership(state, key, len(chanPeers), func(i int) (api.PeerIdentityInfo, gossipdiscovery.NetworkMember, *gossip.Envelope, bool) {
		identity, aliveInfo, listed := state.member(chanPeers[i].PKIid)
		return identity, aliveInfo, chanPeers[i].Envelope, listed
	})
}

func (s *Service) localMembershipResponse(_ *discovery.Query, state *requestState) *discovery.QueryResult {
	if err := s.views(state); err != nil {
		return wrapError(err)
	}
	return s.membership(state, localMembership, len(state.identities), func(i int) (api.PeerIdentityInfo, gossipdiscovery.NetworkMember, *gossip.Envelope, bool) {
		identity, aliveInfo, listed := state.member(state.identities[i].PKIId)
		return identity, aliveInfo, nil, listed
	})
}

// membership lists by organization the peers among the candidates that are alive and have an identity. It
// counts the result in the response and charges it before building it. The size of a membership with a
// key is counted once per request.
func (s *Service) membership(state *requestState, key string, candidates int, candidate func(int) (api.PeerIdentityInfo, gossipdiscovery.NetworkMember, *gossip.Envelope, bool)) *discovery.QueryResult {
	if err := s.views(state); err != nil {
		return wrapError(err)
	}
	counted, exists := state.memberships[key]
	if !exists || key == "" {
		if err := state.work.Charge(satMul(uint64(candidates), scanWork)); err != nil {
			return wrapError(err)
		}
		for _, org := range state.orgs {
			counted.size += uint64(len(org)) + entryBytes
		}
		for i := range candidates {
			if identity, aliveInfo, stateInfo, ok := candidate(i); ok {
				counted.size += uint64(len(identity.Identity)+proto.Size(aliveInfo.Envelope)+proto.Size(stateInfo)) + entryBytes
				counted.listed++
			}
		}
		if key != "" {
			state.memberships[key] = counted
		}
	}
	size, listed := counted.size, counted.listed
	if err := state.work.Respond(size); err != nil {
		return wrapError(err)
	}
	if err := state.work.Charge(satMul(listed+uint64(len(state.orgs)), entryWork)); err != nil {
		return wrapError(err)
	}
	membersByOrgs := make(map[string]*discovery.Peers, len(state.orgs))
	for _, org := range state.orgs {
		membersByOrgs[org] = &discovery.Peers{}
	}
	for i := range candidates {
		if identity, aliveInfo, stateInfo, ok := candidate(i); ok {
			peers := membersByOrgs[string(identity.Organization)]
			peers.Peers = append(peers.Peers, &discovery.Peer{Identity: identity.Identity, MembershipInfo: aliveInfo.Envelope, StateInfo: stateInfo})
		}
	}
	return wrapPeerResponse(membersByOrgs)
}

// views fetches the alive peers and the peer identities of the request, which its queries share, and the
// organizations of the identities.
func (s *Service) views(state *requestState) error {
	if state.orgs != nil {
		return nil
	}
	alive, err := state.work.Alive(s.Peers)
	if err != nil {
		return err
	}
	identities, byPKIID, err := state.work.Identities(s.IdentityInfo)
	if err != nil {
		return err
	}
	if err := state.work.Charge(satMul(uint64(len(identities)), entryWork)); err != nil {
		return err
	}
	orgs := make(map[string]struct{})
	state.orgs = []string{}
	for _, identity := range identities {
		if _, exists := orgs[string(identity.Organization)]; !exists {
			orgs[string(identity.Organization)] = struct{}{}
			state.orgs = append(state.orgs, string(identity.Organization))
		}
	}
	state.aliveByID, state.identities, state.byPKIID = alive, identities, byPKIID
	return nil
}

// member returns the identity and the alive info of a peer, and whether it is listed: alive with an identity.
func (state *requestState) member(pkiID common2.PKIidType) (api.PeerIdentityInfo, gossipdiscovery.NetworkMember, bool) {
	identity, hasIdentity := state.byPKIID[string(pkiID)]
	aliveInfo, isAlive := state.aliveByID[string(pkiID)]
	return identity, aliveInfo, hasIdentity && isAlive
}

func satMul(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	if hi != 0 {
		return math.MaxUint64
	}
	return lo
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
		// A hash is 32 bytes; the client chose the length of the one it claims.
		claimed := req.GetAuthentication().GetClientTlsCertHash()
		claimed = claimed[:min(len(claimed), 32)]
		logger.Warningf("client claimed TLS hash %s doesn't match computed TLS hash from gRPC stream %s", hex.EncodeToString(claimed), hex.EncodeToString(computedHash))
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
		if err := validateInterest(interest); err != nil {
			return err
		}
	}
	return nil
}

func validateInterest(interest *peer.ChaincodeInterest) error {
	if len(interest.GetChaincodes()) == 0 {
		return errors.New("chaincode interest must contain at least one chaincode")
	}
	for _, cc := range interest.GetChaincodes() {
		if cc.GetName() == "" {
			return errors.New("chaincode name in interest cannot be empty")
		}
	}
	return validateKeyPolicies(interest.GetChaincodes())
}

func validateKeyPolicies(chaincodes []*peer.ChaincodeCall) error {
	for _, cc := range chaincodes {
		for i, keyPolicy := range cc.GetKeyPolicies() {
			identities := keyPolicy.GetIdentities()
			if err := validateSignaturePolicy(keyPolicy.GetRule(), identities, make([]bool, len(identities))); err != nil {
				return errors.Wrapf(err, "invalid key policy %d of chaincode %.256s", i, cc.GetName())
			}
		}
	}
	return nil
}

// validatePrincipal rejects the principals that policy inquiry cannot compare, which it would
// otherwise skip with a warning for every principal set that contains them.
func validatePrincipal(principal *msp.MSPPrincipal) error {
	var dst proto.Message
	switch principal.GetPrincipalClassification() {
	case msp.MSPPrincipal_ROLE:
		dst = &msp.MSPRole{}
	case msp.MSPPrincipal_ORGANIZATION_UNIT:
		dst = &msp.OrganizationUnit{}
	case msp.MSPPrincipal_IDENTITY:
		dst = &msp.SerializedIdentity{}
	default:
		return errors.Errorf("principal classification %d is not supported", principal.GetPrincipalClassification())
	}
	if err := proto.Unmarshal(principal.GetPrincipal(), dst); err != nil {
		return errors.Wrap(err, "malformed principal")
	}
	return nil
}

// Client-supplied raw protobuf policies bypass the DSL parser's guards; a
// negative threshold hangs policy inquiry and an out-of-range principal index
// panics it. Only referenced principals are checked, each once.
func validateSignaturePolicy(policy *common.SignaturePolicy, identities []*msp.MSPPrincipal, checked []bool) error {
	switch t := policy.GetType().(type) {
	case *common.SignaturePolicy_NOutOf_:
		if t.NOutOf.GetN() < 0 {
			return errors.Errorf("NOutOf threshold %d is negative", t.NOutOf.GetN())
		}
		// Policy inquiry takes such an NOutOf for a leaf and finds no principal set for it.
		if t.NOutOf.GetN() == 0 || len(t.NOutOf.GetRules()) == 0 {
			return errors.New("NOutOf has a zero threshold or no rules")
		}
		for _, rule := range t.NOutOf.GetRules() {
			if err := validateSignaturePolicy(rule, identities, checked); err != nil {
				return err
			}
		}
	case *common.SignaturePolicy_SignedBy:
		if t.SignedBy < 0 || int(t.SignedBy) >= len(identities) {
			return errors.Errorf("SignedBy index %d out of range of %d principals", t.SignedBy, len(identities))
		}
		if !checked[t.SignedBy] {
			if err := validatePrincipal(identities[t.SignedBy]); err != nil {
				return errors.Wrapf(err, "invalid principal %d", t.SignedBy)
			}
			checked[t.SignedBy] = true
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
