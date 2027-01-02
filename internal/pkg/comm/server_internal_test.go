/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package comm

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"testing"

	"github.com/hyperledger/fabric/common/crypto/tlsgen"
	"github.com/stretchr/testify/require"
)

// The effective per-connection stream cap resolves at the documented
// boundaries: an unset value selects the default, and any explicit value
// (including the unlimited sentinel used by the orderer cluster listener)
// is applied verbatim.
func TestEffectiveMaxConcurrentStreams(t *testing.T) {
	t.Parallel()

	require.Equal(t, DefaultMaxConcurrentStreams, effectiveMaxConcurrentStreams(0))
	require.Equal(t, uint32(1), effectiveMaxConcurrentStreams(1))
	require.Equal(t, DefaultMaxConcurrentStreams, effectiveMaxConcurrentStreams(DefaultMaxConcurrentStreams))
	require.Equal(t, UnlimitedMaxConcurrentStreams, effectiveMaxConcurrentStreams(UnlimitedMaxConcurrentStreams))
}

// A server that requires client certificates pins them to the client root CAs
// it was configured with, and to an empty set when none were configured. A nil
// ClientCAs pool would send crypto/tls to the host trust store instead, so a
// node whose client root CAs only arrive later, with the first channel
// configuration, would accept any certificate a public CA issued until then.
func TestServerClientRootCAsAreNeverTheHostTrustStore(t *testing.T) {
	t.Parallel()

	ca, err := tlsgen.NewCA()
	require.NoError(t, err)
	keyPair, err := ca.NewServerCertKeyPair("127.0.0.1")
	require.NoError(t, err)

	clientCAsOf := func(clientRootCAs [][]byte) *x509.CertPool {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { listener.Close() })

		server, err := NewGRPCServerFromListener(listener, ServerConfig{
			SecOpts: SecureOptions{
				UseTLS:            true,
				Certificate:       keyPair.Cert,
				Key:               keyPair.Key,
				RequireClientCert: true,
				ClientRootCAs:     clientRootCAs,
			},
		})
		require.NoError(t, err)

		config := server.tls.Config()
		require.Equal(t, tls.RequireAndVerifyClientCert, config.ClientAuth)
		return config.ClientCAs
	}

	withoutRoots := clientCAsOf(nil)
	require.NotNil(t, withoutRoots, "client certificates would be verified against the host trust store")
	require.True(t, withoutRoots.Equal(x509.NewCertPool()), "no client root CA was configured")

	withRoots := clientCAsOf([][]byte{ca.CertBytes()})
	require.NotNil(t, withRoots)
	require.False(t, withRoots.Equal(x509.NewCertPool()))
}
