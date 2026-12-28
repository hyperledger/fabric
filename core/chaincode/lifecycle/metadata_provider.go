/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package lifecycle

import (
	"bytes"
	"reflect"
	"strconv"
	"sync"

	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/common/chaincode"
	"github.com/hyperledger/fabric/common/policies"
	"github.com/hyperledger/fabric/common/policydsl"
	"github.com/hyperledger/fabric/core/chaincode/implicitcollection"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/proto"
)

// LegacyMetadataProvider provides metadata for a lscc-defined chaincode
// on a specific channel.
type LegacyMetadataProvider interface {
	Metadata(channel string, cc string, collections ...string) *chaincode.Metadata
}

// ChaincodeInfoProvider provides metadata for a _lifecycle-defined
// chaincode on a specific channel
type ChaincodeInfoProvider interface {
	// ChaincodeInfo returns the chaincode definition and its install info.
	// An error is returned only if either the channel or the chaincode do not exist.
	ChaincodeInfo(channelID, name string) (*LocalChaincodeInfo, error)
}

// ChannelPolicyReferenceProvider is used to determine if a set of signature is valid and complies with a policy
type ChannelPolicyReferenceProvider interface {
	// NewPolicy creates a new policy based on the policy bytes
	NewPolicy(channelID, channelConfigPolicyReference string) (policies.Policy, error)
}

type channelPolicyReferenceProviderImpl struct {
	ChannelConfigSource
}

// NewPolicy implements the method of the same name of the ChannelPolicyReferenceProvider interface
func (c *channelPolicyReferenceProviderImpl) NewPolicy(channelID, channelConfigPolicyReference string) (policies.Policy, error) {
	cc := c.GetStableChannelConfig(channelID)
	pm := cc.PolicyManager()
	p, ok := pm.GetPolicy(channelConfigPolicyReference)
	if !ok {
		return nil, errors.Errorf("could not retrieve policy for reference '%s' on channel '%s'", channelConfigPolicyReference, channelID)
	}

	return p, nil
}

// NewMetadataProvider returns a new MetadataProvider instance
func NewMetadataProvider(cip ChaincodeInfoProvider, lmp LegacyMetadataProvider, ccs ChannelConfigSource) *MetadataProvider {
	return &MetadataProvider{
		ChaincodeInfoProvider:  cip,
		LegacyMetadataProvider: lmp,
		ChannelPolicyReferenceProvider: &channelPolicyReferenceProviderImpl{
			ChannelConfigSource: ccs,
		},
	}
}

type MetadataProvider struct {
	ChaincodeInfoProvider          ChaincodeInfoProvider
	LegacyMetadataProvider         LegacyMetadataProvider
	ChannelPolicyReferenceProvider ChannelPolicyReferenceProvider

	// converted holds the last conversion of each policy reference of each channel, so that a policy is
	// converted once until the channel's config replaces it.
	mutex     sync.Mutex
	converted map[string]convertedPolicy
}

// convertedPolicy is a policy of a channel and its conversion to a SignaturePolicyEnvelope.
type convertedPolicy struct {
	policy   policies.Policy
	envelope []byte
}

// convert returns the encoded SignaturePolicyEnvelope of the channel's policy p of the reference, converting
// it with cp only if p is not the policy converted last for the reference.
func (mp *MetadataProvider) convert(channelID, reference string, p policies.Policy, cp policies.Converter) ([]byte, error) {
	// The config's policy manager wraps the same policy in a new logger at each lookup.
	policy := p
	if pl, ok := p.(*policies.PolicyLogger); ok {
		policy = pl.Policy
	}
	cacheable := policy != nil && reflect.TypeOf(policy).Comparable()
	key := channelID + "\x00" + reference
	if cacheable {
		mp.mutex.Lock()
		cp, exists := mp.converted[key]
		mp.mutex.Unlock()
		if exists && cp.policy == policy {
			return bytes.Clone(cp.envelope), nil
		}
	}
	spe, err := cp.Convert()
	if err != nil {
		return nil, err
	}
	envelope, err := proto.Marshal(spe)
	if err != nil || !cacheable {
		return envelope, err
	}
	mp.mutex.Lock()
	if mp.converted == nil {
		mp.converted = make(map[string]convertedPolicy)
	}
	mp.converted[key] = convertedPolicy{policy: policy, envelope: envelope}
	mp.mutex.Unlock()
	return bytes.Clone(envelope), nil
}

