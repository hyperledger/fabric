/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package discovery

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/hyperledger/fabric-lib-go/common/flogging/floggingtest"
	"github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/discovery"
	"github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	configtxtest "github.com/hyperledger/fabric/common/configtx/test"
	"github.com/hyperledger/fabric/discovery/endorsement"
	"github.com/hyperledger/fabric/discovery/support/config"
	"github.com/hyperledger/fabric/gossip/api"
	gcommon "github.com/hyperledger/fabric/gossip/common"
	gdisc "github.com/hyperledger/fabric/gossip/discovery"
	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/proto"
)

func TestConfig(t *testing.T) {
	for _, trueOfFalse := range []bool{true, false} {
		conf := Config{
			AuthCacheEnabled:             trueOfFalse,
			AuthCachePurgeRetentionRatio: 0.5,
			AuthCacheMaxSize:             42,
		}
		service := NewService(conf, &mockSupport{})
		require.Equal(t, trueOfFalse, service.auth.conf.enabled)
		require.Equal(t, 42, service.auth.conf.maxCacheSize)
		require.InDelta(t, 0.5, service.auth.conf.purgeRetentionRatio, 0)
	}
}

func TestServiceQueryLimit(t *testing.T) {
	newService := func(advertised ...string) (*Service, *mockSupport) {
		sup := &mockSupport{}
		// Two peers advertise the chaincodes, which count once.
		for range 2 {
			var chaincodes []*gossip.Chaincode
			for _, name := range advertised {
				chaincodes = append(chaincodes, &gossip.Chaincode{Name: name, Version: "1.0"})
			}
			sup.peersOfChannel = append(sup.peersOfChannel, gdisc.NetworkMember{Properties: &gossip.Properties{Chaincodes: chaincodes}})
		}
		sup.On("ChannelExists", "mychannel").Return(true)
		sup.On("EligibleForService", mock.Anything, mock.Anything).Return(nil)
		sup.On("Config", "mychannel").Return(&discovery.ConfigResult{}, nil)
		sup.On("PeersForEndorsement", mock.Anything).Return(&discovery.EndorsementDescriptor{Chaincode: "cc"}, nil)
		sup.On("Peers").Return(gdisc.Members{})
		sup.On("IdentityInfo").Return(api.PeerIdentitySet{})
		return NewService(Config{}, sup), sup
	}
	ccQuery := func(names ...string) *discovery.Query {
		interests := make([]*peer.ChaincodeInterest, len(names))
		for i, name := range names {
			interests[i] = &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: name}}}
		}
		return &discovery.Query{Channel: "mychannel", Query: &discovery.Query_CcQuery{CcQuery: &discovery.ChaincodeQuery{Interests: interests}}}
	}
	configQuery := &discovery.Query{Channel: "mychannel", Query: &discovery.Query_ConfigQuery{ConfigQuery: &discovery.ConfigQuery{}}}
	localQuery := &discovery.Query{Query: &discovery.Query_LocalPeers{LocalPeers: &discovery.LocalPeerQuery{}}}
	repeat := func(q *discovery.Query, n int) []*discovery.Query {
		res := make([]*discovery.Query, n)
		for i := range res {
			res[i] = q
		}
		return res
	}
	discover := func(s *Service, queries ...*discovery.Query) []*discovery.QueryResult {
		req := &discovery.Request{Authentication: &discovery.AuthInfo{ClientIdentity: []byte{1, 2, 3}}, Queries: queries}
		resp, err := s.Discover(context.Background(), toSignedRequest(req))
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), len(queries))
		return resp.GetResults()
	}

	t.Run("one chaincode query per advertised chaincode", func(t *testing.T) {
		// The Java SDK queries every chaincode the channel's peers advertise in one request.
		var names []string
		var queries []*discovery.Query
		for i := range 150 {
			names = append(names, fmt.Sprintf("cc%d", i))
			queries = append(queries, ccQuery(names[i]))
		}
		s, sup := newService(names...)
		for _, r := range discover(s, queries...) {
			require.Len(t, r.GetCcQueryRes().GetContent(), 1)
		}
		sup.AssertNumberOfCalls(t, "PeersForEndorsement", 150)

		// The limit is 16 + 2 x 150 queries and chaincode interests. A query past it fails on its own,
		// and a smaller one after it still fits.
		results := discover(s, append(repeat(configQuery, 16+2*150-1), ccQuery("cc0", "cc1"), configQuery, configQuery)...)
		require.NotNil(t, results[16+2*150-2].GetConfigResult())
		exceeded := "request exceeds the limit of 316 queries and chaincode interests for channel 'mychannel'"
		require.Equal(t, exceeded, results[16+2*150-1].GetError().GetContent())
		require.NotNil(t, results[16+2*150].GetConfigResult())
		require.Equal(t, exceeded, results[16+2*150+1].GetError().GetContent())
		sup.AssertNumberOfCalls(t, "PeersForEndorsement", 150)
	})

	t.Run("every query type counts", func(t *testing.T) {
		s, sup := newService()
		results := discover(s, append(repeat(configQuery, 15), ccQuery("cc0"), ccQuery("cc0"))...)
		require.NotNil(t, results[14].GetConfigResult())
		require.NotNil(t, results[15].GetCcQueryRes())
		require.Equal(t, "request exceeds the limit of 16 queries and chaincode interests for channel 'mychannel'", results[16].GetError().GetContent())
		sup.AssertNumberOfCalls(t, "PeersForEndorsement", 1)

		results = discover(s, repeat(localQuery, 17)...)
		require.NotNil(t, results[15].GetMembers())
		require.Equal(t, "request exceeds the limit of 16 queries and chaincode interests for channel ''", results[16].GetError().GetContent())
	})

	t.Run("eligibility checked once per channel", func(t *testing.T) {
		s, sup := newService()
		discover(s, append(repeat(configQuery, 10), repeat(localQuery, 10)...)...)
		sup.AssertNumberOfCalls(t, "EligibleForService", 2)
	})
}

func TestServiceLogsOneWarningPerRequest(t *testing.T) {
	oldLogger := logger
	l, recorder := floggingtest.NewTestLogger(t, floggingtest.AtLevel(zapcore.WarnLevel))
	logger = l
	defer func() { logger = oldLogger }()

	sup := &mockSupport{}
	sup.On("ChannelExists", "mychannel").Return(true)
	sup.On("ChannelExists", mock.Anything).Return(false)
	sup.On("EligibleForService", mock.Anything, mock.Anything).Return(nil)
	sup.On("PeersForEndorsement", mock.Anything).Return(nil, errors.New("chaincode not found"))
	service := NewService(Config{}, sup)

	var queries []*discovery.Query
	for i := range 10 {
		queries = append(queries,
			&discovery.Query{Channel: fmt.Sprintf("nochannel%d", i), Query: &discovery.Query_ConfigQuery{ConfigQuery: &discovery.ConfigQuery{}}},
			&discovery.Query{Channel: "mychannel", Query: &discovery.Query_CcQuery{CcQuery: &discovery.ChaincodeQuery{
				Interests: []*peer.ChaincodeInterest{{Chaincodes: []*peer.ChaincodeCall{{Name: fmt.Sprintf("cc%d", i)}}}},
			}}},
		)
	}
	req := &discovery.Request{Authentication: &discovery.AuthInfo{ClientIdentity: []byte{1, 2, 3}}, Queries: queries}
	resp, err := service.Discover(context.Background(), toSignedRequest(req))
	require.NoError(t, err)
	for _, r := range resp.GetResults() {
		require.NotNil(t, r.GetError())
	}
	require.Len(t, recorder.Entries(), 1)
	require.Contains(t, recorder.Entries()[0], `got query for channel "nochannel0"`)
}

