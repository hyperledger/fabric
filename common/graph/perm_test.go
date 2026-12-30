/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package graph

import (
	"errors"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPermute(t *testing.T) {
	vR := NewTreeVertex("r", nil)
	vR.Threshold = 2

	vD := vR.AddDescendant(NewTreeVertex("D", nil))
	vD.Threshold = 2
	for _, id := range []string{"A", "B", "C"} {
		vD.AddDescendant(NewTreeVertex(id, nil))
	}

	vE := vR.AddDescendant(NewTreeVertex("E", nil))
	vE.Threshold = 2
	for _, id := range []string{"a", "b", "c"} {
		vE.AddDescendant(NewTreeVertex(id, nil))
	}

	vF := vR.AddDescendant(NewTreeVertex("F", nil))
	vF.Threshold = 2
	for _, id := range []string{"1", "2", "3"} {
		vF.AddDescendant(NewTreeVertex(id, nil))
	}

	permutations := vR.ToTree().Permute(1000)
	// For a subtree with r-(D,E) we have 9 combinations (3 combinations of each subtree where D and E are the roots)
	// For a subtree with r-(D,F) we have 9 combinations from the same logic
	// For a subtree with r-(E,F) we have 9 combinations too
	// Total 27 combinations
	require.Len(t, permutations, 27)

	listCombination := func(i Iterator) []string {
		var traversal []string
		for {
			v := i.Next()
			if v == nil {
				break
			}
			traversal = append(traversal, v.Id)
		}
		return traversal
	}

	// First combination is a left most traversal on the combination graph
	expectedScan := []string{"r", "D", "E", "A", "B", "a", "b"}
	require.Equal(t, expectedScan, listCombination(permutations[0].BFS()))

	// Last combination is a right most traversal on the combination graph
	expectedScan = []string{"r", "E", "F", "b", "c", "2", "3"}
	require.Equal(t, expectedScan, listCombination(permutations[26].BFS()))
}

func TestPermuteTooManyCombinations(t *testing.T) {
	root := NewTreeVertex("r", nil)
	root.Threshold = 500
	for i := range 1000 {
		root.AddDescendant(NewTreeVertex(strconv.Itoa(i), nil))
	}
	permutations := root.ToTree().Permute(501)
	require.Len(t, permutations, 501)
}

func TestMaxDescendants(t *testing.T) {
	for _, tc := range []struct {
		n, k, bound  int
		keep         int
		combinations uint64
	}{
		{n: 10, k: 3, bound: 120, keep: 10, combinations: 120}, // C(10,3) = 120 fits exactly
		{n: 10, k: 3, bound: 119, keep: 9, combinations: 84},
		{n: 20, k: 10, bound: 1000, keep: 13, combinations: 286}, // C(14,10) = 1001
		{n: 5, k: 0, bound: 1, keep: 5, combinations: 1},
		{n: 5, k: 5, bound: 1, keep: 5, combinations: 1},
		{n: 3, k: 5, bound: 10, keep: 3, combinations: 0},
		{n: 3, k: -1, bound: 10, keep: 3, combinations: 0},
		// Below one combination, k descendants are still kept, as the threshold needs them.
		{n: 10, k: 3, bound: 0, keep: 3, combinations: 1},
		{n: 10, k: 3, bound: -5, keep: 3, combinations: 1},
	} {
		keep, combinations := maxDescendants(tc.n, tc.k, tc.bound)
		require.Equal(t, tc.keep, keep, "%+v", tc)
		require.Equal(t, tc.combinations, combinations, "%+v", tc)
	}
}

// leaves returns a root of the given threshold over n leaves.
func leaves(threshold, n int) *TreeVertex {
	root := NewTreeVertex("r", nil)
	root.Threshold = threshold
	for i := range n {
		root.AddDescendant(NewTreeVertex(strconv.Itoa(i), nil))
	}
	return root
}

func TestPermuteThresholdBoundaries(t *testing.T) {
	// A threshold of zero is met by no descendant, a threshold above the descendants by no permutation.
	require.Len(t, leaves(0, 3).ToTree().Permute(100), 1)
	require.Empty(t, leaves(0, 3).ToTree().Permute(100)[0].Root.Descendants)
	require.Empty(t, leaves(4, 3).ToTree().Permute(100))
	require.Empty(t, leaves(-1, 3).ToTree().Permute(100))
	require.Len(t, leaves(3, 3).ToTree().Permute(100), 1)
	// A bound below one combination still keeps the descendants a threshold needs.
	require.Len(t, leaves(2, 5).ToTree().Permute(0), 1)
}

func TestPermuteKeepsARandomSubset(t *testing.T) {
	permutations := leaves(10, 20).ToTree().Permute(1000)
	require.Len(t, permutations, 286)
	kept := map[string]struct{}{}
	seen := map[string]struct{}{}
	for _, p := range permutations {
		var ids []string
		for _, v := range p.Root.Descendants {
			ids = append(ids, v.Id)
			kept[v.Id] = struct{}{}
		}
		require.Len(t, ids, 10)
		key := strings.Join(ids, ",")
		require.NotContains(t, seen, key)
		seen[key] = struct{}{}
	}
	// The permutations choose 10 of the same 13 descendants.
	require.Len(t, kept, 13)
}

// countingCharger records what it is charged, and fails the charge numbered failAt.
type countingCharger struct {
	charges, failAt int
	empty           int
	visits, bytes   uint64
}

var errCharge = errors.New("over budget")

func (c *countingCharger) Charge(visits, bytes uint64) error {
	c.charges++
	if visits == 0 && bytes == 0 {
		c.empty++
	}
	if c.charges == c.failAt {
		return errCharge
	}
	c.visits += visits
	c.bytes += bytes
	return nil
}

// nested returns a root of threshold 2 over three vertices of threshold 2 over three leaves each.
func nested() *TreeVertex {
	root := NewTreeVertex("r", nil)
	root.Threshold = 2
	for _, id := range []string{"D", "E", "F"} {
		v := root.AddDescendant(NewTreeVertex(id, nil))
		v.Threshold = 2
		for i := range 3 {
			v.AddDescendant(NewTreeVertex(id+strconv.Itoa(i), nil))
		}
	}
	return root
}

func TestPermuteWithinStopsBeforeTheWork(t *testing.T) {
	ids := func(trees []*Tree) [][]string {
		var res [][]string
		for _, tree := range trees {
			var traversal []string
			for it := tree.BFS(); ; {
				v := it.Next()
				if v == nil {
					break
				}
				traversal = append(traversal, v.Id)
			}
			res = append(res, traversal)
		}
		return res
	}
	// With a charger that never fails, it is Permute.
	all := &countingCharger{}
	within, err := nested().ToTree().PermuteWithin(1000, all)
	require.NoError(t, err)
	require.Equal(t, ids(nested().ToTree().Permute(1000)), ids(within))
	require.Len(t, within, 27)

	// Each charge that fails stops the permutation with its error, before the step it was for.
	for failAt := 1; failAt <= all.charges; failAt++ {
		charger := &countingCharger{failAt: failAt}
		root := leaves(10, 20)
		res, err := root.ToTree().PermuteWithin(1000, charger)
		if failAt > charger.charges && err == nil {
			continue
		}
		require.ErrorIs(t, err, errCharge, "charge %d", failAt)
		require.Nil(t, res)
		require.Equal(t, failAt, charger.charges, "no charge after the one that failed")
		if failAt == 1 {
			// The first charge comes before pruning, so the tree is as it was.
			require.Len(t, root.Descendants, 20)
		}
	}
}

// The charger can stop a permutation at each combination it chooses, selects and clones, which are paid for at once.
func TestPermuteWithinAsksAtEachCombination(t *testing.T) {
	charger := &countingCharger{}
	permutations, err := leaves(4, 6).ToTree().PermuteWithin(100, charger)
	require.NoError(t, err)
	require.Len(t, permutations, 15)
	require.Equal(t, 3*15, charger.empty)
}

func TestPermuteWithinChargesWhatItAllocates(t *testing.T) {
	measure := measuresAllocations(t)
	deep := func() *TreeVertex {
		// MAJORITY of 7 of ANY of 3, the shape of a MAJORITY policy over organizations of three roles.
		root := NewTreeVertex("r", nil)
		root.Threshold = 4
		for i := range 7 {
			v := root.AddDescendant(NewTreeVertex(strconv.Itoa(i), nil))
			v.Threshold = 1
			for j := range 3 {
				v.AddDescendant(NewTreeVertex(strconv.Itoa(i)+"."+strconv.Itoa(j), nil))
			}
		}
		return root
	}
	for _, tc := range []struct {
		name         string
		root         *TreeVertex
		permutations int
	}{
		{name: "8 of 16", root: leaves(8, 16), permutations: 12870},
		{name: "nested", root: nested(), permutations: 27},
		{name: "4 of 7 of 1 of 3", root: deep(), permutations: 35 * 81},
	} {
		t.Run(tc.name, func(t *testing.T) {
			charger := &countingCharger{}
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			permutations, err := tc.root.ToTree().PermuteWithin(100000, charger)
			runtime.ReadMemStats(&after)
			require.NoError(t, err)
			require.Len(t, permutations, tc.permutations)
			if measure {
				require.LessOrEqual(t, after.TotalAlloc-before.TotalAlloc, charger.bytes)
			}
		})
	}
}
