/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package lifecycle

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	cb "github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	lb "github.com/hyperledger/fabric-protos-go-apiv2/peer/lifecycle"
	"github.com/hyperledger/fabric/common/cauthdsl"
	"github.com/hyperledger/fabric/common/chaincode"
	"github.com/hyperledger/fabric/common/policies"
	"github.com/hyperledger/fabric/common/policydsl"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// countingProvider makes policies that count their conversions, and fail them if they are of failing.
type countingProvider struct {
	inner       policies.Provider
	conversions *atomic.Int64
	failing     string
}

func (p countingProvider) NewPolicy(data []byte) (policies.Policy, proto.Message, error) {
	policy, msg, err := p.inner.NewPolicy(data)
	if err != nil {
		return nil, nil, err
	}
	var principal string
	if ids := msg.(*cb.SignaturePolicyEnvelope).GetIdentities(); len(ids) > 0 {
		principal = string(ids[0].GetPrincipal())
	}
	return &countingPolicy{Policy: policy, conversions: p.conversions, fails: p.failing != "" && strings.Contains(principal, p.failing)}, msg, nil
}

type countingPolicy struct {
	policies.Policy
	conversions *atomic.Int64
	fails       bool
}

func (c *countingPolicy) Convert() (*cb.SignaturePolicyEnvelope, error) {
	c.conversions.Add(1)
	if c.fails {
		return nil, errors.New("conversion failed")
	}
	return c.Policy.(policies.Converter).Convert()
}

// channelPolicies returns the policy manager of a channel config whose application has the MAJORITY
// Endorsement policy of the given organizations, as the peer builds it from a config.
func channelPolicies(t *testing.T, orgs int, conversions *atomic.Int64, failing string) *policies.ManagerImpl {
	app := &cb.ConfigGroup{Groups: map[string]*cb.ConfigGroup{}, Policies: map[string]*cb.ConfigPolicy{
		"Endorsement": {Policy: &cb.Policy{Type: int32(cb.Policy_IMPLICIT_META), Value: protoutil.MarshalOrPanic(&cb.ImplicitMetaPolicy{Rule: cb.ImplicitMetaPolicy_MAJORITY, SubPolicy: "Endorsement"})}},
	}}
	for i := range orgs {
		mspID := fmt.Sprintf("Org%dMSP", i+1)
		app.Groups[mspID] = &cb.ConfigGroup{Policies: map[string]*cb.ConfigPolicy{
			"Endorsement": {Policy: &cb.Policy{Type: int32(cb.Policy_SIGNATURE), Value: protoutil.MarshalOrPanic(policydsl.SignedByMspPeer(mspID))}},
		}}
	}
	provider := countingProvider{inner: cauthdsl.NewPolicyProvider(nil), conversions: conversions, failing: failing}
	manager, err := policies.NewManagerImpl("Channel", map[int32]policies.Provider{int32(cb.Policy_SIGNATURE): provider}, &cb.ConfigGroup{Groups: map[string]*cb.ConfigGroup{"Application": app}})
	require.NoError(t, err)
	return manager
}

// configPolicies resolves policy references in the channel's current policy manager.
type configPolicies struct {
	mutex   sync.Mutex
	manager *policies.ManagerImpl
}

func (c *configPolicies) set(manager *policies.ManagerImpl) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.manager = manager
}

func (c *configPolicies) NewPolicy(_, reference string) (policies.Policy, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	policy, ok := c.manager.GetPolicy(reference)
	if !ok {
		return nil, fmt.Errorf("no policy %s", reference)
	}
	return policy, nil
}

type referenceDefinition struct{}

func (referenceDefinition) ChaincodeInfo(_, _ string) (*LocalChaincodeInfo, error) {
	return &LocalChaincodeInfo{Definition: &ChaincodeDefinition{Sequence: 1, ValidationInfo: &lb.ChaincodeValidationInfo{
		ValidationParameter: protoutil.MarshalOrPanic(&peer.ApplicationPolicy{Type: &peer.ApplicationPolicy_ChannelConfigPolicyReference{
			ChannelConfigPolicyReference: "/Channel/Application/Endorsement",
		}}),
	}}}, nil
}

// lookup returns what MetadataWithin returns when it may charge anything.
func lookup(mp *MetadataProvider, channel string, cc string, collections ...string) *chaincode.Metadata {
	md, _ := mp.MetadataWithin(nil, func(_, _ int) error { return nil }, channel, cc, collections...)
	return md
}

// The policy manager wraps a policy in a new logger at each lookup; the cache keys on the policy within, so
// a policy is converted once per config, by one lookup however many wait for it, and a failed conversion
// is not repeated.
func TestChannelPolicyConversionIsCached(t *testing.T) {
	var conversions atomic.Int64
	refs := &configPolicies{manager: channelPolicies(t, 10, &conversions, "")}
	provider := NewMetadataProvider(referenceDefinition{}, nil, nil)
	provider.ChannelPolicyReferenceProvider = refs

	first := lookup(provider, "ch", "cc")
	require.NotNil(t, first)
	for range 20 {
		require.Equal(t, first.Policy, lookup(provider, "ch", "cc").Policy)
	}
	require.EqualValues(t, 2*10, conversions.Load(), "the 10 organizations' policies are sized and converted once")

	// Lookups share the encoding of the conversion.
	require.Same(t, &first.Policy[0], &lookup(provider, "ch", "cc").Policy[0])

	// A config update replaces the policy; concurrent lookups of it convert it once.
	refs.set(channelPolicies(t, 11, &conversions, ""))
	conversions.Store(0)
	var wg sync.WaitGroup
	encodings := make(chan *byte, 32)
	for range 32 {
		wg.Go(func() {
			md := lookup(provider, "ch", "cc")
			env := &cb.SignaturePolicyEnvelope{}
			if md == nil || proto.Unmarshal(md.Policy, env) != nil || len(env.GetIdentities()) != 11 {
				t.Error("wrong conversion")
				return
			}
			encodings <- &md.Policy[0]
		})
	}
	wg.Wait()
	shared := <-encodings
	for range 31 {
		require.Same(t, shared, <-encodings)
	}

	// A policy that does not convert is not converted again.
	refs.set(channelPolicies(t, 11, &conversions, "Org3MSP"))
	conversions.Store(0)
	require.Nil(t, lookup(provider, "ch", "cc"))
	failed := conversions.Load()
	require.Positive(t, failed)
	for range 10 {
		require.Nil(t, lookup(provider, "ch", "cc"))
	}
	require.Equal(t, failed, conversions.Load())
}