func TestService(t *testing.T) {
	conf := Config{
		AuthCacheEnabled: true,
	}
	ctx := context.Background()
	req := &discovery.Request{
		Authentication: &discovery.AuthInfo{
			ClientIdentity: []byte{1, 2, 3},
		},
		Queries: []*discovery.Query{
			{
				Channel: "noneExistentChannel",
			},
		},
	}
	mockSup := &mockSupport{}
	mockSup.On("ChannelExists", "noneExistentChannel").Return(false)
	mockSup.On("ChannelExists", "channelWithAccessDenied").Return(true)
	mockSup.On("ChannelExists", "channelWithAccessGranted").Return(true)
	mockSup.On("ChannelExists", "channelWithSomeProblem").Return(true)
	mockSup.On("EligibleForService", "channelWithAccessDenied", mock.Anything).Return(errors.New("foo"))
	mockSup.On("EligibleForService", "channelWithAccessGranted", mock.Anything).Return(nil)
	mockSup.On("EligibleForService", "channelWithSomeProblem", mock.Anything).Return(nil)
	ed1 := &discovery.EndorsementDescriptor{
		Chaincode: "cc1",
	}
	ed2 := &discovery.EndorsementDescriptor{
		Chaincode: "cc2",
	}
	ed3 := &discovery.EndorsementDescriptor{
		Chaincode: "cc3",
	}
	mockSup.On("PeersForEndorsement", "unknownCC").Return(nil, errors.New("unknown chaincode"))
	mockSup.On("PeersForEndorsement", "cc1").Return(ed1, nil)
	mockSup.On("PeersForEndorsement", "cc2").Return(ed2, nil)
	mockSup.On("PeersForEndorsement", "cc3").Return(ed3, nil)

	service := NewService(conf, mockSup)

	// Scenario I: Channel does not exist
	resp, err := service.Discover(ctx, toSignedRequest(req))
	require.NoError(t, err)
	require.Equal(t, wrapResult(&discovery.Error{Content: "access denied"}), resp)

	// Scenario II: Channel does not exist
	req.Queries[0].Channel = "channelWithAccessDenied"
	resp, err = service.Discover(ctx, toSignedRequest(req))
	require.NoError(t, err)
	require.Equal(t, wrapResult(&discovery.Error{Content: "access denied"}), resp)

	// Scenario III: Request with nil query
	req.Queries[0].Channel = "channelWithAccessGranted"
	req.Queries[0].Query = nil
	resp, err = service.Discover(ctx, toSignedRequest(req))
	require.NoError(t, err)
	require.Contains(t, resp.GetResults()[0].GetError().GetContent(), "unknown or missing request type")

	// Scenario IV: Request payload is invalid
	signedRequest := toSignedRequest(req)
	// Corrupt the payload by appending a zero byte at its end
	signedRequest.Payload = append(signedRequest.Payload, 0)
	resp, err = service.Discover(ctx, signedRequest)
	require.Nil(t, resp)
	require.Contains(t, err.Error(), "failed parsing request")

	// Scenario V: Request a CC query with no chaincodes at all
	req.Queries[0].Query = &discovery.Query_CcQuery{
		CcQuery: &discovery.ChaincodeQuery{
			Interests: []*peer.ChaincodeInterest{
				{},
			},
		},
	}
	resp, err = service.Discover(ctx, toSignedRequest(req))
	require.NoError(t, err)
	require.Contains(t, resp.GetResults()[0].GetError().GetContent(), "chaincode interest must contain at least one chaincode")

	// Scenario VI: Request a CC query with no interests at all
	req.Queries[0].Query = &discovery.Query_CcQuery{
		CcQuery: &discovery.ChaincodeQuery{
			Interests: []*peer.ChaincodeInterest{},
		},
	}
	resp, err = service.Discover(ctx, toSignedRequest(req))
	require.NoError(t, err)
	require.Contains(t, resp.GetResults()[0].GetError().GetContent(), "chaincode query must have at least one chaincode interest")

	// Scenario VII: Request a CC query with a chaincode name that is empty
	req.Queries[0].Query = &discovery.Query_CcQuery{
		CcQuery: &discovery.ChaincodeQuery{
			Interests: []*peer.ChaincodeInterest{{
				Chaincodes: []*peer.ChaincodeCall{{
					Name: "",
				}},
			}},
		},
	}
	resp, err = service.Discover(ctx, toSignedRequest(req))
	require.NoError(t, err)
	require.Contains(t, resp.GetResults()[0].GetError().GetContent(), "chaincode name in interest cannot be empty")

	// Scenario VIII: Request with a CC query where one chaincode is unavailable
	req.Queries[0].Query = &discovery.Query_CcQuery{
		CcQuery: &discovery.ChaincodeQuery{
			Interests: []*peer.ChaincodeInterest{
				{
					Chaincodes: []*peer.ChaincodeCall{{Name: "unknownCC"}},
				},
				{
					Chaincodes: []*peer.ChaincodeCall{{Name: "cc1"}},
				},
			},
		},
	}

	resp, err = service.Discover(ctx, toSignedRequest(req))
	require.NoError(t, err)
	require.Contains(t, resp.GetResults()[0].GetError().GetContent(), "failed constructing descriptor")
	require.Contains(t, resp.GetResults()[0].GetError().GetContent(), "unknownCC")

	// Scenario IX: Request with a CC query where all are available
	req.Queries[0].Query = &discovery.Query_CcQuery{
		CcQuery: &discovery.ChaincodeQuery{
			Interests: []*peer.ChaincodeInterest{
				{
					Chaincodes: []*peer.ChaincodeCall{{Name: "cc1"}},
				},
				{
					Chaincodes: []*peer.ChaincodeCall{{Name: "cc2"}},
				},
				{
					Chaincodes: []*peer.ChaincodeCall{{Name: "cc3"}},
				},
			},
		},
	}
	resp, err = service.Discover(ctx, toSignedRequest(req))
	require.NoError(t, err)
	expected := wrapResult(&discovery.ChaincodeQueryResult{
		Content: []*discovery.EndorsementDescriptor{ed1, ed2, ed3},
	})
	require.Equal(t, expected, resp)

	// Scenario X: Request with a config query
	mockSup.On("Config", mock.Anything).Return(nil, errors.New("failed fetching config")).Once()
	req.Queries[0].Query = &discovery.Query_ConfigQuery{
		ConfigQuery: &discovery.ConfigQuery{},
	}
	resp, err = service.Discover(ctx, toSignedRequest(req))
	require.NoError(t, err)
	require.Contains(t, resp.GetResults()[0].GetError().GetContent(), "failed fetching config for channel channelWithAccessGranted")

	// Scenario XI: Request with a config query
	mockSup.On("Config", mock.Anything).Return(&discovery.ConfigResult{}, nil).Once()
	req.Queries[0].Query = &discovery.Query_ConfigQuery{
		ConfigQuery: &discovery.ConfigQuery{},
	}
	resp, err = service.Discover(ctx, toSignedRequest(req))
	require.NoError(t, err)
	require.NotNil(t, resp.GetResults()[0].GetConfigResult())

	// Scenario XII: Request with a membership query
	// Peers in membership view: { p0, p1, p2, p3}
	// Peers in channel view: {p1, p2, p4}
	// So that means that the returned peers for the channel should be the intersection
	// which is: {p1, p2}, but the returned peers for the local query should be
	// simply the membership view.
	peersInMembershipView := gdisc.Members{
		aliveMsg(0), aliveMsg(1), aliveMsg(2), aliveMsg(3),
	}
	peersInChannelView := gdisc.Members{
		stateInfoMsg(1), stateInfoMsg(2), stateInfoMsg(4),
	}
	// EligibleForService for an "empty" channel
	mockSup.On("EligibleForService", "", mock.Anything).Return(nil).Once()
	mockSup.On("PeersAuthorizedByCriteria", gcommon.ChannelID("channelWithAccessGranted")).Return(peersInChannelView, nil).Once()
	mockSup.On("PeersAuthorizedByCriteria", gcommon.ChannelID("channelWithSomeProblem")).Return(nil, errors.New("an error occurred")).Once()
	mockSup.On("Peers").Return(peersInMembershipView).Twice()
	mockSup.On("IdentityInfo").Return(api.PeerIdentitySet{
		idInfo(0, "O2"), idInfo(1, "O2"), idInfo(2, "O3"),
		idInfo(3, "O3"), idInfo(4, "O3"),
	}).Twice()

	req.Queries = []*discovery.Query{
		{
			Channel: "channelWithAccessGranted",
			Query: &discovery.Query_PeerQuery{
				PeerQuery: &discovery.PeerMembershipQuery{},
			},
		},
		{
			Query: &discovery.Query_LocalPeers{
				LocalPeers: &discovery.LocalPeerQuery{},
			},
		},
		{
			Channel: "channelWithSomeProblem",
			Query: &discovery.Query_PeerQuery{
				PeerQuery: &discovery.PeerMembershipQuery{
					Filter: &peer.ChaincodeInterest{},
				},
			},
		},
	}
	resp, err = service.Discover(ctx, toSignedRequest(req))
	require.NoError(t, err)
	expectedChannelResponse := &discovery.PeerMembershipResult{
		PeersByOrg: map[string]*discovery.Peers{
			"O2": {
				Peers: []*discovery.Peer{
					{
						Identity:       idInfo(1, "O2").Identity,
						StateInfo:      stateInfoMsg(1).Envelope,
						MembershipInfo: aliveMsg(1).Envelope,
					},
				},
			},
			"O3": {
				Peers: []*discovery.Peer{
					{
						Identity:       idInfo(2, "O3").Identity,
						StateInfo:      stateInfoMsg(2).Envelope,
						MembershipInfo: aliveMsg(2).Envelope,
					},
				},
			},
		},
	}
	expectedLocalResponse := &discovery.PeerMembershipResult{
		PeersByOrg: map[string]*discovery.Peers{
			"O2": {
				Peers: []*discovery.Peer{
					{
						Identity:       idInfo(0, "O2").Identity,
						MembershipInfo: aliveMsg(0).Envelope,
					},
					{
						Identity:       idInfo(1, "O2").Identity,
						MembershipInfo: aliveMsg(1).Envelope,
					},
				},
			},
			"O3": {
				Peers: []*discovery.Peer{
					{
						Identity:       idInfo(2, "O3").Identity,
						MembershipInfo: aliveMsg(2).Envelope,
					},
					{
						Identity:       idInfo(3, "O3").Identity,
						MembershipInfo: aliveMsg(3).Envelope,
					},
				},
			},
		},
	}

	require.Len(t, resp.GetResults(), 3)
	require.Len(t, resp.GetResults()[0].GetMembers().GetPeersByOrg(), 2)
	require.Len(t, resp.GetResults()[1].GetMembers().GetPeersByOrg(), 2)
	require.Equal(t, "an error occurred", resp.GetResults()[2].GetError().GetContent())

	for org, responsePeers := range resp.GetResults()[0].GetMembers().GetPeersByOrg() {
		err := peers(expectedChannelResponse.GetPeersByOrg()[org].GetPeers()).compare(responsePeers.GetPeers())
		require.NoError(t, err)
	}
	for org, responsePeers := range resp.GetResults()[1].GetMembers().GetPeersByOrg() {
		err := peers(expectedLocalResponse.GetPeersByOrg()[org].GetPeers()).compare(responsePeers.GetPeers())
		require.NoError(t, err)
	}

	// Scenario XIII: The client is eligible for channel queries but not for channel-less
	// since it's not an admin. It sends a query for a channel-less query but puts a channel in the query.
	// It should fail because channel-less query types cannot have a channel configured in them.
	req.Queries = []*discovery.Query{
		{
			Channel: "channelWithAccessGranted",
			Query: &discovery.Query_LocalPeers{
				LocalPeers: &discovery.LocalPeerQuery{},
			},
		},
	}
	resp, err = service.Discover(ctx, toSignedRequest(req))
	require.NoError(t, err)
	require.Contains(t, resp.GetResults()[0].GetError().GetContent(), "unknown or missing request type")
}

