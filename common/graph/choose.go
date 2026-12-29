/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package graph

import (
	"math/big"
	"slices"
)

type indiceSet struct {
	indices []int
}

type indiceSets []*indiceSet

// CombinationsExceed computes the number of combinations
// of choosing K elements from N elements, and returns
// whether the number of combinations exceeds a given threshold.
// If n < k then it returns false.
func CombinationsExceed(n, k, threshold int) bool {
	if n < k {
		return false
	}
	combinations := &big.Int{}
	combinations = combinations.Binomial(int64(n), int64(k))
	t := &big.Int{}
	t.SetInt64(int64(threshold))
	return combinations.Cmp(t) > 0
}

// chooseKoutOfN returns the combinations of k of n indices, or the first error of proceed, which it calls before each.
func chooseKoutOfN(n, k int, proceed func() error) (indiceSets, error) {
	if k < 0 || k > n {
		return nil, nil
	}
	if k == 0 {
		return indiceSets{&indiceSet{}}, nil
	}
	// The combinations in lexicographic order, each allocated once.
	indices := make([]int, k)
	for i := range indices {
		indices[i] = i
	}
	var res indiceSets
	for {
		if err := proceed(); err != nil {
			return nil, err
		}
		res = append(res, &indiceSet{indices: slices.Clone(indices)})
		i := k - 1
		for i >= 0 && indices[i] == n-k+i {
			i--
		}
		if i < 0 {
			return res, nil
		}
		indices[i]++
		for j := i + 1; j < k; j++ {
			indices[j] = indices[j-1] + 1
		}
	}
}
