/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package inquire

import (
	"github.com/hyperledger/fabric/common/policies"
)

// ComparablePrincipalSets aggregate ComparablePrincipalSets
type ComparablePrincipalSets []ComparablePrincipalSet

// ToPrincipalSets converts this ComparablePrincipalSets to a PrincipalSets
func (cps ComparablePrincipalSets) ToPrincipalSets() policies.PrincipalSets {
	var res policies.PrincipalSets
	for _, cp := range cps {
		res = append(res, cp.ToPrincipalSet())
	}
	return res
}

// Merge returns ComparablePrincipalSets that the underlying PrincipalSets consist of
// PrincipalSets that satisfy the endorsement policies that both ComparablePrincipalSets were derived of.
// More formally speaking, let EP1 and EP2 be endorsement policies, and
// P1 and P2 be the principal sets that each principal set p in P1 satisfies EP1,
// and each principal set p in P2 satisfies EP2.
// Denote as S1 and S2 the ComparablePrincipalSets derived from EP1 and EP2 respectively.
// Then, S = Merge(S1, S2) wields ComparablePrincipalSets
// such that every ComparablePrincipalSet s in S, satisfies both EP1 and EP2.
func Merge(s1, s2 ComparablePrincipalSets) ComparablePrincipalSets {
	// A nil budget is unlimited, so there is no error.
	res, _ := MergeWithin(s1, s2, nil)
	return res
}

// MergeWithin is Merge, charging the work it does to the budget. It returns an error
// before a step that would exceed what is left of the budget. A nil budget is unlimited.
func MergeWithin(s1, s2 ComparablePrincipalSets, budget *Budget) (ComparablePrincipalSets, error) {
	idx, err := newPrincipalIndex(budget, s1, s2)
	if err != nil {
		return nil, err
	}
	f1, f2 := idx.families[0], idx.families[1]
	var res classedSets
	setsIn1ToTheContainingSetsIn2, err := idx.containedInMapping(budget, f1, f2)
	if err != nil {
		return nil, err
	}
	if err := idx.mergeMapping(budget, &res, f1, setsIn1ToTheContainingSetsIn2, f2); err != nil {
		return nil, err
	}
	// Without loss of generality, remove all principal sets in s1 that
	// are contained by principal sets in s2, in order not to have duplicates
	if f1, err = f1.excludeIndices(budget, setsIn1ToTheContainingSetsIn2.keys()); err != nil {
		return nil, err
	}
	setsIn2ToTheContainingSetsIn1, err := idx.containedInMapping(budget, f2, f1)
	if err != nil {
		return nil, err
	}
	if err := idx.mergeMapping(budget, &res, f2, setsIn2ToTheContainingSetsIn1, f1); err != nil {
		return nil, err
	}

	// Now, purge the principal sets from the original groups s1 and s2
	// that are found to contain sets from the other group.
	// The motivation is to be left with s1 and s2 that only contain sets that aren't
	// contained or contain any set of the other group.
	if f1, err = f1.excludeIndices(budget, setsIn2ToTheContainingSetsIn1.values(len(f1.sets))); err != nil {
		return nil, err
	}
	// Both masks of s2 index it as given, so they are applied together, before it is compacted.
	excluded := setsIn2ToTheContainingSetsIn1.keys()
	for j, containing := range setsIn1ToTheContainingSetsIn2.values(len(f2.sets)) {
		excluded[j] = excluded[j] || containing
	}
	if f2, err = f2.excludeIndices(budget, excluded); err != nil {
		return nil, err
	}

	// We're only left with sets that are not contained in the other sets,
	// in both sets. Therefore we should combine them to form principal sets
	// that contain both sets.
	for i := range f1.sets {
		for j := range f2.sets {
			if err := idx.mergePair(budget, &res, f1, i, f2, j); err != nil {
				return nil, err
			}
		}
	}
	return idx.reduce(budget, res)
}
