/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package inquire

import (
	"fmt"
	"math"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/hyperledger/fabric/common/policydsl"
	"github.com/stretchr/testify/require"
)

var (
	member1 = NewComparablePrincipal(member("Org1MSP"))
	member2 = NewComparablePrincipal(member("Org2MSP"))
	member3 = NewComparablePrincipal(member("Org3MSP"))
	member4 = NewComparablePrincipal(member("Org4MSP"))
	member5 = NewComparablePrincipal(member("Org5MSP"))
	peer1   = NewComparablePrincipal(peer("Org1MSP"))
	peer2   = NewComparablePrincipal(peer("Org2MSP"))
	peer3   = NewComparablePrincipal(peer("Org3MSP"))
	peer4   = NewComparablePrincipal(peer("Org4MSP"))
	peer5   = NewComparablePrincipal(peer("Org5MSP"))
)

func TestString(t *testing.T) {
	cps := ComparablePrincipalSet{member1, member2, NewComparablePrincipal(ou("Org3MSP"))}
	require.Equal(t, "[Org1MSP.MEMBER, Org2MSP.MEMBER, Org3MSP.ou]", cps.String())
}

func TestClone(t *testing.T) {
	cps := ComparablePrincipalSet{member1, member2}
	clone := cps.Clone()
	require.Equal(t, cps, clone)
	// Nil out the first entry and ensure that it isn't reflected in the clone
	cps[0] = nil
	require.NotSame(t, cps[0], clone[0])
}

func TestMergeInclusiveWithPlurality(t *testing.T) {
	// Scenario:
	// S1 = {Org1.member, Org2.member, Org2.member}, {Org3.peer, Org4.peer}
	// S2 = {Org1.peer, Org2.peer}, {Org3.member, Org4.member}
	// Expected merge result:
	// {Org1.peer, Org2.peer, Org2.member}, {Org3.peer, Org4.peer}

	members12 := ComparablePrincipalSet{member1, member2, member2}
	members34 := ComparablePrincipalSet{member3, member4}
	peers12 := ComparablePrincipalSet{peer1, peer2}
	peers34 := ComparablePrincipalSet{peer3, peer4}

	peers12member2 := ComparablePrincipalSet{peer1, peer2, member2}

	s1 := ComparablePrincipalSets{members12, peers34}
	s2 := ComparablePrincipalSets{peers12, members34}

	merged := Merge(s1, s2)
	expected := ComparablePrincipalSets{peers12member2, peers34}
	require.Equal(t, expected, merged)

	// Shuffle the order of principal sets and ensure the result is the same
	s1 = ComparablePrincipalSets{peers34, members12}
	s2 = ComparablePrincipalSets{members34, peers12}
	merged = Merge(s1, s2)
	require.Equal(t, expected, merged)

	// Shuffle the order to the call
	merged = Merge(s2, s1)
	expected = ComparablePrincipalSets{peers34, peers12member2}
	require.Equal(t, expected, merged)
}

func TestMergeExclusiveWithPlurality(t *testing.T) {
	// Scenario:
	// S1 = {Org1.member, Org2.member, Org2.member}, {Org3.peer, Org4.peer}
	// S2 = {Org2.member, Org3.member}, {Org4.peer, Org5.peer}
	// Expected merge result:
	// {Org1.member, Org2.member, Org3.member}, {Org3.peer, Org4.peer, Org5.peer},
	// {Org1.member, Org2.member, Org4.peer, Org5.peer}, {Org3.peer, Org4.peer, Org2.member, Org3.member}

	members122 := ComparablePrincipalSet{member1, member2, member2}
	members23 := ComparablePrincipalSet{member2, member3}
	peers34 := ComparablePrincipalSet{peer3, peer4}
	peers45 := ComparablePrincipalSet{peer4, peer5}
	members1223 := ComparablePrincipalSet{member1, member2, member2, member3}
	peers345 := ComparablePrincipalSet{peer3, peer4, peer5}
	members122peers45 := ComparablePrincipalSet{member1, member2, member2, peer4, peer5}
	peers34members23 := ComparablePrincipalSet{peer3, peer4, member2, member3}

	s1 := ComparablePrincipalSets{members122, peers34}
	s2 := ComparablePrincipalSets{members23, peers45}
	merged := Merge(s1, s2)
	expected := ComparablePrincipalSets{members1223, peers345, members122peers45, peers34members23}
	require.True(t, expected.IsEqual(merged))
}

