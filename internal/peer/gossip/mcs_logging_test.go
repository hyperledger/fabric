/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package gossip

import (
	"bytes"
	"fmt"
	"sync"
	"testing"

	"github.com/hyperledger/fabric-lib-go/bccsp/factory"
	"github.com/hyperledger/fabric-lib-go/common/flogging"
	pmsp "github.com/hyperledger/fabric-protos-go-apiv2/msp"
	"github.com/hyperledger/fabric/gossip/api"
	gcommon "github.com/hyperledger/fabric/gossip/common"
	gidentity "github.com/hyperledger/fabric/gossip/identity"
	"github.com/hyperledger/fabric/internal/peer/gossip/mocks"
	"github.com/hyperledger/fabric/msp/mgmt"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

type longestLineObserver struct {
	mu      sync.Mutex
	longest zapcore.Entry
}

func (o *longestLineObserver) Check(zapcore.Entry, *zapcore.CheckedEntry) {}

func (o *longestLineObserver) WriteEntry(e zapcore.Entry, _ []zapcore.Field) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(e.Message) > len(o.longest.Message) {
		o.longest = e
	}
}

func (o *longestLineObserver) longestLine() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.longest.Message)
}

type orgOfAnyIdentity struct{}

func (orgOfAnyIdentity) OrgByPeerIdentity(api.PeerIdentityType) api.OrgIdentityType {
	return api.OrgIdentityType("org")
}

// Remote peers choose the identities the crypto service is asked about, so its
// error texts and log lines must not grow with the identity.
func TestRejectedLargeIdentityIsDescribedBySize(t *testing.T) {
	const maxLine = 1024
	cryptoProvider := factory.GetDefault()
	localMSP := mgmt.GetLocalMSP(cryptoProvider)
	signer, err := localMSP.GetDefaultSigningIdentity()
	require.NoError(t, err)
	selfIdentity, err := signer.Serialize()
	require.NoError(t, err)
	mcs := NewMCS(&mocks.ChannelPolicyManagerGetter{}, signer, NewDeserializersManager(localMSP), cryptoProvider, mockChannelConfigGetter)
	idMapper := gidentity.NewIdentityMapper(mcs, selfIdentity, func(gcommon.PKIidType, api.PeerIdentityType) {}, orgOfAnyIdentity{})
	defer idMapper.Stop()

	defer flogging.ActivateSpec(flogging.Global.Spec())
	flogging.ActivateSpec("peer.gossip.mcs=debug")

	t.Run("identity of an unknown MSP", func(t *testing.T) {
		// The identity store rejects it, and the handshake logs that error.
		unknownMSP, err := proto.Marshal(&pmsp.SerializedIdentity{Mspid: "UnknownMSP", IdBytes: bytes.Repeat([]byte{'A'}, 3<<20)})
		require.NoError(t, err)
		obs := &longestLineObserver{}
		defer flogging.SetObserver(flogging.SetObserver(obs))
		err = idMapper.Put(gcommon.PKIidType("remote peer"), unknownMSP)
		require.Error(t, err)
		require.Contains(t, err.Error(), fmt.Sprintf("identity of %d bytes", len(unknownMSP)))
		require.Less(t, len(err.Error()), maxLine)
		require.Less(t, obs.longestLine(), maxLine)
	})

	t.Run("identities at and above the limit", func(t *testing.T) {
		// An unknown field changes the size of an identity and nothing else.
		sized := func(size int) []byte {
			field := protowire.AppendTag(bytes.Clone(selfIdentity), 99, protowire.BytesType)
			return protowire.AppendBytes(field, make([]byte, size-len(field)-protowire.SizeVarint(uint64(size))))
		}
		atLimit := sized(maxIdentityBytes)
		require.Len(t, atLimit, maxIdentityBytes)
		require.NoError(t, mcs.ValidateIdentity(atLimit))
		_, err := mcs.Expiration(atLimit)
		require.NoError(t, err)

		aboveLimit := sized(maxIdentityBytes + 1)
		require.Len(t, aboveLimit, maxIdentityBytes+1)
		message := []byte("message")
		signature, err := signer.Sign(message)
		require.NoError(t, err)
		require.NoError(t, mcs.Verify(atLimit, signature, message))
		require.NotNil(t, mcs.GetPKIidOfCert(atLimit))
		// Without its dependencies the service panics if it does more than check the size.
		bare := NewMCS(nil, nil, nil, nil, nil)
		require.Nil(t, bare.GetPKIidOfCert(aboveLimit))
		_, expirationErr := bare.Expiration(aboveLimit)
		for _, err := range []error{
			expirationErr,
			bare.ValidateIdentity(aboveLimit),
			bare.Verify(aboveLimit, signature, message),
			bare.VerifyByChannel(gcommon.ChannelID("channel"), aboveLimit, signature, message),
		} {
			require.ErrorContains(t, err, "identity of 65537 bytes exceeds the limit of 65536 bytes")
		}
	})

	t.Run("bytes that are not an identity", func(t *testing.T) {
		// Pulled identity messages carry certificates that are not validated yet.
		obs := &longestLineObserver{}
		defer flogging.SetObserver(flogging.SetObserver(obs))
		require.Nil(t, mcs.GetPKIidOfCert(bytes.Repeat([]byte{0xff}, 3<<20)))
		require.Less(t, obs.longestLine(), maxLine)
	})
}