func (mp *MetadataProvider) toSignaturePolicyEnvelope(channelID string, policyBytes []byte) ([]byte, error) {
	p := &peer.ApplicationPolicy{}
	err := proto.Unmarshal(policyBytes, p)
	if err != nil {
		return nil, errors.Wrap(err, "failed to unmarshal ApplicationPolicy bytes")
	}

	switch policy := p.GetType().(type) {
	case *peer.ApplicationPolicy_SignaturePolicy:
		return protoutil.MarshalOrPanic(policy.SignaturePolicy), nil
	case *peer.ApplicationPolicy_ChannelConfigPolicyReference:
		p, err := mp.ChannelPolicyReferenceProvider.NewPolicy(channelID, policy.ChannelConfigPolicyReference)
		if err != nil {
			return nil, errors.WithMessagef(err, "could not retrieve policy for reference '%s' on channel '%s'", policy.ChannelConfigPolicyReference, channelID)
		}

		cp, ok := p.(policies.Converter)
		if !ok {
			return nil, errors.Errorf("policy with reference '%s' on channel '%s' is not convertible to SignaturePolicyEnvelope", policy.ChannelConfigPolicyReference, channelID)
		}

		spe, err := mp.convert(channelID, policy.ChannelConfigPolicyReference, p, cp)
		if err != nil {
			return nil, errors.WithMessagef(err, "error converting policy with reference '%s' on channel '%s' to SignaturePolicyEnvelope", policy.ChannelConfigPolicyReference, channelID)
		}

		return spe, nil
	default:
		// this will only happen if a new policy type is added to the oneof
		return nil, errors.Errorf("unsupported policy type %T on channel '%s'", policy, channelID)
	}
}

// Metadata implements the metadata retriever support interface for service discovery
func (mp *MetadataProvider) Metadata(channel string, ccName string, collections ...string) *chaincode.Metadata {
	ccInfo, err := mp.ChaincodeInfoProvider.ChaincodeInfo(channel, ccName)
	if err != nil {
		logger.Debugf("chaincode %.256q on channel '%s' not defined in _lifecycle. requesting metadata from lscc", ccName, channel)
		// fallback to legacy metadata via cclifecycle
		return mp.LegacyMetadataProvider.Metadata(channel, ccName, collections...)
	}

	spe, err := mp.toSignaturePolicyEnvelope(channel, ccInfo.Definition.ValidationInfo.GetValidationParameter())
	if err != nil {
		logger.Errorf("could not convert policy for chaincode '%s' on channel '%s', err '%s'", ccName, channel, err)
		return nil
	}

	// report the sequence as the version to service discovery since
	// the version is no longer required to change when updating any
	// part of the chaincode definition
	ccMetadata := &chaincode.Metadata{
		Name:               ccName,
		Version:            strconv.FormatInt(ccInfo.Definition.Sequence, 10),
		Policy:             spe,
		CollectionPolicies: map[string][]byte{},
	}

	// The cached definition is shared state accessed concurrently; implicit
	// collections must be synthesized on a per-call copy, never appended to it.
	collectionsConfig := ccInfo.Definition.Collections
	configs := collectionsConfig.GetConfig()
	copied := false
	for _, col := range collections {
		if isImplicit, mspID := implicitcollection.MspIDIfImplicitCollection(col); isImplicit {
			// Implicit collection

			if !copied {
				copied = true
				configs = make([]*peer.CollectionConfig, len(configs), len(configs)+len(collections))
				copy(configs, collectionsConfig.GetConfig())
			}

			spe := policydsl.SignedByMspMember(mspID)
			configs = append(configs, &peer.CollectionConfig{
				Payload: &peer.CollectionConfig_StaticCollectionConfig{
					StaticCollectionConfig: &peer.StaticCollectionConfig{
						Name: col,
						MemberOrgsPolicy: &peer.CollectionPolicyConfig{
							Payload: &peer.CollectionPolicyConfig_SignaturePolicy{
								SignaturePolicy: spe,
							},
						},
						EndorsementPolicy: &peer.ApplicationPolicy{
							Type: &peer.ApplicationPolicy_SignaturePolicy{
								SignaturePolicy: spe,
							},
						},
					},
				},
			})
		}
	}

	if copied {
		collectionsConfig = &peer.CollectionConfigPackage{Config: configs}
	}
	ccMetadata.CollectionsConfig = collectionsConfig

	if collectionsConfig == nil {
		return ccMetadata
	}

	// Index the collections by name, so that looking up the requested names is linear in their number.
	endorsementPolicies := make(map[string]*peer.ApplicationPolicy, len(collectionsConfig.GetConfig()))
	for _, conf := range collectionsConfig.GetConfig() {
		staticCollConfig := conf.GetStaticCollectionConfig()
		if staticCollConfig.GetEndorsementPolicy() != nil {
			endorsementPolicies[staticCollConfig.GetName()] = staticCollConfig.GetEndorsementPolicy()
		}
	}

	// process any existing collection endorsement policies
	for _, collectionName := range collections {
		policy, exists := endorsementPolicies[collectionName]
		if !exists {
			continue
		}
		ep := protoutil.MarshalOrPanic(policy)
		cspe, err := mp.toSignaturePolicyEnvelope(channel, ep)
		if err != nil {
			logger.Errorf("could not convert collection policy for chaincode '%s' collection '%s' on channel '%s', err '%s'", ccName, collectionName, channel, err)
			return nil
		}
		ccMetadata.CollectionPolicies[collectionName] = cspe
	}

	return ccMetadata
}
