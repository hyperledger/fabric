// Copyright IBM Corp. All Rights Reserved.
//
// SPDX-License-Identifier: Apache-2.0

package smartbft_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyperledger/SmartBFT/smartbftprotos"
	"github.com/hyperledger/fabric-lib-go/common/flogging"
	cb "github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	ab "github.com/hyperledger/fabric-protos-go-apiv2/orderer"
	"github.com/hyperledger/fabric/common/channelconfig"
	"github.com/hyperledger/fabric/common/crypto/tlsgen"
	"github.com/hyperledger/fabric/internal/configtxlator/update"
	"github.com/hyperledger/fabric/orderer/consensus/smartbft"
	smartBFTMocks "github.com/hyperledger/fabric/orderer/consensus/smartbft/mocks"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

var nonce uint64 = 0

// Scenario:
// 1. Start a network of 4 nodes
// 2. Submit a TX and wait for the TX to be received by all nodes
// 3. Restart all nodes
// 4. Submit a TX and wait for the TX to be received by all nodes
func TestSuccessfulTxPropagation(t *testing.T) {
	dir := t.TempDir()
	channelId := "testchannel"

	// start a network
	networkSetupInfo := NewNetworkSetupInfo(t, channelId, dir)
	nodeMap := networkSetupInfo.CreateNodes(4)
	networkSetupInfo.StartAllNodes()

	// wait until all nodes have the genesis block in their ledger
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(1)
	}

	// send a tx to all nodes and wait the tx will be added to each ledger
	env := createEndorserTxEnvelope("TEST_MESSAGE #1", channelId)
	err := networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(2)
	}

	// restarting all nodes
	err = networkSetupInfo.RestartAllNodes()
	require.NoError(t, err)

	// send a tx to all nodes again and wait the tx will be added to each ledger
	env = createEndorserTxEnvelope("TEST_MESSAGE #2", channelId)
	err = networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(3)
	}
}

// Scenario:
// 1. Start a network of 4 nodes
// 2. Submit a TX and wait for the TX to be received by all nodes
// 3. Stop the leader and wait for a new one to be elected
// 4. Submit a TX and wait for the TX to be received by all nodes
func TestStopLeaderAndSuccessfulTxPropagation(t *testing.T) {
	dir := t.TempDir()
	channelId := "testchannel"

	// start a network
	networkSetupInfo := NewNetworkSetupInfo(t, channelId, dir)
	nodeMap := networkSetupInfo.CreateNodes(4)
	networkSetupInfo.StartAllNodes()

	// wait until all nodes have the genesis block in their ledger
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(1)
	}

	// send a tx to all nodes and wait the tx will be added to each ledger
	env := createEndorserTxEnvelope("TEST_MESSAGE #1", channelId)
	err := networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(2)
	}

	// get leader id
	leaderId := networkSetupInfo.GetAgreedLeader()

	// stop the leader
	nodeMap[leaderId].Stop()

	// wait for a new leader to be elected
	require.Eventually(t, func() bool {
		newLeaderId := networkSetupInfo.GetAgreedLeader()
		return leaderId != newLeaderId
	}, 1*time.Minute, 100*time.Millisecond)

	// send a tx to all nodes again and wait the tx will be added to each ledger, except the ledger of the old leader which is stopped
	env = createEndorserTxEnvelope("TEST_MESSAGE #2", channelId)
	err = networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		if node.NodeId == leaderId {
			continue
		}
		node.State.WaitLedgerHeightToBe(3)
	}
}

// Scenario:
// 1. Start a network of 4 nodes
// 2. Submit a TX and wait for the TX to be received by all nodes
// 3. Stop the leader and wait for a new one to be elected
// 4. Submit some more TXs and wait for the TXs to be received by all available nodes
// 5. Start the old leader
// 6. Make sure the old leader has synced with the nodes in the network
// 7. Submit a TX and wait for the TX to be received by all nodes
func TestSyncNode(t *testing.T) {
	dir := t.TempDir()
	channelId := "testchannel"

	// start a network
	networkSetupInfo := NewNetworkSetupInfo(t, channelId, dir)
	nodeMap := networkSetupInfo.CreateNodes(4)
	networkSetupInfo.StartAllNodes()

	// wait until all nodes have the genesis block in their ledger
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(1)
	}

	// send a tx to all nodes and wait the tx will be added to each ledger
	env := createEndorserTxEnvelope("TEST_MESSAGE #1", channelId)
	err := networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(2)
	}

	// get leader id
	leaderId := networkSetupInfo.GetAgreedLeader()

	// stop the leader
	nodeMap[leaderId].Stop()

	// wait for a new leader to be elected
	require.Eventually(t, func() bool {
		newLeaderId := networkSetupInfo.GetAgreedLeader()
		return leaderId != newLeaderId
	}, 1*time.Minute, 100*time.Millisecond)

	// send 5 txs to all available nodes and wait the tx will be added to each ledger except the ledger of the old leader
	numberTxs := 5
	for i := range numberTxs {
		message := "TEST_MESSAGE #" + strconv.Itoa(i+2)
		env = createEndorserTxEnvelope(message, channelId)
		err = networkSetupInfo.SendTxToAllAvailableNodes(env)
		require.NoError(t, err)
		for _, node := range nodeMap {
			if node.NodeId == leaderId {
				continue
			}
			node.State.WaitLedgerHeightToBe(i + 3)
		}
	}

	// restart the old leader
	nodeMap[leaderId].Restart(networkSetupInfo.configInfo)

	// make sure the old leader has synced with the nodes in the network
	nodeMap[leaderId].State.WaitLedgerHeightToBe(7)

	// send a tx to all nodes and wait the tx will be added to each ledger
	env = createEndorserTxEnvelope("TEST_MESSAGE #7", channelId)
	err = networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(8)
	}
}

