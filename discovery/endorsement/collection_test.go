/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package endorsement

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/common/policies"
	"github.com/hyperledger/fabric/common/policies/inquire"
	"github.com/hyperledger/fabric/gossip/api"
	gcommon "github.com/hyperledger/fabric/gossip/common"
	disc "github.com/hyperledger/fabric/gossip/discovery"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
)

func TestPrincipalsFromCollectionConfig(t *testing.T) {
	t.Run("Empty config", func(t *testing.T) {
		res, err := principalsFromCollectionConfig(nil, nil)
		require.NoError(t, err)
		require.Empty(t, res)
	})

	t.Run("Not empty config", func(t *testing.T) {
		org1AndOrg2 := []*msp.MSPPrincipal{orgPrincipal("Org1MSP"), orgPrincipal("Org2MSP")}
		org3AndOrg4 := []*msp.MSPPrincipal{orgPrincipal("Org3MSP"), orgPrincipal("Org4MSP")}
		col2principals := map[string][]*msp.MSPPrincipal{
			"foo": org1AndOrg2,
			"bar": org3AndOrg4,
		}
		config := buildCollectionConfig(col2principals)
		res, err := principalsFromCollectionConfig(config, nil)
		require.NoError(t, err)
		assertEqualPrincipalSets(t, org1AndOrg2, res["foo"])
		assertEqualPrincipalSets(t, org3AndOrg4, res["bar"])
		require.Empty(t, res["baz"])
	})
}

func TestNewCollectionFilterInvalidInput(t *testing.T) {
	t.Run("Invalid collection type", func(t *testing.T) {
		collections := &peer.CollectionConfigPackage{}
		collections.Config = []*peer.CollectionConfig{
			{
				Payload: nil,
			},
		}
		filter, err := principalsFromCollectionConfig(collections, nil)
		require.Nil(t, filter)
		require.Contains(t, err.Error(), "expected a static collection")
	})

	t.Run("Invalid membership policy", func(t *testing.T) {
		collections := &peer.CollectionConfigPackage{}
		collections.Config = []*peer.CollectionConfig{
			{
				Payload: &peer.CollectionConfig_StaticCollectionConfig{
					StaticCollectionConfig: &peer.StaticCollectionConfig{
						Name: "foo",
					},
				},
			},
		}
		filter, err := principalsFromCollectionConfig(collections, nil)
		require.Nil(t, filter)
		require.Contains(t, err.Error(), "MemberOrgsPolicy of foo is nil")
	})

	t.Run("Missing policy", func(t *testing.T) {
		collections := &peer.CollectionConfigPackage{}
		collections.Config = []*peer.CollectionConfig{
			{
				Payload: &peer.CollectionConfig_StaticCollectionConfig{
					StaticCollectionConfig: &peer.StaticCollectionConfig{
						Name:             "foo",
						MemberOrgsPolicy: &peer.CollectionPolicyConfig{},
					},
				},
			},
		}
		filter, err := principalsFromCollectionConfig(collections, nil)
		require.Nil(t, filter)
		require.Contains(t, err.Error(), "policy of foo is nil")
	})
}

func TestToIdentityFilter(t *testing.T) {
	col2principals := make(principalSetsByCollectionName)
	col2principals["foo"] = []*msp.MSPPrincipal{orgPrincipal("Org1MSP"), orgPrincipal("Org2MSP")}

	t.Run("collection doesn't exist in mapping", func(t *testing.T) {
		filter, _, err := col2principals.toIdentityFilter("mychannel", newMemoizedEvaluator(&principalEvaluatorMock{}, nil), "mycc", []string{"bar"}, nil)
		require.Nil(t, filter)
		require.Equal(t, "collection bar doesn't exist in collection config for chaincode mycc", err.Error())
	})

	t.Run("collection exists in mapping", func(t *testing.T) {
		filter, _, err := col2principals.toIdentityFilter("mychannel", newMemoizedEvaluator(&principalEvaluatorMock{}, nil), "mycc", []string{"foo"}, nil)
		require.NoError(t, err)
		identity := protoutil.MarshalOrPanic(&msp.SerializedIdentity{
			Mspid: "Org2MSP",
		})
		requireAccepts(t, true, filter, identity)
		identity = protoutil.MarshalOrPanic(&msp.SerializedIdentity{
			Mspid: "Org3MSP",
		})
		requireAccepts(t, false, filter, identity)
	})
}

func requireAccepts(t *testing.T, expected bool, filter identityFilter, identity api.PeerIdentityType) {
	t.Helper()
	accepted, err := filter(identity)
	require.NoError(t, err)
	require.Equal(t, expected, accepted)
}

