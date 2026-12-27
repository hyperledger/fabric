/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package lifecycle

import (
	"crypto/mldsa"
	"os"
	"path/filepath"
	"syscall"

	"github.com/hyperledger/fabric/integration/nwo"
	"github.com/hyperledger/fabric/integration/nwo/fabricconfig"
	"github.com/hyperledger/fabric/integration/raft"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/tedsuo/ifrit"
	"github.com/tedsuo/ifrit/ginkgomon_v2"
)

var _ = Describe("Lifecycle with Channel V3_2 capabilities and ML-DSA identities", func() {
	var (
		testDir      string
		network      *nwo.Network
		ordererProcs []ifrit.Process
		peerProcs    []ifrit.Process
		channelID    string
		chaincode    nwo.Chaincode
	)

	BeforeEach(func() {
		var err error
		testDir, err = os.MkdirTemp("", "lifecycle")
		Expect(err).NotTo(HaveOccurred())

		channelID = "testchannel"
		chaincode = nwo.Chaincode{
			Name:            "mycc",
			Version:         "0.0",
			Path:            components.Build("github.com/hyperledger/fabric/integration/chaincode/simple/cmd"),
			Lang:            "binary",
			PackageFile:     filepath.Join(testDir, "simplecc.tar.gz"),
			Ctor:            `{"Args":["init","a","100","b","200"]}`,
			SignaturePolicy: `AND ('Org1MSP.peer', 'Org2MSP.peer')`,
			Sequence:        "1",
			InitRequired:    true,
			Label:           "my_simple_chaincode",
		}
	})

	AfterEach(func() {
		for _, process := range append(ordererProcs, peerProcs...) {
			process.Signal(syscall.SIGTERM)
			Eventually(process.Wait(), network.EventuallyTimeout).Should(Receive())
		}
		if network != nil {
			network.Cleanup()
		}
		os.RemoveAll(testDir)
	})

	newMLDSAKey := func() *mldsa.PrivateKey {
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		Expect(err).NotTo(HaveOccurred(), "Could not generate the new key")
		return key
	}

	// These networks start no containers, so no Docker client is needed.
	It("invoke chaincode after upgrading Channel to V3_2 and add ML-DSA peer and orderer", func() {
		networkConfig := nwo.MultiNodeEtcdRaft()
		networkConfig.Peers = append(networkConfig.Peers, &nwo.Peer{Name: "peer1", Organization: "Org1"})

		network = nwo.New(networkConfig, testDir, nil, StartPort(), components)
		network.GenerateConfigTree()
		network.Bootstrap()

		org1Peer0 := network.Peer("Org1", "peer0")
		org2Peer0 := network.Peer("Org2", "peer0")
		orderer1 := network.Orderer("orderer1")
		orderer2 := network.Orderer("orderer2")
		orderer3 := network.Orderer("orderer3")

		By("starting ECDSA peers and orderers")
		org1p0Proc := ifrit.Invoke(network.PeerRunner(org1Peer0))
		org2p0Proc := ifrit.Invoke(network.PeerRunner(org2Peer0))
		peerProcs = []ifrit.Process{org1p0Proc, org2p0Proc}
		Eventually(org1p0Proc.Ready(), network.EventuallyTimeout).Should(BeClosed())
		Eventually(org2p0Proc.Ready(), network.EventuallyTimeout).Should(BeClosed())

		o1Runner := network.OrdererRunner(orderer1)
		o2Runner := network.OrdererRunner(orderer2)
		o3Runner := network.OrdererRunner(orderer3)
		o1Proc := ifrit.Invoke(o1Runner)
		o2Proc := ifrit.Invoke(o2Runner)
		o3Proc := ifrit.Invoke(o3Runner)
		ordererProcs = []ifrit.Process{o1Proc, o2Proc, o3Proc}
		Eventually(o1Proc.Ready(), network.EventuallyTimeout).Should(BeClosed())
		Eventually(o2Proc.Ready(), network.EventuallyTimeout).Should(BeClosed())
		Eventually(o3Proc.Ready(), network.EventuallyTimeout).Should(BeClosed())

		By("joining the orderers and peers to testchannel")
		nwo.JoinOrderersAppChannelCluster(network, channelID, orderer1, orderer2, orderer3)
		raft.FindLeader([]*ginkgomon_v2.Runner{o1Runner, o2Runner, o3Runner})
		network.JoinChannel(channelID, orderer1, org1Peer0, org2Peer0)
		network.VerifyMembership(network.PeersWithChannel(channelID), channelID)

		By("enabling V2_0 application and V3_0 channel capabilities")
		nwo.EnableCapabilities(network, channelID, "Application", "V2_0", orderer1, org1Peer0, org2Peer0)
		nwo.EnableChannelCapabilities(network, channelID, "V3_0", true, orderer1, []*nwo.Orderer{orderer1}, org1Peer0, org2Peer0)

		By("deploying the chaincode")
		nwo.DeployChaincode(network, channelID, orderer1, chaincode)
		RunQueryInvokeQuery(network, orderer1, "mycc", 100, org1Peer0, org2Peer0)

		By("enabling V3_2 channel capabilities, which support ML-DSA")
		nwo.EnableChannelCapabilities(network, channelID, "V3_2", true, orderer1, []*nwo.Orderer{orderer1}, org1Peer0, org2Peer0)

		By("replacing the signing identity of orderer3 with an ML-DSA one and restarting it")
		o3Proc.Signal(syscall.SIGTERM)
		Eventually(o3Proc.Wait(), network.EventuallyTimeout).Should(Receive())
		key := newMLDSAKey()
		giveCertAndKeyForEntity(network, orderer3, key.PublicKey(), key)

		o3Runner = network.OrdererRunner(orderer3)
		o3Proc = ifrit.Invoke(o3Runner)
		Eventually(o3Proc.Ready(), network.EventuallyTimeout).Should(BeClosed())
		ordererProcs[2] = o3Proc
		raft.FindLeader([]*ginkgomon_v2.Runner{o3Runner})

		By("starting and joining a peer with an ML-DSA identity")
		mldsaPeer := network.Peer("Org1", "peer1")
		peerKey := newMLDSAKey()
		giveCertAndKeyForEntity(network, mldsaPeer, peerKey.PublicKey(), peerKey)
		mldsaPeerProc := ifrit.Invoke(network.PeerRunner(mldsaPeer))
		Eventually(mldsaPeerProc.Ready(), network.EventuallyTimeout).Should(BeClosed())
		peerProcs = append(peerProcs, mldsaPeerProc)

		mldsaPeer.Channels = []*nwo.PeerChannel{{Name: channelID, Anchor: false}}
		network.JoinChannel(channelID, orderer1, mldsaPeer)
		nwo.WaitUntilEqualLedgerHeight(network, channelID, nwo.GetMaxLedgerHeight(network, channelID, org1Peer0), mldsaPeer)

		By("installing the chaincode on the ML-DSA peer and checking its state")
		nwo.PackageAndInstallChaincode(network, chaincode, mldsaPeer)
		QueryChaincode(network, "mycc", mldsaPeer, 90)

		By("pinning the block delivery of org2Peer0 to the ML-DSA orderer")
		org2p0Proc.Signal(syscall.SIGTERM)
		Eventually(org2p0Proc.Wait(), network.EventuallyTimeout).Should(Receive())
		peerConfig := network.ReadPeerConfig(org2Peer0)
		peerConfig.Peer.Deliveryclient.AddressOverrides = []*fabricconfig.AddressOverride{}
		for _, o := range []*nwo.Orderer{orderer1, orderer2} {
			peerConfig.Peer.Deliveryclient.AddressOverrides = append(peerConfig.Peer.Deliveryclient.AddressOverrides, &fabricconfig.AddressOverride{
				From:        network.OrdererAddress(o, nwo.ListenPort),
				To:          network.OrdererAddress(orderer3, nwo.ListenPort),
				CACertsFile: network.CACertsBundlePath(),
			})
		}
		network.WritePeerConfig(org2Peer0, peerConfig)
		org2p0Proc = ifrit.Invoke(network.PeerRunner(org2Peer0))
		Eventually(org2p0Proc.Ready(), network.EventuallyTimeout).Should(BeClosed())
		peerProcs[1] = org2p0Proc

		By("invoking with the ML-DSA endorser through the ML-DSA orderer")
		RunQueryInvokeQuery(network, orderer3, "mycc", 90, mldsaPeer, org2Peer0)

		By("ensuring all peers are in the same state")
		QueryChaincode(network, "mycc", org1Peer0, 80)
		QueryChaincode(network, "mycc", org2Peer0, 80)
		QueryChaincode(network, "mycc", mldsaPeer, 80)
	})

	It("deploy chaincode in a Channel V3_2 and downgrade Channel to V3_0", func() {
		networkConfig := nwo.BasicEtcdRaft()
		networkConfig.Peers = append(networkConfig.Peers, &nwo.Peer{Name: "peer1", Organization: "Org1"})

		network = nwo.New(networkConfig, testDir, nil, StartPort(), components)
		network.GenerateConfigTree()
		network.Bootstrap()

		orderer := network.Orderer("orderer")
		org1Peer0 := network.Peer("Org1", "peer0")
		org2Peer0 := network.Peer("Org2", "peer0")
		mldsaPeer := network.Peer("Org1", "peer1")

		By("starting peers and the orderer")
		org1p0Proc := ifrit.Invoke(network.PeerRunner(org1Peer0))
		org2p0Proc := ifrit.Invoke(network.PeerRunner(org2Peer0))
		peerProcs = []ifrit.Process{org1p0Proc, org2p0Proc}
		Eventually(org1p0Proc.Ready(), network.EventuallyTimeout).Should(BeClosed())
		Eventually(org2p0Proc.Ready(), network.EventuallyTimeout).Should(BeClosed())

		ordererRunner := network.OrdererRunner(orderer)
		ordererProc := ifrit.Invoke(ordererRunner)
		ordererProcs = []ifrit.Process{ordererProc}
		Eventually(ordererProc.Ready(), network.EventuallyTimeout).Should(BeClosed())

		By("joining the orderer and peers to testchannel")
		nwo.JoinOrdererJoinPeersAppChannel(network, channelID, orderer, ordererRunner)
		network.VerifyMembership(network.PeersWithChannel(channelID), channelID)

		By("enabling V2_0 application and V3_2 channel capabilities")
		nwo.EnableCapabilities(network, channelID, "Application", "V2_0", orderer, org1Peer0, org2Peer0)
		nwo.EnableChannelCapabilities(network, channelID, "V3_2", false, orderer, []*nwo.Orderer{orderer}, org1Peer0, org2Peer0)

		By("deploying the chaincode")
		nwo.DeployChaincode(network, channelID, orderer, chaincode, org1Peer0, org2Peer0)

		By("starting and joining a peer with an ML-DSA identity")
		key := newMLDSAKey()
		giveCertAndKeyForEntity(network, mldsaPeer, key.PublicKey(), key)
		mldsaPeerProc := ifrit.Invoke(network.PeerRunner(mldsaPeer))
		Eventually(mldsaPeerProc.Ready(), network.EventuallyTimeout).Should(BeClosed())
		peerProcs = append(peerProcs, mldsaPeerProc)

		mldsaPeer.Channels = []*nwo.PeerChannel{{Name: channelID, Anchor: false}}
		network.JoinChannel(channelID, orderer, mldsaPeer)
		nwo.WaitUntilEqualLedgerHeight(network, channelID, nwo.GetMaxLedgerHeight(network, channelID, org1Peer0), mldsaPeer)
		nwo.PackageAndInstallChaincode(network, chaincode, mldsaPeer)

		By("invoking the chaincode with the ML-DSA endorser")
		endorsers := []*nwo.Peer{mldsaPeer, org2Peer0}
		RunQueryInvokeQuery(network, orderer, "mycc", 100, endorsers...)

		By("downgrading the channel capabilities to V3_0")
		nwo.EnableChannelCapabilities(network, channelID, "V3_0", false, orderer, []*nwo.Orderer{orderer}, org1Peer0, org2Peer0)

		By("invoking the chaincode again, but expecting a failure")
		RunInvokeAndExpectFailure(network, orderer, "mycc", "(ENDORSEMENT_POLICY_FAILURE)", endorsers...)
	})
})