// Scenario:
// 1. Start a network of 4 nodes
// 2. Submit a TX and wait for the TX to be received by all nodes
// 3. Add new node to the network
// 4. Submit a TX and wait for the TX to be received by all nodes
// 5. Remove node from the network
// 6. Submit a TX and wait for the TX to be received by all nodes
func TestAddAndRemoveNode(t *testing.T) {
	dir := t.TempDir()
	channelId := "testchannel"

	// start a network
	networkSetupInfo := NewNetworkSetupInfo(t, channelId, dir)
	nodeMap := networkSetupInfo.CreateNodes(4)
	networkSetupInfo.StartAllNodes()

	// wait until all nodes have the genesis block in their ledger
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(1)
	}

	// send a tx to all nodes and wait the tx will be added to each ledger
	env := createEndorserTxEnvelope("TEST_MESSAGE #1", channelId)
	err := networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(2)
	}

	// send a new config block to all nodes, to notice them about the new node
	env = addNodeToConfig(t, networkSetupInfo.genesisBlock, 5, networkSetupInfo.tlsCA, networkSetupInfo.dir, networkSetupInfo.channelId)
	err = networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(3)
	}

	// add new node to the network
	nodesMap, newNode := networkSetupInfo.AddNewNode()
	newNode.Start()
	require.Len(t, nodesMap, 5)
	require.Len(t, networkSetupInfo.nodeIdToNode, 5)

	// send a tx to all nodes again and wait the tx will be added to each ledger
	env = createEndorserTxEnvelope("TEST_ADDITION_OF_NODE", channelId)
	err = networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(4)
	}

	// get leader id and ask for the last config block
	leaderId := networkSetupInfo.GetAgreedLeader()
	lastConfigBlock := nodesMap[leaderId].GetConfigBlock(networkSetupInfo.configInfo.numsOfConfigBlocks[len(networkSetupInfo.configInfo.numsOfConfigBlocks)-1])

	// stop the node that should be removed
	nodeToRemove := nodesMap[uint64(5)]
	nodeToRemove.Stop()

	// send a new config block to all nodes, to remove node number 5
	env = removeNodeFromConfig(t, lastConfigBlock, 5, networkSetupInfo.channelId)
	err = networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		if node.NodeId == nodeToRemove.NodeId {
			continue
		}
		node.State.WaitLedgerHeightToBe(5)
	}

	// remove node from the network
	nodesMap = networkSetupInfo.RemoveNode(uint64(5))
	require.Len(t, nodesMap, 4)
	require.Len(t, networkSetupInfo.nodeIdToNode, 4)

	// send a tx to all nodes again and wait the tx will be added to each ledger
	env = createEndorserTxEnvelope("TEST_REMOVAL_OF_NODE", channelId)
	err = networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(6)
	}
}

// Scenario:
// 1. Start a network of 4 nodes
// 2. Submit a TX and wait for the TX to be received by all nodes
// 3. Stop the leader and wait for a new leader to be elected
// 4. Add new node to the network
// 5. Start the old leader and make sure he has synced with other nodes about the config change
// 4. Submit a TX and wait for the TX to be received by all nodes
func TestAddNodeWhileAnotherNodeIsDown(t *testing.T) {
	dir := t.TempDir()
	channelId := "testchannel"

	// start a network
	networkSetupInfo := NewNetworkSetupInfo(t, channelId, dir)
	nodeMap := networkSetupInfo.CreateNodes(4)
	networkSetupInfo.StartAllNodes()

	// wait until all nodes have the genesis block in their ledger
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(1)
	}

	// send a tx to all nodes and wait the tx will be added to each ledger
	env := createEndorserTxEnvelope("TEST_MESSAGE #1", channelId)
	err := networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(2)
	}

	// get leader id
	leaderId := networkSetupInfo.GetAgreedLeader()

	// stop the leader
	nodeMap[leaderId].Stop()

	// wait for a new leader to be elected
	require.Eventually(t, func() bool {
		newLeaderId := networkSetupInfo.GetAgreedLeader()
		return leaderId != newLeaderId
	}, 1*time.Minute, 100*time.Millisecond)

	// send a new config block to all available nodes, to notice them about the new node
	env = addNodeToConfig(t, networkSetupInfo.genesisBlock, 5, networkSetupInfo.tlsCA, networkSetupInfo.dir, networkSetupInfo.channelId)
	err = networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		if node.NodeId == leaderId {
			continue
		}
		node.State.WaitLedgerHeightToBe(3)
	}

	// add new node to the network
	nodesMap, newNode := networkSetupInfo.AddNewNode()
	newNode.Start()
	require.Len(t, nodesMap, 5)
	require.Len(t, networkSetupInfo.nodeIdToNode, 5)

	// restart the old leader
	nodeMap[leaderId].Restart(networkSetupInfo.configInfo)

	// make sure the old leader has synced with the nodes in the network
	nodeMap[leaderId].State.WaitLedgerHeightToBe(3)

	// send a tx to all nodes again and wait the tx will be added to each ledger
	env = createEndorserTxEnvelope("TEST_ADDITION_OF_NODE", channelId)
	err = networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(4)
	}
}