func TestValidateStructure(t *testing.T) {
	extractHash := func(ctx context.Context) []byte {
		return nil
	}
	// Scenarios I-V without TLS, scenarios VI onwards TLS

	// Scenario I: Nil request
	res, err := validateStructure(context.Background(), nil, false, extractHash)
	require.Nil(t, res)
	require.Equal(t, "nil request", err.Error())

	// Scenario II: Malformed envelope
	res, err = validateStructure(context.Background(), &discovery.SignedRequest{
		Payload: []byte{1, 2, 3},
	}, false, extractHash)
	require.Nil(t, res)
	require.Contains(t, err.Error(), "failed parsing request")

	// Scenario III: Empty request
	res, err = validateStructure(context.Background(), &discovery.SignedRequest{}, false, extractHash)
	require.Nil(t, res)
	require.Equal(t, "access denied, no authentication info in request", err.Error())

	// Scenario IV: request without a client identity
	req := &discovery.Request{
		Authentication: &discovery.AuthInfo{},
	}
	b, _ := proto.Marshal(req)
	res, err = validateStructure(context.Background(), &discovery.SignedRequest{
		Payload: b,
	}, false, extractHash)
	require.Nil(t, res)
	require.Equal(t, "access denied, client identity wasn't supplied", err.Error())

	// Scenario V: request with a client identity, should succeed because no TLS is used
	req = &discovery.Request{
		Authentication: &discovery.AuthInfo{
			ClientIdentity: []byte{1, 2, 3},
		},
	}
	b, _ = proto.Marshal(req)
	res, err = validateStructure(context.Background(), &discovery.SignedRequest{
		Payload: b,
	}, false, extractHash)
	require.NoError(t, err)
	// Ensure returned request is as before serialization to bytes
	require.True(t, proto.Equal(req, res))

	// Scenario VI: request with a client identity but with TLS enabled but client doesn't send a TLS cert
	req = &discovery.Request{
		Authentication: &discovery.AuthInfo{
			ClientIdentity: []byte{1, 2, 3},
		},
	}
	b, _ = proto.Marshal(req)
	res, err = validateStructure(context.Background(), &discovery.SignedRequest{
		Payload: b,
	}, true, extractHash)
	require.Nil(t, res)
	require.Equal(t, "client didn't send a TLS certificate", err.Error())

	// Scenario VII: request with a client identity and with TLS enabled but the TLS cert hash doesn't match
	// the computed one
	extractHash = func(ctx context.Context) []byte {
		return []byte{1, 2}
	}
	req = &discovery.Request{
		Authentication: &discovery.AuthInfo{
			ClientIdentity:    []byte{1, 2, 3},
			ClientTlsCertHash: []byte{1, 2, 3},
		},
	}
	b, _ = proto.Marshal(req)
	res, err = validateStructure(context.Background(), &discovery.SignedRequest{
		Payload: b,
	}, true, extractHash)
	require.Nil(t, res)
	require.Equal(t, "client claimed TLS hash doesn't match computed TLS hash from gRPC stream", err.Error())

	// Scenario VIII: request with a client identity and with TLS enabled and the TLS cert hash doesn't match
	// the computed one
	extractHash = func(ctx context.Context) []byte {
		return []byte{1, 2, 3}
	}
	req = &discovery.Request{
		Authentication: &discovery.AuthInfo{
			ClientIdentity:    []byte{1, 2, 3},
			ClientTlsCertHash: []byte{1, 2, 3},
		},
	}
	b, _ = proto.Marshal(req)
	res, err = validateStructure(context.Background(), &discovery.SignedRequest{
		Payload: b,
	}, true, extractHash)
	require.NoError(t, err)
	require.NotNil(t, res)
}

