/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package common

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsNotSame(t *testing.T) {
	id := PKIidType("1")
	require.True(t, id.IsNotSameFilter(PKIidType("2")))
	require.False(t, id.IsNotSameFilter(PKIidType("1")))
	require.False(t, id.IsNotSameFilter(id))
}

func TestPKIidTypeStringer(t *testing.T) {
	tests := []struct {
		input    PKIidType
		expected string
	}{
		{nil, "<nil>"},
		{PKIidType{}, ""},
		{PKIidType{0, 1, 2, 3}, "00010203"},
		{PKIidType(bytes.Repeat([]byte{0xab}, 32)), strings.Repeat("ab", 32)},
		{PKIidType(bytes.Repeat([]byte{0xab}, 1<<20)), strings.Repeat("ab", 32) + "...(1048576 bytes)"},
	}
	for _, tt := range tests {
		require.Equal(t, tt.expected, tt.input.String())
	}
}

func TestHexPrefix(t *testing.T) {
	require.Empty(t, HexPrefix(nil))
	require.Equal(t, strings.Repeat("ab", 32), HexPrefix(bytes.Repeat([]byte{0xab}, 32)))
	require.Equal(t, strings.Repeat("ab", 32)+"...(33 bytes)", HexPrefix(bytes.Repeat([]byte{0xab}, 33)))
}

func TestTextPrefix(t *testing.T) {
	require.Equal(t, "mychannel", TextPrefix("mychannel"))
	require.Equal(t, "peer0.org1.example.com:7051", TextPrefix([]byte("peer0.org1.example.com:7051")))
	require.Equal(t, strings.Repeat("a", 512)+"...(1048576 bytes)", TextPrefix(strings.Repeat("a", 1<<20)))
}

func TestTextEnds(t *testing.T) {
	require.Equal(t, strings.Repeat("a", 512), TextEnds(strings.Repeat("a", 512)))
	long := strings.Repeat("h", 256) + "x" + strings.Repeat("t", 256)
	require.Equal(t, strings.Repeat("h", 256)+"...(513 bytes)..."+strings.Repeat("t", 256), TextEnds(long))
	reason := TextEnds("identity " + strings.Repeat("A", 1<<20) + " for MSP Org1MSP has trailing bytes")
	require.Less(t, len(reason), 600)
	require.True(t, strings.HasSuffix(reason, " for MSP Org1MSP has trailing bytes"))
}

func TestErrorEnds(t *testing.T) {
	err := errors.New(strings.Repeat("A", 1<<20) + " the reason")
	require.Equal(t, TextEnds(err.Error()), fmt.Sprint(ErrorEnds{Err: err}))
	require.Equal(t, "short", fmt.Sprint(ErrorEnds{Err: errors.New("short")}))
}