func TestMergePartialExclusiveWithPlurality(t *testing.T) {
	// Scenario:
	// S1 = {Org1.member, Org2.member}, {Org3.peer, Org4.peer, Org5.member}
	// S2 = {Org2.member, Org3.member}, {Org3.peer, Org4.member, Org4.member}, {Org4.peer, Org5.member}
	// The naive solution would be:
	// {Org1.member, Org2.member, Org3.member}, {Org3.peer, Org4.peer, Org4.member, Org5.member}, {Org3.peer, Org4.peer, Org5.member}
	// However - {Org3.peer, Org4.peer, Org4.member, Org5.member} contains {Org3.peer, Org4.peer, Org5.member}
	// So the result should be optimized, hence {Org3.peer, Org4.peer, Org4.member, Org5.member} will be omitted.
	// Expected merge result:
	// {Org1.member, Org2.member, Org3.member}, {Org3.peer, Org4.peer, Org5.member}

	members12 := ComparablePrincipalSet{member1, member2}
	members23 := ComparablePrincipalSet{member2, member3}
	peers34member5 := ComparablePrincipalSet{peer3, peer4, member5}
	peer3members44 := ComparablePrincipalSet{peer3, member4, member4}
	peer4member5 := ComparablePrincipalSet{peer4, member5}
	members123 := ComparablePrincipalSet{member1, member2, member3}

	s1 := ComparablePrincipalSets{members12, peers34member5}
	s2 := ComparablePrincipalSets{members23, peer3members44, peer4member5}
	merged := Merge(s1, s2)
	expected := ComparablePrincipalSets{members123, peers34member5}
	require.True(t, expected.IsEqual(merged))
}

func TestMergeSubsetPrincipalSets(t *testing.T) {
	member1And2 := ComparablePrincipalSets{ComparablePrincipalSet{member1, member2}}
	member1Or2 := ComparablePrincipalSets{ComparablePrincipalSet{member1}, ComparablePrincipalSet{member2}}
	merged := Merge(member1And2, member1Or2)
	expected := member1And2
	require.True(t, expected.IsEqual(merged))
}

func TestEqual(t *testing.T) {
	member1 := NewComparablePrincipal(member("Org1MSP"))
	member2 := NewComparablePrincipal(member("Org2MSP"))
	anotherMember1 := NewComparablePrincipal(member("Org1MSP"))
	require.False(t, member1.Equal(member2))
	require.True(t, member1.Equal(anotherMember1))
}

// canonical returns the sets as sorted lists of their principals, repetitions included, sorted.
func canonical(cps ComparablePrincipalSets) []string {
	res := make([]string, len(cps))
	for i, set := range cps {
		keys := make([]string, len(set))
		for k, p := range set {
			keys[k] = fmt.Sprintf("%d/%x", p.principal.GetPrincipalClassification(), p.principal.GetPrincipal())
		}
		slices.Sort(keys)
		res[i] = strings.Join(keys, ",")
	}
	slices.Sort(res)
	return res
}

func outOf(t *testing.T, k, n int, role, mspPrefix string) ComparablePrincipalSets {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("'%s%dMSP.%s'", mspPrefix, i, role)
	}
	p, err := policydsl.FromString(fmt.Sprintf("OutOf(%d, %s)", k, strings.Join(ids, ", ")))
	require.NoError(t, err)
	var res ComparablePrincipalSets
	for _, ps := range NewInquireableSignaturePolicy(p).SatisfiedBy() {
		res = append(res, NewComparablePrincipalSet(ps))
	}
	return res
}

// letters returns sets of member principals of orgs named by single letters.
func letters(sets ...string) ComparablePrincipalSets {
	res := make(ComparablePrincipalSets, len(sets))
	for i, set := range sets {
		for _, org := range set {
			res[i] = append(res[i], NewComparablePrincipal(member(string(org)+"MSP")))
		}
	}
	return res
}