func TestCombine(t *testing.T) {
	filter1 := identityFilter(func(identity api.PeerIdentityType) (bool, error) {
		return bytes.Equal([]byte("p1"), identity) || bytes.Equal([]byte("p2"), identity), nil
	})

	filter2 := identityFilter(func(identity api.PeerIdentityType) (bool, error) {
		return bytes.Equal([]byte("p2"), identity) || bytes.Equal([]byte("p3"), identity), nil
	})

	filter := identityFilters{filter1, filter2}.combine()
	requireAccepts(t, false, filter, api.PeerIdentityType("p1"))
	requireAccepts(t, true, filter, api.PeerIdentityType("p2"))
	requireAccepts(t, false, filter, api.PeerIdentityType("p3"))
	requireAccepts(t, false, filter, api.PeerIdentityType("p4"))
}

func TestToMemberFilter(t *testing.T) {
	unauthorizedIdentity := api.PeerIdentityType("unauthorizedIdentity")
	authorizedIdentity := api.PeerIdentityType("authorizedIdentity")
	notPresentIdentity := api.PeerIdentityType("api.PeerIdentityInfo")

	filter := identityFilter(func(identity api.PeerIdentityType) (bool, error) {
		return bytes.Equal(authorizedIdentity, identity), nil
	})
	identityInfoByID := map[string]api.PeerIdentityInfo{
		"authorizedIdentity":   {PKIId: gcommon.PKIidType(authorizedIdentity), Identity: authorizedIdentity},
		"unauthorizedIdentity": {PKIId: gcommon.PKIidType(unauthorizedIdentity), Identity: unauthorizedIdentity},
	}
	memberFilter := filter.toMemberFilter(identityInfoByID)

	t.Run("Member is authorized", func(t *testing.T) {
		authorized, err := memberFilter(disc.NetworkMember{
			PKIid: gcommon.PKIidType(authorizedIdentity),
		})
		require.NoError(t, err)
		require.True(t, authorized)
	})

	t.Run("Member is unauthorized", func(t *testing.T) {
		authorized, err := memberFilter(disc.NetworkMember{
			PKIid: gcommon.PKIidType(unauthorizedIdentity),
		})
		require.NoError(t, err)
		require.False(t, authorized)
	})

	t.Run("Member is not found in mapping", func(t *testing.T) {
		authorized, err := memberFilter(disc.NetworkMember{
			PKIid: gcommon.PKIidType(notPresentIdentity),
		})
		require.NoError(t, err)
		require.False(t, authorized)
	})
}

func TestIsIdentityAuthorizedByPrincipalSet(t *testing.T) {
	principals := []*msp.MSPPrincipal{orgPrincipal("Org1MSP"), orgPrincipal("Org2MSP")}
	t.Run("Authorized", func(t *testing.T) {
		identity := protoutil.MarshalOrPanic(&msp.SerializedIdentity{
			Mspid: "Org1MSP",
		})
		authorized, err := isIdentityAuthorizedByPrincipalSet("mychannel", newMemoizedEvaluator(&principalEvaluatorMock{}, nil), principals, identity)
		require.NoError(t, err)
		require.True(t, authorized)
	})

	t.Run("Unauthorized", func(t *testing.T) {
		identity := protoutil.MarshalOrPanic(&msp.SerializedIdentity{
			Mspid: "Org3MSP",
		})
		authorized, err := isIdentityAuthorizedByPrincipalSet("mychannel", newMemoizedEvaluator(&principalEvaluatorMock{}, nil), principals, identity)
		require.NoError(t, err)
		require.False(t, authorized)
	})
}

func TestFilterForPrincipalSets(t *testing.T) {
	org1AndOrg2 := []*msp.MSPPrincipal{orgPrincipal("Org1MSP"), orgPrincipal("Org2MSP")}
	org2AndOrg3 := []*msp.MSPPrincipal{orgPrincipal("Org2MSP"), orgPrincipal("Org3MSP")}
	org3AndOrg4 := []*msp.MSPPrincipal{orgPrincipal("Org3MSP"), orgPrincipal("Org4MSP")}

	identity := protoutil.MarshalOrPanic(&msp.SerializedIdentity{
		Mspid: "Org2MSP",
	})

	t.Run("Identity is authorized by all principals", func(t *testing.T) {
		filter := filterForPrincipalSets("mychannel", newMemoizedEvaluator(&principalEvaluatorMock{}, nil), policies.PrincipalSets{org1AndOrg2, org2AndOrg3})
		requireAccepts(t, true, filter, identity)
	})

	t.Run("Identity is not authorized by all principals", func(t *testing.T) {
		filter := filterForPrincipalSets("mychannel", newMemoizedEvaluator(&principalEvaluatorMock{}, nil), policies.PrincipalSets{org1AndOrg2, org3AndOrg4})
		requireAccepts(t, false, filter, identity)
	})
}

