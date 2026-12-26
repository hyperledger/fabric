/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package multichannel

import (
	"testing"

	"github.com/hyperledger/fabric-lib-go/bccsp/sw"
	"github.com/hyperledger/fabric-lib-go/common/metrics/disabled"
	"github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric/common/crypto/tlsgen"
	"github.com/hyperledger/fabric/core/config/configtest"
	"github.com/hyperledger/fabric/internal/configtxgen/encoder"
	"github.com/hyperledger/fabric/internal/configtxgen/genesisconfig"
	"github.com/hyperledger/fabric/orderer/common/localconfig"
	"github.com/hyperledger/fabric/orderer/common/msgprocessor"
	msgprocessormocks "github.com/hyperledger/fabric/orderer/common/msgprocessor/mocks"
	"github.com/hyperledger/fabric/orderer/common/multichannel/mocks"
	"github.com/hyperledger/fabric/orderer/consensus"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
)

// The consenter re-processes a config message it received from another orderer when the config sequence has
// advanced; a config envelope without a LastUpdate must be rejected, not crash the orderer.
func TestProcessConfigMsgWithoutLastUpdate(t *testing.T) {
	confAppRaft := genesisconfig.Load(genesisconfig.SampleDevModeEtcdRaftProfile, configtest.GetDevConfigDir())
	confAppRaft.Consortiums = nil
	confAppRaft.Consortium = ""
	tlsCA, err := tlsgen.NewCA()
	require.NoError(t, err)
	generateCertificates(t, confAppRaft, tlsCA, t.TempDir())
	bootstrapper, err := encoder.NewBootstrapper(confAppRaft)
	require.NoError(t, err)
	lf, _ := newLedgerAndFactory(t.TempDir(), "my-raft-channel", bootstrapper.GenesisBlockForChannel("my-raft-channel"))
	cryptoProvider, err := sw.NewDefaultSecurityLevelWithKeystore(sw.NewDummyKeyStore())
	require.NoError(t, err)

	var support consensus.ConsenterSupport
	consenter := &mocks.Consenter{}
	consenter.HandleChainCalls(func(s consensus.ConsenterSupport, md *common.Metadata) (consensus.Chain, error) {
		support = s
		return handleChainCluster(s, md)
	})
	consenter.IsChannelMemberReturns(true, nil)
	registrar := NewRegistrar(localconfig.TopLevel{}, lf, mockCrypto(), &disabled.Provider{}, cryptoProvider, nil)
	registrar.Initialize(map[string]consensus.Consenter{confAppRaft.Orderer.OrdererType: consenter})
	require.NotNil(t, support)

	env, err := protoutil.CreateSignedEnvelope(common.HeaderType_CONFIG, "my-raft-channel", nil, &common.ConfigEnvelope{Config: &common.Config{}}, 0, 0)
	require.NoError(t, err)

	config, seq, err := support.ProcessConfigMsg(env)
	require.ErrorIs(t, err, msgprocessor.ErrEmptyMessage)
	require.EqualError(t, err, "config update for existing channel did not pass initial checks: Message was empty")
	require.Nil(t, config)
	require.Zero(t, seq)
}

func TestConsensusMetadataValidation(t *testing.T) {
	oldConsensusMetadata := []byte("old consensus metadata")
	newConsensusMetadata := []byte("new consensus metadata")
	mockValidator := &mocks.ConfigTXValidator{}
	mockValidator.ChannelIDReturns("mychannel")
	mockValidator.ProposeConfigUpdateReturns(testConfigEnvelope(t), nil)
	mockOrderer := &mocks.OrdererConfig{}
	mockOrderer.ConsensusMetadataReturns(oldConsensusMetadata)
	mockResources := &mocks.Resources{}
	mockResources.ConfigtxValidatorReturns(mockValidator)
	mockResources.OrdererConfigReturns(mockOrderer, true)
	mockChannelConfig := &mocks.ChannelConfig{}
	mockChannelConfig.OrdererAddressesReturns([]string{"127.0.0.1"})
	mockChannelCapabilities := &mocks.ChannelCapabilities{}
	mockChannelCapabilities.ConsensusTypeBFTReturns(true)
	mockChannelConfig.CapabilitiesReturns(mockChannelCapabilities)
	mockResources.ChannelConfigReturns(mockChannelConfig)

	ms := &mutableResourcesMock{
		Resources:               mockResources,
		newConsensusMetadataVal: newConsensusMetadata,
	}
	cryptoProvider, err := sw.NewDefaultSecurityLevelWithKeystore(sw.NewDummyKeyStore())
	require.NoError(t, err)
	mv := &msgprocessormocks.MetadataValidator{}
	cs := &ChainSupport{
		ledgerResources: &ledgerResources{
			configResources: &configResources{
				mutableResources: ms,
				bccsp:            cryptoProvider,
			},
		},
		MetadataValidator: mv,
		BCCSP:             cryptoProvider,
	}

	// case 1: valid consensus metadata update
	_, err = cs.ProposeConfigUpdate(&common.Envelope{})
	require.NoError(t, err)

	// validate arguments to ValidateConsensusMetadata
	require.Equal(t, 1, mv.ValidateConsensusMetadataCallCount())
	om, nm, nc := mv.ValidateConsensusMetadataArgsForCall(0)
	require.False(t, nc)
	require.Equal(t, oldConsensusMetadata, om.ConsensusMetadata())
	require.Equal(t, newConsensusMetadata, nm.ConsensusMetadata())

	// case 2: invalid consensus metadata update
	mv.ValidateConsensusMetadataReturns(errors.New("bananas"))
	_, err = cs.ProposeConfigUpdate(&common.Envelope{})
	require.EqualError(t, err, "consensus metadata update for channel config update is invalid: bananas")
}

func TestBundleValidation(t *testing.T) {
	mockValidator := &mocks.ConfigTXValidator{}
	mockValidator.ChannelIDReturns("mychannel")
	mockValidator.ProposeConfigUpdateReturns(testConfigEnvelope(t), nil)

	mockResources := &mocks.Resources{}
	mockResources.ConfigtxValidatorReturns(mockValidator)

	mockChannelConfig := &mocks.ChannelConfig{}
	mockChannelConfig.OrdererAddressesReturns([]string{"127.0.0.1"})

	mockChannelCapabilities := &mocks.ChannelCapabilities{}
	mockChannelCapabilities.ConsensusTypeBFTReturns(true)
	mockChannelConfig.CapabilitiesReturns(mockChannelCapabilities)
	mockResources.ChannelConfigReturns(mockChannelConfig)

	mockNewResources := &mutableResourcesMock{
		Resources: mockResources,
	}
	mockNewResources.ValidateNewReturns(errors.New("new config is bad"))

	cryptoProvider, err := sw.NewDefaultSecurityLevelWithKeystore(sw.NewDummyKeyStore())
	require.NoError(t, err)

	cs := &ChainSupport{
		ledgerResources: &ledgerResources{
			configResources: &configResources{
				mutableResources: mockNewResources,
				bccsp:            cryptoProvider,
			},
		},
		BCCSP: cryptoProvider,
	}

	_, err = cs.ProposeConfigUpdate(&common.Envelope{})
	require.EqualError(t, err, "new config is bad")
}
