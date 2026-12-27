/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package plugindispatcher_test

import (
	"fmt"
	"testing"

	"github.com/hyperledger/fabric-lib-go/bccsp/sw"
	"github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/common/semaphore"
	tmocks "github.com/hyperledger/fabric/core/committer/txvalidator/mocks"
	txvalidatorv20 "github.com/hyperledger/fabric/core/committer/txvalidator/v20"
	"github.com/hyperledger/fabric/core/committer/txvalidator/v20/plugindispatcher"
	mocktxvalidator "github.com/hyperledger/fabric/core/mocks/txvalidator"
	"github.com/hyperledger/fabric/internal/pkg/txflags"
	mspmgmt "github.com/hyperledger/fabric/msp/mgmt"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/require"
)

func TestPendingInvalidTxSignalsReleasedOnNextBlock(t *testing.T) {
	cryptoProvider, err := sw.NewDefaultSecurityLevelWithKeystore(sw.NewDummyKeyStore())
	require.NoError(t, err)
	pv := plugindispatcher.NewPluginValidator(nil, nil, nil, nil, nil, nil)
	v := &txvalidatorv20.TxValidator{
		ChannelID:        "mychannel",
		Semaphore:        semaphore.New(10),
		ChannelResources: &mocktxvalidator.Support{ACVal: &tmocks.ApplicationCapabilities{}},
		Dispatcher:       plugindispatcher.New("mychannel", nil, nil, nil, pv),
		CryptoProvider:   cryptoProvider,
	}

	// signed by an identity no MSP of the named channel knows; rejected at the creator signature check
	foreignTx := func(channel string) []byte {
		chdr := protoutil.MakeChannelHeader(common.HeaderType_ENDORSER_TRANSACTION, 0, channel, 0)
		shdr := &common.SignatureHeader{Creator: []byte("creator"), Nonce: []byte("nonce")}
		payload := &common.Payload{Header: protoutil.MakePayloadHeader(chdr, shdr)}
		return protoutil.MarshalOrPanic(&common.Envelope{Payload: protoutil.MarshalOrPanic(payload), Signature: []byte("signature")})
	}
	requireAllFlags := func(block *common.Block, code peer.TxValidationCode) {
		txsFilter := txflags.ValidationFlags(block.GetMetadata().GetMetadata()[common.BlockMetadataIndex_TRANSACTIONS_FILTER])
		for i := range txsFilter {
			require.Equal(t, code, txsFilter.Flag(i))
		}
	}

	const foreignChannels = 100
	mspManagers := len(mspmgmt.GetDeserializers())
	block1 := protoutil.NewBlock(1, nil)
	for i := range foreignChannels {
		block1.Data.Data = append(block1.Data.Data, foreignTx(fmt.Sprintf("foreign-%d", i)))
	}
	require.NoError(t, v.Validate(block1))
	requireAllFlags(block1, peer.TxValidationCode_BAD_CREATOR_SIGNATURE)
	require.Equal(t, foreignChannels+1, plugindispatcher.PendingInvalidTxChannels(pv))

	// a block without invalid transactions releases the signals of the previous one
	require.NoError(t, v.Validate(protoutil.NewBlock(2, nil)))
	require.Zero(t, plugindispatcher.PendingInvalidTxChannels(pv))

	block3 := protoutil.NewBlock(3, nil)
	block3.Data.Data = [][]byte{foreignTx("mychannel")}
	require.NoError(t, v.Validate(block3))
	requireAllFlags(block3, peer.TxValidationCode_BAD_CREATOR_SIGNATURE)
	require.Equal(t, 1, plugindispatcher.PendingInvalidTxChannels(pv))
	// the signature check must not register an MSP manager per channel name it is shown
	mspManagersAfter := len(mspmgmt.GetDeserializers())
	require.Equal(t, mspManagers, mspManagersAfter)
}
