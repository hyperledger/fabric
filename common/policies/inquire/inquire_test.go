/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package inquire

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/hyperledger/fabric-lib-go/common/flogging/floggingtest"
	"github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric/common/policydsl"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/proto"
)

type testCase struct {
	name       string
	policy     string
	expected   map[string]struct{}
	principals []*msp.MSPPrincipal
}

func createPrincipals(orgNames ...string) []*msp.MSPPrincipal {
	principals := make([]*msp.MSPPrincipal, 0)
	appendPrincipal := func(orgName string) {
		principals = append(principals, &msp.MSPPrincipal{
			PrincipalClassification: msp.MSPPrincipal_ROLE,
			Principal:               protoutil.MarshalOrPanic(&msp.MSPRole{Role: msp.MSPRole_MEMBER, MspIdentifier: orgName}),
		})
	}
	for _, org := range orgNames {
		appendPrincipal(org)
	}
	return principals
}

var cases = []testCase{
	{
		name:   "orOfAnds",
		policy: "OR(AND('A.member', 'B.member'), 'C.member', AND('A.member', 'D.member'))",
		expected: map[string]struct{}{
			fmt.Sprintf("%v", []string{"A", "B"}): {},
			fmt.Sprintf("%v", []string{"C"}):      {},
			fmt.Sprintf("%v", []string{"A", "D"}): {},
		},
		principals: createPrincipals("A", "B", "C", "D", "A"),
	},
	{
		name:   "andOfOrs",
		policy: "AND('A.member', 'C.member', OR('B.member', 'D.member'))",
		expected: map[string]struct{}{
			fmt.Sprintf("%v", []string{"A", "C", "B"}): {},
			fmt.Sprintf("%v", []string{"A", "C", "D"}): {},
		},
		principals: createPrincipals("A", "C", "B", "D"),
	},
	{
		name:   "orOfOrs",
		policy: "OR('A.member', OR('B.member', 'C.member'))",
		expected: map[string]struct{}{
			fmt.Sprintf("%v", []string{"A"}): {},
			fmt.Sprintf("%v", []string{"B"}): {},
			fmt.Sprintf("%v", []string{"C"}): {},
		},
		principals: createPrincipals("A", "B", "C"),
	},
	{
		name:   "andOfAnds",
		policy: "AND('A.member', AND('B.member', 'C.member'), AND('D.member','A.member'))",
		expected: map[string]struct{}{
			fmt.Sprintf("%v", []string{"A", "B", "C", "D", "A"}): {},
		},
		principals: createPrincipals("A", "B", "C", "D"),
	},
}

func mspId(principal *msp.MSPPrincipal) string {
	role := &msp.MSPRole{}
	proto.Unmarshal(principal.GetPrincipal(), role)
	return role.GetMspIdentifier()
}

func TestSatisfiedBy(t *testing.T) {
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			p, err := policydsl.FromString(test.policy)
			require.NoError(t, err)

			ip := NewInquireableSignaturePolicy(p)
			satisfiedBy := ip.SatisfiedBy()

			actual := make(map[string]struct{})
			for _, ps := range satisfiedBy {
				var principals []string
				for _, principal := range ps {
					principals = append(principals, mspId(principal))
				}
				actual[fmt.Sprintf("%v", principals)] = struct{}{}
			}

			require.Equal(t, test.expected, actual)
		})
	}
}

// Raw protobuf policies bypass the DSL parser's guards; malformed thresholds
// and indices must terminate inquiry instead of hanging or panicking.
func TestSatisfiedByMalformedPolicies(t *testing.T) {
	signedBy := func(i int32) *common.SignaturePolicy {
		return &common.SignaturePolicy{Type: &common.SignaturePolicy_SignedBy{SignedBy: i}}
	}

	negativeThreshold := NewInquireableSignaturePolicy(&common.SignaturePolicyEnvelope{
		Identities: createPrincipals("A"),
		Rule: &common.SignaturePolicy{Type: &common.SignaturePolicy_NOutOf_{
			NOutOf: &common.SignaturePolicy_NOutOf{N: -1, Rules: []*common.SignaturePolicy{signedBy(0)}},
		}},
	})
	require.Empty(t, negativeThreshold.SatisfiedBy())

	negativeIndex := NewInquireableSignaturePolicy(&common.SignaturePolicyEnvelope{
		Identities: createPrincipals("A"),
		Rule:       signedBy(-1),
	})
	require.NotPanics(t, func() {
		require.Empty(t, negativeIndex.SatisfiedBy())
	})
}

func TestSatisfiedByEmptyPolicy(t *testing.T) {
	backupLogger := logger
	defer func() {
		logger = backupLogger
	}()

	logged := make(map[string]struct{})

	logger = logger.WithOptions(zap.Hooks(func(entry zapcore.Entry) error {
		logged[entry.Message] = struct{}{}
		return nil
	}))

	ip := NewInquireableSignaturePolicy(&common.SignaturePolicyEnvelope{
		Identities: []*msp.MSPPrincipal{{}},
	})

	require.Nil(t, ip.SatisfiedBy())

	require.Equal(t, map[string]struct{}{
		"Malformed policy, it is either not composed of signature policy envelopes or is missing some": {},
	}, logged)
}

