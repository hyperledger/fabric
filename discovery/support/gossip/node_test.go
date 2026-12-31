/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package gossip_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/bccsp/sw"
	"github.com/hyperledger/fabric-lib-go/common/metrics/disabled"
	gp "github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric/common/policies"
	"github.com/hyperledger/fabric/discovery/support/gossip"
	"github.com/hyperledger/fabric/gossip/api"
	"github.com/hyperledger/fabric/gossip/common"
	"github.com/hyperledger/fabric/gossip/discovery"
	gossipnode "github.com/hyperledger/fabric/gossip/gossip"
	"github.com/hyperledger/fabric/gossip/gossip/channel"
	"github.com/hyperledger/fabric/gossip/metrics"
	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/hyperledger/fabric/gossip/util"
	"github.com/hyperledger/fabric/internal/cryptogen/ca"
	cryptogenmsp "github.com/hyperledger/fabric/internal/cryptogen/msp"
	peergossip "github.com/hyperledger/fabric/internal/peer/gossip"
	"github.com/hyperledger/fabric/msp"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/encoding/protowire"
)

var nodeChannel = common.ChannelID("mychannel")

// memberPolicies is the policy manager of a channel whose policies accept every identity of the MSP.
type memberPolicies struct {
	policies.Policy
	msp msp.MSP
}

func (p memberPolicies) Manager([]string) (policies.Manager, bool) { return p, true }
func (p memberPolicies) GetPolicy(string) (policies.Policy, bool)  { return p, true }
func (p memberPolicies) EvaluateSignedData(signed []*protoutil.SignedData) error {
	id, err := p.msp.DeserializeIdentity(signed[0].Identity)
	if err != nil {
		return err
	}
	return id.Verify(signed[0].Data, signed[0].Signature)
}

type channelPolicies struct{ memberPolicies }

func (c channelPolicies) Manager(string) policies.Manager { return c.memberPolicies }

type joinOrg1 struct{}

func (joinOrg1) SequenceNumber() uint64                             { return 1 }
func (joinOrg1) Members() []api.OrgIdentityType                     { return []api.OrgIdentityType{[]byte("Org1MSP")} }
func (joinOrg1) AnchorPeersOf(api.OrgIdentityType) []api.AnchorPeer { return nil }

// nodePeer is a peer of Org1MSP with an identity of its CA.
type nodePeer struct {
	msp.SigningIdentity
	mcs      *peergossip.MSPMessageCryptoService
	advisor  api.SecurityAdvisor
	identity []byte
	pkiID    common.PKIidType
}

func newNodePeer(t *testing.T, dir, name string, signCA, tlsCA *ca.CA) *nodePeer {
	dir = filepath.Join(dir, name)
	require.NoError(t, cryptogenmsp.GenerateLocalMSP(dir, name, nil, signCA, tlsCA, cryptogenmsp.PEER, true, "ecdsa"))
	keys, err := sw.NewFileBasedKeyStore(nil, filepath.Join(dir, "msp", "keystore"), true)
	require.NoError(t, err)
	csp, err := sw.NewDefaultSecurityLevelWithKeystore(keys)
	require.NoError(t, err)
	org1, err := msp.New(&msp.BCCSPNewOpts{Version: msp.MSPv1_4_3}, csp)
	require.NoError(t, err)
	conf, err := msp.GetLocalMspConfig(filepath.Join(dir, "msp"), nil, "Org1MSP")
	require.NoError(t, err)
	require.NoError(t, org1.Setup(conf))
	signer, err := org1.GetDefaultSigningIdentity()
	require.NoError(t, err)
	identity, err := signer.Serialize()
	require.NoError(t, err)
	deserializers := peergossip.NewDeserializersManager(org1)
	mcs := peergossip.NewMCS(channelPolicies{memberPolicies{msp: org1}}, signer, deserializers, csp, nil)
	return &nodePeer{SigningIdentity: signer, mcs: mcs, advisor: peergossip.NewSecurityAdvisor(deserializers), identity: identity, pkiID: mcs.GetPKIidOfCert(identity)}
}