// A check that the budget does not allow is an error of the filter, not a peer that is not authorized, and
// ends the filtering at once.
func TestFilterStopsAtAFailedCheck(t *testing.T) {
	principals := make([]*msp.MSPPrincipal, 10)
	for i := range principals {
		principals[i] = orgPrincipal(fmt.Sprintf("Org%dMSP", i+1))
	}
	identity := api.PeerIdentityType(protoutil.MarshalOrPanic(&msp.SerializedIdentity{Mspid: "NoSuchMSP"}))
	identityInfoByID := map[string]api.PeerIdentityInfo{"peer": {Identity: identity}}
	members := slices.Repeat(disc.Members{{PKIid: gcommon.PKIidType("peer")}}, 1000)

	for name, stop := range map[string]func(*inquire.Budget, chan struct{}){
		"exhausted": func(budget *inquire.Budget, _ chan struct{}) { _ = budget.Spend(math.MaxUint64) },
		"cancelled": func(_ *inquire.Budget, done chan struct{}) { close(done) },
	} {
		t.Run(name, func(t *testing.T) {
			budget := inquire.NewBudget(RequestWorkLimit)
			done := make(chan struct{})
			budget.StopOn(done)
			evaluator := &countingPrincipalEvaluator{}
			filter := filterForPrincipalSets("mychannel", newMemoizedEvaluator(stoppingEvaluator{evaluator, func() {
				if evaluator.calls == 3 {
					stop(budget, done)
				}
			}}, budget), policies.PrincipalSets{principals, principals})

			var visited int
			accepts := identityFilters{filter, filter}.combine().toMemberFilter(identityInfoByID)
			_, err := filterMembers(budget, members, func(member disc.NetworkMember) (bool, error) {
				visited++
				return accepts(member)
			})
			require.ErrorContains(t, err, "work ")
			require.Equal(t, 3, evaluator.calls)
			require.Equal(t, 1, visited)
		})
	}
}

// A check that the budget does not allow is an error at every step between the budget and the loops.
func TestChecksReturnTheErrorOfTheBudget(t *testing.T) {
	const exceeded = "work exceeds the limit of 0 units"
	evaluator := newMemoizedEvaluator(&principalEvaluatorMock{}, inquire.NewBudget(0))
	principal := orgPrincipal("Org1MSP")

	_, err := satisfiesPrincipal(evaluator, "mychannel", memberIdentities{})(disc.NetworkMember{}, principal)
	require.EqualError(t, err, exceeded)
	_, err = isIdentityAuthorizedByPrincipalSet("mychannel", evaluator, policies.PrincipalSet{principal}, nil)
	require.EqualError(t, err, exceeded)
	filter := filterForPrincipalSets("mychannel", evaluator, policies.PrincipalSets{{principal}})
	_, err = filter(nil)
	require.EqualError(t, err, exceeded)
	_, err = identityFilters{filter}.combine()(nil)
	require.EqualError(t, err, exceeded)
	_, err = filter.toMemberFilter(map[string]api.PeerIdentityInfo{"p": {}})(disc.NetworkMember{PKIid: gcommon.PKIidType("p")})
	require.EqualError(t, err, exceeded)
}

// stoppingEvaluator calls then after each check.
type stoppingEvaluator struct {
	principalEvaluator
	then func()
}

func (e stoppingEvaluator) SatisfiesPrincipal(channel string, identity []byte, principal *msp.MSPPrincipal) error {
	defer e.then()
	return e.principalEvaluator.SatisfiesPrincipal(channel, identity, principal)
}

func buildCollectionConfig(col2principals map[string][]*msp.MSPPrincipal) *peer.CollectionConfigPackage {
	collections := &peer.CollectionConfigPackage{}
	for col, principals := range col2principals {
		collections.Config = append(collections.Config, &peer.CollectionConfig{
			Payload: &peer.CollectionConfig_StaticCollectionConfig{
				StaticCollectionConfig: &peer.StaticCollectionConfig{
					Name: col,
					MemberOrgsPolicy: &peer.CollectionPolicyConfig{
						Payload: &peer.CollectionPolicyConfig_SignaturePolicy{
							SignaturePolicy: &common.SignaturePolicyEnvelope{
								Identities: principals,
							},
						},
					},
				},
			},
		})
	}

	return collections
}

func orgPrincipal(mspID string) *msp.MSPPrincipal {
	return &msp.MSPPrincipal{
		PrincipalClassification: msp.MSPPrincipal_ROLE,
		Principal: protoutil.MarshalOrPanic(&msp.MSPRole{
			MspIdentifier: mspID,
			Role:          msp.MSPRole_PEER,
		}),
	}
}

func assertEqualPrincipalSets(t *testing.T, ps1, ps2 policies.PrincipalSet) {
	ps1s := fmt.Sprintf("%v", ps1)
	ps2s := fmt.Sprintf("%v", ps2)
	require.Equal(t, ps1s, ps2s)
}