// Scenario:
// 1. Start a network of 4 nodes
// 2. Submit a TX and wait for the TX to be received by all nodes
// 3. Add new node to the network
// 4. Submit a TX and wait for the TX to be received by all nodes
// 5. Remove node from the network
// 6. Submit a TX and wait for the TX to be received by all nodes
// NOTE: in this scenario node 5 is not stopped and is only removed from the list of nodes, in such a case nodes 1-4 should ignore its messages.
func TestAddAndRemoveNodeWithoutStop(t *testing.T) {
	dir := t.TempDir()
	channelId := "testchannel"

	flogging.ActivateSpec("debug")
	defer flogging.ActivateSpec("info")

	// start a network
	networkSetupInfo := NewNetworkSetupInfo(t, channelId, dir)
	networkSetupInfo.configInfo.leaderHeartbeatTimeout = time.Minute
	nodeMap := networkSetupInfo.CreateNodes(4)
	networkSetupInfo.StartAllNodes()

	// wait until all nodes have the genesis block in their ledger
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(1)
	}

	// send a tx to all nodes and wait the tx will be added to each ledger
	env := createEndorserTxEnvelope("TEST_MESSAGE #1", channelId)
	err := networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(2)
	}

	// send a new config block to all nodes, to notice them about the new node
	env = addNodeToConfig(t, networkSetupInfo.genesisBlock, 5, networkSetupInfo.tlsCA, networkSetupInfo.dir, networkSetupInfo.channelId)
	err = networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(3)
	}

	// add new node to the network
	nodesMap, newNode := networkSetupInfo.AddNewNode()
	newNode.Start()
	require.Len(t, nodesMap, 5)
	require.Len(t, networkSetupInfo.nodeIdToNode, 5)

	// send a tx to all nodes again and wait the tx will be added to each ledger
	env = createEndorserTxEnvelope("TEST_ADDITION_OF_NODE", channelId)
	err = networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(4)
	}

	// get leader id and ask for the last config block
	leaderId := networkSetupInfo.GetAgreedLeader()
	lastConfigBlock := nodesMap[leaderId].GetConfigBlock(networkSetupInfo.configInfo.numsOfConfigBlocks[len(networkSetupInfo.configInfo.numsOfConfigBlocks)-1])

	nodeToRemove := nodesMap[uint64(5)]

	// send a new config block to all nodes, to remove node number 5
	env = removeNodeFromConfig(t, lastConfigBlock, 5, networkSetupInfo.channelId)
	err = networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		if node.NodeId == nodeToRemove.NodeId {
			continue
		}
		node.State.WaitLedgerHeightToBe(5)
	}

	// remove node from the network
	nodesMap = networkSetupInfo.RemoveNode(uint64(5))
	require.Len(t, nodesMap, 4)
	require.Len(t, networkSetupInfo.nodeIdToNode, 4)

	// send a tx to all nodes again and wait the tx will be added to each ledger
	env = createEndorserTxEnvelope("TEST_REMOVAL_OF_NODE", channelId)
	err = networkSetupInfo.SendTxToAllAvailableNodes(env)
	require.NoError(t, err)
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(6)
	}
}

func createEndorserTxEnvelope(message string, channelId string) *cb.Envelope {
	return &cb.Envelope{
		Payload: protoutil.MarshalOrPanic(&cb.Payload{
			Header: &cb.Header{
				ChannelHeader: protoutil.MarshalOrPanic(&cb.ChannelHeader{
					Type:      int32(cb.HeaderType_ENDORSER_TRANSACTION),
					ChannelId: channelId,
				}),
				SignatureHeader: protoutil.MarshalOrPanic(&cb.SignatureHeader{
					Creator: protoutil.MarshalOrPanic(&msp.SerializedIdentity{
						Mspid:   "mockMSP",
						IdBytes: []byte("mockClient"),
					}),
					Nonce: generateNonce(),
				}),
			},
			Data: []byte(message),
		}),
		Signature: []byte{1, 2, 3},
	}
}

func generateNonce() []byte {
	nonceBuf := new(bytes.Buffer)
	err := binary.Write(nonceBuf, binary.LittleEndian, nonce)
	if err != nil {
		panic("Cannot generate nonce")
	}
	nonce++
	return nonceBuf.Bytes()
}

