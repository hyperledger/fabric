/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package channelconfig_test

import (
	"testing"

	"github.com/hyperledger/fabric-lib-go/bccsp/sw"
	"github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric/common/channelconfig"
	"github.com/hyperledger/fabric/common/configtx"
	"github.com/hyperledger/fabric/core/config/configtest"
	"github.com/hyperledger/fabric/internal/configtxgen/encoder"
	"github.com/hyperledger/fabric/internal/configtxgen/genesisconfig"
	"github.com/hyperledger/fabric/internal/configtxlator/update"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestWithRealConfigtx(t *testing.T) {
	conf := genesisconfig.Load(genesisconfig.SampleDevModeSoloProfile, configtest.GetDevConfigDir())

	gb := encoder.New(conf).GenesisBlockForChannel("foo")
	env := protoutil.ExtractEnvelopeOrPanic(gb, 0)
	cryptoProvider, err := sw.NewDefaultSecurityLevelWithKeystore(sw.NewDummyKeyStore())
	require.NoError(t, err)

	_, err = channelconfig.NewBundleFromEnvelope(env, cryptoProvider)
	require.NoError(t, err)
}

func TestImplicitMetaPolicyAbsoluteSubPolicy(t *testing.T) {
	conf := genesisconfig.Load(genesisconfig.SampleDevModeSoloProfile, configtest.GetDevConfigDir())
	cg, err := encoder.NewChannelGroup(conf)
	require.NoError(t, err)

	// The sub-policy names the SampleOrg group itself rather than a policy inside it.
	cg.Groups[channelconfig.ApplicationGroupKey].Policies[channelconfig.AdminsPolicyKey].Policy = &common.Policy{
		Type: int32(common.Policy_IMPLICIT_META),
		Value: protoutil.MarshalOrPanic(&common.ImplicitMetaPolicy{
			SubPolicy: "/Channel/Application/SampleOrg",
			Rule:      common.ImplicitMetaPolicy_MAJORITY,
		}),
	}

	cryptoProvider, err := sw.NewDefaultSecurityLevelWithKeystore(sw.NewDummyKeyStore())
	require.NoError(t, err)
	bundle, err := channelconfig.NewBundle("foo", &common.Config{ChannelGroup: cg}, cryptoProvider)
	require.NoError(t, err)

	policy, ok := bundle.PolicyManager().GetPolicy("/Channel/Application/Admins")
	require.True(t, ok)
	require.EqualError(t, policy.EvaluateSignedData(nil), "implicit policy evaluation failed - 0 sub-policies were satisfied, but this policy requires 1 of the '/Channel/Application/SampleOrg' sub-policies to be satisfied")
}

func TestModPolicyGroupPath(t *testing.T) {
	conf := genesisconfig.Load(genesisconfig.SampleDevModeSoloProfile, configtest.GetDevConfigDir())
	cg, err := encoder.NewChannelGroup(conf)
	require.NoError(t, err)
	config := &common.Config{ChannelGroup: cg}
	// The mod_policy names the root group rather than a policy in it.
	cg.Groups[channelconfig.ApplicationGroupKey].Groups["SampleOrg"].Policies[channelconfig.ReadersPolicyKey].ModPolicy = "/Channel"

	cryptoProvider, err := sw.NewDefaultSecurityLevelWithKeystore(sw.NewDummyKeyStore())
	require.NoError(t, err)
	bundle, err := channelconfig.NewBundle("foo", config, cryptoProvider)
	require.NoError(t, err)

	next := proto.Clone(config).(*common.Config)
	next.ChannelGroup.Groups[channelconfig.ApplicationGroupKey].Groups["SampleOrg"].Policies[channelconfig.ReadersPolicyKey].Policy = &common.Policy{
		Type:  int32(common.Policy_IMPLICIT_META),
		Value: protoutil.MarshalOrPanic(&common.ImplicitMetaPolicy{SubPolicy: "Readers", Rule: common.ImplicitMetaPolicy_ANY}),
	}
	configUpdate, err := update.Compute(config, next)
	require.NoError(t, err)
	configUpdate.ChannelId = "foo"
	env, err := protoutil.CreateSignedEnvelope(common.HeaderType_CONFIG_UPDATE, "foo", nil,
		&common.ConfigUpdateEnvelope{ConfigUpdate: protoutil.MarshalOrPanic(configUpdate)}, 0, 0)
	require.NoError(t, err)
	validator, err := configtx.NewValidatorImpl("foo", config, channelconfig.RootGroupKey, bundle.PolicyManager())
	require.NoError(t, err)
	_, err = validator.ProposeConfigUpdate(env)
	require.ErrorContains(t, err, "unexpected missing policy /Channel for item [Policy] /Channel/Application/SampleOrg/Readers")
}

func TestImplicitMetaPolicyUnknownRule(t *testing.T) {
	conf := genesisconfig.Load(genesisconfig.SampleDevModeSoloProfile, configtest.GetDevConfigDir())
	cg, err := encoder.NewChannelGroup(conf)
	require.NoError(t, err)
	config := &common.Config{ChannelGroup: cg}
	cg.Groups[channelconfig.ApplicationGroupKey].Policies[channelconfig.AdminsPolicyKey].Policy = &common.Policy{
		Type:  int32(common.Policy_IMPLICIT_META),
		Value: protoutil.MarshalOrPanic(&common.ImplicitMetaPolicy{SubPolicy: "Admins", Rule: 99}),
	}

	// The channel config still loads.
	cryptoProvider, err := sw.NewDefaultSecurityLevelWithKeystore(sw.NewDummyKeyStore())
	require.NoError(t, err)
	bundle, err := channelconfig.NewBundle("foo", config, cryptoProvider)
	require.NoError(t, err)

	policy, ok := bundle.PolicyManager().GetPolicy("/Channel/Application/Admins")
	require.True(t, ok)
	require.EqualError(t, policy.EvaluateSignedData(nil), "implicit policy over the 'Admins' sub-policies has an unknown rule and is never satisfied")

	// An unsigned update of a policy whose mod_policy is /Channel/Application/Admins is rejected.
	next := proto.Clone(config).(*common.Config)
	next.ChannelGroup.Groups[channelconfig.ApplicationGroupKey].Policies[channelconfig.WritersPolicyKey].Policy = &common.Policy{
		Type:  int32(common.Policy_IMPLICIT_META),
		Value: protoutil.MarshalOrPanic(&common.ImplicitMetaPolicy{SubPolicy: "Readers", Rule: common.ImplicitMetaPolicy_ANY}),
	}
	configUpdate, err := update.Compute(config, next)
	require.NoError(t, err)
	configUpdate.ChannelId = "foo"
	env, err := protoutil.CreateSignedEnvelope(common.HeaderType_CONFIG_UPDATE, "foo", nil,
		&common.ConfigUpdateEnvelope{ConfigUpdate: protoutil.MarshalOrPanic(configUpdate)}, 0, 0)
	require.NoError(t, err)
	validator, err := configtx.NewValidatorImpl("foo", config, channelconfig.RootGroupKey, bundle.PolicyManager())
	require.NoError(t, err)
	_, err = validator.ProposeConfigUpdate(env)
	require.ErrorContains(t, err, "policy for [Policy] /Channel/Application/Writers not satisfied")
}

func TestOrgSpecificOrdererEndpoints(t *testing.T) {
	t.Run("could not create channel orderer config with empty organization endpoints", func(t *testing.T) {
		conf := genesisconfig.Load(genesisconfig.SampleDevModeSoloProfile, configtest.GetDevConfigDir())

		cg, err := encoder.NewChannelGroup(conf)
		require.NoError(t, err)

		cg.Groups["Orderer"].Groups["SampleOrg"].Values[channelconfig.EndpointsKey] = &common.ConfigValue{ModPolicy: channelconfig.AdminsPolicyKey}

		cryptoProvider, err := sw.NewDefaultSecurityLevelWithKeystore(sw.NewDummyKeyStore())
		require.NoError(t, err)
		_, err = channelconfig.NewChannelConfig(cg, cryptoProvider)
		require.EqualError(t, err, "could not create channel Orderer sub-group config: some orderer organizations endpoints are empty: [SampleOrg]")
	})

	t.Run("could not create channelgroup with empty organization endpoints", func(t *testing.T) {
		conf := genesisconfig.Load(genesisconfig.SampleDevModeSoloProfile, configtest.GetDevConfigDir())
		conf.Capabilities = map[string]bool{"V3_0": true}
		conf.Orderer.Organizations[0].OrdererEndpoints = nil
		conf.Orderer.Addresses = []string{}

		cg, err := encoder.NewChannelGroup(conf)
		require.Nil(t, cg)
		require.EqualError(t, err, "could not create orderer group: failed to create orderer org: orderer endpoints for organization SampleOrg are missing and must be configured when capability V3_0 is enabled")

		conf.Orderer.Organizations[0].OrdererEndpoints = []string{"127.0.0.1:7050"}
		cg, err = encoder.NewChannelGroup(conf)
		require.NoError(t, err)

		cryptoProvider, err := sw.NewDefaultSecurityLevelWithKeystore(sw.NewDummyKeyStore())
		require.NoError(t, err)
		_, err = channelconfig.NewChannelConfig(cg, cryptoProvider)
		require.NoError(t, err)
	})

	t.Run("With V2_0 Capability", func(t *testing.T) {
		conf := genesisconfig.Load(genesisconfig.SampleDevModeSoloProfile, configtest.GetDevConfigDir())
		conf.Capabilities = map[string]bool{"V2_0": true}
		require.NotEmpty(t, conf.Orderer.Organizations[0].OrdererEndpoints)

		cg, err := encoder.NewChannelGroup(conf)
		require.NoError(t, err)

		cryptoProvider, err := sw.NewDefaultSecurityLevelWithKeystore(sw.NewDummyKeyStore())
		require.NoError(t, err)
		cc, err := channelconfig.NewChannelConfig(cg, cryptoProvider)
		require.NoError(t, err)

		err = cc.Validate(cc.Capabilities())
		require.NoError(t, err)

		require.NotEmpty(t, cc.OrdererConfig().Organizations()["SampleOrg"].Endpoints)
	})

	t.Run("no global address With V3_0 Capability", func(t *testing.T) {
		conf := genesisconfig.Load(genesisconfig.SampleDevModeSoloProfile, configtest.GetDevConfigDir())
		conf.Orderer.Addresses = []string{"globalAddress"}
		conf.Capabilities = map[string]bool{"V3_0": true}
		require.NotEmpty(t, conf.Orderer.Organizations[0].OrdererEndpoints)
		require.NotEmpty(t, conf.Orderer.Addresses)

		_, err := encoder.NewChannelGroup(conf)
		require.EqualError(t, err, "could not create orderer group: global orderer endpoints exist, but can not be used with V3_0 capability: [globalAddress]")
	})
}