func TestValidateCCQuery(t *testing.T) {
	err := validateCCQuery(&discovery.ChaincodeQuery{
		Interests: []*peer.ChaincodeInterest{
			nil,
		},
	})
	require.Equal(t, "chaincode interest is nil", err.Error())
}

// Client-supplied key policies are raw protobufs that bypass the DSL parser;
// malformed ones must be rejected before they reach policy inquiry.
func TestValidateCCQueryKeyPolicies(t *testing.T) {
	signedBy := func(i int32) *common.SignaturePolicy {
		return &common.SignaturePolicy{Type: &common.SignaturePolicy_SignedBy{SignedBy: i}}
	}
	nOutOf := func(n int32, rules ...*common.SignaturePolicy) *common.SignaturePolicy {
		return &common.SignaturePolicy{Type: &common.SignaturePolicy_NOutOf_{
			NOutOf: &common.SignaturePolicy_NOutOf{N: n, Rules: rules},
		}}
	}
	anonymous := &msp.MSPPrincipal{PrincipalClassification: msp.MSPPrincipal_ANONYMITY}
	queryWithPolicy := func(rule *common.SignaturePolicy, numIdentities int) *discovery.ChaincodeQuery {
		// The last principal is unsupported by policy inquiry; it is valid as long as no rule refers to it.
		identities := make([]*msp.MSPPrincipal, numIdentities)
		identities[numIdentities-1] = anonymous
		return &discovery.ChaincodeQuery{
			Interests: []*peer.ChaincodeInterest{{
				Chaincodes: []*peer.ChaincodeCall{{
					Name: "mycc",
					KeyPolicies: []*common.SignaturePolicyEnvelope{{
						Rule:       rule,
						Identities: identities,
					}},
				}},
			}},
		}
	}

	for _, testCase := range []struct {
		name        string
		rule        *common.SignaturePolicy
		identities  int
		expectedErr string
	}{
		{name: "negative threshold", rule: nOutOf(-1, signedBy(0)), identities: 2, expectedErr: "threshold -1 is negative"},
		{name: "nested negative threshold", rule: nOutOf(1, nOutOf(-2, signedBy(0))), identities: 2, expectedErr: "threshold -2 is negative"},
		{name: "threshold without rules", rule: nOutOf(1), identities: 2, expectedErr: "zero threshold or no rules"},
		{name: "nested threshold without rules", rule: nOutOf(1, signedBy(0), nOutOf(1)), identities: 2, expectedErr: "zero threshold or no rules"},
		{name: "zero threshold", rule: nOutOf(0, signedBy(0)), identities: 2, expectedErr: "zero threshold or no rules"},
		{name: "nested zero threshold", rule: nOutOf(1, signedBy(0), nOutOf(0, signedBy(0))), identities: 2, expectedErr: "zero threshold or no rules"},
		{name: "negative principal index", rule: signedBy(-1), identities: 2, expectedErr: "index -1 out of range"},
		{name: "principal index out of range", rule: signedBy(2), identities: 2, expectedErr: "index 2 out of range"},
		{name: "referenced unsupported principal", rule: nOutOf(1, signedBy(0), signedBy(1)), identities: 2, expectedErr: "invalid principal 1: principal classification 3 is not supported"},
		{name: "empty rule", rule: &common.SignaturePolicy{}, identities: 2, expectedErr: "rule is empty"},
		{name: "nil rule", rule: nil, identities: 2, expectedErr: "rule is empty"},
		{name: "valid policy", rule: nOutOf(1, signedBy(0)), identities: 2},
		{name: "unreferenced unsupported principal", rule: signedBy(0), identities: 2},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			err := validateCCQuery(queryWithPolicy(testCase.rule, testCase.identities))
			if testCase.expectedErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, testCase.expectedErr)
			}
		})
	}
}

func wrapResult(responses ...any) *discovery.Response {
	response := &discovery.Response{}
	for _, res := range responses {
		response.Results = append(response.Results, wrapQueryResult(res))
	}
	return response
}

func wrapQueryResult(res any) *discovery.QueryResult {
	if err, isErr := res.(*discovery.Error); isErr {
		return &discovery.QueryResult{
			Result: &discovery.QueryResult_Error{
				Error: err,
			},
		}
	}
	if ccRes, isCCQuery := res.(*discovery.ChaincodeQueryResult); isCCQuery {
		return &discovery.QueryResult{
			Result: &discovery.QueryResult_CcQueryRes{
				CcQueryRes: ccRes,
			},
		}
	}
	if membRes, isMembershipQuery := res.(*discovery.PeerMembershipResult); isMembershipQuery {
		return &discovery.QueryResult{
			Result: &discovery.QueryResult_Members{
				Members: membRes,
			},
		}
	}
	if confRes, isConfQuery := res.(*discovery.ConfigResult); isConfQuery {
		return &discovery.QueryResult{
			Result: &discovery.QueryResult_ConfigResult{
				ConfigResult: confRes,
			},
		}
	}
	panic(fmt.Sprint("invalid type:", reflect.TypeOf(res)))
}

func toSignedRequest(req *discovery.Request) *discovery.SignedRequest {
	b, _ := proto.Marshal(req)
	return &discovery.SignedRequest{
		Payload: b,
	}
}

type mockSupport struct {
	mock.Mock
	peersOfChannel gdisc.Members
	// channelFetches counts the fetches of the peers of each channel.
	channelFetches map[string]int
}

func (ms *mockSupport) ConfigSequence(channel string) uint64 {
	return 0
}

func (ms *mockSupport) IdentityInfo() api.PeerIdentitySet {
	return ms.Called().Get(0).(api.PeerIdentitySet)
}

func (ms *mockSupport) ChannelExists(channel string) bool {
	return ms.Called(channel).Get(0).(bool)
}

func (ms *mockSupport) PeersOfChannel(channel gcommon.ChannelID) gdisc.Members {
	if ms.channelFetches != nil {
		ms.channelFetches[string(channel)]++
	}
	return ms.peersOfChannel
}

func (ms *mockSupport) Peers() gdisc.Members {
	return ms.Called().Get(0).(gdisc.Members)
}

func (ms *mockSupport) PeersForEndorsementWithin(work *endorsement.Work, channel gcommon.ChannelID, interest *peer.ChaincodeInterest) (*discovery.EndorsementDescriptor, error) {
	cc := interest.GetChaincodes()[0].GetName()
	if cc == "exhausting" {
		return nil, work.Charge(math.MaxUint64)
	}
	args := ms.MethodCalled("PeersForEndorsement", cc)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	// The analyzer counts a descriptor in the response before it builds it.
	desc := args.Get(0).(*discovery.EndorsementDescriptor)
	if err := work.Respond(uint64(proto.Size(desc))); err != nil {
		return nil, err
	}
	return desc, args.Error(1)
}

func (ms *mockSupport) PeersAuthorizedByCriteriaWithin(_ *endorsement.Work, chainID gcommon.ChannelID, interest *peer.ChaincodeInterest) (gdisc.Members, error) {
	args := ms.MethodCalled("PeersAuthorizedByCriteria", chainID)
	if args.Error(1) != nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(gdisc.Members), args.Error(1)
}