// addNodeToConfig creates a config block based on the last config block. It is useful for addition of a node
func addNodeToConfig(t *testing.T, lastConfigBlock *cb.Block, nodeId uint32, tlsCA tlsgen.CA, certDir string, channelId string) *cb.Envelope {
	// copy the last config block
	clonedLastConfigBlock := proto.Clone(lastConfigBlock).(*cb.Block)

	// fetch the ConfigEnvelope from the block
	env := protoutil.UnmarshalEnvelopeOrPanic(clonedLastConfigBlock.GetData().GetData()[0])
	payload := protoutil.UnmarshalPayloadOrPanic(env.GetPayload())
	configEnv, err := protoutil.UnmarshalConfigEnvelope(payload.GetData())
	require.NoError(t, err)
	originalConfigEnv := proto.Clone(configEnv).(*cb.ConfigEnvelope)

	// create the crypto material for the new node
	host := fmt.Sprintf("bft%d.example.com", nodeId-1)
	srvP, clnP := generateSingleCertificateSmartBFT(t, tlsCA, certDir, int(nodeId), host)
	clientCert, err := os.ReadFile(clnP)
	require.NoError(t, err)
	serverCert, err := os.ReadFile(srvP)
	require.NoError(t, err)

	// update the consenter mapping to include the new node
	newOrderer := &cb.Consenter{
		Id:            nodeId,
		Host:          host,
		Port:          7050,
		MspId:         "SampleOrg",
		Identity:      clientCert,
		ClientTlsCert: clientCert,
		ServerTlsCert: serverCert,
	}

	currentOrderers := &cb.Orderers{}
	err = proto.Unmarshal(configEnv.GetConfig().GetChannelGroup().GetGroups()[channelconfig.OrdererGroupKey].GetValues()[channelconfig.OrderersKey].GetValue(), currentOrderers)
	require.NoError(t, err)
	currentOrderers.ConsenterMapping = append(currentOrderers.ConsenterMapping, newOrderer)
	configEnv.Config.ChannelGroup.Groups[channelconfig.OrdererGroupKey].Values[channelconfig.OrderersKey] = &cb.ConfigValue{
		Version:   configEnv.GetConfig().GetChannelGroup().GetGroups()[channelconfig.OrdererGroupKey].GetValues()[channelconfig.OrderersKey].GetVersion() + 1,
		Value:     protoutil.MarshalOrPanic(currentOrderers),
		ModPolicy: channelconfig.AdminsPolicyKey,
	}

	// update organization endpoints
	ordererEndpoints := configEnv.GetConfig().GetChannelGroup().GetGroups()[channelconfig.OrdererGroupKey].GetGroups()["SampleOrg"].GetValues()["Endpoints"].GetValue()
	ordererEndpointsVal := &cb.OrdererAddresses{}
	err = proto.Unmarshal(ordererEndpoints, ordererEndpointsVal)
	require.NoError(t, err)
	ordererAddresses := ordererEndpointsVal.GetAddresses()
	ordererAddresses = append(ordererAddresses, fmt.Sprintf("%s:%d", newOrderer.GetHost(), newOrderer.GetPort()))
	configEnv.Config.ChannelGroup.Groups[channelconfig.OrdererGroupKey].Groups["SampleOrg"].Values["Endpoints"].Value = protoutil.MarshalOrPanic(&cb.OrdererAddresses{
		Addresses: ordererAddresses,
	})

	// increase the sequence
	configEnv.Config.Sequence = configEnv.GetConfig().GetSequence() + 1

	// calculate config update tx
	configUpdate, err := update.Compute(originalConfigEnv.GetConfig(), configEnv.GetConfig())
	require.NoError(t, err)
	signerSerializer := smartBFTMocks.NewSignerSerializer(t)
	signerSerializer.EXPECT().Serialize().RunAndReturn(
		func() ([]byte, error) {
			return []byte{1, 2, 3}, nil
		},
	).Maybe()
	signerSerializer.EXPECT().Sign(mock.Anything).RunAndReturn(
		func(message []byte) ([]byte, error) {
			return message, nil
		},
	).Maybe()
	configUpdateTx, err := protoutil.CreateSignedEnvelope(cb.HeaderType_CONFIG_UPDATE, channelId, signerSerializer, configUpdate, 0, 0)
	require.NoError(t, err)

	// return the updated Envelope
	return &cb.Envelope{
		Payload: protoutil.MarshalOrPanic(&cb.Payload{
			Data: protoutil.MarshalOrPanic(&cb.ConfigEnvelope{
				Config:     configEnv.GetConfig(),
				LastUpdate: configUpdateTx,
			}),
			Header: &cb.Header{
				ChannelHeader: protoutil.MarshalOrPanic(&cb.ChannelHeader{
					Type:      int32(cb.HeaderType_CONFIG),
					ChannelId: channelId,
				}),
			},
		}),
	}
}

