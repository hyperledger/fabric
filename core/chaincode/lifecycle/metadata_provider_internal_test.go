/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package lifecycle

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	cb "github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	lb "github.com/hyperledger/fabric-protos-go-apiv2/peer/lifecycle"
	"github.com/hyperledger/fabric/common/cauthdsl"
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

// The policy manager wraps a policy in a new logger at each lookup; the cache keys on the policy within, so
// a policy is converted once per config, by one lookup however many wait for it, and a failed conversion
// is not repeated.
func TestChannelPolicyConversionIsCached(t *testing.T) {
	var conversions atomic.Int64
	refs := &configPolicies{manager: channelPolicies(t, 10, &conversions, "")}
	provider := NewMetadataProvider(referenceDefinition{}, nil, nil)
	provider.ChannelPolicyReferenceProvider = refs

	first := provider.Metadata("ch", "cc")
	require.NotNil(t, first)
	for range 20 {
		require.Equal(t, first.Policy, provider.Metadata("ch", "cc").Policy)
	}
	require.EqualValues(t, 10, conversions.Load(), "the 10 organizations' policies are converted once")

	// Each lookup gets its own copy.
	provider.Metadata("ch", "cc").Policy[0] ^= 0xff
	require.Equal(t, first.Policy, provider.Metadata("ch", "cc").Policy)

	// A config update replaces the policy; concurrent lookups of it convert it once.
	refs.set(channelPolicies(t, 11, &conversions, ""))
	conversions.Store(0)
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			md := provider.Metadata("ch", "cc")
			env := &cb.SignaturePolicyEnvelope{}
			if md == nil || proto.Unmarshal(md.Policy, env) != nil || len(env.GetIdentities()) != 11 {
				t.Error("wrong conversion")
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 11, conversions.Load())

	// A policy that does not convert is not converted again.
	refs.set(channelPolicies(t, 11, &conversions, "Org3MSP"))
	conversions.Store(0)
	require.Nil(t, provider.Metadata("ch", "cc"))
	failed := conversions.Load()
	require.Positive(t, failed)
	for range 10 {
		require.Nil(t, provider.Metadata("ch", "cc"))
	}
	require.Equal(t, failed, conversions.Load())
}

// panickingPolicy panics when it is converted.
type panickingPolicy struct{ policies.Policy }

func (*panickingPolicy) Convert() (*cb.SignaturePolicyEnvelope, error) { panic("conversion panicked") }

type fixedPolicy struct{ policy policies.Policy }

func (f fixedPolicy) NewPolicy(_, _ string) (policies.Policy, error) { return f.policy, nil }

// A conversion that panics is not taken for a success by the lookups after it.
func TestPanickedConversionIsAFailure(t *testing.T) {
	provider := NewMetadataProvider(referenceDefinition{}, nil, nil)
	provider.ChannelPolicyReferenceProvider = fixedPolicy{&panickingPolicy{}}
	require.PanicsWithValue(t, "conversion panicked", func() { provider.Metadata("ch", "cc") })
	require.Nil(t, provider.Metadata("ch", "cc"))
}