func (*mockSupport) Chaincodes(id gcommon.ChannelID) []*gossip.Chaincode {
	panic("implement me")
}

func (ms *mockSupport) EligibleForService(channel string, data protoutil.SignedData) error {
	return ms.Called(channel, data).Error(0)
}

func (ms *mockSupport) Config(channel string) (*discovery.ConfigResult, error) {
	args := ms.Called(channel)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*discovery.ConfigResult), args.Error(1)
}

func idInfo(id int, org string) api.PeerIdentityInfo {
	endpoint := fmt.Sprintf("p%d", id)
	return api.PeerIdentityInfo{
		PKIId:        gcommon.PKIidType(endpoint),
		Organization: api.OrgIdentityType(org),
		Identity:     api.PeerIdentityType(endpoint),
	}
}

func stateInfoMsg(id int) gdisc.NetworkMember {
	endpoint := fmt.Sprintf("p%d", id)
	pkiID := gcommon.PKIidType(endpoint)
	si := &gossip.StateInfo{
		PkiId: pkiID,
	}
	gm := &gossip.GossipMessage{
		Content: &gossip.GossipMessage_StateInfo{
			StateInfo: si,
		},
	}
	sm, _ := protoext.NoopSign(gm)
	return gdisc.NetworkMember{
		PKIid:    pkiID,
		Envelope: sm.Envelope,
	}
}

func aliveMsg(id int) gdisc.NetworkMember {
	endpoint := fmt.Sprintf("p%d", id)
	pkiID := gcommon.PKIidType(endpoint)
	am := &gossip.AliveMessage{
		Membership: &gossip.Member{
			PkiId:    pkiID,
			Endpoint: endpoint,
		},
	}
	gm := &gossip.GossipMessage{
		Content: &gossip.GossipMessage_AliveMsg{
			AliveMsg: am,
		},
	}
	sm, _ := protoext.NoopSign(gm)
	return gdisc.NetworkMember{
		PKIid:    pkiID,
		Endpoint: endpoint,
		Envelope: sm.Envelope,
	}
}

type peers []*discovery.Peer

