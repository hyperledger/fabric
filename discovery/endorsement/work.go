/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package endorsement

import (
	"github.com/hyperledger/fabric/common/policies"
	"github.com/hyperledger/fabric/common/policies/inquire"
)

// RequestWorkLimit bounds the work of answering one discovery request, or one call of the analyzer
// made outside of a request, in the units of inquire.Budget: 1.3 times the largest interest measured,
// the MAJORITY of 100 organizations.
const RequestWorkLimit = 1 << 33

// Costs, in the units of inquire.Budget, of the steps the analyzer charges besides inquiry and merging.
const (
	callWork       = 1 << 16 // looking up the metadata and the policies of a chaincode call
	nameWork       = 1 << 12 // looking up a collection name of a call, besides its bytes
	nameByteWork   = 128     // a byte of a collection name, which the lookups copy several times
	evaluationWork = 1 << 17 // checking whether a peer identity satisfies a principal
	visitWork      = 16      // visiting a peer, a chaincode or a principal while filtering
	layoutWork     = 4096    // a layout, besides its groups
	groupWork      = 1024    // a group of a layout or a peer of a group
)

// Work is the work of one request: the budget it is charged to, the principal sets of the policies it
// has inquired, and the principals it has checked peer identities against, which its interests share.
type Work struct {
	budget     *inquire.Budget
	families   map[string]inquire.ComparablePrincipalSets
	evaluators map[string]*memoizedEvaluator
}

// NewWork returns the work of a request that may take limit units.
func NewWork(limit uint64) *Work {
	return &Work{
		budget:     inquire.NewBudget(limit),
		families:   make(map[string]inquire.ComparablePrincipalSets),
		evaluators: make(map[string]*memoizedEvaluator),
	}
}

// evaluator returns the memoized evaluator of the channel.
func (w *Work) evaluator(channel string, evaluator principalEvaluator) *memoizedEvaluator {
	me, exists := w.evaluators[channel]
	if !exists {
		me = newMemoizedEvaluator(evaluator, w.budget)
		w.evaluators[channel] = me
	}
	return me
}

// principalSets returns the principal sets of the policy, inquiring each policy content once per request.
func (w *Work) principalSets(policy policies.InquireablePolicy, key string, keyed bool) (inquire.ComparablePrincipalSets, error) {
	if keyed {
		if sets, exists := w.families[key]; exists {
			return sets, nil
		}
	}
	sets, err := inquire.SatisfiedByWithin(policy, w.budget)
	if err != nil {
		return nil, err
	}
	if keyed {
		w.families[key] = sets
	}
	return sets, nil
}

// spend charges n times units to the budget of the work.
func (w *Work) spend(n, units uint64) error {
	if n != 0 && units > (1<<64-1)/n {
		return w.budget.Spend(1<<64 - 1)
	}
	return w.budget.Spend(n * units)
}
