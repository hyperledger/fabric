/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package gateway

import (
	"bytes"
	"testing"

	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/stretchr/testify/require"
)

// PKI-IDs that differ only after their first 32 bytes, which is where their printed form is cut.
func longPKIIDs() (string, string) {
	prefix := bytes.Repeat([]byte{0xab}, 32)
	return string(append(prefix, "peer-a"...)), string(append(prefix, "peer-b"...))
}

func TestPlanDistinguishesLongPKIIDs(t *testing.T) {
	idA, idB := longPKIIDs()
	endorserA := &endorser{endpointConfig: &endpointConfig{pkiid: []byte(idA), address: "peer1:8051", mspid: "msp1"}}
	endorserB := &endorser{endpointConfig: &endpointConfig{pkiid: []byte(idB), address: "peer2:9051", mspid: "msp2"}}
	plan := newPlan(
		[]*layout{{required: map[string]int{"g1": 1, "g2": 1}}},
		map[string][]*endorser{"g1": {endorserA}, "g2": {endorserB}},
	)

	require.True(t, plan.processEndorsement(endorserA, &peer.ProposalResponse{Payload: []byte("p"), Endorsement: &peer.Endorsement{Endorser: []byte("a")}}))
	require.True(t, plan.processEndorsement(endorserB, &peer.ProposalResponse{Payload: []byte("p"), Endorsement: &peer.Endorsement{Endorser: []byte("b")}}))
	require.NotNil(t, plan.completedLayout)
}

func TestRegistryConnectsPeersWithLongPKIIDs(t *testing.T) {
	idA, idB := longPKIIDs()
	test := prepareTest(t, &testDef{members: []networkMember{
		{"id1", "localhost:7051", "msp1", 0},
		{idA, "peer1:8051", "msp1", 0},
		{idB, "peer2:9051", "msp2", 0},
	}})

	require.NoError(t, test.server.registry.connectChannelPeers(testChannel, false))
	require.Contains(t, test.server.registry.remoteEndorsers, "peer1:8051")
	require.Contains(t, test.server.registry.remoteEndorsers, "peer2:9051")
}