func TestMergeExpectedSets(t *testing.T) {
	for _, tc := range []struct {
		s1, s2   ComparablePrincipalSets
		expected ComparablePrincipalSets
	}{
		// {A} is in both families and {P} in {P,Q}; {R,S} has to be combined with each of {Z} and {W}.
		{s1: letters("A", "PQ", "RS"), s2: letters("P", "Z", "A", "W"), expected: letters("A", "PQ", "RSZ", "RSW")},
		{s1: letters("P", "Z", "A", "W"), s2: letters("A", "PQ", "RS"), expected: letters("A", "PQ", "ZRS", "WRS")},
		{s1: letters("A", "B"), s2: letters("C", "D"), expected: letters("AC", "AD", "BC", "BD")},
		{s1: letters("A"), s2: letters("B", "A", "CA"), expected: letters("A")},
		// Principal plurality: bitsets alone collapse {A,A,B}, {A,B,B}, and {A,B}.
		{s1: letters("AB"), s2: letters("AA", "BB"), expected: letters("ABA", "ABB")},
		{s1: letters("AB"), s2: letters("AA", "B"), expected: letters("AB")},
		{s1: letters("AB"), s2: letters("AA", "AA"), expected: letters("ABA")},
	} {
		merged := Merge(tc.s1, tc.s2)
		require.Equal(t, canonical(tc.expected), canonical(merged), "%v %v", tc.s1, tc.s2)
	}
}

// covers returns whether set has a distinct principal that IsA each principal of sub.
func covers(set, sub ComparablePrincipalSet) bool {
	used := make([]bool, len(set))
	var match func(k int) bool
	match = func(k int) bool {
		if k == len(sub) {
			return true
		}
		for m, p := range set {
			if !used[m] && p.IsA(sub[k]) {
				used[m] = true
				if match(k + 1) {
					return true
				}
				used[m] = false
			}
		}
		return false
	}
	return match(0)
}

func TestMergeSetsSatisfyBothFamilies(t *testing.T) {
	universe := []*ComparablePrincipal{
		member1, member2, member3, peer1, peer2, peer3,
		NewComparablePrincipal(ou("Org1MSP")), NewComparablePrincipal(member("Org1MSP")),
		NewComparablePrincipal(identity("Org1MSP", []byte{1})), NewComparablePrincipal(identity("Org2MSP", []byte{1})),
	}
	rng := rand.New(rand.NewPCG(3, 4))
	family := func() ComparablePrincipalSets {
		s := make(ComparablePrincipalSets, 1+rng.IntN(6))
		for i := range s {
			// Repeated principals are allowed, as in policies that require two signatures of one role.
			set := make(ComparablePrincipalSet, 1+rng.IntN(3))
			for k := range set {
				set[k] = universe[rng.IntN(len(universe))]
			}
			s[i] = set
		}
		return s
	}
	for iteration := range 20000 {
		s1, s2 := family(), family()
		merged, err := MergeWithin(s1, s2, NewBudget(1<<30))
		require.NoError(t, err)
		require.NotEmpty(t, merged)
		for _, set := range merged {
			require.True(t, slices.ContainsFunc(s1, func(sub ComparablePrincipalSet) bool { return covers(set, sub) }), "iteration %d: %v %v", iteration, s1, s2)
			require.True(t, slices.ContainsFunc(s2, func(sub ComparablePrincipalSet) bool { return covers(set, sub) }), "iteration %d: %v %v", iteration, s1, s2)
		}
	}
}

func TestMergeLegitimatePolicies(t *testing.T) {
	for _, tc := range []struct {
		name   string
		s1, s2 ComparablePrincipalSets
		size   int
	}{
		// Chaincode-to-chaincode call of two chaincodes with the default MAJORITY policy of 9 orgs.
		{name: "MAJORITY of 9 twice", s1: outOf(t, 5, 9, "member", "Org"), s2: outOf(t, 5, 9, "member", "Org"), size: 126},
		{name: "MAJORITY of 12 peers and members", s1: outOf(t, 7, 12, "peer", "Org"), s2: outOf(t, 7, 12, "member", "Org"), size: 792},
		// The largest MAJORITY within the bound on the principal sets of one policy (C(15,8) = 6435),
		// with a collection policy of 2 orgs.
		{name: "MAJORITY of 15 and a 2-org collection", s1: outOf(t, 8, 15, "member", "Org"), s2: outOf(t, 1, 2, "member", "Org"), size: 5148},
	} {
		t.Run(tc.name, func(t *testing.T) {
			merged := Merge(tc.s1, tc.s2)
			require.Len(t, merged, tc.size)
		})
	}
}