func (ps peers) exists(p *discovery.Peer) error {
	var found bool
	for _, q := range ps {
		if proto.Equal(p, q) {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("%v wasn't found in %v", ps, p)
	}
	return nil
}

func (ps peers) compare(otherPeers peers) error {
	if len(ps) != len(otherPeers) {
		return fmt.Errorf("size mismatch: %d, %d", len(ps), len(otherPeers))
	}

	for _, p := range otherPeers {
		if err := ps.exists(p); err != nil {
			return err
		}
	}

	for _, p := range ps {
		if err := otherPeers.exists(p); err != nil {
			return err
		}
	}
	return nil
}

func TestServiceStopsForAClientThatIsGone(t *testing.T) {
	sup := &mockSupport{}
	sup.On("ChannelExists", "mychannel").Return(true)
	sup.On("EligibleForService", mock.Anything, mock.Anything).Return(nil)
	sup.On("PeersOfChannel", gcommon.ChannelID("mychannel")).Return(gdisc.Members{})
	sup.On("PeersForEndorsement", mock.Anything).Return(&discovery.EndorsementDescriptor{Chaincode: "cc"}, nil)
	service := NewService(Config{}, sup)

	query := &discovery.Query{Channel: "mychannel", Query: &discovery.Query_CcQuery{CcQuery: &discovery.ChaincodeQuery{
		Interests: []*peer.ChaincodeInterest{{Chaincodes: []*peer.ChaincodeCall{{Name: "cc"}}}},
	}}}
	req := &discovery.Request{Authentication: &discovery.AuthInfo{ClientIdentity: []byte{1, 2, 3}}, Queries: []*discovery.Query{query, query}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := service.Discover(ctx, toSignedRequest(req))
	require.ErrorIs(t, err, context.Canceled)
	sup.AssertNotCalled(t, "PeersForEndorsement", mock.Anything)
}

// A client that goes away during a query stops it before its next interest.
func TestServiceStopsAQueryForAClientThatIsGone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sup := &mockSupport{}
	sup.On("ChannelExists", "mychannel").Return(true)
	sup.On("EligibleForService", mock.Anything, mock.Anything).Return(nil)
	sup.On("PeersForEndorsement", mock.Anything).Return(&discovery.EndorsementDescriptor{Chaincode: "cc"}, nil).Run(func(mock.Arguments) { cancel() })
	service := NewService(Config{}, sup)

	interest := &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc"}}}
	query := &discovery.Query{Channel: "mychannel", Query: &discovery.Query_CcQuery{CcQuery: &discovery.ChaincodeQuery{
		Interests: []*peer.ChaincodeInterest{interest, interest, interest},
	}}}
	resp, err := service.Discover(ctx, toSignedRequest(&discovery.Request{Authentication: &discovery.AuthInfo{ClientIdentity: []byte{1, 2, 3}}, Queries: []*discovery.Query{query}}))
	require.NoError(t, err)
	require.Equal(t, "context canceled", resp.GetResults()[0].GetError().GetContent())
	sup.AssertNumberOfCalls(t, "PeersForEndorsement", 1)
}

func TestServiceValidatesPeerQueryFilter(t *testing.T) {
	sup := &mockSupport{}
	sup.On("ChannelExists", "mychannel").Return(true)
	sup.On("EligibleForService", mock.Anything, mock.Anything).Return(nil)
	sup.On("PeersOfChannel", gcommon.ChannelID("mychannel")).Return(gdisc.Members{})
	sup.On("PeersAuthorizedByCriteria", gcommon.ChannelID("mychannel")).Return(gdisc.Members{}, nil)
	sup.On("Peers").Return(gdisc.Members{})
	sup.On("IdentityInfo").Return(api.PeerIdentitySet{})
	service := NewService(Config{}, sup)

	membership := func(filter *peer.ChaincodeInterest) *discovery.Query {
		return &discovery.Query{Channel: "mychannel", Query: &discovery.Query_PeerQuery{PeerQuery: &discovery.PeerMembershipQuery{Filter: filter}}}
	}
	negative := &common.SignaturePolicyEnvelope{
		Rule:       &common.SignaturePolicy{Type: &common.SignaturePolicy_NOutOf_{NOutOf: &common.SignaturePolicy_NOutOf{N: -1}}},
		Identities: []*msp.MSPPrincipal{{}},
	}
	req := &discovery.Request{Authentication: &discovery.AuthInfo{ClientIdentity: []byte{1, 2, 3}}, Queries: []*discovery.Query{
		membership(&peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc"}, nil}}),
		membership(&peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc", KeyPolicies: []*common.SignaturePolicyEnvelope{negative}}}}),
		membership(nil),
	}}
	resp, err := service.Discover(context.Background(), toSignedRequest(req))
	require.NoError(t, err)
	require.Equal(t, "invalid filter: chaincode name in interest cannot be empty", resp.GetResults()[0].GetError().GetContent())
	require.Contains(t, resp.GetResults()[1].GetError().GetContent(), "invalid filter: invalid key policy 0 of chaincode cc")
	require.NotNil(t, resp.GetResults()[2].GetMembers())
	sup.AssertNumberOfCalls(t, "PeersAuthorizedByCriteria", 1)
}

// The membership of a channel is listed in full by every peer query, and the results of a request must
// stay below what the peer sends in a message, 100 MiB unless configured.
func TestServiceBoundsTheResponse(t *testing.T) {
	sup := &mockSupport{}
	var chaincodes []*gossip.Chaincode
	for i := range 200 {
		chaincodes = append(chaincodes, &gossip.Chaincode{Name: fmt.Sprintf("cc%d", i), Version: "1.0"})
	}
	var ids api.PeerIdentitySet
	for i := range 100 {
		pkiID := gcommon.PKIidType(fmt.Sprintf("p%d", i))
		// A peer advertising 200 chaincodes sends them in its state info envelope.
		sup.peersOfChannel = append(sup.peersOfChannel, gdisc.NetworkMember{
			PKIid: pkiID, Envelope: &gossip.Envelope{Payload: make([]byte, 4096)}, Properties: &gossip.Properties{Chaincodes: chaincodes},
		})
		ids = append(ids, api.PeerIdentityInfo{PKIId: pkiID, Organization: api.OrgIdentityType("Org1MSP"), Identity: make([]byte, 900)})
	}
	sup.On("ChannelExists", "mychannel").Return(true)
	sup.On("EligibleForService", mock.Anything, mock.Anything).Return(nil)
	sup.On("PeersAuthorizedByCriteria", gcommon.ChannelID("mychannel")).Return(sup.peersOfChannel, nil)
	sup.On("Peers").Return(sup.peersOfChannel)
	sup.On("IdentityInfo").Return(ids)

	// As many peer queries as the channel allows: 16 + 2 x 200.
	query := &discovery.Query{Channel: "mychannel", Query: &discovery.Query_PeerQuery{PeerQuery: &discovery.PeerMembershipQuery{}}}
	queries := make([]*discovery.Query, 416)
	for i := range queries {
		queries[i] = query
	}
	for _, tc := range []struct{ maxSendMsgSize, sent int }{{0, 100 << 20}, {-1, 100 << 20}, {16 << 20, 16 << 20}} {
		service := NewService(Config{MaxSendMsgSize: tc.maxSendMsgSize}, sup)
		resp, err := service.Discover(context.Background(), toSignedRequest(&discovery.Request{
			Authentication: &discovery.AuthInfo{ClientIdentity: []byte{1, 2, 3}}, Queries: queries,
		}))
		require.NoError(t, err)
		require.NotNil(t, resp.GetResults()[0].GetMembers())
		require.Contains(t, resp.GetResults()[415].GetError().GetContent(), "the response exceeds the limit")
		require.Less(t, proto.Size(resp), tc.sent)
		require.Greater(t, proto.Size(resp), tc.sent/2)
	}
}

// Results past the response limit become errors, which may use what the limit holds back, so that a
// request still gets a result for each of its queries.
func TestServiceAnswersEveryQueryPastTheResponseLimit(t *testing.T) {
	sup := &mockSupport{}
	var chaincodes []*gossip.Chaincode
	for i := range 200 {
		chaincodes = append(chaincodes, &gossip.Chaincode{Name: fmt.Sprintf("cc%d", i), Version: "1.0"})
	}
	var ids api.PeerIdentitySet
	for i := range 20 {
		pkiID := gcommon.PKIidType(fmt.Sprintf("p%d", i))
		sup.peersOfChannel = append(sup.peersOfChannel, gdisc.NetworkMember{
			PKIid: pkiID, Envelope: &gossip.Envelope{Payload: make([]byte, 300)}, Properties: &gossip.Properties{Chaincodes: chaincodes},
		})
		ids = append(ids, api.PeerIdentityInfo{PKIId: pkiID, Organization: api.OrgIdentityType("Org1MSP"), Identity: make([]byte, 300)})
	}
	sup.On("ChannelExists", "mychannel").Return(true)
	sup.On("EligibleForService", mock.Anything, mock.Anything).Return(nil)
	sup.On("PeersAuthorizedByCriteria", gcommon.ChannelID("mychannel")).Return(sup.peersOfChannel, nil)
	sup.On("Peers").Return(sup.peersOfChannel)
	sup.On("IdentityInfo").Return(ids)

	query := &discovery.Query{Channel: "mychannel", Query: &discovery.Query_PeerQuery{PeerQuery: &discovery.PeerMembershipQuery{}}}
	queries := make([]*discovery.Query, 416)
	for i := range queries {
		queries[i] = query
	}
	// A result is about 18 KB, so half of the queries fit in 4 MiB and each other one is an error.
	for _, maxSendMsgSize := range []int{4 << 20, 4<<20 + 4321, 4<<20 + 9876} {
		service := NewService(Config{MaxSendMsgSize: maxSendMsgSize}, sup)
		resp, err := service.Discover(context.Background(), toSignedRequest(&discovery.Request{
			Authentication: &discovery.AuthInfo{ClientIdentity: []byte{1, 2, 3}}, Queries: queries,
		}))
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), len(queries))
		require.NotNil(t, resp.GetResults()[0].GetMembers())
		require.Contains(t, resp.GetResults()[415].GetError().GetContent(), "the response exceeds the limit")
		require.Less(t, proto.Size(resp), maxSendMsgSize)
	}
}

// The Gateway's endorsement plans get the response limit of the peer's configured send size.
func TestServiceGatewayUsesTheConfiguredSendSize(t *testing.T) {
	sup := &mockSupport{}
	large := &discovery.EndorsementDescriptor{Chaincode: "cc", Layouts: []*discovery.Layout{{QuantitiesByGroup: map[string]uint32{strings.Repeat("G", 100<<10): 1}}}}
	sup.On("PeersForEndorsement", "cc").Return(large, nil)
	interest := &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: "cc"}}}

	_, err := NewService(Config{MaxSendMsgSize: 64 << 10}, sup).PeersForEndorsement(gcommon.ChannelID("mychannel"), interest)
	require.EqualError(t, err, fmt.Sprintf("the response exceeds the limit of %d bytes", 64<<10-1<<10))
	desc, err := NewService(Config{}, sup).PeersForEndorsement(gcommon.ChannelID("mychannel"), interest)
	require.NoError(t, err)
	require.Equal(t, large, desc)
}

