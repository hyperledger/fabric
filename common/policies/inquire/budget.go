/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package inquire

import (
	"math"
	"math/bits"
	"slices"

	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/pkg/errors"
)

// Budget bounds the CPU time and the memory of the work it is charged with.
type Budget struct {
	limit     uint64
	remaining uint64
	// done, when closed, stops the work at its next charge.
	done <-chan struct{}
	// failed is the error of every charge after the first that failed.
	failed error
}

// StopOn makes the budget fail every charge once done is closed.
func (b *Budget) StopOn(done <-chan struct{}) {
	b.done = done
}

// NewBudget returns a budget of the given number of units.
func NewBudget(limit uint64) *Budget {
	return &Budget{limit: limit, remaining: limit}
}

// Spend charges units to the budget. If they exceed what is left, it returns an error,
// and the budget is exhausted: every later Spend fails too. A nil budget is unlimited.
func (b *Budget) Spend(units uint64) error {
	if b == nil {
		return nil
	}
	if b.failed != nil {
		return b.failed
	}
	if b.done != nil {
		select {
		case <-b.done:
			b.failed = errors.New("work stopped: the request was cancelled")
			return b.failed
		default:
		}
	}
	if units > b.remaining {
		b.failed = errors.Errorf("work exceeds the limit of %d units", b.limit)
		return b.failed
	}
	b.remaining -= units
	return nil
}

// Spent returns the units charged to the budget, which does not include a charge that failed.
func (b *Budget) Spent() uint64 {
	if b == nil {
		return 0
	}
	return b.limit - b.remaining
}

// refund returns units that were charged for work that turned out not to be needed.
func (b *Budget) refund(units uint64) {
	if b != nil && b.failed == nil {
		b.remaining += units
	}
}

// Costs in budget units. A budget of n units allocates at most n/8 bytes, and the other costs
// keep CPU time under half a nanosecond per unit on the worst shapes measured for each step of Merge.
const (
	allocatedByteCost = 8    // bounds the memory allocated under a budget to an eighth of its units
	wordCost          = 2    // one 64-bit word of a bitset operation
	lookupCost        = 32   // finding the class of a principal by its pointer
	isACost           = 16   // one IsA call, besides comparing the bytes of the principals
	comparedBytes     = 8    // bytes of principals IsA compares per unit
	mergedSetCost     = 2048 // appending a merged set to the result, besides building it
	visitCost         = 32   // visiting a vertex of a policy tree
	graphVertexBytes  = 192  // a vertex of a policy tree, its id and its slot among its parent's descendants
	principalBytes    = 2048 // a comparable principal and the messages it unmarshals, besides their bytes
)

// classedSets are principal sets along with the class of each of their principals.
type classedSets struct {
	sets    ComparablePrincipalSets
	classes [][]int
}

func (cs *classedSets) add(set ComparablePrincipalSet, classes []int) {
	cs.sets = append(cs.sets, set)
	cs.classes = append(cs.classes, classes)
}

func (cs classedSets) excludeIndices(budget *Budget, excluded []bool) (classedSets, error) {
	if err := budget.Spend(satMul(uint64(len(cs.sets)), 48*allocatedByteCost)); err != nil {
		return classedSets{}, err
	}
	res := classedSets{
		sets:    make(ComparablePrincipalSets, 0, len(cs.sets)),
		classes: make([][]int, 0, len(cs.sets)),
	}
	for i := range cs.sets {
		if i >= len(excluded) || !excluded[i] {
			res.add(cs.sets[i], cs.classes[i])
		}
	}
	return res, nil
}

// containment maps each index of some sets to the indices of the sets of another family that contain it.
type containment [][]int

// keys returns which indices of the first family are contained in some set.
func (c containment) keys() []bool {
	res := make([]bool, len(c))
	for i, js := range c {
		res[i] = len(js) > 0
	}
	return res
}

// values returns which of the n indices of the second family contain some set.
func (c containment) values(n int) []bool {
	res := make([]bool, n)
	for _, js := range c {
		for _, j := range js {
			res[j] = true
		}
	}
	return res
}

