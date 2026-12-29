/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package graph

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCombinationsExceed(t *testing.T) {
	// 20 choose 5 is 15504.
	require.False(t, CombinationsExceed(20, 5, 15504))
	require.False(t, CombinationsExceed(20, 5, 15505))
	require.True(t, CombinationsExceed(20, 5, 15503))

	// A huge number of combinations doesn't overflow.
	require.True(t, CombinationsExceed(10000, 500, 9000))

	// N < K returns false
	require.False(t, CombinationsExceed(20, 30, 0))
}

func TestChooseKoutOfN(t *testing.T) {
	expectedSets := indiceSets{
		&indiceSet{[]int{0, 1, 2, 3}},
		&indiceSet{[]int{0, 1, 2, 4}},
		&indiceSet{[]int{0, 1, 2, 5}},
		&indiceSet{[]int{0, 1, 3, 4}},
		&indiceSet{[]int{0, 1, 3, 5}},
		&indiceSet{[]int{0, 1, 4, 5}},
		&indiceSet{[]int{0, 2, 3, 4}},
		&indiceSet{[]int{0, 2, 3, 5}},
		&indiceSet{[]int{0, 2, 4, 5}},
		&indiceSet{[]int{0, 3, 4, 5}},
		&indiceSet{[]int{1, 2, 3, 4}},
		&indiceSet{[]int{1, 2, 3, 5}},
		&indiceSet{[]int{1, 2, 4, 5}},
		&indiceSet{[]int{1, 3, 4, 5}},
		&indiceSet{[]int{2, 3, 4, 5}},
	}
	proceed := func() error { return nil }
	sets, err := chooseKoutOfN(6, 4, proceed)
	require.NoError(t, err)
	require.Equal(t, indiceSetsToStrings(expectedSets), indiceSetsToStrings(sets))

	// It stops at the first combination it may not go on to.
	for stopAt := range expectedSets {
		var asked int
		_, err := chooseKoutOfN(6, 4, func() error {
			asked++
			if asked > stopAt {
				return errCharge
			}
			return nil
		})
		require.Equal(t, errCharge, err)
		require.Equal(t, stopAt+1, asked)
	}
}

// A negative threshold comes from a malformed raw protobuf policy; without a
// guard the recursion has no base case and never terminates.
func TestChooseNegativeK(t *testing.T) {
	for _, n := range []int{3, 0} {
		sets, err := chooseKoutOfN(n, -1, func() error { return nil })
		require.NoError(t, err)
		require.Empty(t, sets)
	}
}

func indiceSetsToStrings(sets indiceSets) []string {
	var res []string
	for _, set := range sets {
		res = append(res, fmt.Sprintf("%v", set.indices))
	}
	return res
}
