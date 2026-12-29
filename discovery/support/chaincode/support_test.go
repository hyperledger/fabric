/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package chaincode

import (
	"bytes"
	"errors"
	"testing"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric/common/chaincode"
	"github.com/hyperledger/fabric/common/policies"
	"github.com/hyperledger/fabric/common/policies/inquire"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
)

func proceed() error { return nil }

func TestSupport(t *testing.T) {
	emptySignaturePolicyEnvelope := &common.SignaturePolicyEnvelope{}
	ccmd1 := &chaincode.Metadata{Policy: protoutil.MarshalOrPanic(emptySignaturePolicyEnvelope)}
	notEmptySignaturePolicyEnvelope := &common.SignaturePolicyEnvelope{
		Rule:       &common.SignaturePolicy{},
		Identities: []*msp.MSPPrincipal{{Principal: []byte("principal-1")}},
	}
	ccmd2 := &chaincode.Metadata{Policy: protoutil.MarshalOrPanic(notEmptySignaturePolicyEnvelope)}
	notEmptySignaturePolicyEnvelope2 := &common.SignaturePolicyEnvelope{
		Rule:       &common.SignaturePolicy{},
		Identities: []*msp.MSPPrincipal{{Principal: []byte("principal-2")}},
	}
	ccmd3 := &chaincode.Metadata{
		Policy:             protoutil.MarshalOrPanic(notEmptySignaturePolicyEnvelope),
		CollectionPolicies: map[string][]byte{"col1": protoutil.MarshalOrPanic(notEmptySignaturePolicyEnvelope2)},
	}

	tests := []struct {
		name           string
		input          *chaincode.Metadata
		collNames      []string
		expectedReturn []policies.InquireablePolicy
	}{
		{
			name:           "Invalid policy bytes",
			input:          &chaincode.Metadata{Policy: []byte{1, 2, 3}},
			collNames:      nil,
			expectedReturn: nil,
		},
		{
			name:           "Empty signature policy envelope",
			input:          ccmd1,
			collNames:      nil,
			expectedReturn: nil,
		},
		{
			name:           "Not Empty signature policy envelope",
			input:          ccmd2,
			collNames:      nil,
			expectedReturn: []policies.InquireablePolicy{inquire.NewInquireableSignaturePolicy(notEmptySignaturePolicyEnvelope)},
		},
		{
			name:           "Not Empty signature policy envelopes with existing collection policy",
			input:          ccmd3,
			collNames:      []string{"col1"},
			expectedReturn: []policies.InquireablePolicy{inquire.NewInquireableSignaturePolicy(notEmptySignaturePolicyEnvelope2)},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			res, err := NewDiscoverySupport().PoliciesByChaincode(proceed, test.input, test.collNames...)
			require.NoError(t, err)
			require.Len(t, res, len(test.expectedReturn))
			for i := range test.expectedReturn {
				require.Equal(t, res[i].SatisfiedBy(), test.expectedReturn[i].SatisfiedBy())
			}
		})
	}
}

// PoliciesByChaincode asks before it decodes each distinct policy, and stops once it may not go on.
func TestPoliciesByChaincodeStops(t *testing.T) {
	policy := func(principal string) []byte {
		return protoutil.MarshalOrPanic(&common.SignaturePolicyEnvelope{
			Rule: &common.SignaturePolicy{}, Identities: []*msp.MSPPrincipal{{Principal: []byte(principal)}},
		})
	}
	shared := policy("shared")
	metadata := &chaincode.Metadata{Name: "cc", Policy: policy("chaincode"), CollectionPolicies: map[string][]byte{"a": shared, "b": shared, "c": policy("c")}}
	names := []string{"a", "b", "c", "without a policy", "another without a policy"}

	var asked int
	res, err := NewDiscoverySupport().PoliciesByChaincode(func() error { asked++; return nil }, metadata, names...)
	require.NoError(t, err)
	require.Len(t, res, 3)
	require.Equal(t, 3, asked)
	for stopAt := range asked {
		var asked int
		_, err := NewDiscoverySupport().PoliciesByChaincode(func() error {
			asked++
			if asked > stopAt {
				return errors.New("stopped")
			}
			return nil
		}, metadata, names...)
		require.EqualError(t, err, "stopped")
		require.Equal(t, stopAt+1, asked)
	}
}

// Not parallel: it captures the output of the global logger.
func TestInvalidPoliciesAreNotLogged(t *testing.T) {
	valid := protoutil.MarshalOrPanic(&common.SignaturePolicyEnvelope{Rule: &common.SignaturePolicy{}, Identities: []*msp.MSPPrincipal{{}}})
	invalid := protoutil.MarshalOrPanic(&common.SignaturePolicyEnvelope{Identities: []*msp.MSPPrincipal{{Principal: make([]byte, 1<<20)}}})
	logs := &bytes.Buffer{}
	defer flogging.SetWriter(flogging.SetWriter(logs))
	for _, metadata := range []*chaincode.Metadata{
		{Name: "cc", Policy: invalid},
		{Name: "cc", Policy: valid, CollectionPolicies: map[string][]byte{"col": invalid}},
	} {
		logs.Reset()
		res, err := NewDiscoverySupport().PoliciesByChaincode(proceed, metadata, "col")
		require.NoError(t, err)
		require.Empty(t, res)
		require.Contains(t, logs.String(), "Invalid policy for chaincode")
		require.Less(t, logs.Len(), 1024)
	}
}
