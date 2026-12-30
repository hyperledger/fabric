/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package inquire

import (
	"fmt"
	"strconv"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric/common/graph"
	"github.com/hyperledger/fabric/common/policies"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/proto"
)

var logger = flogging.MustGetLogger("policies.inquire")

const (
	combinationsUpperBound = 10000
)

type inquireableSignaturePolicy struct {
	sigPol *common.SignaturePolicyEnvelope
}

// NewInquireableSignaturePolicy creates a signature policy that can be inquired,
// from a policy and a signature policy.
func NewInquireableSignaturePolicy(sigPol *common.SignaturePolicyEnvelope) policies.InquireablePolicy {
	return &inquireableSignaturePolicy{
		sigPol: sigPol,
	}
}

// PolicyKey returns the encoding of the policy as a comparable key.
func (isp *inquireableSignaturePolicy) PolicyKey() string {
	// Marshal fails only on invalid strings or missing required fields, which these messages do not have.
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(isp.sigPol)
	return string(b)
}

// SatisfiedBy returns a slice of PrincipalSets that each of them
// satisfies the policy.
func (isp *inquireableSignaturePolicy) SatisfiedBy() []policies.PrincipalSet {
	// A nil budget is unlimited, so there is no error.
	res, _ := isp.satisfiedBy(nil)
	return res
}

func (isp *inquireableSignaturePolicy) satisfiedBy(budget *Budget) ([]policies.PrincipalSet, error) {
	vertices, idBytes := policyTreeSize(isp.sigPol.GetRule(), 1)
	if err := budget.Spend(satAdd(satMul(vertices, visitCost+graphVertexBytes*allocatedByteCost), satMul(idBytes, allocatedByteCost))); err != nil {
		return nil, err
	}
	rootId := strconv.Itoa(0)
	root := graph.NewTreeVertex(rootId, isp.sigPol.GetRule())
	computePolicyTree(root)
	perms, err := root.ToTree().PermuteWithin(combinationsUpperBound, budgetCharger{budget})
	if err != nil {
		return nil, err
	}
	// Each permutation is walked once, with a queue of its vertices and a pointer per leaf.
	if err := budget.Spend(satMul(uint64(len(perms)), satMul(vertices, visitCost+48*allocatedByteCost))); err != nil {
		return nil, err
	}
	var res []policies.PrincipalSet
	for _, perm := range perms {
		// Paid for above; an empty charge stops the walk once the budget is stopped.
		if err := budget.Spend(0); err != nil {
			return nil, err
		}
		principalSet := principalsOfTree(perm, isp.sigPol.GetIdentities())
		if len(principalSet) == 0 {
			return nil, nil
		}
		res = append(res, principalSet)
	}
	return res, nil
}

// policyTreeSize returns the vertices of the tree of rule, and the bytes of their ids, the root's being idLen.
func policyTreeSize(rule *common.SignaturePolicy, idLen uint64) (uint64, uint64) {
	vertices, idBytes := uint64(1), idLen
	for i, child := range rule.GetNOutOf().GetRules() {
		v, b := policyTreeSize(child, idLen+1+uint64(len(strconv.Itoa(i))))
		vertices, idBytes = satAdd(vertices, v), satAdd(idBytes, b)
	}
	return vertices, idBytes
}

// budgetCharger charges the permutations of a policy tree to a budget.
type budgetCharger struct {
	budget *Budget
}

func (c budgetCharger) Charge(visits, bytes uint64) error {
	return c.budget.Spend(satAdd(satMul(visits, visitCost), satMul(bytes, allocatedByteCost)))
}

// SatisfiedByWithin returns the principal sets that satisfy the policy as comparable principal sets,
// charging their computation to the budget. It returns no sets if the policy cannot be satisfied.
func SatisfiedByWithin(policy policies.InquireablePolicy, budget *Budget) (ComparablePrincipalSets, error) {
	var sets []policies.PrincipalSet
	if isp, ok := policy.(*inquireableSignaturePolicy); ok {
		var err error
		if sets, err = isp.satisfiedBy(budget); err != nil {
			return nil, err
		}
	} else {
		sets = policy.SatisfiedBy()
	}
	// Sets of one policy name the principals of its envelope, so each is unmarshalled once.
	comparable := make(map[*msp.MSPPrincipal]*ComparablePrincipal)
	res := make(ComparablePrincipalSets, 0, len(sets))
	for _, set := range sets {
		if err := budget.Spend(satMul(uint64(len(set))*8+24, allocatedByteCost)); err != nil {
			return nil, err
		}
		cps := make(ComparablePrincipalSet, len(set))
		for i, principal := range set {
			cp, exists := comparable[principal]
			if !exists {
				if err := budget.Spend(satMul(uint64(len(principal.GetPrincipal()))+principalBytes, allocatedByteCost)); err != nil {
					return nil, err
				}
				if cp = NewComparablePrincipal(principal); cp == nil {
					return nil, errors.New("failed creating a comparable principal set")
				}
				comparable[principal] = cp
			}
			cps[i] = cp
		}
		res = append(res, cps)
	}
	return res, nil
}

func principalsOfTree(tree *graph.Tree, principals policies.PrincipalSet) policies.PrincipalSet {
	var principalSet policies.PrincipalSet
	i := tree.BFS()
	for {
		v := i.Next()
		if v == nil {
			break
		}
		if !v.IsLeaf() {
			continue
		}
		pol := v.Data.(*common.SignaturePolicy)
		if pol == nil {
			logger.Warnf("Malformed policy, it is either not composed of signature policy envelopes or is missing some")
			return nil
		}
		switch principalIndex := pol.GetType().(type) {
		case *common.SignaturePolicy_SignedBy:
			// Raw protobuf policies bypass the DSL parser, so negative indices
			// must be rejected here as well.
			if principalIndex.SignedBy < 0 || len(principals) <= int(principalIndex.SignedBy) {
				logger.Warning("Failed computing principalsOfTree, index out of bounds")
				return nil
			}
			principal := principals[principalIndex.SignedBy]
			principalSet = append(principalSet, principal)
		default:
			// Leaf vertex is not of type SignedBy
			logger.Debugf("Leaf vertex %.256s is of type %T", v.Id, pol.GetType())
			return nil
		}
	}
	return principalSet
}

func computePolicyTree(v *graph.TreeVertex) {
	sigPol := v.Data.(*common.SignaturePolicy)
	if p := sigPol.GetNOutOf(); p != nil {
		v.Threshold = int(p.GetN())
		for i, rule := range p.GetRules() {
			id := fmt.Sprintf("%s.%d", v.Id, i)
			u := v.AddDescendant(graph.NewTreeVertex(id, rule))
			computePolicyTree(u)
		}
	}
}
