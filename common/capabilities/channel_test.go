/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package capabilities

import (
	"crypto/mldsa"
	"testing"

	cb "github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric/msp"
	"github.com/stretchr/testify/require"
)

func TestChannelV10(t *testing.T) {
	cp := NewChannelProvider(map[string]*cb.Capability{})
	require.NoError(t, cp.Supported())
	require.Equal(t, msp.MSPv1_0, cp.MSPVersion())
	require.False(t, cp.ConsensusTypeMigration())
	require.False(t, cp.OrgSpecificOrdererEndpoints())
	require.False(t, cp.ConsensusTypeBFT())
}

func TestChannelV11(t *testing.T) {
	cp := NewChannelProvider(map[string]*cb.Capability{
		ChannelV1_1: {},
	})
	require.NoError(t, cp.Supported())
	require.Equal(t, msp.MSPv1_1, cp.MSPVersion())
	require.False(t, cp.ConsensusTypeMigration())
	require.False(t, cp.OrgSpecificOrdererEndpoints())
	require.False(t, cp.ConsensusTypeBFT())
}

func TestChannelV13(t *testing.T) {
	cp := NewChannelProvider(map[string]*cb.Capability{
		ChannelV1_1: {},
		ChannelV1_3: {},
	})
	require.NoError(t, cp.Supported())
	require.Equal(t, msp.MSPv1_3, cp.MSPVersion())
	require.False(t, cp.ConsensusTypeMigration())
	require.False(t, cp.OrgSpecificOrdererEndpoints())
	require.False(t, cp.ConsensusTypeBFT())

	cp = NewChannelProvider(map[string]*cb.Capability{
		ChannelV1_3: {},
	})
	require.NoError(t, cp.Supported())
	require.Equal(t, msp.MSPv1_3, cp.MSPVersion())
	require.False(t, cp.ConsensusTypeMigration())
	require.False(t, cp.OrgSpecificOrdererEndpoints())
	require.False(t, cp.ConsensusTypeBFT())
}

func TestChannelV142(t *testing.T) {
	cp := NewChannelProvider(map[string]*cb.Capability{
		ChannelV1_3:   {},
		ChannelV1_4_2: {},
	})
	require.NoError(t, cp.Supported())
	require.Equal(t, msp.MSPv1_3, cp.MSPVersion())
	require.True(t, cp.ConsensusTypeMigration())
	require.True(t, cp.OrgSpecificOrdererEndpoints())
	require.False(t, cp.ConsensusTypeBFT())

	cp = NewChannelProvider(map[string]*cb.Capability{
		ChannelV1_4_2: {},
	})
	require.NoError(t, cp.Supported())
	require.Equal(t, msp.MSPv1_3, cp.MSPVersion())
	require.True(t, cp.ConsensusTypeMigration())
	require.True(t, cp.OrgSpecificOrdererEndpoints())
	require.False(t, cp.ConsensusTypeBFT())
}

func TestChannelV143(t *testing.T) {
	cp := NewChannelProvider(map[string]*cb.Capability{
		ChannelV1_3:   {},
		ChannelV1_4_2: {},
		ChannelV1_4_3: {},
	})
	require.NoError(t, cp.Supported())
	require.Equal(t, msp.MSPv1_4_3, cp.MSPVersion())
	require.True(t, cp.ConsensusTypeMigration())
	require.True(t, cp.OrgSpecificOrdererEndpoints())
	require.False(t, cp.ConsensusTypeBFT())

	cp = NewChannelProvider(map[string]*cb.Capability{
		ChannelV1_4_3: {},
	})
	require.NoError(t, cp.Supported())
	require.Equal(t, msp.MSPv1_4_3, cp.MSPVersion())
	require.True(t, cp.ConsensusTypeMigration())
	require.True(t, cp.OrgSpecificOrdererEndpoints())
	require.False(t, cp.ConsensusTypeBFT())
}

func TestChannelV20(t *testing.T) {
	cp := NewChannelProvider(map[string]*cb.Capability{
		ChannelV2_0: {},
	})
	require.NoError(t, cp.Supported())
	require.Equal(t, msp.MSPv1_4_3, cp.MSPVersion())
	require.True(t, cp.ConsensusTypeMigration())
	require.True(t, cp.OrgSpecificOrdererEndpoints())
	require.False(t, cp.ConsensusTypeBFT())
}

func TestChannelV30(t *testing.T) {
	cp := NewChannelProvider(map[string]*cb.Capability{
		ChannelV3_0: {},
	})
	require.NoError(t, cp.Supported())
	require.Equal(t, msp.MSPv3_0, cp.MSPVersion())
	require.True(t, cp.ConsensusTypeMigration())
	require.True(t, cp.OrgSpecificOrdererEndpoints())
	require.True(t, cp.ConsensusTypeBFT())
}

func TestChannelV32(t *testing.T) {
	defer func(available bool) { mldsaAvailable = available }(mldsaAvailable)
	mldsaAvailable = true

	cp := NewChannelProvider(map[string]*cb.Capability{
		ChannelV3_2: {},
	})
	require.NoError(t, cp.Supported())
	require.Equal(t, msp.MSPv3_2, cp.MSPVersion())
	require.True(t, cp.ConsensusTypeMigration())
	require.True(t, cp.OrgSpecificOrdererEndpoints())
	require.True(t, cp.ConsensusTypeBFT())
}

func TestChannelV30AndV32(t *testing.T) {
	defer func(available bool) { mldsaAvailable = available }(mldsaAvailable)
	mldsaAvailable = true

	cp := NewChannelProvider(map[string]*cb.Capability{
		ChannelV3_0: {},
		ChannelV3_2: {},
	})
	require.NoError(t, cp.Supported())
	require.Equal(t, msp.MSPv3_2, cp.MSPVersion())
	require.True(t, cp.ConsensusTypeMigration())
	require.True(t, cp.OrgSpecificOrdererEndpoints())
	require.True(t, cp.ConsensusTypeBFT())
}

func TestChannelV32WithoutMLDSA(t *testing.T) {
	defer func(available bool) { mldsaAvailable = available }(mldsaAvailable)
	mldsaAvailable = false

	cp := NewChannelProvider(map[string]*cb.Capability{
		ChannelV3_0: {},
		ChannelV3_2: {},
	})
	require.EqualError(t, cp.Supported(), "Channel capability V3_2 is required but not supported")

	cp = NewChannelProvider(map[string]*cb.Capability{
		ChannelV3_0: {},
	})
	require.NoError(t, cp.Supported())
}

func TestChannelV32SupportMatchesMLDSA(t *testing.T) {
	_, err := mldsa.GenerateKey(mldsa.MLDSA44())
	cp := NewChannelProvider(map[string]*cb.Capability{
		ChannelV3_2: {},
	})
	require.Equal(t, err == nil, cp.Supported() == nil)
}

func TestChannelNotSupported(t *testing.T) {
	cp := NewChannelProvider(map[string]*cb.Capability{
		ChannelV1_1:           {},
		ChannelV1_3:           {},
		"Bogus_Not_Supported": {},
	})
	require.EqualError(t, cp.Supported(), "Channel capability Bogus_Not_Supported is required but not supported")
}