// removeNodeFromConfig creates a config block based on the last config block. It is useful for removal of a node
func removeNodeFromConfig(t *testing.T, lastConfigBlock *cb.Block, nodeId uint32, channelId string) *cb.Envelope {
	// copy the last config block
	clonedLastConfigBlock := proto.Clone(lastConfigBlock).(*cb.Block)

	// fetch the ConfigEnvelope from the block
	env := protoutil.UnmarshalEnvelopeOrPanic(clonedLastConfigBlock.GetData().GetData()[0])
	payload := protoutil.UnmarshalPayloadOrPanic(env.GetPayload())
	configEnv, err := protoutil.UnmarshalConfigEnvelope(payload.GetData())
	require.NoError(t, err)
	originalConfigEnv := proto.Clone(configEnv).(*cb.ConfigEnvelope)

	// update the consenter mapping to exclude the new node
	currentOrderers := &cb.Orderers{}
	err = proto.Unmarshal(configEnv.GetConfig().GetChannelGroup().GetGroups()[channelconfig.OrdererGroupKey].GetValues()[channelconfig.OrderersKey].GetValue(), currentOrderers)
	require.NoError(t, err)
	var newConsenterMapping []*cb.Consenter
	var ordererAddress string
	for i, consenter := range currentOrderers.GetConsenterMapping() {
		if consenter.GetId() == nodeId {
			newConsenterMapping = append(currentOrderers.ConsenterMapping[:i], currentOrderers.GetConsenterMapping()[i+1:]...)
			ordererAddress = fmt.Sprintf("%s:%d", consenter.GetHost(), consenter.GetPort())
			break
		}
	}

	currentOrderers.ConsenterMapping = newConsenterMapping
	configEnv.Config.ChannelGroup.Groups[channelconfig.OrdererGroupKey].Values[channelconfig.OrderersKey] = &cb.ConfigValue{
		Version:   configEnv.GetConfig().GetChannelGroup().GetGroups()[channelconfig.OrdererGroupKey].GetValues()[channelconfig.OrderersKey].GetVersion() + 1,
		Value:     protoutil.MarshalOrPanic(currentOrderers),
		ModPolicy: channelconfig.AdminsPolicyKey,
	}

	// update organization endpoints to exclude the node's endpoint
	ordererEndpoints := configEnv.GetConfig().GetChannelGroup().GetGroups()[channelconfig.OrdererGroupKey].GetGroups()["SampleOrg"].GetValues()["Endpoints"].GetValue()
	ordererEndpointsVal := &cb.OrdererAddresses{}
	err = proto.Unmarshal(ordererEndpoints, ordererEndpointsVal)
	require.NoError(t, err)
	ordererAddresses := ordererEndpointsVal.GetAddresses()
	var newOrdererAddresses []string
	for i, address := range ordererAddresses {
		if address == ordererAddress {
			newOrdererAddresses = append(ordererAddresses[:i], ordererAddresses[i+1:]...)
		}
	}
	configEnv.Config.ChannelGroup.Groups[channelconfig.OrdererGroupKey].Groups["SampleOrg"].Values["Endpoints"].Value = protoutil.MarshalOrPanic(&cb.OrdererAddresses{
		Addresses: newOrdererAddresses,
	})

	// increase the sequence
	configEnv.Config.Sequence = configEnv.GetConfig().GetSequence() + 1

	// calculate config update tx
	configUpdate, err := update.Compute(originalConfigEnv.GetConfig(), configEnv.GetConfig())
	require.NoError(t, err)
	signerSerializer := smartBFTMocks.NewSignerSerializer(t)
	signerSerializer.EXPECT().Serialize().RunAndReturn(
		func() ([]byte, error) {
			return []byte{1, 2, 3}, nil
		},
	).Maybe()
	signerSerializer.EXPECT().Sign(mock.Anything).RunAndReturn(
		func(message []byte) ([]byte, error) {
			return message, nil
		},
	).Maybe()
	configUpdateTx, err := protoutil.CreateSignedEnvelope(cb.HeaderType_CONFIG_UPDATE, channelId, signerSerializer, configUpdate, 0, 0)
	require.NoError(t, err)

	// return the updated Envelope
	return &cb.Envelope{
		Payload: protoutil.MarshalOrPanic(&cb.Payload{
			Data: protoutil.MarshalOrPanic(&cb.ConfigEnvelope{
				Config:     configEnv.GetConfig(),
				LastUpdate: configUpdateTx,
			}),
			Header: &cb.Header{
				ChannelHeader: protoutil.MarshalOrPanic(&cb.ChannelHeader{
					Type:      int32(cb.HeaderType_CONFIG),
					ChannelId: channelId,
				}),
			},
		}),
	}
}

// Scenario:
// 1. Start a network of 4 nodes, submit TXs and wait for all nodes to commit them
// 2. Stop the leader and wait for a new one to be elected
// 3. Lower BatchSize.MaxMessageCount to 3 while transactions are queued, then raise it to 7 the same way
// 4. Every running node commits every transaction, each block honours the limit in force and no node rejects
// an honest proposal, commit signature or last decision for its size
func TestBatchSizeChangeWithTransactionsInFlight(t *testing.T) {
	logs := &boundRejections{}
	defer flogging.SetWriter(flogging.SetWriter(logs))

	dir := t.TempDir()
	channelId := "testchannel"
	networkSetupInfo := NewNetworkSetupInfo(t, channelId, dir)
	// Shorter than the harness default of 20s so the leader change below takes seconds.
	networkSetupInfo.configInfo.leaderHeartbeatTimeout = 3 * time.Second
	nodeMap := networkSetupInfo.CreateNodes(4)
	networkSetupInfo.StartAllNodes()
	for _, node := range nodeMap {
		node.State.WaitLedgerHeightToBe(1)
	}

	sent := 0
	send := func(count int) {
		for range count {
			require.NoError(t, networkSetupInfo.SendTxToAllAvailableNodes(createEndorserTxEnvelope(fmt.Sprintf("tx-%d", sent), channelId)))
			sent++
		}
	}
	waitForAllTxs := func() {
		require.Eventually(t, func() bool {
			for _, node := range nodeMap {
				if node.IsAvailable() && endorserTxCount(node.State.GetLedgerArray()) != sent {
					return false
				}
			}
			return true
		}, time.Minute, 100*time.Millisecond)
	}

	send(10)
	waitForAllTxs()

	oldLeader := networkSetupInfo.GetAgreedLeader()
	require.NotZero(t, oldLeader)
	nodeMap[oldLeader].Stop()
	require.Eventually(t, func() bool {
		leader := networkSetupInfo.GetAgreedLeader()
		return leader != 0 && leader != oldLeader
	}, time.Minute, 100*time.Millisecond)
	reference := nodeMap[networkSetupInfo.GetAgreedLeader()]

	require.NoError(t, networkSetupInfo.SendTxToAllAvailableNodes(setMaxMessageCountInConfig(t, networkSetupInfo.genesisBlock, 3, channelId)))
	send(40)
	waitForAllTxs()

	lastConfigBlock := reference.State.GetLastBlock()
	for _, block := range reference.State.GetLedgerArray()[1:] {
		if protoutil.IsConfigBlock(block) {
			lastConfigBlock = block
		}
	}
	send(20)
	require.NoError(t, networkSetupInfo.SendTxToAllAvailableNodes(setMaxMessageCountInConfig(t, lastConfigBlock, 7, channelId)))
	send(60)
	waitForAllTxs()

	ledger := reference.State.GetLedgerArray()
	limits := []int{int(batchSizeOf(t, networkSetupInfo.genesisBlock).GetMaxMessageCount()), 3, 7}
	configBlocks := 0
	largest := make([]int, len(limits))
	for _, block := range ledger[1:] {
		if protoutil.IsConfigBlock(block) {
			configBlocks++
			continue
		}
		size := len(block.GetData().GetData())
		require.LessOrEqual(t, size, limits[configBlocks], "block %d", block.GetHeader().GetNumber())
		largest[configBlocks] = max(largest[configBlocks], size)
	}
	require.Equal(t, 2, configBlocks)
	require.Equal(t, []int{3, 7}, largest[1:], "full batches at the lowered and the raised limit")
	require.Zero(t, logs.count.Load(), "a node rejected an honest proposal: %v", logs.last.Load())
	for id, node := range nodeMap {
		if !node.IsAvailable() {
			continue
		}
		require.Equal(t, protoutil.BlockHeaderHash(ledger[len(ledger)-1].GetHeader()), protoutil.BlockHeaderHash(node.State.GetLastBlock().GetHeader()), "node %d", id)
	}
}