// panickingPolicy panics when it is converted, after it was sized.
type panickingPolicy struct {
	policies.Policy
	sized bool
}

func (p *panickingPolicy) Convert() (*cb.SignaturePolicyEnvelope, error) {
	if p.sized {
		panic("conversion panicked")
	}
	p.sized = true
	return policydsl.SignedByMspMember("Org1MSP"), nil
}

type fixedPolicy struct{ policy policies.Policy }

func (f fixedPolicy) NewPolicy(_, _ string) (policies.Policy, error) { return f.policy, nil }

// A conversion that panics is not taken for a success by the lookups after it.
func TestPanickedConversionIsAFailure(t *testing.T) {
	provider := NewMetadataProvider(referenceDefinition{}, nil, nil)
	provider.ChannelPolicyReferenceProvider = fixedPolicy{&policies.ImplicitMetaPolicy{SubPolicies: []policies.Policy{&panickingPolicy{}}}}
	require.PanicsWithValue(t, "conversion panicked", func() { lookup(provider, "ch", "cc") })
	require.Nil(t, lookup(provider, "ch", "cc"))
}

type fixedDefinition struct{ definition *ChaincodeDefinition }

func (f fixedDefinition) ChaincodeInfo(_, name string) (*LocalChaincodeInfo, error) {
	if name != "cc" {
		return nil, errors.New("not defined")
	}
	return &LocalChaincodeInfo{Definition: f.definition}, nil
}

// MetadataWithin charges the configs, and each requested policy as the definition has it, and stops at the first
// charge that fails.
func TestMetadataWithinChargesEachStep(t *testing.T) {
	signature := func(orgs int) *peer.ApplicationPolicy {
		var ids []string
		for i := range orgs {
			ids = append(ids, fmt.Sprintf("Org%dMSP", i+1))
		}
		return &peer.ApplicationPolicy{Type: &peer.ApplicationPolicy_SignaturePolicy{SignaturePolicy: policydsl.SignedByAnyMember(ids)}}
	}
	reference := &peer.ApplicationPolicy{Type: &peer.ApplicationPolicy_ChannelConfigPolicyReference{ChannelConfigPolicyReference: "/Channel/Application/Endorsement"}}
	collections := &peer.CollectionConfigPackage{}
	for name, policy := range map[string]*peer.ApplicationPolicy{"small": signature(1), "large": signature(100), "shared": reference, "none": nil} {
		collections.Config = append(collections.Config, &peer.CollectionConfig{Payload: &peer.CollectionConfig_StaticCollectionConfig{
			StaticCollectionConfig: &peer.StaticCollectionConfig{Name: name, EndorsementPolicy: policy},
		}})
	}
	validationParameter := protoutil.MarshalOrPanic(signature(10))
	var conversions atomic.Int64
	provider := NewMetadataProvider(fixedDefinition{&ChaincodeDefinition{
		Sequence: 1, Collections: collections,
		ValidationInfo: &lb.ChaincodeValidationInfo{ValidationParameter: validationParameter},
	}}, nil, nil)
	provider.ChannelPolicyReferenceProvider = &configPolicies{manager: channelPolicies(t, 200, &conversions, "")}

	// The policy of the channel is charged for its conversion by the first lookup only.
	require.NotNil(t, lookup(provider, "ch", "cc", "shared"))
	for _, names := range [][]string{nil, {"small"}, {"large", "none"}, {"shared", "nosuch"}, {"_implicit_org_Org1MSP", "large", "shared", "_implicit_org_Org2MSP"}} {
		var charges, empty, configs, policyBytes int
		md, err := provider.MetadataWithin(nil, func(c, b int) error {
			charges, configs, policyBytes = charges+1, configs+c, policyBytes+b
			if c == 0 && b == 0 {
				empty++
			}
			return nil
		}, "ch", "cc", names...)
		require.NoError(t, err)
		require.Len(t, md.CollectionsConfig.GetConfig(), configs, "%v", names)
		expected := len(validationParameter)
		for _, conf := range md.CollectionsConfig.GetConfig() {
			if config := conf.GetStaticCollectionConfig(); slices.Contains(names, config.GetName()) {
				expected += proto.Size(config.GetEndorsementPolicy())
			}
		}
		require.Equal(t, expected, policyBytes, "%v", names)
		if len(names) > 0 {
			require.Equal(t, configs, empty, "the caller may stop at each config that is indexed")
		}

		for failAt := range charges {
			var calls int
			md, err := provider.MetadataWithin(nil, func(_, _ int) error {
				calls++
				if calls > failAt {
					return errors.New("cannot pay")
				}
				return nil
			}, "ch", "cc", names...)
			require.EqualError(t, err, "cannot pay")
			require.Nil(t, md)
			require.Equal(t, failAt+1, calls)
		}
	}
}
