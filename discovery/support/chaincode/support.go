/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package chaincode

import (
	"github.com/hyperledger/fabric-lib-go/common/flogging"
	common2 "github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric/common/chaincode"
	"github.com/hyperledger/fabric/common/policies"
	"github.com/hyperledger/fabric/common/policies/inquire"
	"google.golang.org/protobuf/proto"
)

var logger = flogging.MustGetLogger("discovery.DiscoverySupport")

// DiscoverySupport implements support that is used for service discovery
// that is related to chaincode
type DiscoverySupport struct{}

// NewDiscoverySupport creates a new DiscoverySupport
func NewDiscoverySupport() *DiscoverySupport {
	return &DiscoverySupport{}
}

// PoliciesByChaincode returns the distinct policies of the collections in the chaincode's metadata, or the policy of
// the chaincode if there are none. It calls proceed before it decodes each policy, and returns its error.
func (s *DiscoverySupport) PoliciesByChaincode(proceed func() error, chaincodeData *chaincode.Metadata, collections ...string) ([]policies.InquireablePolicy, error) {
	cc := chaincodeData.Name

	// chaincode policy
	if err := proceed(); err != nil {
		return nil, err
	}
	pol := &common2.SignaturePolicyEnvelope{}
	if err := proto.Unmarshal(chaincodeData.Policy, pol); err != nil {
		logger.Errorf("Failed unmarshalling policy for chaincode %.256q: %.256s", cc, err.Error())
		return nil, nil
	}
	if len(pol.GetIdentities()) == 0 || pol.GetRule() == nil {
		logger.Errorf("Invalid policy for chaincode %.256q: it has %d identities, and a rule: %t", cc, len(pol.GetIdentities()), pol.GetRule() != nil)
		return nil, nil
	}
	// chaincodeData.CollectionPolicies will be nil when using legacy lifecycle (lscc)
	// because collection endorsement policies are not supported in lscc
	chaincodePolicy := inquire.NewInquireableSignaturePolicy(pol)
	if chaincodeData.CollectionPolicies == nil || len(collections) == 0 {
		return []policies.InquireablePolicy{chaincodePolicy}, nil
	}

	// process any collection policies
	inquireablePolicies := make(map[string]struct{})
	var chaincodePolicyApplies bool
	uniqueInquireablePolicies := []policies.InquireablePolicy{}

	for _, collectionName := range collections {
		// default to the chaincode policy if the collection policy doesn't exist
		if _, collectionPolicyExists := chaincodeData.CollectionPolicies[collectionName]; !collectionPolicyExists {
			if chaincodePolicyApplies {
				continue
			}
			chaincodePolicyApplies = true
			if _, exists := inquireablePolicies[string(chaincodeData.Policy)]; !exists {
				uniqueInquireablePolicies = append(uniqueInquireablePolicies, chaincodePolicy)
				inquireablePolicies[string(chaincodeData.Policy)] = struct{}{}
			}
			continue
		}

		collectionPolicy := chaincodeData.CollectionPolicies[collectionName]
		// Many collections may have one policy of the channel, which is decoded and added once.
		if _, exists := inquireablePolicies[string(collectionPolicy)]; exists {
			continue
		}
		if err := proceed(); err != nil {
			return nil, err
		}
		pol := &common2.SignaturePolicyEnvelope{}
		if err := proto.Unmarshal(collectionPolicy, pol); err != nil {
			logger.Errorf("Failed unmarshalling collection policy for chaincode %.256q collection %.256q: %.256s", cc, collectionName, err.Error())
			return nil, nil
		}
		if len(pol.GetIdentities()) == 0 || pol.GetRule() == nil {
			logger.Errorf("Invalid policy for chaincode %.256q collection %.256q: it has %d identities, and a rule: %t",
				cc, collectionName, len(pol.GetIdentities()), pol.GetRule() != nil)
			return nil, nil
		}
		uniqueInquireablePolicies = append(uniqueInquireablePolicies, inquire.NewInquireableSignaturePolicy(pol))
		inquireablePolicies[string(collectionPolicy)] = struct{}{}
	}

	return uniqueInquireablePolicies, nil
}