// boundRejections counts the log lines of the checks that bound what decoding a proposal costs.
type boundRejections struct {
	count atomic.Int64
	last  atomic.Value
}

func (c *boundRejections) Write(p []byte) (int, error) {
	for _, rejection := range []string{
		"than the batch limit of",
		"metadata has more than",
		"metadata of a proposal must not carry signatures",
		"nor the one after it",
		"black list has more than",
	} {
		if bytes.Contains(p, []byte(rejection)) {
			c.count.Add(1)
			c.last.Store(string(p))
			break
		}
	}
	return len(p), nil
}

func endorserTxCount(ledger []*cb.Block) int {
	count := 0
	for _, block := range ledger[1:] {
		if !protoutil.IsConfigBlock(block) {
			count += len(block.GetData().GetData())
		}
	}
	return count
}

func batchSizeOf(t *testing.T, configBlock *cb.Block) *ab.BatchSize {
	env := protoutil.UnmarshalEnvelopeOrPanic(configBlock.GetData().GetData()[0])
	configEnv, err := protoutil.UnmarshalConfigEnvelope(protoutil.UnmarshalPayloadOrPanic(env.GetPayload()).GetData())
	require.NoError(t, err)
	batchSize := &ab.BatchSize{}
	value := configEnv.GetConfig().GetChannelGroup().GetGroups()[channelconfig.OrdererGroupKey].GetValues()[channelconfig.BatchSizeKey]
	require.NoError(t, proto.Unmarshal(value.GetValue(), batchSize))
	return batchSize
}

// setMaxMessageCountInConfig creates a config transaction based on the last config block that sets BatchSize.MaxMessageCount
func setMaxMessageCountInConfig(t *testing.T, lastConfigBlock *cb.Block, maxMessageCount uint32, channelId string) *cb.Envelope {
	env := protoutil.UnmarshalEnvelopeOrPanic(proto.Clone(lastConfigBlock).(*cb.Block).GetData().GetData()[0])
	configEnv, err := protoutil.UnmarshalConfigEnvelope(protoutil.UnmarshalPayloadOrPanic(env.GetPayload()).GetData())
	require.NoError(t, err)
	originalConfigEnv := proto.Clone(configEnv).(*cb.ConfigEnvelope)

	ordererGroup := configEnv.GetConfig().GetChannelGroup().GetGroups()[channelconfig.OrdererGroupKey]
	batchSize := batchSizeOf(t, lastConfigBlock)
	batchSize.MaxMessageCount = maxMessageCount
	ordererGroup.Values[channelconfig.BatchSizeKey] = &cb.ConfigValue{
		Version:   ordererGroup.GetValues()[channelconfig.BatchSizeKey].GetVersion() + 1,
		Value:     protoutil.MarshalOrPanic(batchSize),
		ModPolicy: channelconfig.AdminsPolicyKey,
	}
	configEnv.Config.Sequence = configEnv.GetConfig().GetSequence() + 1

	configUpdate, err := update.Compute(originalConfigEnv.GetConfig(), configEnv.GetConfig())
	require.NoError(t, err)
	signerSerializer := smartBFTMocks.NewSignerSerializer(t)
	signerSerializer.EXPECT().Serialize().Return([]byte{1, 2, 3}, nil).Maybe()
	signerSerializer.EXPECT().Sign(mock.Anything).RunAndReturn(func(message []byte) ([]byte, error) { return message, nil }).Maybe()
	configUpdateTx, err := protoutil.CreateSignedEnvelope(cb.HeaderType_CONFIG_UPDATE, channelId, signerSerializer, configUpdate, 0, 0)
	require.NoError(t, err)

	return &cb.Envelope{
		Payload: protoutil.MarshalOrPanic(&cb.Payload{
			Data: protoutil.MarshalOrPanic(&cb.ConfigEnvelope{Config: configEnv.GetConfig(), LastUpdate: configUpdateTx}),
			Header: &cb.Header{
				ChannelHeader: protoutil.MarshalOrPanic(&cb.ChannelHeader{Type: int32(cb.HeaderType_CONFIG), ChannelId: channelId}),
			},
		}),
	}
}

// TestErrored verifies Errored() returns an open channel before Halt and a closed one after; double-Halt is safe.
func TestErrored(t *testing.T) {
	dir := t.TempDir()
	channelId := "testchannel"

	networkSetupInfo := NewNetworkSetupInfo(t, channelId, dir)
	nodeMap := networkSetupInfo.CreateNodes(1)
	node := nodeMap[1]

	chain := node.Chain

	// before Halt: Errored() must return a non-nil, open channel.
	errC := chain.Errored()
	require.NotNil(t, errC)
	select {
	case <-errC:
		t.Fatal("Errored channel should not be closed before Halt")
	default:
	}

	node.Start()
	node.State.WaitLedgerHeightToBe(1)

	chain.Halt()

	// after Halt: the channel returned before Halt must now be closed.
	select {
	case <-errC:
		// expected
	default:
		t.Fatal("Errored channel should be closed after Halt")
	}

	// calling Halt a second time must not panic.
	require.NotPanics(t, chain.Halt)

	// Errored() after Halt must still return a closed channel.
	require.NotNil(t, chain.Errored())
	select {
	case <-chain.Errored():
		// expected
	default:
		t.Fatal("Errored channel should be closed after repeated Halt")
	}
}

