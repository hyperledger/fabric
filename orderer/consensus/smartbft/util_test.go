/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package smartbft

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"math/big"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/bccsp/sw"
	"github.com/hyperledger/fabric-lib-go/common/flogging"
	cb "github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric/common/channelconfig"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestWorker(t *testing.T) {
	work := make([][]byte, 13)

	for i := range 13 {
		work[i] = make([]byte, 2)
		binary.BigEndian.PutUint16(work[i], uint16(i))
	}

	workDone := make(map[int]struct{})

	var lock sync.Mutex

	var workers []worker
	for i := range 7 {
		workers = append(workers, worker{
			workerNum: 7,
			work:      work,
			id:        i,
			f: func(data []byte) {
				lock.Lock()
				defer lock.Unlock()

				workDone[int(binary.BigEndian.Uint16(data))] = struct{}{}
			},
		})
	}

	var wg sync.WaitGroup
	wg.Add(7)

	for i := range workers {
		go func(i int, w worker) {
			defer wg.Done()
			w.doWork()
		}(i, workers[i])
	}

	wg.Wait()

	require.Len(t, workDone, 13)
}

// TestRemoteNodesFromConfigBlockNonECDSAIdentity ensures that a config block
// whose consenter identity cannot be sanitized is rejected with an error
// instead of crashing the orderer. The identity is a certificate signed by an
// ECDSA CA but carrying a non-ECDSA subject public key, e.g. what cryptogen
// produces for a node with PublicKeyAlgorithm ed25519 under an ecdsa CA.
func TestRemoteNodesFromConfigBlockNonECDSAIdentity(t *testing.T) {
	ed25519Pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	for _, tc := range []struct {
		name   string
		pubKey any
	}{
		{name: "ed25519", pubKey: ed25519Pub},
		{name: "rsa", pubKey: &rsaKey.PublicKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			block := configBlockWithConsenterIdentity(t, certSignedByECDSACA(t, tc.pubKey))

			cryptoProvider, err := sw.NewDefaultSecurityLevelWithKeystore(sw.NewDummyKeyStore())
			require.NoError(t, err)

			require.NotPanics(t, func() {
				_, err := remoteNodesFromConfigBlock(block, flogging.MustGetLogger("test"), cryptoProvider)
				require.Error(t, err)
				require.Contains(t, err.Error(), "failed to sanitize identity of consenter 1")
				require.Contains(t, err.Error(), "only ECDSA public keys are supported")
			})
		})
	}
}

// configBlockWithConsenterIdentity returns testdata/mychannel.block with the
// identity of its first consenter replaced by the given PEM certificate.
func configBlockWithConsenterIdentity(t *testing.T, identity []byte) *cb.Block {
	blockBytes, err := os.ReadFile("testdata/mychannel.block")
	require.NoError(t, err)
	block := &cb.Block{}
	require.NoError(t, proto.Unmarshal(blockBytes, block))

	env, err := protoutil.ExtractEnvelope(block, 0)
	require.NoError(t, err)
	payload, err := protoutil.UnmarshalPayload(env.GetPayload())
	require.NoError(t, err)
	configEnv, err := protoutil.UnmarshalConfigEnvelope(payload.GetData())
	require.NoError(t, err)

	orderersValue := configEnv.GetConfig().GetChannelGroup().GetGroups()[channelconfig.OrdererGroupKey].GetValues()[channelconfig.OrderersKey]
	orderers := &cb.Orderers{}
	require.NoError(t, proto.Unmarshal(orderersValue.GetValue(), orderers))
	require.NotEmpty(t, orderers.GetConsenterMapping())
	orderers.ConsenterMapping[0].Identity = identity
	orderersValue.Value = protoutil.MarshalOrPanic(orderers)

	payload.Data = protoutil.MarshalOrPanic(configEnv)
	env.Payload = protoutil.MarshalOrPanic(payload)
	block.Data.Data[0] = protoutil.MarshalOrPanic(env)
	return block
}

// certSignedByECDSACA returns a PEM certificate for the given subject public
// key, signed by a freshly generated ECDSA P-256 CA.
func certSignedByECDSACA(t *testing.T, pubKey any) []byte {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)

	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "orderer"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, pubKey, caKey)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
}
