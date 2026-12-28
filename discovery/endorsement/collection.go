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
)

func principalsFromCollectionConfig(ccp *peer.CollectionConfigPackage) (principalSetsByCollectionName, error) {
	principalSetsByCollections := make(principalSetsByCollectionName)
	if ccp == nil {
		return principalSetsByCollections, nil
	}
	for _, colConfig := range ccp.GetConfig() {
		staticCol := colConfig.GetStaticCollectionConfig()
		if staticCol == nil {
			// Right now we only support static collections, so if we got something else
			// we should refuse to process further
			return nil, errors.Errorf("expected a static collection but got %v instead", colConfig)
		}
		if staticCol.GetMemberOrgsPolicy() == nil {
			return nil, errors.Errorf("MemberOrgsPolicy of %s is nil", staticCol.GetName())
		}
		pol := staticCol.GetMemberOrgsPolicy().GetSignaturePolicy()
		if pol == nil {
			return nil, errors.Errorf("policy of %s is nil", staticCol.GetName())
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

// toIdentityFilter converts this principalSetsByCollectionName mapping to a filter
// which accepts or rejects identities of peers that satisfy the collections of the distinct names.
func (psbc principalSetsByCollectionName) toIdentityFilter(channel string, evaluator principalEvaluator, cc string, names []string) (identityFilter, error) {
	var principalSets policies.PrincipalSets
	for _, col := range names {
		// Each collection we're interested in should exist in the principalSetsByCollectionName mapping.
		// Otherwise, we have no way of computing a filter because we can't locate the principals the peer identities
		// need to satisfy.
		principalSet, exists := psbc[col]
		if !exists {
			return nil, errors.Errorf("collection %.256s doesn't exist in collection config for chaincode %.256s", col, cc)
		}
		principalSets = append(principalSets, principalSet)
	}
	return filterForPrincipalSets(channel, evaluator, principalSets), nil
}

// distinct returns the names without repetitions, in their order.
func distinct(names []string) []string {
	if len(names) < 2 {
		return names
	}
	seen := make(map[string]struct{}, len(names))
	res := make([]string, 0, len(names))
	for _, name := range names {
		if _, exists := seen[name]; !exists {
			seen[name] = struct{}{}
			res = append(res, name)
		}
	}
	return res
}

// memoizedEvaluator remembers which principals each identity satisfies, for the checks of one
// request on one channel, so that its interests, calls and collections check each pair once.
// It charges each check to the budget, and fails every check once the budget is exhausted.
type memoizedEvaluator struct {
	principalEvaluator
	budget    *inquire.Budget
	satisfies map[string]map[msp.MSPPrincipal_Classification]map[string]error
}

func newMemoizedEvaluator(evaluator principalEvaluator, budget *inquire.Budget) *memoizedEvaluator {
	return &memoizedEvaluator{
		principalEvaluator: evaluator,
		budget:             budget,
		satisfies:          make(map[string]map[msp.MSPPrincipal_Classification]map[string]error),
	}
}

func (me *memoizedEvaluator) SatisfiesPrincipal(channel string, identity []byte, principal *msp.MSPPrincipal) error {
	// Looking a pair up hashes the identity and the principal.
	if err := me.budget.Spend(2*visitWork + uint64(len(identity)+len(principal.GetPrincipal()))/4); err != nil {
		return err
	}
	byClassification, exists := me.satisfies[string(identity)]
	if !exists {
		byClassification = make(map[msp.MSPPrincipal_Classification]map[string]error)
		me.satisfies[string(identity)] = byClassification
	}
	results, exists := byClassification[principal.GetPrincipalClassification()]
	if !exists {
		results = make(map[string]error)
		byClassification[principal.GetPrincipalClassification()] = results
	}
	if err, checked := results[string(principal.GetPrincipal())]; checked {
		return err
	}
	// The maps keep a copy of the identity and of the principal.
	if err := me.budget.Spend(evaluationWork + 16*uint64(len(identity)+len(principal.GetPrincipal()))); err != nil {
		return err
	}
	err := me.principalEvaluator.SatisfiesPrincipal(channel, identity, principal)
	results[string(principal.GetPrincipal())] = err
	return err
}

// filterForPrincipalSets creates a filter of peer identities out of the given PrincipalSets
func filterForPrincipalSets(channel string, evaluator principalEvaluator, sets policies.PrincipalSets) identityFilter {
	return func(identity api.PeerIdentityType) bool {
		// Iterate over all principal sets and ensure each principal set
		// authorizes the identity.
		for _, principalSet := range sets {
			if !isIdentityAuthorizedByPrincipalSet(channel, evaluator, principalSet, identity) {
				return false
			}
		}
		return true
	}
}

// isIdentityAuthorizedByPrincipalSet returns whether the given identity satisfies some principal out of the given PrincipalSet
func isIdentityAuthorizedByPrincipalSet(channel string, evaluator principalEvaluator, principalSet policies.PrincipalSet, identity api.PeerIdentityType) bool {
	// We look for a principal which authorizes the identity
	// among all principals in the principalSet
	for _, principal := range principalSet {
		err := evaluator.SatisfiesPrincipal(channel, identity, principal)
		if err != nil {
			continue
		}
		// Else, err is nil, so we found a principal which authorized
		// the given identity.
		return true
	}
	return false
}