func makeBlockWithDecisionView(number uint64, viewMetadata []byte, commitView *uint64) *cb.Block {
	block := protoutil.NewBlock(number, []byte{1, 2, 3})
	block.Data = &cb.BlockData{Data: [][]byte{nonConfigTx}}
	block.Header.DataHash = protoutil.ComputeBlockDataHash(block.GetData())
	block.Metadata.Metadata[cb.BlockMetadataIndex_SIGNATURES] = protoutil.MarshalOrPanic(&cb.Metadata{
		Value: protoutil.MarshalOrPanic(&cb.OrdererBlockMetadata{
			LastConfig:        &cb.LastConfig{Index: 0},
			ConsenterMetadata: viewMetadata,
			CommitView:        commitView,
		}),
		Signatures: []*cb.MetadataSignature{
			{
				Signature:        []byte{1, 2, 3},
				IdentifierHeader: protoutil.MarshalOrPanic(&cb.IdentifierHeader{Identifier: 1, Nonce: []byte{1, 2, 3}}),
			},
		},
	})
	return block
}

func TestBlockToDecisionCommitView(t *testing.T) {
	dir := t.TempDir()
	channelId := "testchannel"

	networkSetupInfo := NewNetworkSetupInfo(t, channelId, dir)
	chain := networkSetupInfo.CreateNodes(1)[1].Chain

	viewMetadata := protoutil.MarshalOrPanic(&smartbftprotos.ViewMetadata{LatestSequence: 1, ViewId: 2})

	for _, testCase := range []struct {
		name       string
		commitView *uint64
	}{
		{name: "view 0", commitView: proto.Uint64(0)},
		{name: "view 42", commitView: proto.Uint64(42)},
		{name: "no view", commitView: nil},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			decision := chain.BlockToDecision(makeBlockWithDecisionView(1, viewMetadata, testCase.commitView))

			require.Equal(t, testCase.commitView, decision.CommitView)
			if testCase.commitView != nil {
				require.NotNil(t, decision.CommitView)
				require.Equal(t, *testCase.commitView, *decision.CommitView)
			}

			// The decision's signatures carry the view: it is certificate data.
			require.Len(t, decision.Signatures, 1)
			sig := &smartbft.Signature{}
			require.NoError(t, sig.Unmarshal(decision.Signatures[0].Msg))
			ordererMDInSignature := &cb.OrdererBlockMetadata{}
			require.NoError(t, proto.Unmarshal(sig.OrdererBlockMetadata, ordererMDInSignature))
			require.Equal(t, testCase.commitView, ordererMDInSignature.CommitView)

			// The proposal carries neither the signatures nor the view.
			tuple := &smartbft.ByteBufferTuple{}
			require.NoError(t, tuple.FromBytes(decision.Proposal.Payload))
			blockMD := &cb.BlockMetadata{}
			require.NoError(t, proto.Unmarshal(tuple.B, blockMD))
			sigMD := &cb.Metadata{}
			require.NoError(t, proto.Unmarshal(blockMD.GetMetadata()[cb.BlockMetadataIndex_SIGNATURES], sigMD))
			require.Empty(t, sigMD.GetSignatures())
			ordererMDInProposal := &cb.OrdererBlockMetadata{}
			require.NoError(t, proto.Unmarshal(sigMD.GetValue(), ordererMDInProposal))
			require.Nil(t, ordererMDInProposal.CommitView)
			require.Equal(t, viewMetadata, ordererMDInProposal.GetConsenterMetadata())
		})
	}

	// Two certificates for the same block made in different views produce the same proposal.
	decisionView0 := chain.BlockToDecision(makeBlockWithDecisionView(1, viewMetadata, proto.Uint64(0)))
	decisionView42 := chain.BlockToDecision(makeBlockWithDecisionView(1, viewMetadata, proto.Uint64(42)))
	require.Equal(t, decisionView0.Proposal, decisionView42.Proposal)
	require.Equal(t, decisionView0.Proposal.Digest(), decisionView42.Proposal.Digest())
}

