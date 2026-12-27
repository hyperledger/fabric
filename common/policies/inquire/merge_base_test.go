/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package inquire

import (
	"maps"
	"slices"
)

// The previous Merge and its helpers, verbatim but for names and the iteration order of
// baseOfMapping, are the reference the tests compare Merge with.

// baseCartesianProduct returns a basePairs that is comprised of the combination
// of every possible pair of ComparablePrincipalSet such that the first element is in s1,
// and the second element is in s2.
func baseCartesianProduct(s1, s2 ComparablePrincipalSets) basePairs {
	var res basePairs
	for _, x := range s1 {
		var set basePairs
		// For every set in the first sets,
		// combine it with every set in the second sets
		for _, y := range s2 {
			set = append(set, basePair{
				contained:  x,
				containing: y,
			})
		}
		res = append(res, set...)
	}
	return res
}

// basePair is a tuple of 2 ComparablePrincipalSets
type basePair struct {
	contained  ComparablePrincipalSet
	containing ComparablePrincipalSet
}

// baseMergeWithPlurality returns a ComparablePrincipalSet that merges the contained and containing
// ComparablePrincipalSets in the basePair while satisfying plurality requirements
func (pair basePair) baseMergeWithPlurality() ComparablePrincipalSet {
	var principalsToAdd []*ComparablePrincipal
	used := make(map[int]struct{})
	// Iterate over the contained set and for each principal
	for _, principal := range pair.contained {
		var covered bool
		// Search a principal in the containing set to cover the principal in the contained set
		for i, coveringPrincipal := range pair.containing {
			// The principal found shouldn't be used twice
			if _, isUsed := used[i]; isUsed {
				continue
			}
			// All identities that satisfy the found principal, should satisfy the covered principal as well.
			if coveringPrincipal.IsA(principal) {
				used[i] = struct{}{}
				covered = true
				break
			}
		}
		// If we haven't found a cover to the principal, it's because we already used up all the potential candidates
		// among the containing set, so just add it to the principals set to be added later.
		if !covered {
			principalsToAdd = append(principalsToAdd, principal)
		}
	}

	res := pair.containing.Clone()
	res = append(res, principalsToAdd...)
	return res
}

// basePairs aggregates []basePairs
type basePairs []basePair

// baseToMergedPrincipalSets converts the basePairs to ComparablePrincipalSets
// while taking into account plurality of each pair
func (pairs basePairs) baseToMergedPrincipalSets() ComparablePrincipalSets {
	var res ComparablePrincipalSets
	for _, pair := range pairs {
		res = append(res, pair.baseMergeWithPlurality())
	}
	return res
}

// baseOfMapping returns basePairs comprising only of the indices found in the given keys
func (cps ComparablePrincipalSets) baseOfMapping(mapping map[int][]int, sets2 ComparablePrincipalSets) basePairs {
	var res []basePair
	// The previous Merge iterated the map in random order; index order is one of the orders it took.
	for _, i := range slices.Sorted(maps.Keys(mapping)) {
		js := mapping[i]
		for _, j := range js {
			res = append(res, basePair{
				contained:  cps[i],
				containing: sets2[j],
			})
		}
	}
	return res
}

// baseExcludeIndices returns a ComparablePrincipalSets without the given indices found in the keys
func (cps ComparablePrincipalSets) baseExcludeIndices(mapping map[int][]int) ComparablePrincipalSets {
	var res ComparablePrincipalSets
	for i, set := range cps {
		if _, exists := mapping[i]; exists {
			continue
		}
		res = append(res, set)
	}
	return res
}

// Contains returns whether this ComparablePrincipalSet contains the given ComparablePrincipal.
// A ComparablePrincipalSet X contains a ComparablePrincipal y if
// there is a ComparablePrincipal x in X such that x.IsA(y).
// From here it follows that every signature set that satisfies X, also satisfies y.
func (cps ComparablePrincipalSet) baseContains(s *ComparablePrincipal) bool {
	for _, cp := range cps {
		if cp.IsA(s) {
			return true
		}
	}
	return false
}

// baseIsContainedIn returns whether this ComparablePrincipalSet is contained in the given ComparablePrincipalSet.
// More formally- a ComparablePrincipalSet X is said to be contained in ComparablePrincipalSet Y
// if for each ComparablePrincipalSet x in X there is a ComparablePrincipalSet y in Y such that y.IsA(x) is true.
// If a ComparablePrincipalSet X is contained by a ComparablePrincipalSet Y then if a signature set satisfies Y,
// it also satisfies X, because for each x in X there is a y in Y such that there exists a signature of a corresponding
// identity such that the identity satisfies y, and therefore satisfies x too.
func (cps ComparablePrincipalSet) baseIsContainedIn(set ComparablePrincipalSet) bool {
	for _, cp := range cps {
		if !set.baseContains(cp) {
			return false
		}
	}
	return true
}

// baseComputeContainedInMapping returns a mapping from the indices in the first ComparablePrincipalSets
// to the indices in the second ComparablePrincipalSets that the corresponding ComparablePrincipalSets in
// the first ComparablePrincipalSets are contained in the second ComparablePrincipalSets given.
func baseComputeContainedInMapping(s1, s2 []ComparablePrincipalSet) baseIntMapping {
	mapping := make(map[int][]int)
	for i, ps1 := range s1 {
		for j, ps2 := range s2 {
			if !ps1.baseIsContainedIn(ps2) {
				continue
			}
			mapping[i] = append(mapping[i], j)
		}
	}
	return mapping
}

// baseIntMapping maps integers to sets of integers
type baseIntMapping map[int][]int

func (im baseIntMapping) invert() baseIntMapping {
	res := make(baseIntMapping)
	for i, js := range im {
		for _, j := range js {
			res[j] = append(res[j], i)
		}
	}
	return res
}

// baseIsSubset returns whether this ComparablePrincipalSet is a subset of the given ComparablePrincipalSet
func (cps ComparablePrincipalSet) baseIsSubset(sets ComparablePrincipalSet) bool {
	for _, p1 := range cps {
		var found bool
		for _, p2 := range sets {
			if p1.Equal(p2) {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}
