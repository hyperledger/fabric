/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package graph

import (
	"math"
	"math/bits"
	"math/rand/v2"
	"slices"
)

// Charger is charged for the work of a permutation before the work is done; an error it
// returns stops the permutation.
type Charger interface {
	// Charge is given the vertices about to be visited and the bytes about to be allocated.
	Charge(visits, bytes uint64) error
}

// Allocated sizes of a vertex, with its slot among its parent's descendants, of a pointer, and of a
// permutation besides its vertices: the replaced vertex, its tree, and its slots in growing slices.
const (
	vertexBytes      = 80
	pointerBytes     = 8
	permutationBytes = 16 * pointerBytes
)

type unlimited struct{}

func (unlimited) Charge(_, _ uint64) error { return nil }

// treePermutations represents possible permutations
// of a tree
type treePermutations struct {
	combinationUpperBound  int                             // The upper bound of combinations of direct descendants.
	originalRoot           *TreeVertex                     // The root vertex of all sub-trees
	permutations           []*TreeVertex                   // The accumulated permutations
	sizes                  []uint64                        // The number of vertices of each permutation
	descendantPermutations map[*TreeVertex][][]*TreeVertex // Defines the combinations of sub-trees based on the threshold of the current vertex
	charger                Charger
}

// newTreePermutation creates a new treePermutations object with a given root vertex
func newTreePermutation(root *TreeVertex, combinationUpperBound int, charger Charger) *treePermutations {
	return &treePermutations{
		charger:                charger,
		combinationUpperBound:  combinationUpperBound,
		descendantPermutations: make(map[*TreeVertex][][]*TreeVertex),
		originalRoot:           root,
		permutations:           []*TreeVertex{root},
	}
}

// permute returns Trees that their vertices and edges all exist in the original tree who's vertex
// is the 'originalRoot' field of the treePermutations
func (tp *treePermutations) permute() ([]*Tree, error) {
	if err := tp.computeDescendantPermutations(); err != nil {
		return nil, err
	}
	sizes := make(map[*TreeVertex]uint64)
	tp.sizes = []uint64{tp.originalRoot.sizes(sizes)}
	if err := tp.charger.Charge(tp.sizes[0], tp.sizes[0]*2*pointerBytes); err != nil {
		return nil, err
	}

	it := newBFSIterator(tp.originalRoot)
	for {
		v := it.Next()
		if v == nil {
			break
		}

		if len(v.Descendants) == 0 {
			continue
		}

		// Iterate over all permutations where v exists
		// and separate them to 2 sets: a indiceSet where it exists and a indiceSet where it doesn't
		var total uint64
		for _, size := range tp.sizes {
			total = satAdd(total, size)
		}
		if err := tp.charger.Charge(total, satMul(uint64(len(tp.permutations)), 4*pointerBytes)); err != nil {
			return nil, err
		}
		var permutationsWhereVexists []*TreeVertex
		var permutationsWhereVdoesntExist []*TreeVertex
		var sizesWhereVexists, sizesWhereVdoesntExist []uint64
		for i, perm := range tp.permutations {
			if perm.Exists(v.Id) {
				permutationsWhereVexists = append(permutationsWhereVexists, perm)
				sizesWhereVexists = append(sizesWhereVexists, tp.sizes[i])
			} else {
				permutationsWhereVdoesntExist = append(permutationsWhereVdoesntExist, perm)
				sizesWhereVdoesntExist = append(sizesWhereVdoesntExist, tp.sizes[i])
			}
		}

		// Remove the permutations where v exists from the permutations
		tp.permutations = permutationsWhereVdoesntExist
		tp.sizes = sizesWhereVdoesntExist

		// Next, we replace each occurrence of a permutation where v exists,
		// with multiple occurrences of its descendants permutations
		// A clone copies the whole permutation, and then v keeps only the selected descendants.
		var cloned uint64
		for _, size := range sizesWhereVexists {
			cloned = satAdd(cloned, size)
		}
		cloned = satMul(cloned, uint64(len(tp.descendantPermutations[v])))
		clones := satMul(uint64(len(permutationsWhereVexists)), uint64(len(tp.descendantPermutations[v])))
		if err := tp.charger.Charge(satMul(cloned, 2), satAdd(satMul(cloned, vertexBytes), satMul(clones, permutationBytes))); err != nil {
			return nil, err
		}
		for i, perm := range permutationsWhereVexists {
			// For each permutation of v's descendants, clone the graph
			// and create a new graph with v replaced with the permutated graph
			// of v connected to the descendant permutation
			for _, permutation := range tp.descendantPermutations[v] {
				// The step is paid for; an empty charge lets a charger stop it between clones.
				if err := tp.charger.Charge(0, 0); err != nil {
					return nil, err
				}
				subGraph := &TreeVertex{
					Id:          v.Id,
					Data:        v.Data,
					Descendants: permutation,
				}
				newTree := perm.Clone()
				newTree.replace(v.Id, subGraph)
				// Add the new option to the permutations
				tp.permutations = append(tp.permutations, newTree)
				size := sizesWhereVexists[i] - sizes[v] + 1
				for _, u := range permutation {
					size += sizes[u]
				}
				tp.sizes = append(tp.sizes, size)
			}
		}
	}

	res := make([]*Tree, len(tp.permutations))
	for i, perm := range tp.permutations {
		res[i] = perm.ToTree()
	}
	return res, nil
}