func TestBlockToDecisionPreservesLegacyMetadataBytes(t *testing.T) {
	dir := t.TempDir()
	channelId := "testchannel"

	networkSetupInfo := NewNetworkSetupInfo(t, channelId, dir)
	chain := networkSetupInfo.CreateNodes(1)[1].Chain

	viewMetadata := protoutil.MarshalOrPanic(&smartbftprotos.ViewMetadata{LatestSequence: 1, ViewId: 2})

	// A legacy block can carry the fields of OrdererBlockMetadata in any order. Concatenating
	// the single-field messages puts ConsenterMetadata before LastConfig, which is not the order
	// proto.Marshal produces. BlockToDecision must keep the bytes exactly as they are.
	consenterMetadata := protoutil.MarshalOrPanic(&cb.OrdererBlockMetadata{ConsenterMetadata: viewMetadata})
	lastConfig := protoutil.MarshalOrPanic(&cb.OrdererBlockMetadata{LastConfig: &cb.LastConfig{Index: 0}})
	legacyValue := append(consenterMetadata, lastConfig...)

	block := protoutil.NewBlock(1, []byte{1, 2, 3})
	block.Data = &cb.BlockData{Data: [][]byte{nonConfigTx}}
	block.Header.DataHash = protoutil.ComputeBlockDataHash(block.GetData())
	block.Metadata.Metadata[cb.BlockMetadataIndex_SIGNATURES] = protoutil.MarshalOrPanic(&cb.Metadata{
		Value: legacyValue,
		Signatures: []*cb.MetadataSignature{{
			Signature:        []byte{1, 2, 3},
			IdentifierHeader: protoutil.MarshalOrPanic(&cb.IdentifierHeader{Identifier: 1, Nonce: []byte{1, 2, 3}}),
		}},
	})

	decision := chain.BlockToDecision(block)
	require.Nil(t, decision.CommitView)

	tuple := &smartbft.ByteBufferTuple{}
	require.NoError(t, tuple.FromBytes(decision.Proposal.Payload))
	blockMD := &cb.BlockMetadata{}
	require.NoError(t, proto.Unmarshal(tuple.B, blockMD))
	sigMD := &cb.Metadata{}
	require.NoError(t, proto.Unmarshal(blockMD.GetMetadata()[cb.BlockMetadataIndex_SIGNATURES], sigMD))
	require.Equal(t, legacyValue, sigMD.GetValue())
}

func TestBlockToDecisionPanicsOnMalformedMetadata(t *testing.T) {
	dir := t.TempDir()
	channelId := "testchannel"

	networkSetupInfo := NewNetworkSetupInfo(t, channelId, dir)
	chain := networkSetupInfo.CreateNodes(1)[1].Chain

	makeBlock := func(signatureMetadata []byte) *cb.Block {
		block := protoutil.NewBlock(1, []byte{1, 2, 3})
		block.Data = &cb.BlockData{Data: [][]byte{nonConfigTx}}
		block.Header.DataHash = protoutil.ComputeBlockDataHash(block.GetData())
		block.Metadata.Metadata[cb.BlockMetadataIndex_SIGNATURES] = signatureMetadata
		return block
	}

	t.Run("malformed signature metadata", func(t *testing.T) {
		require.Panics(t, func() {
			chain.BlockToDecision(makeBlock([]byte{0xff, 0xff, 0xff}))
		})
	})

	t.Run("malformed orderer block metadata", func(t *testing.T) {
		signatureMetadata := protoutil.MarshalOrPanic(&cb.Metadata{Value: []byte{0xff, 0xff, 0xff}})
		require.Panics(t, func() {
			chain.BlockToDecision(makeBlock(signatureMetadata))
		})
	})
}

// Scenario:
// 1. Start a network with a single node and commit a block.
// 2. Restart the node at a decision whose signatures carry a view and commit another block.
// 3. Emulate an upgrade from a version whose commit signatures have no view: clear the commit view
// from the last block and restart the node.
// 4. Commit another block. The previous commit signatures have no view, so the node must skip
// verifying them instead of stalling.
func TestRestartAtDecisionWithoutCommitView(t *testing.T) {
	dir := t.TempDir()
	channelId := "testchannel"

	networkSetupInfo := NewNetworkSetupInfo(t, channelId, dir)
	node := networkSetupInfo.CreateNodes(1)[1]
	node.Start()
	defer func() {
		if node.IsStarted {
			node.Stop()
		}
	}()
	node.State.WaitLedgerHeightToBe(1)

	env := createEndorserTxEnvelope("TEST_MESSAGE #1", channelId)
	require.NoError(t, networkSetupInfo.SendTxToAllAvailableNodes(env))
	node.State.WaitLedgerHeightToBe(2)

	// The decision certificate carries the view it was committed in.
	require.Equal(t, proto.Uint64(0), node.Chain.BlockToDecision(node.State.GetLastBlock()).CommitView)

	// Restart at a decision whose signatures carry a view, and keep deciding.
	node.Stop()
	require.NoError(t, node.Restart(networkSetupInfo.configInfo))

	env = createEndorserTxEnvelope("TEST_MESSAGE #2", channelId)
	require.NoError(t, networkSetupInfo.SendTxToAllAvailableNodes(env))
	node.State.WaitLedgerHeightToBe(3)

	// Emulate an upgrade from a version whose commit signatures have no view.
	node.Stop()
	lastBlock := proto.Clone(node.State.GetLastBlock()).(*cb.Block)
	sigMD := &cb.Metadata{}
	require.NoError(t, proto.Unmarshal(lastBlock.GetMetadata().GetMetadata()[cb.BlockMetadataIndex_SIGNATURES], sigMD))
	ordererMD := &cb.OrdererBlockMetadata{}
	require.NoError(t, proto.Unmarshal(sigMD.GetValue(), ordererMD))
	ordererMD.CommitView = nil
	sigMD.Value = protoutil.MarshalOrPanic(ordererMD)
	lastBlock.Metadata.Metadata[cb.BlockMetadataIndex_SIGNATURES] = protoutil.MarshalOrPanic(sigMD)
	node.State.ReplaceLastBlock(lastBlock)

	require.NoError(t, node.Restart(networkSetupInfo.configInfo))

	// The previous commit signatures have no view. The node must not ask the application to verify
	// them, and must keep deciding.
	env = createEndorserTxEnvelope("TEST_MESSAGE #3", channelId)
	require.NoError(t, networkSetupInfo.SendTxToAllAvailableNodes(env))
	node.State.WaitLedgerHeightToBe(4)

	// The new decision carries the view again.
	require.Equal(t, proto.Uint64(0), node.Chain.BlockToDecision(node.State.GetLastBlock()).CommitView)
}
