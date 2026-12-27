/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package privdata

import (
	mspp "github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/common/cauthdsl"
	"github.com/hyperledger/fabric/common/policies"
	"github.com/hyperledger/fabric/msp"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/proto"
)

// getPolicy creates a new policy from the policy envelope. It will return an error if the envelope has invalid policy config.
// Some caller (e.g., MembershipProvider.AsMemberOf) may drop the error and treat it as a RejectAll policy.
// In the future, we must revisit the callers if this method will return different types of errors.
func getPolicy(collectionPolicyConfig *peer.CollectionPolicyConfig, deserializer msp.IdentityDeserializer) (policies.Policy, error) {
	if collectionPolicyConfig == nil {
		return nil, errors.New("collection policy config is nil")
	}
	accessPolicyEnvelope := collectionPolicyConfig.GetSignaturePolicy()
	if accessPolicyEnvelope == nil {
		return nil, errors.New("collection config access policy is nil")
	}
	// create access policy from the envelope

	pp := cauthdsl.EnvelopeBasedPolicyProvider{Deserializer: deserializer}
	accessPolicy, err := pp.NewPolicy(accessPolicyEnvelope)
	if err != nil {
		return nil, errors.WithMessage(err, "failed constructing policy object out of collection policy config")
	}

	return accessPolicy, nil
}

// getMemberOrgs returns a map containing member orgs from a list of MSPPrincipals,
// it will skip identities it fails to process. identityMSPID resolves the MSP ID of an IDENTITY principal.
func getMemberOrgs(identities []*mspp.MSPPrincipal, identityMSPID func(serializedIdentity []byte) (string, error)) map[string]struct{} {
	memberOrgs := map[string]struct{}{}

	// get member org MSP IDs from the envelope
	for _, principal := range identities {
		switch principal.GetPrincipalClassification() {
		case mspp.MSPPrincipal_ROLE:
			// Principal contains the msp role
			mspRole := &mspp.MSPRole{}
			err := proto.Unmarshal(principal.GetPrincipal(), mspRole)
			if err == nil {
				memberOrgs[mspRole.GetMspIdentifier()] = struct{}{}
			}
		case mspp.MSPPrincipal_IDENTITY:
			mspID, err := identityMSPID(principal.GetPrincipal())
			if err == nil {
				memberOrgs[mspID] = struct{}{}
			}
		case mspp.MSPPrincipal_ORGANIZATION_UNIT:
			OU := &mspp.OrganizationUnit{}
			err := proto.Unmarshal(principal.GetPrincipal(), OU)
			if err == nil {
				memberOrgs[OU.GetMspIdentifier()] = struct{}{}
			}
		}
	}
	return memberOrgs
}

// deserializedMSPID resolves the MSP ID of a serialized identity through the channel's deserializer,
// which also checks that the MSP is defined on the channel and that the certificate parses.
func deserializedMSPID(deserializer msp.IdentityDeserializer) func([]byte) (string, error) {
	return func(serializedIdentity []byte) (string, error) {
		identity, err := deserializer.DeserializeIdentity(serializedIdentity)
		if err != nil {
			return "", err
		}
		return identity.GetMSPIdentifier(), nil
	}
}

// serializedMSPID reads the MSP ID recorded in a serialized identity without validating the identity.
func serializedMSPID(serializedIdentity []byte) (string, error) {
	sid := &mspp.SerializedIdentity{}
	if err := proto.Unmarshal(serializedIdentity, sid); err != nil {
		return "", err
	}
	return sid.GetMspid(), nil
}