// sign returns the envelope of a message of the peer.
func (p *nodePeer) sign(t *testing.T, msg *gp.GossipMessage) *gp.Envelope {
	envelope, err := (&protoext.SignedGossipMessage{GossipMessage: msg}).Sign(p.Sign)
	require.NoError(t, err)
	return envelope
}

// connect opens a gossip stream of the peer to the node, which sends the identity as given.
func (p *nodePeer) connect(t *testing.T, address string, cert tls.Certificate, identity []byte) gp.Gossip_GossipStreamClient {
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{InsecureSkipVerify: true, Certificates: []tls.Certificate{cert}})))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	stream, err := gp.NewGossipClient(conn).GossipStream(context.Background())
	require.NoError(t, err)
	certHash := sha256.Sum256(cert.Certificate[0])
	require.NoError(t, stream.Send(p.sign(t, &gp.GossipMessage{Tag: gp.GossipMessage_EMPTY, Content: &gp.GossipMessage_Conn{
		Conn: &gp.ConnEstablish{PkiId: p.pkiID, Identity: identity, TlsCertHash: certHash[:]},
	}})))
	go func() {
		for {
			if _, err := stream.Recv(); err != nil {
				return
			}
		}
	}()
	return stream
}

func startNode(t *testing.T, p *nodePeer) (*gossipnode.Node, string, tls.Certificate) {
	_, server, certs, dialOpts, _ := util.CreateGRPCLayer()
	node := gossipnode.New(&gossipnode.Config{
		ID: "node", InternalEndpoint: server.Address(), ExternalEndpoint: server.Address(), TLSCerts: certs,
		MaxBlockCountToStore: 10, MaxPropagationBurstLatency: 100 * time.Millisecond, MaxPropagationBurstSize: 10, PropagateIterations: 1, PropagatePeerNum: 3,
		PullInterval: time.Hour, PullPeerNum: 3, PublishCertPeriod: time.Hour, PublishStateInfoInterval: time.Hour, RequestStateInfoInterval: time.Hour,
		TimeForMembershipTracker: time.Hour, DigestWaitTime: time.Second, RequestWaitTime: time.Second, ResponseWaitTime: time.Second,
		DialTimeout: time.Second, ConnTimeout: 10 * time.Second, RecvBuffSize: 20, SendBuffSize: 20, MsgExpirationTimeout: channel.DefMsgExpirationTimeout,
		AliveTimeInterval: time.Hour, AliveExpirationTimeout: 10 * time.Hour, AliveExpirationCheckInterval: time.Hour, ReconnectInterval: time.Hour,
		MaxConnectionAttempts: 3, MsgExpirationFactor: 20,
	}, server.Server(), p.advisor, p.mcs, p.identity, dialOpts, metrics.NewGossipMetrics(&disabled.Provider{}), nil)
	go server.Start()
	t.Cleanup(func() { node.Stop(); server.Stop() })
	node.JoinChan(joinOrg1{}, nodeChannel)
	node.UpdateLedgerHeight(5, nodeChannel)
	return node, server.Address(), *certs.TLSClientCert.Load().(*tls.Certificate)
}

func memberOf(members []discovery.NetworkMember, pkiID common.PKIidType) *discovery.NetworkMember {
	for _, member := range members {
		if string(member.PKIid) == string(pkiID) {
			return &member
		}
	}
	return nil
}

