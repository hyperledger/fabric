/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package endorsement

import (
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/common/policies"
	"github.com/hyperledger/fabric/common/policies/inquire"
	"github.com/hyperledger/fabric/gossip/api"
	"github.com/pkg/errors"
	"go.uber.org/zap/zapcore"
)

// principalsFromCollectionConfig returns the principals of each collection, charging them before they are collected.
func principalsFromCollectionConfig(ccp *peer.CollectionConfigPackage, budget *inquire.Budget) (principalSetsByCollectionName, error) {
	principalSetsByCollections := make(principalSetsByCollectionName)
	if ccp == nil {
		return principalSetsByCollections, nil
	}
	for _, colConfig := range ccp.GetConfig() {
		staticCol := colConfig.GetStaticCollectionConfig()
		if staticCol == nil {
			// Right now we only support static collections, so if we got something else
			// we should refuse to process further
			return nil, errors.Errorf("expected a static collection but got %T instead", colConfig.GetPayload())
		}
		if staticCol.GetMemberOrgsPolicy() == nil {
			return nil, errors.Errorf("MemberOrgsPolicy of %.256s is nil", staticCol.GetName())
		}
		pol := staticCol.GetMemberOrgsPolicy().GetSignaturePolicy()
		if pol == nil {
			return nil, errors.Errorf("policy of %.256s is nil", staticCol.GetName())
		}
		if err := budget.Spend(groupWork * uint64(len(pol.GetIdentities()))); err != nil {
			return nil, err
		}
		var principals policies.PrincipalSet
		// We now extract all principals from the policy
		for _, principal := range pol.GetIdentities() {
			principals = append(principals, principal)
		}
		principalSetsByCollections[staticCol.GetName()] = principals
	}
	return principalSetsByCollections, nil
}

type principalSetsByCollectionName map[string]policies.PrincipalSet

// toIdentityFilter returns a filter that accepts the identities which satisfy the collections
// of the distinct names, and how many principals it may check an identity against.
func (psbc principalSetsByCollectionName) toIdentityFilter(channel string, evaluator *memoizedEvaluator, cc string, names []string, budget *inquire.Budget) (identityFilter, int, error) {
	var principals int
	var principalSets policies.PrincipalSets
	for _, col := range names {
		if err := budget.Spend(0); err != nil {
			return nil, 0, err
		}
		// Each collection we're interested in should exist in the principalSetsByCollectionName mapping.
		// Otherwise, we have no way of computing a filter because we can't locate the principals the peer identities
		// need to satisfy.
		principalSet, exists := psbc[col]
		if !exists {
			return nil, 0, errors.Errorf("collection %.256s doesn't exist in collection config for chaincode %.256s", col, cc)
		}
		principals += len(principalSet)
		principalSets = append(principalSets, principalSet)
	}
	return filterForPrincipalSets(channel, evaluator, principalSets), principals, nil
}

// distinct returns the names, which are paid for, without repetitions, in their order.
func distinct(names []string, budget *inquire.Budget) ([]string, error) {
	if len(names) < 2 {
		return names, nil
	}
	seen := make(map[string]struct{}, len(names))
	res := make([]string, 0, len(names))
	for _, name := range names {
		if err := budget.Spend(0); err != nil {
			return nil, err
		}
		if _, exists := seen[name]; !exists {
			seen[name] = struct{}{}
			res = append(res, name)
		}
	}
	return res, nil
}

// memoizedEvaluator remembers which principals each identity satisfies, for the checks of one request on one
// channel, and charges each check to the budget.
type memoizedEvaluator struct {
	evaluator principalEvaluator
	budget    *inquire.Budget
	satisfied map[string]map[msp.MSPPrincipal_Classification]map[string]bool
}

func newMemoizedEvaluator(evaluator principalEvaluator, budget *inquire.Budget) *memoizedEvaluator {
	return &memoizedEvaluator{
		evaluator: evaluator,
		budget:    budget,
		satisfied: make(map[string]map[msp.MSPPrincipal_Classification]map[string]bool),
	}
}

// satisfies returns whether the identity satisfies the principal. An error means that the budget does not
// allow the check, so the caller must stop rather than take the identity for one that does not satisfy it.
func (me *memoizedEvaluator) satisfies(channel string, identity []byte, principal *msp.MSPPrincipal) (bool, error) {
	// Looking a pair up hashes the identity and the principal.
	if err := me.budget.Spend(2*visitWork + uint64(len(identity)+len(principal.GetPrincipal()))/4); err != nil {
		return false, err
	}
	byClassification, exists := me.satisfied[string(identity)]
	if !exists {
		byClassification = make(map[msp.MSPPrincipal_Classification]map[string]bool)
		me.satisfied[string(identity)] = byClassification
	}
	results, exists := byClassification[principal.GetPrincipalClassification()]
	if !exists {
		results = make(map[string]bool)
		byClassification[principal.GetPrincipalClassification()] = results
	}
	if satisfied, checked := results[string(principal.GetPrincipal())]; checked {
		return satisfied, nil
	}
	// The maps keep a copy of the identity and of the principal.
	if err := me.budget.Spend(evaluationWork + 16*uint64(len(identity)+len(principal.GetPrincipal()))); err != nil {
		return false, err
	}
	reason := me.evaluator.SatisfiesPrincipal(channel, identity, principal)
	if reason != nil && logger.IsEnabledFor(zapcore.DebugLevel) {
		logger.Debugf("An identity of %d bytes doesn't satisfy a %s principal of %d bytes: %.256s",
			len(identity), principal.GetPrincipalClassification(), len(principal.GetPrincipal()), reason.Error())
	}
	results[string(principal.GetPrincipal())] = reason == nil
	return reason == nil, nil
}

// filterForPrincipalSets creates a filter of peer identities out of the given PrincipalSets
func filterForPrincipalSets(channel string, evaluator *memoizedEvaluator, sets policies.PrincipalSets) identityFilter {
	return func(identity api.PeerIdentityType) (bool, error) {
		// Iterate over all principal sets and ensure each principal set
		// authorizes the identity.
		for _, principalSet := range sets {
			if authorized, err := isIdentityAuthorizedByPrincipalSet(channel, evaluator, principalSet, identity); err != nil || !authorized {
				return false, err
			}
		}
		return true, nil
	}
}

// isIdentityAuthorizedByPrincipalSet returns whether the given identity satisfies some principal out of the given PrincipalSet
func isIdentityAuthorizedByPrincipalSet(channel string, evaluator *memoizedEvaluator, principalSet policies.PrincipalSet, identity api.PeerIdentityType) (bool, error) {
	// We look for a principal which authorizes the identity
	// among all principals in the principalSet
	for _, principal := range principalSet {
		if satisfied, err := evaluator.satisfies(channel, identity, principal); err != nil || satisfied {
			return satisfied, err
		}
	}
	return false, nil
}
