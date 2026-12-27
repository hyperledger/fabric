/*
Copyright IBM Corp All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package raft

import (
	"crypto/mldsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"syscall"

	"github.com/hyperledger/fabric/integration/nwo"
	"github.com/hyperledger/fabric/integration/nwo/commands"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"
	"github.com/onsi/gomega/gexec"
	"github.com/tedsuo/ifrit"
	ginkgomon "github.com/tedsuo/ifrit/ginkgomon_v2"
	"github.com/tedsuo/ifrit/grouper"
)

var _ = Describe("EndToEnd with ML-DSA identities", func() {
	var (
		testDir string
		network *nwo.Network
		procs   []ifrit.Process
	)

	BeforeEach(func() {
		var err error
		testDir, err = os.MkdirTemp("", "e2e-mldsa")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		for _, p := range procs {
			p.Signal(syscall.SIGTERM)
			Eventually(p.Wait(), network.EventuallyTimeout).Should(Receive())
		}
		if network != nil {
			network.Cleanup()
		}
		os.RemoveAll(testDir)
	})

	It("bootstraps and runs a network that uses only ML-DSA identities", func() {
		networkConfig := nwo.MultiNodeEtcdRaft()
		for _, org := range networkConfig.Organizations {
			org.PublicKeyAlgorithm = "mldsa65"
		}
		networkConfig.Profiles[0].ChannelCapabilities = []string{"V3_2"}
		networkConfig.Profiles[0].AppCapabilities = []string{"V2_0"}
		channel := "testchannel"

		// The network starts no containers, so no Docker client is needed.
		network = nwo.New(networkConfig, testDir, nil, StartPort(), components)
		network.GenerateConfigTree()
		network.Bootstrap()

		By("checking that all the generated certificates, including TLS, are ML-DSA")
		expectOnlyMLDSACerts(network.CryptoPath())

		By("starting the orderers and the peers")
		var runners []*ginkgomon.Runner
		members := grouper.Members{}
		for _, o := range network.Orderers {
			r := network.OrdererRunner(o)
			runners = append(runners, r)
			members = append(members, grouper.Member{Name: o.ID(), Runner: r})
		}
		ordererProc := ifrit.Invoke(grouper.NewParallel(syscall.SIGTERM, members))
		peerProc := ifrit.Invoke(network.PeerGroupRunner())
		procs = []ifrit.Process{peerProc, ordererProc}
		Eventually(ordererProc.Ready(), network.EventuallyTimeout).Should(BeClosed())
		Eventually(peerProc.Ready(), network.EventuallyTimeout).Should(BeClosed())

		o1, o2, o3 := network.Orderer("orderer1"), network.Orderer("orderer2"), network.Orderer("orderer3")
		nwo.JoinOrderersAppChannelCluster(network, channel, o1, o2, o3)
		FindLeader(runners)
		network.JoinChannel(channel, o1, network.PeersWithChannel(channel)...)

		By("deploying the chaincode")
		peer := network.Peer("Org1", "peer0")
		chaincode := nwo.Chaincode{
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
		nwo.DeployChaincode(network, channel, o1, chaincode)
		queryA := func(expected string) {
			sess, err := network.PeerUserSession(peer, "User1", commands.ChaincodeQuery{
				ChannelID: channel,
				Name:      "mycc",
				Ctor:      `{"Args":["query","a"]}`,
			})
			Expect(err).NotTo(HaveOccurred())
			Eventually(sess, network.EventuallyTimeout).Should(gexec.Exit(0))
			Expect(sess).To(gbytes.Say(expected))
		}
		queryA("100")

		By("invoking the chaincode through different orderers")
		peers := network.PeersWithChannel(channel)
		addresses := make([]string, len(peers))
		for i, p := range peers {
			addresses[i] = network.PeerAddress(p, nwo.ListenPort)
		}
		for _, o := range []*nwo.Orderer{o2, o3} {
			sess, err := network.PeerUserSession(peer, "User1", commands.ChaincodeInvoke{
				ChannelID:     channel,
				Orderer:       network.OrdererAddress(o, nwo.ListenPort),
				Name:          "mycc",
				Ctor:          `{"Args":["invoke","a","b","10"]}`,
				PeerAddresses: addresses,
				WaitForEvent:  true,
			})
			Expect(err).NotTo(HaveOccurred())
			Eventually(sess, network.EventuallyTimeout).Should(gexec.Exit(0))
			Expect(sess.Err).To(gbytes.Say("Chaincode invoke successful. result: status:200"))
		}
		queryA("80")
	})
})

// expectOnlyMLDSACerts checks that every certificate under dir, and every
// certificate that signed one, uses ML-DSA.
func expectOnlyMLDSACerts(dir string) {
	count, tlsCount := 0, 0
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		block, _ := pem.Decode(raw)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return err
		}
		count++
		if filepath.Base(filepath.Dir(path)) == "tls" {
			tlsCount++
		}
		_, isMLDSA := cert.PublicKey.(*mldsa.PublicKey)
		Expect(isMLDSA).To(BeTrue(), "%s has public key %s", path, cert.PublicKeyAlgorithm)
		Expect(cert.SignatureAlgorithm.String()).To(HavePrefix("ML-DSA"), "%s is signed with %s", path, cert.SignatureAlgorithm)
		return nil
	})
	Expect(err).NotTo(HaveOccurred())
	Expect(count).NotTo(BeZero())
	Expect(tlsCount).NotTo(BeZero(), "no certificates found in tls directories")
}