func TestBudget(t *testing.T) {
	var unlimited *Budget
	require.NoError(t, unlimited.Spend(math.MaxUint64))

	b := NewBudget(10)
	require.NoError(t, b.Spend(10))
	require.NoError(t, b.Spend(0))
	require.EqualError(t, b.Spend(1), "work exceeds the limit of 10 units")
	require.EqualError(t, b.Spend(0), "work exceeds the limit of 10 units")
	require.Equal(t, uint64(10), b.Spent())

	// A charge that fails is not counted, so what was spent before it can still be read.
	b = NewBudget(10)
	require.NoError(t, b.Spend(3))
	require.EqualError(t, b.Spend(8), "work exceeds the limit of 10 units")
	require.Equal(t, uint64(3), b.Spent())
	require.EqualError(t, b.Spend(1), "work exceeds the limit of 10 units")
	require.Equal(t, uint64(3), b.Spent())

	// A budget stops at the first charge after done is closed.
	b = NewBudget(1 << 20)
	done := make(chan struct{})
	b.StopOn(done)
	require.NoError(t, b.Spend(1))
	close(done)
	require.EqualError(t, b.Spend(1), "work stopped: the request was cancelled")
	require.EqualError(t, b.Spend(0), "work stopped: the request was cancelled")
}

// mergeCharged merges s1 and s2 under a budget of limit units, and checks, if measure is set, that the
// memory it allocated was charged to the budget.
func mergeCharged(t *testing.T, measure bool, s1, s2 ComparablePrincipalSets, limit uint64) (ComparablePrincipalSets, error) {
	budget := NewBudget(limit)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	merged, err := MergeWithin(s1, s2, budget)
	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; measure {
		require.LessOrEqual(t, allocated*allocatedByteCost, budget.Spent()+1<<20, "allocated %d bytes, spent %d units", allocated, budget.Spent())
	}
	return merged, err
}

func TestMergeBudget(t *testing.T) {
	measure := measuresAllocations(t)
	const limit = 1 << 30
	const exceeded = "work exceeds the limit of 1073741824 units"
	equal := func(n int) ComparablePrincipalSets {
		res := make(ComparablePrincipalSets, n)
		for i := range res {
			res[i] = ComparablePrincipalSet{member1}
		}
		return res
	}
	orgs := func(n int) ComparablePrincipalSets {
		res := make(ComparablePrincipalSets, n)
		for i := range res {
			res[i] = ComparablePrincipalSet{NewComparablePrincipal(member(fmt.Sprintf("Org%dMSP", i)))}
		}
		return res
	}
	// long returns AND(n x P, OR(orgs)): one set per org, each with n copies of one principal.
	long := func(n, orgs int) ComparablePrincipalSets {
		// The orgs differ from those of orgs(), so that no set contains another.
		p := NewComparablePrincipal(member("PMSP"))
		res := make(ComparablePrincipalSets, orgs)
		for i := range res {
			set := make(ComparablePrincipalSet, n, n+1)
			for k := range set {
				set[k] = p
			}
			res[i] = append(set, NewComparablePrincipal(member(fmt.Sprintf("Long%dMSP", i))))
		}
		return res
	}

	t.Run("every set contained in every other", func(t *testing.T) {
		_, err := mergeCharged(t, measure, equal(10000), equal(10000), limit)
		require.EqualError(t, err, exceeded)
	})

	t.Run("long sets merged with many sets", func(t *testing.T) {
		_, err := mergeCharged(t, measure, long(20000, 50), orgs(150), limit)
		require.EqualError(t, err, exceeded)
		merged, err := mergeCharged(t, measure, long(500, 50), orgs(150), limit)
		require.NoError(t, err)
		require.Len(t, merged, 50*150-50+50)
	})

	t.Run("large identity principal", func(t *testing.T) {
		id := NewComparablePrincipal(identity("Org0MSP", make([]byte, 1<<20)))
		sets := make(ComparablePrincipalSets, 2000)
		for i := range sets {
			sets[i] = ComparablePrincipalSet{id}
		}
		merged, err := mergeCharged(t, measure, sets, orgs(2), limit)
		require.NoError(t, err)
		// Every set merged into the identity is the identity itself.
		require.Equal(t, ComparablePrincipalSets{{id}}, merged)
	})

	t.Run("budget shared by merges", func(t *testing.T) {
		s := outOf(t, 5, 9, "member", "Org")
		budget := NewBudget(limit)
		_, err := MergeWithin(s, s, budget)
		require.NoError(t, err)
		spent := budget.Spent()
		budget = NewBudget(spent + spent/2)
		_, err = MergeWithin(s, s, budget)
		require.NoError(t, err)
		_, err = MergeWithin(s, s, budget)
		require.EqualError(t, err, fmt.Sprintf("work exceeds the limit of %d units", spent+spent/2))
	})
}