func TestSatisfiedByTooManyCombinations(t *testing.T) {
	// We have 26 choose 15 members which is 7,726,160
	// and we ensure we don't return so many combinations,
	// but limit it to combinationsUpperBound.

	p, err := policydsl.FromString("OutOf(15, 'A.member', 'B.member', 'C.member', 'D.member', 'E.member', 'F.member'," +
		" 'G.member', 'H.member', 'I.member', 'J.member', 'K.member', 'L.member', 'M.member', 'N.member', 'O.member', " +
		"'P.member', 'Q.member', 'R.member', 'S.member', 'T.member', 'U.member', 'V.member', 'W.member', 'X.member', " +
		"'Y.member', 'Z.member')")
	require.NoError(t, err)

	ip := NewInquireableSignaturePolicy(p)
	satisfiedBy := ip.SatisfiedBy()

	actual := make(map[string]struct{})
	for _, ps := range satisfiedBy {
		// Every subset is of size 15, as needed by the endorsement policy.
		require.Len(t, ps, 15)
		var principals []string
		for _, principal := range ps {
			principals = append(principals, mspId(principal))
		}
		actual[fmt.Sprintf("%v", principals)] = struct{}{}
	}
	// Total combinations are capped by the combinationsUpperBound.
	require.Less(t, len(actual), combinationsUpperBound)
}

func TestSatisfiedByLeafThatIsNotSignedByIsNotLoggedAsWarning(t *testing.T) {
	oldLogger := logger
	l, recorder := floggingtest.NewTestLogger(t, floggingtest.AtLevel(zapcore.WarnLevel))
	logger = l
	defer func() { logger = oldLogger }()

	signedBy := &common.SignaturePolicy{Type: &common.SignaturePolicy_SignedBy{SignedBy: 0}}
	zeroThreshold := &common.SignaturePolicy{Type: &common.SignaturePolicy_NOutOf_{
		NOutOf: &common.SignaturePolicy_NOutOf{N: 0, Rules: []*common.SignaturePolicy{signedBy}},
	}}
	policy := NewInquireableSignaturePolicy(&common.SignaturePolicyEnvelope{
		Rule:       zeroThreshold,
		Identities: []*msp.MSPPrincipal{{}},
	})
	require.Empty(t, policy.SatisfiedBy())
	require.Empty(t, recorder.Entries())
}

func TestSatisfiedByWithin(t *testing.T) {
	measure := measuresAllocations(t)
	identity := &msp.MSPPrincipal{
		PrincipalClassification: msp.MSPPrincipal_IDENTITY,
		Principal:               protoutil.MarshalOrPanic(&msp.SerializedIdentity{Mspid: "A", IdBytes: make([]byte, 1<<20)}),
	}
	envelope := func(policy string, principals ...*msp.MSPPrincipal) *common.SignaturePolicyEnvelope {
		env, err := policydsl.FromString(policy)
		require.NoError(t, err)
		if principals != nil {
			env.Identities = principals
		}
		return env
	}
	for _, tc := range []struct {
		name   string
		policy *common.SignaturePolicyEnvelope
		sets   int
	}{
		{name: "MAJORITY of 7", policy: envelope("OutOf(4, 'A.member', 'B.member', 'C.member', 'D.member', 'E.member', 'F.member', 'G.member')"), sets: 35},
		{name: "nested", policy: envelope("OutOf(2, OutOf(1, 'A.member', 'B.member'), OutOf(2, 'C.member', 'D.member', 'E.member'))"), sets: 6},
		{name: "repeated principal", policy: envelope("OutOf(3, 'A.member', 'A.member', 'A.member', 'A.member', 'A.member')"), sets: 10},
		{name: "one large principal", policy: envelope("OutOf(1, 'A.member', 'A.member')", identity, identity), sets: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := NewInquireableSignaturePolicy(tc.policy)
			budget := NewBudget(1 << 34)
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			sets, err := SatisfiedByWithin(policy, budget)
			runtime.ReadMemStats(&after)
			require.NoError(t, err)
			require.Len(t, sets, tc.sets)
			require.Equal(t, fmt.Sprint(policy.SatisfiedBy()), fmt.Sprint(sets.ToPrincipalSets()))
			// A budget of n units allocates at most n/8 bytes; 512 bytes of slack absorb small changes of the
			// runtime, and are less than the kilobyte a large principal used to be undercharged.
			if allocated := after.TotalAlloc - before.TotalAlloc; measure {
				require.LessOrEqual(t, allocated*allocatedByteCost, budget.Spent()+512*allocatedByteCost, "allocated %d bytes, spent %d units", allocated, budget.Spent())
			}

			// The work fits a budget of exactly what it spent, and stops with an error in one unit less.
			spent := budget.Spent()
			_, err = SatisfiedByWithin(policy, NewBudget(spent))
			require.NoError(t, err)
			sets, err = SatisfiedByWithin(policy, NewBudget(spent-1))
			require.EqualError(t, err, fmt.Sprintf("work exceeds the limit of %d units", spent-1))
			require.Nil(t, sets)
		})
	}

	t.Run("unsatisfiable", func(t *testing.T) {
		sets, err := SatisfiedByWithin(NewInquireableSignaturePolicy(envelope("OutOf(3, 'A.member', 'B.member')")), NewBudget(1<<20))
		require.NoError(t, err)
		require.Empty(t, sets)
	})

	t.Run("principal that cannot be compared", func(t *testing.T) {
		anonymity := &msp.MSPPrincipal{PrincipalClassification: msp.MSPPrincipal_ANONYMITY}
		_, err := SatisfiedByWithin(NewInquireableSignaturePolicy(envelope("OutOf(1, 'A.member')", anonymity)), NewBudget(1<<20))
		require.EqualError(t, err, "failed creating a comparable principal set")
	})
}