// principalIndex numbers the distinct principals of two families of principal sets, and records which
// satisfy which, so that set containment is a few bitset operations. Equal principals share a number.
type principalIndex struct {
	reps  []*ComparablePrincipal
	words int
	// satisfiedBy[x] has bit y set when principal y IsA principal x.
	satisfiedBy [][]uint64
	families    [2]classedSets
}

func newPrincipalIndex(budget *Budget, s1, s2 ComparablePrincipalSets) (*principalIndex, error) {
	idx := &principalIndex{}
	// Sets derived from one policy share the principal they name, so most lookups find the pointer.
	byPointer := make(map[*msp.MSPPrincipal]int)
	byContent := make(map[string]int)
	var principalBytes uint64
	for f, family := range [2]ComparablePrincipalSets{s1, s2} {
		n := principalCount(family)
		if err := budget.Spend(satAdd(satMul(n, lookupCost+8*allocatedByteCost), satMul(uint64(len(family)), 24*allocatedByteCost))); err != nil {
			return nil, err
		}
		cs := classedSets{sets: family, classes: make([][]int, len(family))}
		for i, set := range family {
			cs.classes[i] = make([]int, len(set))
			for k, p := range set {
				c, exists := byPointer[p.principal]
				if !exists {
					// The key, the map entries and the representative, which the map growth may double.
					raw := p.principal.GetPrincipal()
					if err := budget.Spend(satMul(2*uint64(len(raw))+512, allocatedByteCost)); err != nil {
						return nil, err
					}
					key := append(make([]byte, 0, len(raw)+1), byte(p.principal.GetPrincipalClassification()))
					key = append(key, raw...)
					if c, exists = byContent[string(key)]; !exists {
						c = len(idx.reps)
						byContent[string(key)] = c
						idx.reps = append(idx.reps, p)
						principalBytes += uint64(len(raw))
					}
					byPointer[p.principal] = c
				}
				cs.classes[i][k] = c
			}
		}
		idx.families[f] = cs
	}

	u := uint64(len(idx.reps))
	idx.words = (len(idx.reps) + 63) / 64
	// IsA compares MSP IDs and identities, so every principal's bytes may be compared once per principal.
	isAs := satAdd(satMul(satMul(u, u), isACost), satMul(u, principalBytes/comparedBytes))
	if err := budget.Spend(satAdd(isAs, idx.bitsetsCost(len(idx.reps)))); err != nil {
		return nil, err
	}
	backing := make([]uint64, len(idx.reps)*idx.words)
	idx.satisfiedBy = make([][]uint64, len(idx.reps))
	for x, px := range idx.reps {
		idx.satisfiedBy[x] = backing[x*idx.words : (x+1)*idx.words]
		for y, py := range idx.reps {
			if py.IsA(px) {
				idx.satisfiedBy[x][y/64] |= 1 << (y % 64)
			}
		}
	}
	return idx, nil
}

func (idx *principalIndex) bitsetsCost(sets int) uint64 {
	return satMul(satMul(uint64(sets), uint64(idx.words)), 8*allocatedByteCost)
}

// bitsets returns, for every set, the bitset of the classes of its principals
// and whether that set contains any repeated principal class.
func (idx *principalIndex) bitsets(budget *Budget, cs classedSets) ([][]uint64, []bool, error) {
	cost := satAdd(idx.bitsetsCost(len(cs.sets)), satMul(uint64(len(cs.sets)), 25*allocatedByteCost))
	for _, classes := range cs.classes {
		cost = satAdd(cost, uint64(len(classes))*wordCost)
	}
	if err := budget.Spend(cost); err != nil {
		return nil, nil, err
	}
	backing := make([]uint64, len(cs.sets)*idx.words)
	res := make([][]uint64, len(cs.sets))
	multi := make([]bool, len(cs.sets))
	for i, classes := range cs.classes {
		res[i] = backing[i*idx.words : (i+1)*idx.words]
		for _, c := range classes {
			bit := uint64(1) << (c % 64)
			if res[i][c/64]&bit != 0 {
				multi[i] = true
			}
			res[i][c/64] |= bit
		}
	}
	return res, multi, nil
}

