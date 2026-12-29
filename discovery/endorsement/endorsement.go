/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package endorsement

import (
	"fmt"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/hyperledger/fabric-protos-go-apiv2/discovery"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/common/chaincode"
	"github.com/hyperledger/fabric/common/graph"
	"github.com/hyperledger/fabric/common/policies"
	"github.com/hyperledger/fabric/common/policies/inquire"
	"github.com/hyperledger/fabric/gossip/api"
	"github.com/hyperledger/fabric/gossip/common"
	gossipdiscovery "github.com/hyperledger/fabric/gossip/discovery"
	"github.com/pkg/errors"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

var logger = flogging.MustGetLogger("discovery.endorsement")

type principalEvaluator interface {
	// SatisfiesPrincipal returns whether a given peer identity satisfies a certain principal
	// on a given channel
	SatisfiesPrincipal(channel string, identity []byte, principal *msp.MSPPrincipal) error
}

type chaincodeMetadataFetcher interface {
	// ChaincodeMetadata returns the metadata of the chaincode as appears in the ledger,
	// or nil if the channel doesn't exist, or the chaincode isn't found in the ledger
	Metadata(channel string, cc string, collections ...string) *chaincode.Metadata
}

type policyFetcher interface {
	// PoliciesByChaincode returns the chaincode policy or existing collection level policies that can be
	// inquired for which identities satisfy them
	PoliciesByChaincode(channel string, cc string, collections ...string) []policies.InquireablePolicy
}

type gossipSupport interface {
	// IdentityInfo returns identity information about peers
	IdentityInfo() api.PeerIdentitySet

	// PeersOfChannel returns the NetworkMembers considered alive
	// and also subscribed to the channel given
	PeersOfChannel(common.ChannelID) gossipdiscovery.Members

	// Peers returns the NetworkMembers considered alive
	Peers() gossipdiscovery.Members
}

type membersChaincodeMapping struct {
	members          gossipdiscovery.Members
	chaincodeMapping map[string]gossipdiscovery.NetworkMember
}

type endorsementAnalyzer struct {
	gossipSupport
	principalEvaluator
	policyFetcher
	chaincodeMetadataFetcher
}

// NewEndorsementAnalyzer constructs an NewEndorsementAnalyzer out of the given support
func NewEndorsementAnalyzer(gs gossipSupport, pf policyFetcher, pe principalEvaluator, mf chaincodeMetadataFetcher) *endorsementAnalyzer {
	return &endorsementAnalyzer{
		gossipSupport:            gs,
		policyFetcher:            pf,
		principalEvaluator:       pe,
		chaincodeMetadataFetcher: mf,
	}
}

// peerPrincipalEvaluator returns whether the member satisfies the principal, or an error if it could not check it.
type peerPrincipalEvaluator func(member gossipdiscovery.NetworkMember, principal *msp.MSPPrincipal) (bool, error)

// PeersForEndorsement returns an EndorsementDescriptor for a given set of peers, channel, and chaincode
func (ea *endorsementAnalyzer) PeersForEndorsement(channelID common.ChannelID, interest *peer.ChaincodeInterest) (*discovery.EndorsementDescriptor, error) {
	return ea.PeersForEndorsementWithin(NewWork(RequestWorkLimit), channelID, interest)
}

// PeersForEndorsementWithin is PeersForEndorsement, as part of the given work.
func (ea *endorsementAnalyzer) PeersForEndorsementWithin(w *Work, channelID common.ChannelID, interest *peer.ChaincodeInterest) (*discovery.EndorsementDescriptor, error) {
	membersAndCC, err := ea.peersByCriteria(w, channelID, interest, false)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	aliveByID, err := w.Alive(ea.Peers)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	_, identitiesByID, err := w.Identities(ea.IdentityInfo)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	// Indexing the members, choosing the alive ones and their identities are a few maps of the members.
	if err := w.spend(uint64(len(membersAndCC.members)), 3*memberWork); err != nil {
		return nil, errors.WithStack(err)
	}
	channelMembersById := membersAndCC.members.ByID()
	// Choose only the alive messages of those that have joined the channel
	var aliveMembership gossipdiscovery.Members
	for _, member := range membersAndCC.members {
		if alive, exists := aliveByID[string(member.PKIid)]; exists {
			aliveMembership = append(aliveMembership, alive)
		}
	}
	// Compute a mapping between the PKI-IDs of members to their identities
	identitiesOfMembers := make(memberIdentities, len(aliveMembership))
	for _, member := range aliveMembership {
		if identity, exists := identitiesByID[string(member.PKIid)]; exists {
			identitiesOfMembers[string(member.PKIid)] = identity.Identity
		}
	}
	principalsSets, err := ea.computePrincipalSets(w, channelID, interest)
	if err != nil {
		logger.Debugf("Principal set computation failed: %.256s", err.Error())
		return nil, errors.WithStack(err)
	}

	return ea.computeEndorsementResponse(w, &context{
		chaincode:           interest.GetChaincodes()[0].GetName(),
		channel:             string(channelID),
		principalsSets:      principalsSets,
		channelMembersById:  channelMembersById,
		aliveMembership:     aliveMembership,
		identitiesOfMembers: identitiesOfMembers,
		chaincodeMapping:    membersAndCC.chaincodeMapping,
	})
}

func (ea *endorsementAnalyzer) PeersAuthorizedByCriteria(channelID common.ChannelID, interest *peer.ChaincodeInterest) (gossipdiscovery.Members, error) {
	return ea.PeersAuthorizedByCriteriaWithin(NewWork(RequestWorkLimit), channelID, interest)
}

// PeersAuthorizedByCriteriaWithin is PeersAuthorizedByCriteria, as part of the given work.
func (ea *endorsementAnalyzer) PeersAuthorizedByCriteriaWithin(w *Work, channelID common.ChannelID, interest *peer.ChaincodeInterest) (gossipdiscovery.Members, error) {
	res, err := ea.peersByCriteria(w, channelID, interest, true)
	return res.members, err
}

func (ea *endorsementAnalyzer) peersByCriteria(w *Work, channelID common.ChannelID, interest *peer.ChaincodeInterest, excludePeersWithoutChaincode bool) (membersChaincodeMapping, error) {
	peersOfChannel, err := w.PeersOfChannel(channelID, ea.PeersOfChannel)
	if err != nil {
		return membersChaincodeMapping{}, errors.WithStack(err)
	}
	if interest == nil || len(interest.GetChaincodes()) == 0 {
		return membersChaincodeMapping{members: peersOfChannel}, nil
	}
	_, identitiesByID, err := w.Identities(ea.IdentityInfo)
	if err != nil {
		return membersChaincodeMapping{}, errors.WithStack(err)
	}
	metadataAndCollectionFilters, err := loadMetadataAndFilters(metadataAndFilterContext{
		identityInfoByID: identitiesByID,
		interest:         interest,
		chainID:          channelID,
		evaluator:        w.evaluator(string(channelID), ea),
		fetch:            ea,
		work:             w,
	})
	if err != nil {
		return membersChaincodeMapping{}, errors.WithStack(err)
	}
	metadata := metadataAndCollectionFilters.md
	// Each peer is compared with every chaincode of the calls, and checked against every collection.
	var advertised uint64
	for _, member := range peersOfChannel {
		advertised += 1 + uint64(len(member.Properties.GetChaincodes()))
	}
	if err := w.spend(advertised, visitWork*uint64(len(metadata)+metadataAndCollectionFilters.principals)); err != nil {
		return membersChaincodeMapping{}, errors.WithStack(err)
	}
	// The filtered peers and the index of those with the chaincode: up to 934 bytes per peer measured.
	if err := w.spend(uint64(len(peersOfChannel)), 4*memberWork); err != nil {
		return membersChaincodeMapping{}, errors.WithStack(err)
	}
	// Filter out peers that don't have the chaincode installed on them if required
	peersWithChaincode, err := filterMembers(w.budget, peersOfChannel, peersWithChaincode(metadata...))
	if err != nil {
		return membersChaincodeMapping{}, errors.WithStack(err)
	}
	chanMembership := peersOfChannel
	if excludePeersWithoutChaincode {
		chanMembership = peersWithChaincode
	}

	// Filter out peers that aren't authorized by the collection configs of the chaincode invocation chain
	members, err := filterMembers(w.budget, chanMembership, metadataAndCollectionFilters.isMemberAuthorized)
	if err != nil {
		return membersChaincodeMapping{}, errors.WithStack(err)
	}
	return membersChaincodeMapping{
		members:          members,
		chaincodeMapping: peersWithChaincode.ByID(),
	}, nil
}

type context struct {
	chaincode           string
	channel             string
	aliveMembership     gossipdiscovery.Members
	principalsSets      []policies.PrincipalSet
	channelMembersById  map[string]gossipdiscovery.NetworkMember
	identitiesOfMembers memberIdentities
	chaincodeMapping    map[string]gossipdiscovery.NetworkMember
}

func (ea *endorsementAnalyzer) computeEndorsementResponse(w *Work, ctx *context) (*discovery.EndorsementDescriptor, error) {
	var principals uint64
	for _, set := range ctx.principalsSets {
		principals += uint64(len(set))
	}
	if err := w.spend(principals, groupWork); err != nil {
		return nil, errors.WithStack(err)
	}
	// mapPrincipalsToGroups returns a mapping from principals to their corresponding groups.
	// groups are just human readable representations that mask the principals behind them
	principalGroups, groupsByPointer, err := mapPrincipalsToGroups(w, ctx.principalsSets)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	if err := w.spend(uint64(len(principalGroups))*uint64(len(ctx.aliveMembership)), visitWork); err != nil {
		return nil, errors.WithStack(err)
	}
	// principalsToPeersGraph computes a bipartite graph (V1 U V2 , E)
	// such that V1 is the peers, V2 are the principals,
	// and each e=(peer,principal) is in E if the peer satisfies the principal
	satGraph, err := principalsToPeersGraph(w, principalAndPeerData{
		members: ctx.aliveMembership,
		pGrps:   principalGroups,
	}, satisfiesPrincipal(w.evaluator(ctx.channel, ea), ctx.channel, ctx.identitiesOfMembers))
	if err != nil {
		return nil, errors.WithStack(err)
	}
	if err := w.spend(uint64(len(ctx.principalsSets)), layoutWork); err != nil {
		return nil, errors.WithStack(err)
	}
	layouts := computeLayouts(ctx.principalsSets, groupsByPointer, satGraph)
	// Every peer of a group is listed once, whichever layouts the group is in.
	var response uint64
	for _, v := range satGraph.peerVertices {
		groups := uint64(len(v.Neighbors()))
		if groups == 0 {
			continue
		}
		member := v.Data.(gossipdiscovery.NetworkMember)
		// endorsersByGroup lists only the peers that have the chaincode.
		if _, has := ctx.chaincodeMapping[string(member.PKIid)]; !has {
			continue
		}
		listed := len(ctx.identitiesOfMembers.identityByPKIID(member.PKIid)) + proto.Size(member.Envelope) +
			proto.Size(ctx.channelMembersById[string(member.PKIid)].Envelope) + peerEntryBytes
		response += groups * uint64(listed)
	}
	response += uint64(len(ctx.chaincode)) + peerEntryBytes
	if len(layouts) == 0 {
		return nil, errors.New("no peer combination can satisfy the endorsement policy")
	}
	// The groups and peers are returned whichever layouts are kept, so they must fit before they are listed.
	if err := w.fits(response); err != nil {
		return nil, errors.WithStack(err)
	}

	criteria := &peerMembershipCriteria{
		possibleLayouts:  layouts,
		satGraph:         satGraph,
		chanMemberById:   ctx.channelMembersById,
		idOfMembers:      ctx.identitiesOfMembers,
		chaincodeMapping: ctx.chaincodeMapping,
	}

	groupToEndorserListMapping := endorsersByGroup(criteria)
	layouts = filterOutUnsatisfiedLayouts(groupToEndorserListMapping, layouts)

	if len(layouts) == 0 {
		return nil, errors.New("required chaincodes are not installed on sufficient peers")
	}
	// The response counts the descriptor as it is returned: its groups and peers, and the layouts kept.
	for _, layout := range layouts {
		// A layout is a length-delimited field of the descriptor, with a tag of one byte.
		response += 1 + uint64(protowire.SizeBytes(proto.Size(layout)))
	}
	if err := w.Respond(response); err != nil {
		return nil, errors.WithStack(err)
	}

	return &discovery.EndorsementDescriptor{
		Chaincode:         ctx.chaincode,
		Layouts:           layouts,
		EndorsersByGroups: groupToEndorserListMapping,
	}, nil
}

func filterOutUnsatisfiedLayouts(endorsersByGroup map[string]*discovery.Peers, layouts []*discovery.Layout) []*discovery.Layout {
	// Iterate once again over all layouts and ensure every layout has enough peers in the EndorsersByGroups
	// as required by the quantity in the layout.
	filteredLayouts := make([]*discovery.Layout, 0, len(layouts))
	for _, layout := range layouts {
		var layoutInvalid bool
		for group, quantity := range layout.GetQuantitiesByGroup() {
			peerList := endorsersByGroup[group]
			if peerList == nil || len(peerList.GetPeers()) < int(quantity) {
				layoutInvalid = true
			}
		}
		if layoutInvalid {
			continue
		}
		filteredLayouts = append(filteredLayouts, layout)
	}
	return filteredLayouts
}

// distinctPolicies admits each policy content once per interest: inquiry prunes the combinations of a
// large policy at random, so two inquiries of one policy can disagree and their merge outgrow the budget.
type distinctPolicies map[string]struct{}

// keyedPolicy is a policy along with its encoding, if it has one.
type keyedPolicy struct {
	policy policies.InquireablePolicy
	key    string
	keyed  bool
}

// keyOf returns the policy with its encoding, if it has one.
func keyOf(policy policies.InquireablePolicy) keyedPolicy {
	keyed, ok := policy.(interface{ PolicyKey() string })
	if !ok {
		return keyedPolicy{policy: policy}
	}
	return keyedPolicy{policy: policy, key: keyed.PolicyKey(), keyed: true}
}

// admit returns whether no policy of the same content was admitted before.
func (d distinctPolicies) admit(kp keyedPolicy, budget *inquire.Budget) (bool, error) {
	if !kp.keyed {
		return true, nil
	}
	// The key is as long as the policy, which the request or the channel's config bounds.
	if err := budget.Spend(uint64(len(kp.key)) * 16); err != nil {
		return false, err
	}
	if _, seen := d[kp.key]; seen {
		return false, nil
	}
	d[kp.key] = struct{}{}
	return true, nil
}

// callVisit is what decides how a call adds the policies of its lookup to an interest.
type callVisit struct {
	lookup           *lookup
	disregard        bool
	withoutKeyPolicy bool
}

func computeStateBasedPrincipalSets(w *Work, chaincodes []*peer.ChaincodeCall, seen distinctPolicies, logger *flogging.FabricLogger) (inquire.ComparablePrincipalSets, error) {
	budget := w.budget
	var stateBasedCPS []inquire.ComparablePrincipalSets
	for _, chaincode := range chaincodes {
		if len(chaincode.GetKeyPolicies()) == 0 {
			continue
		}

		logger.Debugf("Chaincode call to %.256q is satisfied by %d state based policies",
			chaincode.GetName(), len(chaincode.GetKeyPolicies()))

		for _, stateBasedPolicy := range chaincode.GetKeyPolicies() {
			// Marshalling the policy into its key costs as much as admitting the key.
			if err := budget.Spend(uint64(proto.Size(stateBasedPolicy)) * 16); err != nil {
				return nil, errors.WithStack(err)
			}
			kp := keyOf(inquire.NewInquireableSignaturePolicy(stateBasedPolicy))
			admitted, err := seen.admit(kp, budget)
			if err != nil {
				return nil, errors.WithStack(err)
			}
			if !admitted {
				continue
			}
			cmpsets, err := w.principalSets(kp.policy, kp.key, kp.keyed)
			if err != nil {
				return nil, errors.WithMessage(err, "failed computing the principal sets of a state based endorsement policy")
			}
			if len(cmpsets) == 0 {
				return nil, errors.New("state based endorsement policy cannot be satisfied")
			}
			stateBasedCPS = append(stateBasedCPS, cmpsets)
		}
	}

	if len(stateBasedCPS) > 0 {
		stateBasedPrincipalSet, err := mergePrincipalSets(stateBasedCPS, budget)
		if err != nil {
			return nil, errors.WithStack(err)
		}

		logger.Debugf("Merged %d state based policies into %d principal sets", len(stateBasedCPS), len(stateBasedPrincipalSet))

		return stateBasedPrincipalSet, nil
	}

	logger.Debugf("No state based policies requested")

	return nil, nil
}

func (ea *endorsementAnalyzer) computePrincipalSets(w *Work, channelID common.ChannelID, interest *peer.ChaincodeInterest) (policies.PrincipalSets, error) {
	sessionLogger := logger.With("channel", string(channelID))
	budget := w.budget
	var inquireablePoliciesForChaincodeAndCollections []keyedPolicy
	seen := distinctPolicies{}
	visited := make(map[callVisit]struct{})
	for _, chaincode := range interest.GetChaincodes() {
		l, err := w.call(string(channelID), chaincode)
		if err != nil {
			return nil, errors.WithStack(err)
		}
		// A call that repeats an earlier one adds no policy; its key policies are added below.
		visit := callVisit{lookup: l, disregard: chaincode.GetDisregardNamespacePolicy(), withoutKeyPolicy: len(chaincode.GetKeyPolicies()) == 0}
		if _, repeated := visited[visit]; repeated {
			continue
		}
		visited[visit] = struct{}{}
		policies, err := w.policies(l, ea, string(channelID), chaincode.GetName())
		if err != nil {
			return nil, errors.WithStack(err)
		}
		if len(policies) == 0 {
			sessionLogger.Debugf("Policy for chaincode %.256q doesn't exist", chaincode.GetName())
			return nil, errors.New("policy not found")
		}
		if chaincode.GetDisregardNamespacePolicy() && len(chaincode.GetKeyPolicies()) == 0 && len(policies) == 1 {
			sessionLogger.Debugf("Client requested to disregard chaincode %.256q's policy, but it did not specify any "+
				"collection policies or key policies. This is probably a bug in the client side code, as the client should"+
				"either not specify DisregardNamespacePolicy, or specify at least one key policy or at least one collection policy", chaincode.GetName())
			return nil, errors.Errorf("requested to disregard chaincode %.256s's policy but key and collection policies are missing, either "+
				"disable DisregardNamespacePolicy or specify at least one key policy or at least one collection policy", chaincode.GetName())
		}
		if chaincode.GetDisregardNamespacePolicy() {
			if len(policies) == 1 {
				sessionLogger.Debugf("Client requested to disregard the namespace policy for chaincode %.256q,"+
					" and no collection policies are present", chaincode.GetName())
				continue
			}
			sessionLogger.Debugf("Client requested to disregard the namespace policy for chaincode %.256q,"+
				" however there exist %d collection policies taken into account", chaincode.GetName(), len(policies)-1)
			policies = policies[1:]
		}
		for _, kp := range policies {
			admitted, err := seen.admit(kp, budget)
			if err != nil {
				return nil, errors.WithStack(err)
			}
			if admitted {
				inquireablePoliciesForChaincodeAndCollections = append(inquireablePoliciesForChaincodeAndCollections, kp)
			}
		}
	}

	var cpss []inquire.ComparablePrincipalSets

	for _, kp := range inquireablePoliciesForChaincodeAndCollections {
		cmpsets, err := w.principalSets(kp.policy, kp.key, kp.keyed)
		if err != nil {
			return nil, errors.WithStack(err)
		}
		if len(cmpsets) == 0 {
			return nil, errors.New("endorsement policy cannot be satisfied")
		}
		cpss = append(cpss, cmpsets)
	}

	stateBasedCPS, err := computeStateBasedPrincipalSets(w, interest.GetChaincodes(), seen, sessionLogger)
	if err != nil {
		return nil, errors.WithStack(err)
	}

	if len(stateBasedCPS) > 0 {
		cpss = append(cpss, stateBasedCPS)
	}

	cps, err := mergePrincipalSets(cpss, budget)
	if err != nil {
		return nil, errors.WithStack(err)
	}

	sessionLogger.Debugf("Merged %d families of principal sets into %d sets", len(cpss), len(cps))

	var converted uint64
	for _, set := range cps {
		converted += 1 + uint64(len(set))
	}
	if err := w.spend(converted, groupWork); err != nil {
		return nil, errors.WithStack(err)
	}
	return cps.ToPrincipalSets(), nil
}

type metadataAndFilterContext struct {
	chainID          common.ChannelID
	interest         *peer.ChaincodeInterest
	fetch            chaincodeMetadataFetcher
	identityInfoByID map[string]api.PeerIdentityInfo
	evaluator        *memoizedEvaluator
	work             *Work
}

// metadataAndColFilter holds metadata and member filters
type metadataAndColFilter struct {
	md                 []*chaincode.Metadata
	isMemberAuthorized memberFilter
	// principals is the number of principals the filter may check a peer against.
	principals int
}

func loadMetadataAndFilters(ctx metadataAndFilterContext) (*metadataAndColFilter, error) {
	sessionLogger := logger.With("channel", string(ctx.chainID))
	var metadata []*chaincode.Metadata
	var filters []identityFilter
	var principals int
	// filtered records the lookups of the interest's calls, and whether a call has added their collection filter.
	filtered := make(map[*lookup]bool)

	for _, chaincode := range ctx.interest.GetChaincodes() {
		l, err := ctx.work.call(string(ctx.chainID), chaincode)
		if err != nil {
			return nil, errors.WithStack(err)
		}
		withFilter, repeated := filtered[l]
		if repeated && (withFilter || len(l.names) == 0 || chaincode.GetNoPrivateReads()) {
			continue
		}
		ccMD, err := ctx.work.metadata(l, ctx.fetch, string(ctx.chainID), chaincode.GetName())
		if err != nil {
			return nil, errors.WithStack(err)
		}
		if ccMD == nil {
			return nil, errors.Errorf("No metadata was found for chaincode %.256s in channel %s", chaincode.GetName(), string(ctx.chainID))
		}
		if !repeated {
			metadata = append(metadata, ccMD)
			filtered[l] = false
		}
		if len(chaincode.GetCollectionNames()) == 0 {
			sessionLogger.Debugf("No collections for %.256q, skipping", chaincode.GetName())
			continue
		}
		if chaincode.GetNoPrivateReads() {
			sessionLogger.Debugf("No private reads, skipping")
			continue
		}
		if l.collections == nil {
			// The configs were charged with the lookup; their principals are charged before they are collected.
			var identities uint64
			for _, conf := range ccMD.CollectionsConfig.GetConfig() {
				identities += uint64(len(conf.GetStaticCollectionConfig().GetMemberOrgsPolicy().GetSignaturePolicy().GetIdentities()))
			}
			if err := ctx.work.spend(identities, groupWork); err != nil {
				return nil, errors.WithStack(err)
			}
			principalSetByCollections, err := principalsFromCollectionConfig(ccMD.CollectionsConfig)
			if err != nil {
				sessionLogger.Debugf("Failed initializing collection filter for chaincode %.256q: %.256s", chaincode.GetName(), err.Error())
				return nil, errors.WithStack(err)
			}
			l.collections = principalSetByCollections
		}
		principalSetByCollections := l.collections
		// A peer is checked against the principals of the requested collections only.
		for _, name := range l.names {
			principals += len(principalSetByCollections[name])
		}
		filter, err := principalSetByCollections.toIdentityFilter(string(ctx.chainID), ctx.evaluator, chaincode.GetName(), l.names)
		if err != nil {
			sessionLogger.Debugf("Failed computing collection principal sets for chaincode %.256q due to %.256s", chaincode.GetName(), err.Error())
			return nil, errors.WithStack(err)
		}
		filters = append(filters, filter)
		filtered[l] = true
	}

	res := computeFiltersWithMetadata(filters, metadata, ctx.identityInfoByID)
	res.principals = principals
	return res, nil
}

func computeFiltersWithMetadata(filters identityFilters, metadata []*chaincode.Metadata, identityInfoByID map[string]api.PeerIdentityInfo) *metadataAndColFilter {
	if len(filters) == 0 {
		return &metadataAndColFilter{
			md:                 metadata,
			isMemberAuthorized: noopMemberFilter,
		}
	}
	filter := filters.combine().toMemberFilter(identityInfoByID)
	return &metadataAndColFilter{
		isMemberAuthorized: filter,
		md:                 metadata,
	}
}

// identityFilter accepts or rejects peer identities, or returns an error if it could not check one
type identityFilter func(api.PeerIdentityType) (bool, error)

// identityFilters aggregates multiple identityFilters
type identityFilters []identityFilter

// memberFilter accepts or rejects NetworkMembers, or returns an error if it could not check one
type memberFilter func(member gossipdiscovery.NetworkMember) (bool, error)

// noopMemberFilter accepts every NetworkMember
func noopMemberFilter(_ gossipdiscovery.NetworkMember) (bool, error) {
	return true, nil
}

// filterMembers returns the members that the filter accepts, and stops at the first it could not check.
// The caller has paid for visiting the members, so the budget is only asked whether to go on.
func filterMembers(budget *inquire.Budget, members gossipdiscovery.Members, accepts memberFilter) (gossipdiscovery.Members, error) {
	var res gossipdiscovery.Members
	for _, member := range members {
		if err := budget.Spend(0); err != nil {
			return nil, err
		}
		accepted, err := accepts(member)
		if err != nil {
			return nil, err
		}
		if accepted {
			res = append(res, member)
		}
	}
	return res, nil
}

// combine combines all identityFilters into a single identityFilter which only accepts identities
// which all the original filters accept
func (filters identityFilters) combine() identityFilter {
	return func(identity api.PeerIdentityType) (bool, error) {
		for _, f := range filters {
			if accepted, err := f(identity); err != nil || !accepted {
				return false, err
			}
		}
		return true, nil
	}
}

// toMemberFilter converts this identityFilter to a memberFilter based on the given mapping
// from PKI-ID as strings, to PeerIdentityInfo which holds the peer identities
func (idf identityFilter) toMemberFilter(identityInfoByID map[string]api.PeerIdentityInfo) memberFilter {
	return func(member gossipdiscovery.NetworkMember) (bool, error) {
		identity, exists := identityInfoByID[string(member.PKIid)]
		if !exists {
			return false, nil
		}
		return idf(identity.Identity)
	}
}

func satisfiesPrincipal(evaluator *memoizedEvaluator, channel string, identitiesOfMembers memberIdentities) peerPrincipalEvaluator {
	// The arguments of a debug line would be allocated for each pair of a peer and a principal.
	debug := logger.IsEnabledFor(zapcore.DebugLevel)
	return func(member gossipdiscovery.NetworkMember, principal *msp.MSPPrincipal) (bool, error) {
		satisfied, err := evaluator.satisfies(channel, identitiesOfMembers.identityByPKIID(member.PKIid), principal)
		if err != nil {
			return false, err
		}
		if debug {
			// TODO: log the principals in a human readable form
			logger.Debugf("Peer %x satisfies a %s principal of %d bytes: %t", member.PKIid, principal.GetPrincipalClassification(), len(principal.GetPrincipal()), satisfied)
		}
		return satisfied, nil
	}
}

type peerMembershipCriteria struct {
	satGraph         *principalPeerGraph
	idOfMembers      memberIdentities
	chanMemberById   map[string]gossipdiscovery.NetworkMember
	possibleLayouts  layouts
	chaincodeMapping map[string]gossipdiscovery.NetworkMember
}

// endorsersByGroup computes a map from groups to peers.
// Each group included, is found in some layout, which means
// that there is some principal combination that includes the corresponding
// group.
// This means that if a group isn't included in the result, there is no
// principal combination (that includes the principal corresponding to the group),
// such that there are enough peers to satisfy the principal combination.
func endorsersByGroup(criteria *peerMembershipCriteria) map[string]*discovery.Peers {
	satGraph := criteria.satGraph
	idOfMembers := criteria.idOfMembers
	chanMemberById := criteria.chanMemberById
	includedGroups := criteria.possibleLayouts.groupsSet()

	res := make(map[string]*discovery.Peers)
	// Map endorsers to their corresponding groups.
	// Iterate the principals, and put the peers into each group that corresponds with a principal vertex
	for grp, principalVertex := range satGraph.principalVertices {
		if _, exists := includedGroups[grp]; !exists {
			// If the current group is not found in any layout, skip the corresponding principal
			continue
		}
		peerList := &discovery.Peers{}
		for _, peerVertex := range principalVertex.Neighbors() {
			member := peerVertex.Data.(gossipdiscovery.NetworkMember)
			// Check if this peer has the chaincode installed
			stateInfo := chanMemberById[string(member.PKIid)]
			_, hasChaincodeInstalled := criteria.chaincodeMapping[string(stateInfo.PKIid)]
			if !hasChaincodeInstalled {
				continue
			}
			peerList.Peers = append(peerList.Peers, &discovery.Peer{
				Identity:       idOfMembers.identityByPKIID(member.PKIid),
				StateInfo:      stateInfo.Envelope,
				MembershipInfo: member.Envelope,
			})
		}

		if len(peerList.GetPeers()) > 0 {
			res[grp] = peerList
		}
	}
	return res
}

// computeLayouts computes all possible principal combinations
// that can be used to satisfy the endorsement policy, given a graph
// of available peers that maps each peer to a principal it satisfies.
// Each such a combination is called a layout, because it maps
// a group (alias for a principal) to a threshold of peers that need to endorse,
// and that satisfy the corresponding principal
func computeLayouts(principalsSets []policies.PrincipalSet, groupsByPointer map[*msp.MSPPrincipal]string, satGraph *principalPeerGraph) []*discovery.Layout {
	var layouts []*discovery.Layout
	// principalsSets is a collection of combinations of principals,
	// such that each combination (given enough peers) satisfies the endorsement policy.
	for _, principalSet := range principalsSets {
		layout := &discovery.Layout{
			QuantitiesByGroup: make(map[string]uint32),
		}
		// Since principalsSet has repetitions, each group counts the principals of the set it is an alias for.
		for _, principal := range principalSet {
			layout.QuantitiesByGroup[groupsByPointer[principal]]++
		}
		// Check that the layout can be satisfied with the current known peers
		// This is done by iterating the current layout, and ensuring that
		// each principal vertex is connected to at least <plurality> peer vertices.
		if isLayoutSatisfied(layout.GetQuantitiesByGroup(), satGraph) {
			// If so, then add the layout to the layouts, since we have enough peers to satisfy the
			// principal combination
			layouts = append(layouts, layout)
		}
	}
	return layouts
}

func isLayoutSatisfied(layout map[string]uint32, satGraph *principalPeerGraph) bool {
	for grp, plurality := range layout {
		// Do we have more than <plurality> peers connected to the principal?
		if len(satGraph.principalVertices[grp].Neighbors()) < int(plurality) {
			return false
		}
	}
	return true
}

type principalPeerGraph struct {
	peerVertices      []*graph.Vertex
	principalVertices map[string]*graph.Vertex
}

type principalAndPeerData struct {
	members gossipdiscovery.Members
	pGrps   principalGroupMapper
}

// principalsToPeersGraph charges each edge to the work before adding it, and stops at the first check that fails.
func principalsToPeersGraph(w *Work, data principalAndPeerData, satisfiesPrincipal peerPrincipalEvaluator) (*principalPeerGraph, error) {
	// Create the peer vertices
	peerVertices := make([]*graph.Vertex, len(data.members))
	for i, member := range data.members {
		peerVertices[i] = graph.NewVertex(string(member.PKIid), member)
	}

	// Create the principal vertices
	principalVertices := make(map[string]*graph.Vertex)
	for pKey, grp := range data.pGrps {
		principalVertices[grp] = graph.NewVertex(grp, pKey.toPrincipal())
	}

	// Connect principals and peers
	for _, principalVertex := range principalVertices {
		for _, peerVertex := range peerVertices {
			// If the current peer satisfies the principal, connect their corresponding vertices with an edge
			principal := principalVertex.Data.(*msp.MSPPrincipal)
			member := peerVertex.Data.(gossipdiscovery.NetworkMember)
			satisfied, err := satisfiesPrincipal(member, principal)
			if err != nil {
				return nil, err
			}
			if satisfied {
				if err := w.budget.Spend(groupWork); err != nil {
					return nil, err
				}
				peerVertex.AddNeighbor(principalVertex)
			}
		}
	}
	return &principalPeerGraph{
		peerVertices:      peerVertices,
		principalVertices: principalVertices,
	}, nil
}

// mapPrincipalsToGroups maps the principals of the sets to groups, and the principals' pointers to the
// same groups. Sets share the pointers of the principals of their policies, so most bytes are read once.
func mapPrincipalsToGroups(w *Work, principalsSets []policies.PrincipalSet) (principalGroupMapper, map[*msp.MSPPrincipal]string, error) {
	groupMapper := make(principalGroupMapper)
	groupsByPointer := make(map[*msp.MSPPrincipal]string)
	for _, principalSet := range principalsSets {
		for _, principal := range principalSet {
			if _, exists := groupsByPointer[principal]; exists {
				continue
			}
			if err := w.spend(uint64(len(principal.GetPrincipal())), principalByteWork); err != nil {
				return nil, nil, err
			}
			groupsByPointer[principal] = groupMapper.group(principalKey{
				principal: string(principal.GetPrincipal()),
				cls:       int32(principal.GetPrincipalClassification()),
			})
		}
	}
	return groupMapper, groupsByPointer, nil
}

type memberIdentities map[string]api.PeerIdentityType

func (m memberIdentities) identityByPKIID(id common.PKIidType) api.PeerIdentityType {
	return m[string(id)]
}

// principalGroupMapper maps principals to names of groups
type principalGroupMapper map[principalKey]string

func (mapper principalGroupMapper) group(principal principalKey) string {
	if grp, exists := mapper[principal]; exists {
		return grp
	}
	grp := fmt.Sprintf("G%d", len(mapper))
	mapper[principal] = grp
	return grp
}

type principalKey struct {
	cls       int32
	principal string
}

func (pk principalKey) toPrincipal() *msp.MSPPrincipal {
	return &msp.MSPPrincipal{
		PrincipalClassification: msp.MSPPrincipal_Classification(pk.cls),
		Principal:               []byte(pk.principal),
	}
}

// layouts is an aggregation of several layouts
type layouts []*discovery.Layout

// groupsSet returns a set of groups that the layouts contain
func (l layouts) groupsSet() map[string]struct{} {
	m := make(map[string]struct{})
	for _, layout := range l {
		for grp := range layout.GetQuantitiesByGroup() {
			m[grp] = struct{}{}
		}
	}
	return m
}

func peersWithChaincode(metadata ...*chaincode.Metadata) memberFilter {
	return func(member gossipdiscovery.NetworkMember) (bool, error) {
		if member.Properties == nil {
			return false, nil
		}
		for _, ccMD := range metadata {
			var found bool
			for _, cc := range member.Properties.GetChaincodes() {
				if cc.GetName() == ccMD.Name && cc.GetVersion() == ccMD.Version {
					found = true
				}
			}
			if !found {
				return false, nil
			}
		}
		return true, nil
	}
}

func mergePrincipalSets(cpss []inquire.ComparablePrincipalSets, budget *inquire.Budget) (inquire.ComparablePrincipalSets, error) {
	// Obtain the first ComparablePrincipalSet first
	var cps inquire.ComparablePrincipalSets
	cps, cpss, err := popComparablePrincipalSets(cpss)
	if err != nil {
		return nil, errors.WithStack(err)
	}

	for _, cps2 := range cpss {
		if cps, err = inquire.MergeWithin(cps, cps2, budget); err != nil {
			return nil, errors.WithStack(err)
		}
	}
	return cps, nil
}

func popComparablePrincipalSets(sets []inquire.ComparablePrincipalSets) (inquire.ComparablePrincipalSets, []inquire.ComparablePrincipalSets, error) {
	if len(sets) == 0 {
		return nil, nil, errors.New("no principal sets remained after filtering")
	}
	cps, cpss := sets[0], sets[1:]
	return cps, cpss, nil
}