// A peer is listed with its MSP ID, its certificate and its signatures as it encodes them, in whichever valid encoding
// gossip returns them.
func TestPeersAreListedInTheirOwnEncoding(t *testing.T) {
	const extra = 64 << 10
	dir := t.TempDir()
	signCA, err := ca.NewCA(filepath.Join(dir, "ca"), "org1", "ca", "", "", "", "", "", "", "ecdsa")
	require.NoError(t, err)
	tlsCA, err := ca.NewCA(filepath.Join(dir, "tlsca"), "org1", "tlsca", "", "", "", "", "", "", "ecdsa")
	require.NoError(t, err)
	node, address, cert := startNode(t, newNodePeer(t, dir, "node", signCA, tlsCA))
	support := gossip.NewDiscoverySupport(node)

	for name, tc := range map[string]struct {
		// The identity is longer in the connection, or in the first of two alive messages.
		connection, alive bool
		// The signatures of the messages are followed by this many bytes.
		signature int
	}{
		"ordinary messages":                      {},
		"a longer identity in the connection":    {connection: true},
		"a longer identity in the alive message": {alive: true},
		"longer signatures":                      {signature: extra},
	} {
		t.Run(name, func(t *testing.T) {
			p := newNodePeer(t, dir, filepath.Base(t.Name()), signCA, tlsCA)
			identity := func(longer bool) []byte {
				if !longer {
					return p.identity
				}
				// Gossip accepts identities of up to 64 KiB.
				return protowire.AppendBytes(protowire.AppendTag(slices.Clone(p.identity), 99, protowire.BytesType), make([]byte, 60<<10))
			}
			// Another peer opens the connection, so that the identity comes with the alive message.
			sender := p
			if tc.alive {
				sender = newNodePeer(t, dir, "sender", signCA, tlsCA)
			}
			connection := sender.identity
			if tc.connection {
				connection = identity(true)
			}
			stream := sender.connect(t, address, cert, connection)
			send := func(envelope *gp.Envelope) {
				require.NoError(t, stream.Send(&gp.Envelope{Payload: envelope.GetPayload(), Signature: append(slices.Clone(envelope.GetSignature()), make([]byte, tc.signature)...)}))
			}
			start := uint64(time.Now().UnixNano())
			alive := func(seq uint64, identity []byte) *gp.Envelope {
				return p.sign(t, &gp.GossipMessage{Tag: gp.GossipMessage_EMPTY, Content: &gp.GossipMessage_AliveMsg{AliveMsg: &gp.AliveMessage{
					Membership: &gp.Member{Endpoint: "peer", PkiId: p.pkiID}, Timestamp: &gp.PeerTime{IncNum: start, SeqNum: seq}, Identity: identity,
				}}})
			}
			first, last := alive(1, identity(tc.alive)), alive(2, p.identity)
			for _, envelope := range []*gp.Envelope{first, last} {
				send(envelope)
				require.Eventually(t, func() bool {
					member := memberOf(node.Peers(), p.pkiID)
					return member != nil && bytes.Equal(member.GetPayload(), envelope.GetPayload())
				}, time.Minute, 10*time.Millisecond)
			}
			stateInfo := p.sign(t, &gp.GossipMessage{Tag: gp.GossipMessage_CHAN_OR_ORG, Content: &gp.GossipMessage_StateInfo{StateInfo: &gp.StateInfo{
				PkiId: p.pkiID, Channel_MAC: channel.GenerateMAC(p.pkiID, nodeChannel), Timestamp: &gp.PeerTime{IncNum: start, SeqNum: 1}, Properties: &gp.Properties{LedgerHeight: 7},
			}}})
			send(stateInfo)
			require.Eventually(t, func() bool { return memberOf(node.PeersOfChannel(nodeChannel), p.pkiID) != nil }, time.Minute, 10*time.Millisecond)
			// The node returns the encodings to test.
			require.Len(t, memberOf(node.PeersOfChannel(nodeChannel), p.pkiID).GetSignature(), len(stateInfo.GetSignature())+tc.signature)
			require.Len(t, node.IdentityInfo().ByID()[string(p.pkiID)].Identity, len(identity(tc.connection || tc.alive)))

			for view, listed := range map[string]struct {
				member *discovery.NetworkMember
				sent   *gp.Envelope
			}{
				"alive":   {memberOf(support.Peers(), p.pkiID), last},
				"channel": {memberOf(support.PeersOfChannel(nodeChannel), p.pkiID), stateInfo},
			} {
				require.NotNil(t, listed.member, view)
				require.Equal(t, listed.sent.GetPayload(), listed.member.GetPayload(), view)
				require.Equal(t, listed.sent.GetSignature(), listed.member.GetSignature(), view)
			}
			info, exists := support.IdentityInfo().ByID()[string(p.pkiID)]
			require.True(t, exists)
			require.Equal(t, api.PeerIdentityType(p.identity), info.Identity)
		})
	}
}
