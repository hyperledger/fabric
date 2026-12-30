/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package lifecycle

import (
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
	// MetadataWithin returns the metadata, or nil if there is none. It charges the bytes it reads from the ledger.
	MetadataWithin(charge func(configs, bytes int) error, channel string, cc string, collections ...string) (*chaincode.Metadata, error)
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
		return nil, errors.Errorf("could not retrieve policy for reference '%.256s' on channel '%s'", channelConfigPolicyReference, channelID)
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
	// converted once until the channel's config replaces it. An entry keeps its policy until the reference
	// is looked up again after a config update; there is one per channel and reference of the definitions.
	mutex     sync.Mutex
	converted map[string]*convertedPolicy
}

// convertedPolicy is a policy of a channel and its conversion to a SignaturePolicyEnvelope, which is ready
// once done is closed.
type convertedPolicy struct {
	policy   policies.Policy
	done     chan struct{}
	envelope []byte
	err      error
}

// convert returns the encoded SignaturePolicyEnvelope of the channel's policy p of the reference, converted once.
// Lookups share the result, an error included, so it must not be modified. The lookup that converts the policy pays
// for that first, and completes it even if its request is cancelled, while the others wait until done is closed.
func (mp *MetadataProvider) convert(done <-chan struct{}, charge func(configs, bytes int) error, channelID, reference string, p policies.Policy, cp policies.Converter) ([]byte, error) {
	policy := unwrap(p)
	cacheable := policy != nil && reflect.TypeOf(policy).Comparable()
	key := channelID + "\x00" + reference
	var conversion *convertedPolicy
	if cacheable {
		conversion = mp.conversion(key, policy, nil)
	}
	if conversion == nil {
		// Nothing is kept of a conversion that is not paid for.
		_, visited := conversionBytes(p)
		if err := charge(0, visited); err != nil {
			return nil, err
		}
		if !cacheable {
			return marshalConversion(cp)
		}
		started := &convertedPolicy{policy: policy, done: make(chan struct{})}
		if conversion = mp.conversion(key, policy, started); conversion == started {
			// Waiting lookups must not block on a conversion that panicked, nor take it for a success.
			conversion.err = errors.New("the conversion did not complete")
			defer close(conversion.done)
			conversion.envelope, conversion.err = marshalConversion(cp)
			return conversion.envelope, conversion.err
		}
	}
	select {
	case <-conversion.done:
		return conversion.envelope, conversion.err
	case <-done:
		return nil, errors.New("the request was cancelled")
	}
}

// conversion returns the conversion of the policy that is kept for the key, or keeps started if there is none.
func (mp *MetadataProvider) conversion(key string, policy policies.Policy, started *convertedPolicy) *convertedPolicy {
	mp.mutex.Lock()
	defer mp.mutex.Unlock()
	if kept, exists := mp.converted[key]; exists && kept.policy == policy {
		return kept
	}
	if started != nil {
		if mp.converted == nil {
			mp.converted = make(map[string]*convertedPolicy)
		}
		mp.converted[key] = started
	}
	return started
}

// unwrap returns the policy within the logger that the config's policy manager adds at each lookup.
func unwrap(p policies.Policy) policies.Policy {
	if pl, ok := p.(*policies.PolicyLogger); ok {
		return pl.Policy
	}
	return p
}

// subPolicyBytes is what converting a subpolicy allocates besides what it visits, 406 bytes measured at 32 per byte.
const subPolicyBytes = 16

// conversionBytes returns bounds on the size of the converted policy, and on the bytes that its conversion visits.
func conversionBytes(p policies.Policy) (size, visited int) {
	p = unwrap(p)
	if implicit, ok := p.(*policies.ImplicitMetaPolicy); ok {
		for _, subPolicy := range implicit.SubPolicies {
			subSize, subVisited := conversionBytes(subPolicy)
			size += subSize
			// Merging a subpolicy visits the principals of those before it, and copies its rules.
			visited += subVisited + size + subSize + subPolicyBytes
		}
		return size, visited
	}
	// The other policies of a config only return the envelope they were made of.
	if cp, ok := p.(policies.Converter); ok {
		if envelope, err := cp.Convert(); err == nil {
			size = proto.Size(envelope)
		}
	}
	return size, 2 * size
}

func marshalConversion(cp policies.Converter) ([]byte, error) {
	spe, err := cp.Convert()
	if err != nil {
		return nil, err
	}
	return proto.Marshal(spe)
}