// containedInMapping maps each set of from to the sets of to that contain it, that is, sets in which
// some principal IsA each principal of the set.
func (idx *principalIndex) containedInMapping(budget *Budget, from, to classedSets) (containment, error) {
	containing, _, err := idx.bitsets(budget, to)
	if err != nil {
		return nil, err
	}
	if err := budget.Spend(satMul(uint64(len(from.sets)), 24*allocatedByteCost)); err != nil {
		return nil, err
	}
	mapping := make(containment, len(from.sets))
	// Matches of a row are collected here and copied, so that a row allocates exactly what it keeps.
	var matches []int
	for i, classes := range from.classes {
		// Charge the most a row can take before doing it, and refund what it did not take.
		perSet := uint64(len(classes)*idx.words + 1)
		reserved := satMul(satMul(uint64(len(containing)), perSet), wordCost)
		if err := budget.Spend(reserved); err != nil {
			return nil, err
		}
		var words uint64
		matches = matches[:0]
		for j, b := range containing {
			contained, examined := idx.containedIn(classes, b)
			words += examined + 1
			if contained {
				matches = append(matches, j)
			}
		}
		budget.refund(reserved - words*wordCost)
		if len(matches) == 0 {
			continue
		}
		// The scratch buffer grows to at most one row, which this charge covers twice over.
		if err := budget.Spend(uint64(len(matches)) * 24 * allocatedByteCost); err != nil {
			return nil, err
		}
		mapping[i] = slices.Clone(matches)
	}
	return mapping, nil
}

// containedIn returns whether every principal of classes is satisfied by a principal of containing,
// and the number of bitset words it examined.
func (idx *principalIndex) containedIn(classes []int, containing []uint64) (bool, uint64) {
	var examined uint64
	for _, c := range classes {
		satisfiers := idx.satisfiedBy[c]
		var found bool
		for k := range satisfiers {
			examined++
			if satisfiers[k]&containing[k] != 0 {
				found = true
				break
			}
		}
		if !found {
			return false, examined
		}
	}
	return true, examined
}

func (idx *principalIndex) mergeMapping(budget *Budget, res *classedSets, from classedSets, mapping containment, to classedSets) error {
	if err := budget.Spend(satMul(uint64(len(to.sets)), allocatedByteCost)); err != nil {
		return err
	}
	// unchanged[j] is whether set j of to is in res as it is. A set that contains many sets of the other
	// family is added once, as reduce would keep only the first of its copies.
	unchanged := make([]bool, len(to.sets))
	for i, js := range mapping {
		for _, j := range js {
			if err := idx.mergePair(budget, res, from, i, to, j); err != nil {
				return err
			}
			if last := len(res.sets) - 1; len(res.sets[last]) == len(to.sets[j]) {
				if unchanged[j] {
					res.sets, res.classes = res.sets[:last], res.classes[:last]
				}
				unchanged[j] = true
			}
		}
	}
	return nil
}

// mergePair adds set j of containing to res, plus each principal of set i of contained
// that no unused principal of set j IsA.
func (idx *principalIndex) mergePair(budget *Budget, res *classedSets, contained classedSets, i int, containing classedSets, j int) error {
	a, b := contained.classes[i], containing.classes[j]
	// A principal pointer and a class per principal, and a flag per covering principal.
	allocated := uint64(16*(len(a)+len(b)) + len(b))
	searches := satMul(uint64(len(a)), uint64(len(b)))
	if err := budget.Spend(satAdd(satAdd(mergedSetCost, satMul(allocated, allocatedByteCost)), satMul(searches, wordCost))); err != nil {
		return err
	}
	set := make(ComparablePrincipalSet, len(b), len(a)+len(b))
	copy(set, containing.sets[j])
	classes := make([]int, len(b), len(a)+len(b))
	copy(classes, b)
	used := make([]bool, len(b))
	for k, x := range a {
		satisfiers := idx.satisfiedBy[x]
		covered := false
		for m, y := range b {
			// The covering principal must satisfy the covered one, and not be used twice.
			if !used[m] && satisfiers[y/64]&(1<<(y%64)) != 0 {
				used[m] = true
				covered = true
				break
			}
		}
		if !covered {
			set = append(set, contained.sets[i][k])
			classes = append(classes, x)
		}
	}
	res.add(set, classes)
	return nil
}

