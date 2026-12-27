/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package msp

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/bccsp"
	"github.com/hyperledger/fabric-lib-go/bccsp/sw"
	"github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func newTestKey(t *testing.T, alg string) crypto.Signer {
	t.Helper()
	switch alg {
	case "ecdsa":
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		return key
	case "ed25519":
		_, key, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		return key
	case "mldsa":
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		require.NoError(t, err)
		return key
	}
	t.Fatalf("unknown algorithm %s", alg)
	return nil
}

func newTestCert(t *testing.T, cn string, isCA bool, key crypto.Signer, parent *x509.Certificate, parentKey crypto.Signer, ous ...string) (*x509.Certificate, []byte) {
	t.Helper()
	pubDER, err := x509.MarshalPKIXPublicKey(key.Public())
	require.NoError(t, err)
	ski := sha256.Sum256(pubDER)
	tpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn, OrganizationalUnit: ous},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		SubjectKeyId:          ski[:],
		BasicConstraintsValid: true,
		IsCA:                  isCA,
		KeyUsage:              x509.KeyUsageDigitalSignature,
	}
	if isCA {
		tpl.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	}
	if parent == nil {
		parent, parentKey = tpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, parent, key.Public(), parentKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// setupTestMSP sets up an MSP of the given version whose CA and signing identity use the given algorithm.
// The signing key is made available either through the BCCSP keystore, or through the KeyMaterial of the config.
// If signingKeyAlg is not empty, the signing key uses that algorithm instead of the one of the certificate.
func setupTestMSP(t *testing.T, version MSPVersion, alg string, keyMaterial bool, signingKeyAlg string) (MSP, crypto.Signer, error) {
	t.Helper()

	caKey := newTestKey(t, alg)
	caCert, caPEM := newTestCert(t, "ca", true, caKey, nil, nil)

	key := newTestKey(t, alg)
	_, certPEM := newTestCert(t, "peer", false, key, caCert, caKey)

	signingKey := key
	if signingKeyAlg != "" {
		signingKey = newTestKey(t, signingKeyAlg)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(signingKey)
	require.NoError(t, err)

	ks, err := sw.NewFileBasedKeyStore(nil, t.TempDir(), false)
	require.NoError(t, err)
	cryptoProvider, err := sw.NewDefaultSecurityLevelWithKeystore(ks)
	require.NoError(t, err)

	signer := &msp.SigningIdentityInfo{PublicSigner: certPEM}
	if keyMaterial {
		signer.PrivateSigner = &msp.KeyInfo{
			KeyIdentifier: "key",
			KeyMaterial:   pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
		}
	} else {
		var importOpts bccsp.KeyImportOpts = &bccsp.MLDSAPrivateKeyImportOpts{Temporary: false}
		if alg == "ed25519" {
			importOpts = &bccsp.ED25519PrivateKeyImportOpts{Temporary: false}
		}
		_, err = cryptoProvider.KeyImport(keyDER, importOpts)
		require.NoError(t, err)
	}

	conf, err := proto.Marshal(&msp.FabricMSPConfig{
		Name:            "TestMSP",
		RootCerts:       [][]byte{caPEM},
		Admins:          [][]byte{certPEM},
		SigningIdentity: signer,
	})
	require.NoError(t, err)

	thisMSP, err := NewBccspMspWithKeyStore(version, ks, cryptoProvider)
	require.NoError(t, err)
	return thisMSP, key, thisMSP.Setup(&msp.MSPConfig{Config: conf})
}

func TestMLDSAIdentity(t *testing.T) {
	thisMSP, key, err := setupTestMSP(t, MSPv3_2, "mldsa", false, "")
	require.NoError(t, err)

	sid, err := thisMSP.GetDefaultSigningIdentity()
	require.NoError(t, err)
	require.NoError(t, thisMSP.Validate(sid.GetPublicVersion()))

	msg := []byte("message")
	sig, err := sid.Sign(msg)
	require.NoError(t, err)
	require.NoError(t, sid.Verify(msg, sig))
	require.Error(t, sid.Verify([]byte("another message"), sig))

	// ML-DSA signs the message, not its digest, so that the signature can be checked by any FIPS 204 verifier
	require.NoError(t, mldsa.Verify(key.Public().(*mldsa.PublicKey), msg, sig, nil))
}

func TestMLDSAIdentityRequiresV32(t *testing.T) {
	for name, version := range map[string]MSPVersion{"v1_4_3": MSPv1_4_3, "v3_0": MSPv3_0} {
		t.Run(name, func(t *testing.T) {
			_, _, err := setupTestMSP(t, version, "mldsa", false, "")
			require.ErrorContains(t, err, "ML-DSA is not supported")
		})
	}
}

func TestSigningIdentityFromKeyMaterial(t *testing.T) {
	for name, tc := range map[string]struct {
		alg     string
		version MSPVersion
	}{
		"ECDSA":   {alg: "ecdsa", version: MSPv1_4_3},
		"Ed25519": {alg: "ed25519", version: MSPv3_0},
		"ML-DSA":  {alg: "mldsa", version: MSPv3_2},
	} {
		t.Run(name, func(t *testing.T) {
			thisMSP, _, err := setupTestMSP(t, tc.version, tc.alg, true, "")
			require.NoError(t, err)

			sid, err := thisMSP.GetDefaultSigningIdentity()
			require.NoError(t, err)
			msg := []byte("message")
			sig, err := sid.Sign(msg)
			require.NoError(t, err)
			require.NoError(t, sid.Verify(msg, sig))
		})
	}
}

func TestSigningIdentityFromKeyMaterialOfAnotherAlgorithm(t *testing.T) {
	_, _, err := setupTestMSP(t, MSPv3_2, "mldsa", true, "ecdsa")
	require.ErrorContains(t, err, "Failed to import private key")
}

// setupTestMSPWithMLDSACA sets up an MSP with an ECDSA signing identity, and an ML-DSA CA of the given role.
func setupTestMSPWithMLDSACA(t *testing.T, version MSPVersion, role string) error {
	t.Helper()

	rootKey := newTestKey(t, "ecdsa")
	rootCert, rootPEM := newTestCert(t, "root", true, rootKey, nil, nil)
	issuer, issuerKey := rootCert, rootKey

	conf := &msp.FabricMSPConfig{Name: "TestMSP", RootCerts: [][]byte{rootPEM}}

	mldsaKey := newTestKey(t, "mldsa")
	switch role {
	case "root":
		mldsaCert, mldsaPEM := newTestCert(t, "mldsa-root", true, mldsaKey, nil, nil)
		conf.RootCerts = [][]byte{mldsaPEM}
		issuer, issuerKey = mldsaCert, mldsaKey
	case "intermediate":
		mldsaCert, mldsaPEM := newTestCert(t, "mldsa-intermediate", true, mldsaKey, rootCert, rootKey)
		conf.IntermediateCerts = [][]byte{mldsaPEM}
		issuer, issuerKey = mldsaCert, mldsaKey
	case "tls root":
		_, mldsaPEM := newTestCert(t, "mldsa-tls-root", true, mldsaKey, nil, nil)
		conf.TlsRootCerts = [][]byte{mldsaPEM}
	case "tls intermediate":
		tlsRootKey := newTestKey(t, "ecdsa")
		tlsRootCert, tlsRootPEM := newTestCert(t, "tls-root", true, tlsRootKey, nil, nil)
		_, mldsaPEM := newTestCert(t, "mldsa-tls-intermediate", true, mldsaKey, tlsRootCert, tlsRootKey)
		conf.TlsRootCerts = [][]byte{tlsRootPEM}
		conf.TlsIntermediateCerts = [][]byte{mldsaPEM}
	default:
		t.Fatalf("unknown role %s", role)
	}

	leafKey := newTestKey(t, "ecdsa")
	_, leafPEM := newTestCert(t, "peer", false, leafKey, issuer, issuerKey)
	leafDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	require.NoError(t, err)
	conf.Admins = [][]byte{leafPEM}
	conf.SigningIdentity = &msp.SigningIdentityInfo{
		PublicSigner:  leafPEM,
		PrivateSigner: &msp.KeyInfo{KeyIdentifier: "key", KeyMaterial: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: leafDER})},
	}
	confBytes, err := proto.Marshal(conf)
	require.NoError(t, err)

	ks, err := sw.NewFileBasedKeyStore(nil, t.TempDir(), false)
	require.NoError(t, err)
	cryptoProvider, err := sw.NewDefaultSecurityLevelWithKeystore(ks)
	require.NoError(t, err)
	thisMSP, err := NewBccspMspWithKeyStore(version, ks, cryptoProvider)
	require.NoError(t, err)
	return thisMSP.Setup(&msp.MSPConfig{Config: confBytes})
}