func (mp *MetadataProvider) toSignaturePolicyEnvelope(done <-chan struct{}, charge func(configs, bytes int) error, channelID string, p *peer.ApplicationPolicy) ([]byte, error) {
	switch policy := p.GetType().(type) {
	case *peer.ApplicationPolicy_SignaturePolicy:
		return protoutil.MarshalOrPanic(policy.SignaturePolicy), nil
	case *peer.ApplicationPolicy_ChannelConfigPolicyReference:
		p, err := mp.ChannelPolicyReferenceProvider.NewPolicy(channelID, policy.ChannelConfigPolicyReference)
		if err != nil {
			return nil, errors.WithMessagef(err, "could not retrieve policy for reference '%.256s' on channel '%s'", policy.ChannelConfigPolicyReference, channelID)
		}

		cp, ok := p.(policies.Converter)
		if !ok {
			return nil, errors.Errorf("policy with reference '%.256s' on channel '%s' is not convertible to SignaturePolicyEnvelope", policy.ChannelConfigPolicyReference, channelID)
		}

		spe, err := mp.convert(done, charge, channelID, policy.ChannelConfigPolicyReference, p, cp)
		if err != nil {
			return nil, errors.WithMessagef(err, "error converting policy with reference '%.256s' on channel '%s' to SignaturePolicyEnvelope", policy.ChannelConfigPolicyReference, channelID)
		}

		return spe, nil
	default:
		// this will only happen if a new policy type is added to the oneof
		return nil, errors.Errorf("unsupported policy type %T on channel '%s'", policy, channelID)
	}
}

// MetadataWithin returns the metadata of the chaincode, whose policies lookups share and must not be modified. It calls
// charge before each step, and after it reads the ledger, and returns its error. It waits for others until done is closed.
func (mp *MetadataProvider) MetadataWithin(done <-chan struct{}, charge func(configs, bytes int) error, channel string, ccName string, collections ...string) (*chaincode.Metadata, error) {
	ccInfo, err := mp.ChaincodeInfoProvider.ChaincodeInfo(channel, ccName)
	if err != nil {
		logger.Debugf("chaincode %.256q on channel '%s' not defined in _lifecycle. requesting metadata from lscc", ccName, channel)
		// fallback to legacy metadata via cclifecycle
		return mp.LegacyMetadataProvider.MetadataWithin(charge, channel, ccName, collections...)
	}

	validationParameter := ccInfo.Definition.ValidationInfo.GetValidationParameter()
	if err := charge(len(ccInfo.Definition.Collections.GetConfig()), len(validationParameter)); err != nil {
		return nil, err
	}
	policy := &peer.ApplicationPolicy{}
	if err := proto.Unmarshal(validationParameter, policy); err != nil {
		logger.Errorf("could not unmarshal policy for chaincode %.256q on channel '%s', err '%.256s'", ccName, channel, err.Error())
		return nil, nil
	}
	spe, err := mp.toSignaturePolicyEnvelope(done, charge, channel, policy)
	if err != nil {
		// A charge that failed fails again; it says nothing of the policy.
		if err := charge(0, 0); err != nil {
			return nil, err
		}
		logger.Errorf("could not convert policy for chaincode %.256q on channel '%s', err '%.256s'", ccName, channel, err.Error())
		return nil, nil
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
			if err := charge(1, 0); err != nil {
				return nil, err
			}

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

	if collectionsConfig == nil || len(collections) == 0 {
		return ccMetadata, nil
	}

	// Index the collections by name, so that looking up the requested names is linear in their number.
	endorsementPolicies := make(map[string]*peer.ApplicationPolicy, len(collectionsConfig.GetConfig()))
	for _, conf := range collectionsConfig.GetConfig() {
		// The configs are charged above; an empty charge lets the caller stop between them.
		if err := charge(0, 0); err != nil {
			return nil, err
		}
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
		if err := charge(0, proto.Size(policy)); err != nil {
			return nil, err
		}
		cspe, err := mp.toSignaturePolicyEnvelope(done, charge, channel, policy)
		if err != nil {
			if err := charge(0, 0); err != nil {
				return nil, err
			}
			logger.Errorf("could not convert collection policy for chaincode %.256q collection %.256q on channel '%s', err '%.256s'", ccName, collectionName, channel, err.Error())
			return nil, nil
		}
		ccMetadata.CollectionPolicies[collectionName] = cspe
	}

	return ccMetadata, nil
}