// computeDescendantPermutations computes all possible combinations of sub-trees
// for all vertices, based on the thresholds.
func (tp *treePermutations) computeDescendantPermutations() error {
	it := newBFSIterator(tp.originalRoot)
	for {
		v := it.Next()
		if v == nil {
			return nil
		}

		// Skip leaves
		if len(v.Descendants) == 0 {
			continue
		}

		// Ensure we don't have too much combinations of descendants, by keeping a random subset of them
		n := len(v.Descendants)
		if err := tp.charger.Charge(uint64(n), uint64(n)*2*pointerBytes); err != nil {
			return err
		}
		keep, combinations := maxDescendants(n, v.Threshold, tp.combinationUpperBound)
		if keep < n {
			kept := rand.Perm(n)[:keep]
			slices.Sort(kept)
			descendants := make([]*TreeVertex, keep)
			for i, index := range kept {
				descendants[i] = v.Descendants[index]
			}
			v.Descendants = descendants
		}

		// Each combination is a slice of indices and one of the descendants they select.
		selected := satMul(combinations, uint64(max(v.Threshold, 0)))
		if err := tp.charger.Charge(selected, satMul(satAdd(selected, combinations), 2*pointerBytes)); err != nil {
			return err
		}
		// The combinations are paid for; an empty charge lets a charger stop between them.
		proceed := func() error { return tp.charger.Charge(0, 0) }
		options, err := chooseKoutOfN(len(v.Descendants), v.Threshold, proceed)
		if err != nil {
			return err
		}
		// Iterate over all options of selecting the threshold out of the descendants
		for _, el := range options {
			if err := proceed(); err != nil {
				return err
			}
			// And for each such option, append it to the current TreeVertex
			tp.descendantPermutations[v] = append(tp.descendantPermutations[v], v.selectDescendants(el.indices))
		}
	}
}

// maxDescendants returns the most of n descendants whose combinations of k do not exceed bound,
// and the number of those combinations.
func maxDescendants(n, k, bound int) (int, uint64) {
	if k < 0 || k > n {
		return n, 0
	}
	// C(m+1, k) = C(m, k) * (m+1) / (m+1-k), which stays exact and below bound * (m+1).
	m, c := k, uint64(1)
	for m < n {
		next := c * uint64(m+1) / uint64(m+1-k)
		if next > uint64(max(bound, 0)) {
			break
		}
		m, c = m+1, next
	}
	return m, c
}

// selectDescendants returns a subset of descendants according to given indices
func (v *TreeVertex) selectDescendants(indices []int) []*TreeVertex {
	r := make([]*TreeVertex, len(indices))
	i := 0
	for _, index := range indices {
		r[i] = v.Descendants[index]
		i++
	}
	return r
}

func satMul(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	if hi != 0 {
		return math.MaxUint64
	}
	return lo
}

func satAdd(a, b uint64) uint64 {
	sum, carry := bits.Add64(a, b, 0)
	if carry != 0 {
		return math.MaxUint64
	}
	return sum
}