// reduce drops every set that contains another set, and of sets that contain each other keeps the
// first, comparing the bitsets of the sets and falling back to multiset comparison when either set
// contains repeated principal classes.
func (idx *principalIndex) reduce(budget *Budget, cs classedSets) (ComparablePrincipalSets, error) {
	sets, multi, err := idx.bitsets(budget, cs)
	if err != nil {
		return nil, err
	}
	hasMulti := slices.Contains(multi, true)
	allocBytes := uint64(24)
	if hasMulti {
		allocBytes++
	}
	if err := budget.Spend(satMul(uint64(len(cs.sets)), allocBytes*allocatedByteCost)); err != nil {
		return nil, err
	}
	var sorted []bool
	if hasMulti {
		sorted = make([]bool, len(cs.sets))
	}
	ensureSorted := func(k int) error {
		if sorted[k] {
			return nil
		}
		kLen := uint64(len(cs.classes[k]))
		if kLen > 1 {
			if err := budget.Spend(satMul(satMul(kLen, uint64(bits.Len64(kLen))), wordCost)); err != nil {
				return err
			}
			slices.Sort(cs.classes[k])
		}
		sorted[k] = true
		return nil
	}
	n := uint64(len(sets))
	perSet := uint64(2*idx.words + 1)
	res := make(ComparablePrincipalSets, 0, len(sets))
	for i := range sets {
		reserved := satMul(satMul(n, perSet), wordCost)
		if err := budget.Spend(reserved); err != nil {
			return nil, err
		}
		var isContaining bool
		var words uint64
		for j := range sets {
			if i == j {
				continue
			}
			subset, examined := isSubset(sets[j], sets[i])
			words += examined + 1
			if !subset {
				continue
			}
			if !multi[i] && !multi[j] {
				// Of two sets that contain each other, keep the one with the lower index,
				// so that all duplicates are dropped in a single pass.
				superset, examined := isSubset(sets[i], sets[j])
				words += examined
				if !superset || j < i {
					isContaining = true
					break
				}
				continue
			}
			if len(cs.classes[j]) > len(cs.classes[i]) {
				continue
			}
			if err := ensureSorted(i); err != nil {
				budget.refund(reserved - words*wordCost)
				return nil, err
			}
			if err := ensureSorted(j); err != nil {
				budget.refund(reserved - words*wordCost)
				return nil, err
			}
			scanReserve := satMul(uint64(len(cs.classes[j])+len(cs.classes[i])), wordCost)
			if err := budget.Spend(scanReserve); err != nil {
				budget.refund(reserved - words*wordCost)
				return nil, err
			}
			subMultiset, scanned := isSortedSubMultiset(cs.classes[j], cs.classes[i])
			budget.refund(scanReserve - scanned*wordCost)
			if !subMultiset {
				continue
			}
			if len(cs.classes[j]) < len(cs.classes[i]) || j < i {
				isContaining = true
				break
			}
		}
		budget.refund(reserved - words*wordCost)
		if !isContaining {
			res = append(res, cs.sets[i])
		}
	}
	return res, nil
}

// isSortedSubMultiset returns whether sorted multiset a is contained in sorted multiset b,
// and the number of comparisons it performed.
func isSortedSubMultiset(a, b []int) (bool, uint64) {
	var ia, ib int
	var steps uint64
	for ia < len(a) && ib < len(b) {
		steps++
		if a[ia] == b[ib] {
			ia++
			ib++
		} else if a[ia] > b[ib] {
			ib++
		} else {
			return false, steps
		}
	}
	return ia == len(a), steps
}

// isSubset returns whether a is a subset of b, and the number of words it examined.
func isSubset(a, b []uint64) (bool, uint64) {
	for k := range a {
		if a[k]&^b[k] != 0 {
			return false, uint64(k + 1)
		}
	}
	return true, uint64(len(a))
}

func principalCount(sets ComparablePrincipalSets) uint64 {
	var n uint64
	for _, set := range sets {
		n += uint64(len(set))
	}
	return n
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