// IsEqual returns whether this ComparablePrincipalSets contains the elements of the given ComparablePrincipalSets
// in some order
func (cps ComparablePrincipalSets) IsEqual(sets ComparablePrincipalSets) bool {
	return cps.IsSubset(sets) && sets.IsSubset(cps)
}

// IsSubset returns whether this ComparablePrincipalSets is a subset of the given ComparablePrincipalSets
func (cps ComparablePrincipalSets) IsSubset(sets ComparablePrincipalSets) bool {
	for _, sets1 := range cps {
		var found bool
		for _, sets2 := range sets {
			if sets1.IsEqual(sets2) {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// IsEqual returns whether this ComparablePrincipalSet contains the elements of the given ComparablePrincipalSet
// in some order
func (cps ComparablePrincipalSet) IsEqual(otherSet ComparablePrincipalSet) bool {
	return cps.isSubset(otherSet) && otherSet.isSubset(cps)
}

// isSubset returns whether every principal of this ComparablePrincipalSet is equal to one of the given set.
func (cps ComparablePrincipalSet) isSubset(set ComparablePrincipalSet) bool {
	for _, p1 := range cps {
		if !slices.ContainsFunc(set, p1.Equal) {
			return false
		}
	}
	return true
}

// mergeRepeating is MergeWithin as it was when it added a set of one family once for every set of the
// other family the set contains, which reduce then dropped.
func mergeRepeating(s1, s2 ComparablePrincipalSets) ComparablePrincipalSets {
	idx, _ := newPrincipalIndex(nil, s1, s2)
	f1, f2 := idx.families[0], idx.families[1]
	var res classedSets
	mergeMapping := func(from classedSets, mapping containment, to classedSets) {
		for i, js := range mapping {
			for _, j := range js {
				_ = idx.mergePair(nil, &res, from, i, to, j)
			}
		}
	}
	in1, _ := idx.containedInMapping(nil, f1, f2)
	mergeMapping(f1, in1, f2)
	f1, _ = f1.excludeIndices(nil, in1.keys())
	in2, _ := idx.containedInMapping(nil, f2, f1)
	mergeMapping(f2, in2, f1)
	f1, _ = f1.excludeIndices(nil, in2.values(len(f1.sets)))
	excluded := in2.keys()
	for j, containing := range in1.values(len(f2.sets)) {
		excluded[j] = excluded[j] || containing
	}
	f2, _ = f2.excludeIndices(nil, excluded)
	for i := range f1.sets {
		for j := range f2.sets {
			_ = idx.mergePair(nil, &res, f1, i, f2, j)
		}
	}
	merged, _ := idx.reduce(nil, res)
	return merged
}

func TestMergeAddsAContainingSetOnce(t *testing.T) {
	universe := []*ComparablePrincipal{
		member1, member2, member3, member4, peer1, peer2, peer3,
		NewComparablePrincipal(ou("Org1MSP")), NewComparablePrincipal(member("Org1MSP")),
		NewComparablePrincipal(identity("Org1MSP", []byte{1})), NewComparablePrincipal(identity("Org2MSP", []byte{1})),
	}
	rng := rand.New(rand.NewPCG(5, 6))
	family := func() ComparablePrincipalSets {
		s := make(ComparablePrincipalSets, 1+rng.IntN(8))
		for i := range s {
			set := make(ComparablePrincipalSet, 1+rng.IntN(4))
			for k := range set {
				set[k] = universe[rng.IntN(len(universe))]
			}
			s[i] = set
		}
		return s
	}
	for iteration := range 20000 {
		s1, s2 := family(), family()
		require.Equal(t, mergeRepeating(s1, s2), Merge(s1, s2), "iteration %d: %v %v", iteration, s1, s2)
	}

	// Each of the 6435 sets of the MAJORITY of 15 contains C(8, 2) = 28 sets of 2 of the 15.
	budget := NewBudget(1 << 32)
	merged, err := MergeWithin(outOf(t, 8, 15, "member", "Org"), outOf(t, 2, 15, "member", "Org"), budget)
	require.NoError(t, err)
	require.Len(t, merged, 6435)
}
