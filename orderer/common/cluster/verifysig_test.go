/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package cluster_test

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/hyperledger/fabric/orderer/common/cluster"
	"github.com/stretchr/testify/require"
)

func certPEM(t *testing.T, pub, priv any) []byte {
	t.Helper()
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "node"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, pub, priv)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestVerifySignature(t *testing.T) {
	msg := []byte("message")
	digest := sha256.Sum256(msg)

	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ecSig, err := ecdsa.SignASN1(rand.Reader, ecKey, digest[:])
	require.NoError(t, err)

	mlKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	require.NoError(t, err)
	mlSig, err := mlKey.Sign(rand.Reader, msg, nil)
	require.NoError(t, err)

	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	edSig := ed25519.Sign(edPriv, msg)

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	ecCert := certPEM(t, &ecKey.PublicKey, ecKey)
	mlCert := certPEM(t, mlKey.PublicKey(), mlKey)

	t.Run("ECDSA signs the digest", func(t *testing.T) {
		require.NoError(t, cluster.VerifySignature(ecCert, msg, ecSig))
		require.EqualError(t, cluster.VerifySignature(ecCert, []byte("other"), ecSig), "signature invalid")
	})

	t.Run("ML-DSA signs the message", func(t *testing.T) {
		require.NoError(t, cluster.VerifySignature(mlCert, msg, mlSig))
		require.EqualError(t, cluster.VerifySignature(mlCert, []byte("other"), mlSig), "signature invalid")
		require.EqualError(t, cluster.VerifySignature(mlCert, digest[:], mlSig), "signature invalid")
		require.EqualError(t, cluster.VerifySignature(mlCert, msg, mlSig[1:]), "signature invalid")
	})

	t.Run("Ed25519 signs the message", func(t *testing.T) {
		edCert := certPEM(t, edPub, edPriv)
		require.NoError(t, cluster.VerifySignature(edCert, msg, edSig))
		require.EqualError(t, cluster.VerifySignature(edCert, []byte("other"), edSig), "signature invalid")
		require.EqualError(t, cluster.VerifySignature(edCert, msg, ecSig), "signature invalid")
	})

	t.Run("a signature of another algorithm is invalid", func(t *testing.T) {
		require.EqualError(t, cluster.VerifySignature(mlCert, msg, ecSig), "signature invalid")
		require.EqualError(t, cluster.VerifySignature(ecCert, msg, mlSig), "signature invalid")
	})

	t.Run("unsupported key", func(t *testing.T) {
		require.EqualError(t, cluster.VerifySignature(certPEM(t, &rsaKey.PublicKey, rsaKey), msg, ecSig), "not valid public key")
	})

	t.Run("bad identity", func(t *testing.T) {
		require.EqualError(t, cluster.VerifySignature([]byte("junk"), msg, ecSig), "pem decoding failed")
	})
}