func TestMLDSACAsRequireV32(t *testing.T) {
	for _, role := range []string{"root", "intermediate"} {
		t.Run(role, func(t *testing.T) {
			require.NoError(t, setupTestMSPWithMLDSACA(t, MSPv3_2, role))
			for name, version := range map[string]MSPVersion{"v1_4_3": MSPv1_4_3, "v3_0": MSPv3_0} {
				err := setupTestMSPWithMLDSACA(t, version, role)
				require.ErrorContains(t, err, "ML-DSA is not supported", name)
				require.ErrorContains(t, err, "CA certificate", name)
			}
		})
	}
}

// TestMLDSATLSCAsAtAllVersions checks that ML-DSA TLS CAs are accepted at every MSP version.
// TLS CA keys are never imported, so binaries without ML-DSA support accept them too.
func TestMLDSATLSCAsAtAllVersions(t *testing.T) {
	for _, role := range []string{"tls root", "tls intermediate"} {
		t.Run(role, func(t *testing.T) {
			for name, version := range map[string]MSPVersion{"v1_4_3": MSPv1_4_3, "v3_0": MSPv3_0, "v3_2": MSPv3_2} {
				require.NoError(t, setupTestMSPWithMLDSACA(t, version, role), name)
			}
		})
	}
}

// setupTestMSPWithMLDSALeaf sets up an MSP with an ECDSA CA and NodeOUs enabled. The CA issues an ML-DSA leaf.
// The role selects where the leaf goes: "admin" puts it in the explicit admins, "signer" makes it the signing
// identity through KeyMaterial, and "deserialize" keeps it out of the config. The leaf is returned serialized.
func setupTestMSPWithMLDSALeaf(t *testing.T, version MSPVersion, role string) (MSP, []byte, error) {
	t.Helper()

	caKey := newTestKey(t, "ecdsa")
	caCert, caPEM := newTestCert(t, "ca", true, caKey, nil, nil)

	ecdsaKey := newTestKey(t, "ecdsa")
	_, ecdsaPEM := newTestCert(t, "ecdsa-admin", false, ecdsaKey, caCert, caKey, "admin")
	mldsaKey := newTestKey(t, "mldsa")
	_, mldsaPEM := newTestCert(t, "mldsa-admin", false, mldsaKey, caCert, caKey, "admin")

	admins, signerPEM, signerKey := [][]byte{ecdsaPEM}, ecdsaPEM, ecdsaKey
	switch role {
	case "admin":
		admins = append(admins, mldsaPEM)
	case "signer":
		signerPEM, signerKey = mldsaPEM, mldsaKey
	case "deserialize":
	default:
		t.Fatalf("unknown role %s", role)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(signerKey)
	require.NoError(t, err)

	conf, err := proto.Marshal(&msp.FabricMSPConfig{
		Name:      "TestMSP",
		RootCerts: [][]byte{caPEM},
		Admins:    admins,
		SigningIdentity: &msp.SigningIdentityInfo{
			PublicSigner:  signerPEM,
			PrivateSigner: &msp.KeyInfo{KeyIdentifier: "key", KeyMaterial: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})},
		},
		FabricNodeOus: &msp.FabricNodeOUs{
			Enable:              true,
			ClientOuIdentifier:  &msp.FabricOUIdentifier{OrganizationalUnitIdentifier: "client"},
			PeerOuIdentifier:    &msp.FabricOUIdentifier{OrganizationalUnitIdentifier: "peer"},
			AdminOuIdentifier:   &msp.FabricOUIdentifier{OrganizationalUnitIdentifier: "admin"},
			OrdererOuIdentifier: &msp.FabricOUIdentifier{OrganizationalUnitIdentifier: "orderer"},
		},
	})
	require.NoError(t, err)

	ks, err := sw.NewFileBasedKeyStore(nil, t.TempDir(), false)
	require.NoError(t, err)
	cryptoProvider, err := sw.NewDefaultSecurityLevelWithKeystore(ks)
	require.NoError(t, err)
	thisMSP, err := NewBccspMspWithKeyStore(version, ks, cryptoProvider)
	require.NoError(t, err)

	serialized, err := proto.Marshal(&msp.SerializedIdentity{Mspid: "TestMSP", IdBytes: mldsaPEM})
	require.NoError(t, err)
	return thisMSP, serialized, thisMSP.Setup(&msp.MSPConfig{Config: conf})
}

// TestMLDSALeafRequiresV32 checks that an ML-DSA leaf issued by an ECDSA CA is rejected below MSPv3_2
// also on the paths that do not validate the identity.
func TestMLDSALeafRequiresV32(t *testing.T) {
	for _, role := range []string{"admin", "signer", "deserialize"} {
		t.Run(role, func(t *testing.T) {
			thisMSP, serialized, err := setupTestMSPWithMLDSALeaf(t, MSPv3_2, role)
			require.NoError(t, err)
			id, err := thisMSP.DeserializeIdentity(serialized)
			require.NoError(t, err)
			require.NoError(t, id.Validate())

			for name, version := range map[string]MSPVersion{"v1_4_3": MSPv1_4_3, "v3_0": MSPv3_0} {
				thisMSP, serialized, err := setupTestMSPWithMLDSALeaf(t, version, role)
				if role != "deserialize" {
					require.ErrorContains(t, err, "ML-DSA is not supported", name)
					continue
				}
				require.NoError(t, err, name)
				_, err = thisMSP.DeserializeIdentity(serialized)
				require.ErrorContains(t, err, "ML-DSA is not supported", name)
			}
		})
	}
}