// allocatedBy returns the bytes f allocates.
func allocatedBy(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// The error of a failed query and the lines logged for a request bound the client's text before formatting
// it, so that their work does not follow the size of what the client sent.
func TestServiceFormatsBoundedText(t *testing.T) {
	measure := measuresAllocations(t)
	sup := &mockSupport{}
	sup.On("ChannelExists", "mychannel").Return(true)
	sup.On("EligibleForService", mock.Anything, mock.Anything).Return(nil)
	sup.On("PeersForEndorsement", mock.Anything).Return(nil, errors.New("no peers"))
	service := NewService(Config{}, sup)

	names := make([]string, 1000000)
	for i := range names {
		names[i] = "c"
	}
	query := &discovery.Query{Channel: "mychannel", Query: &discovery.Query_CcQuery{CcQuery: &discovery.ChaincodeQuery{
		Interests: []*peer.ChaincodeInterest{{Chaincodes: []*peer.ChaincodeCall{{Name: "cc", CollectionNames: names}, {Name: "cc2"}}}},
	}}}
	state := &requestState{work: endorsement.NewWork(endorsement.RequestWorkLimit), ctx: context.Background()}
	var result *discovery.QueryResult
	allocated := allocatedBy(func() { result = service.chaincodeQuery(query, state) })
	require.Equal(t, `failed constructing descriptor for chaincodes:{name:"cc"} and 1 more chaincode calls`, result.GetError().GetContent())
	// Formatting the interest of 3 MB would allocate about 150 MiB.
	if measure {
		require.Less(t, allocated, uint64(1<<20))
	}

	hash := make([]byte, 10<<20)
	signed := toSignedRequest(&discovery.Request{Authentication: &discovery.AuthInfo{ClientIdentity: []byte{1, 2, 3}, ClientTlsCertHash: hash}})
	computed := func(context.Context) []byte { return []byte{1} }
	allocated = allocatedBy(func() {
		_, err := validateStructure(context.Background(), signed, true, computed)
		require.EqualError(t, err, "client claimed TLS hash doesn't match computed TLS hash from gRPC stream")
	})
	// Unmarshalling the hash copies it once; encoding it whole would take twice that again.
	if measure {
		require.Less(t, allocated, uint64(len(hash)+len(hash)/2))
	}
}

// The queries of a request share what gossip and the channel's config tell it, and a result is counted in
// the response before it is built, so that a query past the response limit builds nothing.
func TestServiceCountsResultsBeforeBuildingThem(t *testing.T) {
	sup := &mockSupport{}
	var ids api.PeerIdentitySet
	for i := range 200 {
		pkiID := gcommon.PKIidType(fmt.Sprintf("p%d", i))
		sup.peersOfChannel = append(sup.peersOfChannel, gdisc.NetworkMember{PKIid: pkiID, Envelope: &gossip.Envelope{Payload: make([]byte, 4096)}})
		ids = append(ids, api.PeerIdentityInfo{PKIId: pkiID, Organization: api.OrgIdentityType(fmt.Sprintf("Org%dMSP", i%10)), Identity: make([]byte, 900)})
	}
	sup.On("ChannelExists", "mychannel").Return(true)
	sup.On("EligibleForService", mock.Anything, mock.Anything).Return(nil)
	sup.On("PeersAuthorizedByCriteria", gcommon.ChannelID("mychannel")).Return(sup.peersOfChannel, nil)
	sup.On("Peers").Return(sup.peersOfChannel)
	sup.On("IdentityInfo").Return(ids)
	sup.On("Config", "mychannel").Return(&discovery.ConfigResult{Msps: map[string]*msp.FabricMSPConfig{"Org1MSP": {Name: "Org1MSP", RootCerts: [][]byte{make([]byte, 64<<10)}}}}, nil)
	service := NewService(Config{MaxSendMsgSize: 4096}, sup)

	// As many queries as a channel without chaincodes allows.
	var queries []*discovery.Query
	for range 8 {
		queries = append(queries,
			&discovery.Query{Channel: "mychannel", Query: &discovery.Query_PeerQuery{PeerQuery: &discovery.PeerMembershipQuery{}}},
			&discovery.Query{Channel: "mychannel", Query: &discovery.Query_ConfigQuery{ConfigQuery: &discovery.ConfigQuery{}}})
	}
	resp, err := service.Discover(context.Background(), toSignedRequest(&discovery.Request{Authentication: &discovery.AuthInfo{ClientIdentity: []byte{1, 2, 3}}, Queries: queries}))
	require.NoError(t, err)
	for _, result := range resp.GetResults() {
		require.Contains(t, result.GetError().GetContent(), "the response exceeds the limit")
	}
	// TestServiceCountsAMembershipOncePerRequest counts that a refused membership is not built.
	sup.AssertNumberOfCalls(t, "Peers", 1)
	sup.AssertNumberOfCalls(t, "IdentityInfo", 1)
	sup.AssertNumberOfCalls(t, "Config", 1)
}

// Once the work of a request is exhausted, a query fails before it computes anything, and a chaincode query
// fails with the text clients match for a chaincode query that fails.
func TestServiceQueriesPastTheWorkLimit(t *testing.T) {
	sup := &mockSupport{channelFetches: map[string]int{}}
	for i := range 1000 {
		sup.peersOfChannel = append(sup.peersOfChannel, gdisc.NetworkMember{PKIid: gcommon.PKIidType(fmt.Sprintf("p%d", i)), Properties: &gossip.Properties{
			Chaincodes: []*gossip.Chaincode{{Name: "cc", Version: "1.0"}},
		}})
	}
	sup.On("ChannelExists", mock.Anything).Return(true)
	sup.On("EligibleForService", mock.Anything, mock.Anything).Return(nil)
	service := NewService(Config{}, sup)

	chaincodeQuery := func(channel, cc string) *discovery.Query {
		return &discovery.Query{Channel: channel, Query: &discovery.Query_CcQuery{CcQuery: &discovery.ChaincodeQuery{
			Interests: []*peer.ChaincodeInterest{{Chaincodes: []*peer.ChaincodeCall{{Name: cc}}}},
		}}}
	}
	queries := []*discovery.Query{chaincodeQuery("A", "exhausting")}
	for range 100 {
		queries = append(queries, chaincodeQuery("B", "cc"))
	}
	queries = append(queries, &discovery.Query{Channel: "B", Query: &discovery.Query_ConfigQuery{ConfigQuery: &discovery.ConfigQuery{}}})
	resp, err := service.Discover(context.Background(), toSignedRequest(&discovery.Request{
		Authentication: &discovery.AuthInfo{ClientIdentity: []byte{1, 2, 3}}, Queries: queries,
	}))
	require.NoError(t, err)
	results := resp.GetResults()
	for _, result := range results[1:101] {
		require.Equal(t, `failed constructing descriptor for chaincodes:{name:"cc"}`, result.GetError().GetContent())
	}
	require.Equal(t, "work exceeds the limit of 17179869184 units", results[101].GetError().GetContent())
	require.Zero(t, sup.channelFetches["B"], "the peers of channel B are not fetched")
}

// A channel's membership without a filter is the same for every query of a request, so the request counts
// it once, and a query past the response limit does not look at every peer again.
func TestServiceCountsAMembershipOncePerRequest(t *testing.T) {
	sup := &mockSupport{}
	var peers gdisc.Members
	var ids api.PeerIdentitySet
	for i := range 2000 {
		pkiID := gcommon.PKIidType(fmt.Sprintf("p%d", i))
		peers = append(peers, gdisc.NetworkMember{PKIid: pkiID, Envelope: &gossip.Envelope{Payload: make([]byte, 1024)}})
		ids = append(ids, api.PeerIdentityInfo{PKIId: pkiID, Organization: api.OrgIdentityType(fmt.Sprintf("Org%dMSP", i%10)), Identity: make([]byte, 900)})
	}
	sup.On("Peers").Return(peers)
	sup.On("IdentityInfo").Return(ids)
	service := NewService(Config{}, sup)

	looksAt := func(key string) int {
		state := &requestState{memberships: map[string]membershipSize{}, work: endorsement.NewWork(endorsement.RequestWorkLimit), ctx: context.Background()}
		// No result fits in the response.
		state.work.LimitResponse(64)
		var looks int
		candidate := func(i int) (api.PeerIdentityInfo, gdisc.NetworkMember, *gossip.Envelope, bool) {
			looks++
			identity, alive, listed := state.member(peers[i].PKIid)
			return identity, alive, peers[i].Envelope, listed
		}
		// As many queries as a channel whose peers advertise 200 chaincodes allows.
		for range 416 {
			require.Contains(t, service.membership(state, key, len(peers), candidate).GetError().GetContent(), "the response exceeds the limit")
		}
		return looks
	}
	require.Equal(t, 2000, looksAt("mychannel"))
	// A membership with a filter differs between queries, so each query counts its own.
	require.Equal(t, 416*2000, looksAt(""))
}

// configSupport answers config queries with the discovery support of channel configs.
type configSupport struct {
	*mockSupport
	config *config.DiscoverySupport
}

func (cs configSupport) Config(channel string) (*discovery.ConfigResult, error) {
	return cs.config.Config(channel)
}

// Reading a channel's config, as the peer does from the config it stored, allocates at most an eighth of
// what a config result is charged.
func TestServiceChargesWhatReadingAConfigAllocates(t *testing.T) {
	measure := measuresAllocations(t)
	channelConfig, err := configtxtest.MakeChannelConfig("mychannel")
	require.NoError(t, err)
	stored := protoutil.MarshalOrPanic(channelConfig)
	support := config.NewDiscoverySupport(config.CurrentConfigGetterFunc(func(string) *common.Config {
		read := &common.Config{}
		require.NoError(t, proto.Unmarshal(stored, read))
		return read
	}))
	service := NewService(Config{}, configSupport{mockSupport: &mockSupport{}, config: support})
	query := &discovery.Query{Channel: "mychannel", Query: &discovery.Query_ConfigQuery{ConfigQuery: &discovery.ConfigQuery{}}}
	newState := func() *requestState {
		return &requestState{work: endorsement.NewWork(endorsement.RequestWorkLimit), configs: map[string]*configResult{}}
	}
	// The first query of the process also initializes the message types it uses.
	service.configQuery(query, newState())
	var result *discovery.QueryResult
	allocated := allocatedBy(func() { result = service.configQuery(query, newState()) })
	require.NotNil(t, result.GetConfigResult())
	charged := uint64(proto.Size(result)) * configWork
	if measure {
		require.LessOrEqual(t, allocated*8, charged, "allocated %d bytes, charged %d units", allocated, charged)
	}
}

// A query that fails sends nothing of what its interests counted, so the queries after it have the whole
// response left.
func TestServiceFailedQueryTakesNoResponse(t *testing.T) {
	sup := &mockSupport{}
	sup.On("ChannelExists", "mychannel").Return(true)
	sup.On("EligibleForService", mock.Anything, mock.Anything).Return(nil)
	descriptor := func(cc string, size int) *discovery.EndorsementDescriptor {
		return &discovery.EndorsementDescriptor{Chaincode: cc, Layouts: []*discovery.Layout{{QuantitiesByGroup: map[string]uint32{strings.Repeat("G", size): 1}}}}
	}
	sup.On("PeersForEndorsement", "large").Return(descriptor("large", 40<<10), nil)
	sup.On("PeersForEndorsement", "missing").Return(nil, errors.New("chaincode not found"))
	sup.On("PeersForEndorsement", "small").Return(descriptor("small", 30<<10), nil)
	const maxSendMsgSize = 64 << 10
	service := NewService(Config{MaxSendMsgSize: maxSendMsgSize}, sup)

	call := func(cc string) *peer.ChaincodeInterest {
		return &peer.ChaincodeInterest{Chaincodes: []*peer.ChaincodeCall{{Name: cc}}}
	}
	query := func(interests ...*peer.ChaincodeInterest) *discovery.Query {
		return &discovery.Query{Channel: "mychannel", Query: &discovery.Query_CcQuery{CcQuery: &discovery.ChaincodeQuery{Interests: interests}}}
	}
	resp, err := service.Discover(context.Background(), toSignedRequest(&discovery.Request{
		Authentication: &discovery.AuthInfo{ClientIdentity: []byte{1, 2, 3}},
		// The first interest takes most of the response, and is not sent, as the second fails.
		Queries: []*discovery.Query{query(call("large"), call("missing")), query(call("small"))},
	}))
	require.NoError(t, err)
	require.Equal(t, `failed constructing descriptor for chaincodes:{name:"missing"}`, resp.GetResults()[0].GetError().GetContent())
	require.Len(t, resp.GetResults()[1].GetCcQueryRes().GetContent(), 1)
	require.Less(t, proto.Size(resp), maxSendMsgSize)
}

// A result that does not fit only for its framing is replaced by an error, and gives back what it counted.
func TestServiceRefusedResultTakesNoResponse(t *testing.T) {
	const maxSendMsgSize = 64 << 10
	const resultsLimit = maxSendMsgSize - maxSendMsgSize/64
	descriptor := func(cc string, size int) *discovery.EndorsementDescriptor {
		return &discovery.EndorsementDescriptor{Chaincode: cc, Layouts: []*discovery.Layout{{QuantitiesByGroup: map[string]uint32{strings.Repeat("G", size): 1}}}}
	}
	// A descriptor that leaves fewer bytes of the results limit than the framing of its result.
	size := resultsLimit - 40
	for proto.Size(descriptor("edge", size)) < resultsLimit-4 {
		size++
	}
	sup := &mockSupport{}
	sup.On("ChannelExists", "mychannel").Return(true)
	sup.On("EligibleForService", mock.Anything, mock.Anything).Return(nil)
	sup.On("PeersForEndorsement", "edge").Return(descriptor("edge", size), nil)
	sup.On("PeersForEndorsement", "small").Return(descriptor("small", 1<<10), nil)
	service := NewService(Config{MaxSendMsgSize: maxSendMsgSize}, sup)

	query := func(cc string) *discovery.Query {
		return &discovery.Query{Channel: "mychannel", Query: &discovery.Query_CcQuery{CcQuery: &discovery.ChaincodeQuery{
			Interests: []*peer.ChaincodeInterest{{Chaincodes: []*peer.ChaincodeCall{{Name: cc}}}},
		}}}
	}
	resp, err := service.Discover(context.Background(), toSignedRequest(&discovery.Request{
		Authentication: &discovery.AuthInfo{ClientIdentity: []byte{1, 2, 3}}, Queries: []*discovery.Query{query("edge"), query("small"), query("small")},
	}))
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("the response exceeds the limit of %d bytes", resultsLimit), resp.GetResults()[0].GetError().GetContent())
	require.Len(t, resp.GetResults()[1].GetCcQueryRes().GetContent(), 1)
	require.Len(t, resp.GetResults()[2].GetCcQueryRes().GetContent(), 1)
	require.Less(t, proto.Size(resp), maxSendMsgSize)
}

// The framing that the response counts for a result covers what the encoding adds to its contents, whatever
// their size.
func TestResultFramingCoversTheEncoding(t *testing.T) {
	for _, size := range []int{0, 1, 200, 20_000, 3 << 20} {
		descriptor := &discovery.EndorsementDescriptor{Chaincode: strings.Repeat("a", size)}
		contents := proto.Size(&discovery.ChaincodeQueryResult{Content: []*discovery.EndorsementDescriptor{descriptor}})
		result := &discovery.QueryResult{Result: &discovery.QueryResult_CcQueryRes{CcQueryRes: &discovery.ChaincodeQueryResult{Content: []*discovery.EndorsementDescriptor{descriptor}}}}
		require.LessOrEqual(t, proto.Size(&discovery.Response{Results: []*discovery.QueryResult{result}}), contents+int(resultSize(result)), "%d bytes", size)
	}
	for _, size := range []int{0, 1, 200, 20_000} {
		result := wrapError(errors.New(strings.Repeat("a", size)))
		require.LessOrEqual(t, proto.Size(&discovery.Response{Results: []*discovery.QueryResult{result}}), int(resultSize(result)), "%d bytes", size)
	}
}

// The query limit stops at the peer whose chaincodes the work of the request cannot pay for.
func TestQueryLimitStopsWithTheWork(t *testing.T) {
	member := func(chaincodes ...string) gdisc.NetworkMember {
		properties := &gossip.Properties{}
		for _, name := range chaincodes {
			properties.Chaincodes = append(properties.Chaincodes, &gossip.Chaincode{Name: name})
		}
		return gdisc.NetworkMember{Properties: properties}
	}
	sup := &mockSupport{peersOfChannel: gdisc.Members{member("a", "b"), member("b")}}
	service := NewService(Config{}, sup)

	limit, err := service.queryLimit("mychannel", &requestState{work: endorsement.NewWork(endorsement.RequestWorkLimit)})
	require.NoError(t, err)
	require.Equal(t, minQueriesPerChannel+2*2, limit)

	// Enough for the peers and the chaincodes of the first.
	_, err = service.queryLimit("mychannel", &requestState{work: endorsement.NewWork(2*2048 + 2*entryWork)})
	require.ErrorContains(t, err, "work exceeds the limit")
}
