/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package peer

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/hyperledger/fabric-lib-go/common/metrics/disabled"
	"github.com/hyperledger/fabric-protos-go-apiv2/common"
	"github.com/hyperledger/fabric-protos-go-apiv2/orderer"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/common/deliver"
	commonledger "github.com/hyperledger/fabric/common/ledger"
	"github.com/hyperledger/fabric/common/ledger/blockledger"
	"github.com/hyperledger/fabric/common/policies"
	"github.com/hyperledger/fabric/common/util"
	"github.com/hyperledger/fabric/core/ledger"
	"github.com/hyperledger/fabric/core/ledger/confighistory/confighistorytest"
	"github.com/hyperledger/fabric/core/ledger/kvledger/txmgmt/rwsetutil"
	fake "github.com/hyperledger/fabric/core/peer/mock"
	"github.com/hyperledger/fabric/msp"
	"github.com/hyperledger/fabric/msp/mgmt"
	"github.com/hyperledger/fabric/protoutil"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
	peer2 "google.golang.org/grpc/peer"
	"google.golang.org/protobuf/proto"
)

// defaultPolicyCheckerProvider policy checker provider used by default,
// generates policy checker which always accepts regardless of arguments
// passed in
var defaultPolicyCheckerProvider = func(_ string) deliver.PolicyCheckerFunc {
	return func(_ *common.Envelope, _ string) error {
		return nil
	}
}

//go:generate counterfeiter -o mock/peer_ledger.go -fake-name PeerLedger . peerLedger

type peerLedger interface {
	ledger.PeerLedger
}

//go:generate counterfeiter -o mock/identity_deserializer_manager.go -fake-name IdentityDeserializerManager . identityDeserializerManager

type identityDeserializerManager interface {
	IdentityDeserializerManager
}

//go:generate counterfeiter -o mock/collection_policy_checker.go -fake-name CollectionPolicyChecker . collectionPolicyChecker

type collectionPolicyChecker interface {
	CollectionPolicyChecker
}

// mockIterator mock structure implementing
// the blockledger.Iterator interface
type mockIterator struct {
	mock.Mock
}

func (m *mockIterator) Next() (*common.Block, common.Status) {
	args := m.Called()
	return args.Get(0).(*common.Block), args.Get(1).(common.Status)
}

func (m *mockIterator) ReadyChan() <-chan struct{} {
	panic("implement me")
}

func (m *mockIterator) Close() {
}

// mockReader mock structure implementing
// the blockledger.Reader interface
type mockReader struct {
	mock.Mock
}

func (m *mockReader) Iterator(startType *orderer.SeekPosition) (blockledger.Iterator, uint64) {
	args := m.Called(startType)
	return args.Get(0).(blockledger.Iterator), args.Get(1).(uint64)
}

func (m *mockReader) Height() uint64 {
	args := m.Called()
	return args.Get(0).(uint64)
}

func (m *mockReader) RetrieveBlockByNumber(blockNum uint64) (*common.Block, error) {
	args := m.Called()
	return args.Get(0).(*common.Block), args.Error(1)
}

// mockChainSupport
type mockChainSupport struct {
	mock.Mock
}

func (m *mockChainSupport) Sequence() uint64 {
	return m.Called().Get(0).(uint64)
}

func (m *mockChainSupport) Ledger() ledger.PeerLedger {
	return m.Called().Get(0).(ledger.PeerLedger)
}

func (m *mockChainSupport) PolicyManager() policies.Manager {
	panic("implement me")
}

func (m *mockChainSupport) Reader() blockledger.Reader {
	return m.Called().Get(0).(blockledger.Reader)
}

func (*mockChainSupport) Errored() <-chan struct{} {
	return make(chan struct{})
}

// mockChainManager mock implementation of the ChainManager interface
type mockChainManager struct {
	mock.Mock
}

func (m *mockChainManager) GetChain(channelID string) deliver.Chain {
	args := m.Called(channelID)
	return args.Get(0).(deliver.Chain)
}

// mockDeliverServer mock implementation of the Deliver_DeliverServer
type mockDeliverServer struct {
	mock.Mock
}

func (m *mockDeliverServer) Context() context.Context {
	return m.Called().Get(0).(context.Context)
}

func (m *mockDeliverServer) Recv() (*common.Envelope, error) {
	args := m.Called()
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*common.Envelope), args.Error(1)
}

func (m *mockDeliverServer) Send(response *peer.DeliverResponse) error {
	args := m.Called(response)
	return args.Error(0)
}

func (*mockDeliverServer) RecvMsg(m any) error {
	panic("implement me")
}

func (*mockDeliverServer) SendHeader(metadata.MD) error {
	panic("implement me")
}

func (*mockDeliverServer) SendMsg(m any) error {
	panic("implement me")
}

func (*mockDeliverServer) SetHeader(metadata.MD) error {
	panic("implement me")
}

func (*mockDeliverServer) SetTrailer(metadata.MD) {
	panic("implement me")
}

type testConfig struct {
	channelID     string
	eventName     string
	chaincodeName string
	txID          string
	payload       *common.Payload
	*require.Assertions
}

type testCase struct {
	name    string
	prepare func(wg *sync.WaitGroup) (deliver.ChainManager, peer.Deliver_DeliverServer)
}

func TestFilteredBlockResponseSenderIsFiltered(t *testing.T) {
	var fbrs any = &filteredBlockResponseSender{}
	filtered, ok := fbrs.(deliver.Filtered)
	require.True(t, ok, "should be filtered")
	require.True(t, filtered.IsFiltered(), "should return true from IsFiltered")
}

func TestEventsServer_DeliverFiltered(t *testing.T) {
	tests := []testCase{
		{
			name: "Testing deliver of the filtered block events",
			prepare: func(config testConfig) func(wg *sync.WaitGroup) (deliver.ChainManager, peer.Deliver_DeliverServer) {
				return func(wg *sync.WaitGroup) (deliver.ChainManager, peer.Deliver_DeliverServer) {
					wg.Add(2)
					p := &peer2.Peer{}
					chaincodeActionPayload, err := createChaincodeAction(config.chaincodeName, config.eventName, config.txID)
					config.NoError(err)

					chainManager := createDefaultSupportMamangerMock(config, chaincodeActionPayload, nil)
					// setup mock deliver server
					deliverServer := &mockDeliverServer{}
					deliverServer.On("Context").Return(peer2.NewContext(context.TODO(), p))

					deliverServer.On("Recv").Return(&common.Envelope{
						Payload: protoutil.MarshalOrPanic(config.payload),
					}, nil).Run(func(_ mock.Arguments) {
						// once we are getting new message we need to mock
						// Recv call to get io.EOF to stop the looping for
						// next message and we can assert for the DeliverResponse
						// value we are getting from the deliver server
						deliverServer.Mock = mock.Mock{}
						deliverServer.On("Context").Return(peer2.NewContext(context.TODO(), p))
						deliverServer.On("Recv").Return(&common.Envelope{}, io.EOF)
						deliverServer.On("Send", mock.Anything).Run(func(args mock.Arguments) {
							defer wg.Done()
							response := args.Get(0).(*peer.DeliverResponse)
							switch response.GetType().(type) {
							case *peer.DeliverResponse_Status:
								config.Equal(common.Status_SUCCESS, response.GetStatus())
							case *peer.DeliverResponse_FilteredBlock:
								block := response.GetFilteredBlock()
								config.Equal(uint64(0), block.GetNumber())
								config.Equal(config.channelID, block.GetChannelId())
								config.Len(block.GetFilteredTransactions(), 1)
								tx := block.GetFilteredTransactions()[0]
								config.Equal(config.txID, tx.GetTxid())
								config.Equal(peer.TxValidationCode_VALID, tx.GetTxValidationCode())
								config.Equal(common.HeaderType_ENDORSER_TRANSACTION, tx.GetType())
								transactionActions := tx.GetTransactionActions()
								config.NotNil(transactionActions)
								chaincodeActions := transactionActions.GetChaincodeActions()
								config.Len(chaincodeActions, 1)
								config.Equal(config.eventName, chaincodeActions[0].GetChaincodeEvent().GetEventName())
								config.Equal(config.txID, chaincodeActions[0].GetChaincodeEvent().GetTxId())
								config.Equal(config.chaincodeName, chaincodeActions[0].GetChaincodeEvent().GetChaincodeId())
							default:
								config.FailNow("Unexpected response type")
							}
						}).Return(nil)
					})

					return chainManager, deliverServer
				}
			}(testConfig{
				channelID:     "testChannelID",
				eventName:     "testEvent",
				chaincodeName: "mycc",
				txID:          "testID",
				payload: &common.Payload{
					Header: &common.Header{
						ChannelHeader: protoutil.MarshalOrPanic(&common.ChannelHeader{
							ChannelId: "testChannelID",
							Timestamp: util.CreateUtcTimestamp(),
						}),
						SignatureHeader: protoutil.MarshalOrPanic(&common.SignatureHeader{}),
					},
					Data: protoutil.MarshalOrPanic(&orderer.SeekInfo{
						Start:    &orderer.SeekPosition{Type: &orderer.SeekPosition_Specified{Specified: &orderer.SeekSpecified{Number: 0}}},
						Stop:     &orderer.SeekPosition{Type: &orderer.SeekPosition_Newest{Newest: &orderer.SeekNewest{}}},
						Behavior: orderer.SeekInfo_BLOCK_UNTIL_READY,
					}),
				},
				Assertions: require.New(t),
			}),
		},
		{
			name: "Testing deliver of the filtered block events with nil chaincode action payload",
			prepare: func(config testConfig) func(wg *sync.WaitGroup) (deliver.ChainManager, peer.Deliver_DeliverServer) {
				return func(wg *sync.WaitGroup) (deliver.ChainManager, peer.Deliver_DeliverServer) {
					wg.Add(2)
					p := &peer2.Peer{}
					chainManager := createDefaultSupportMamangerMock(config, nil, nil)

					// setup mock deliver server
					deliverServer := &mockDeliverServer{}
					deliverServer.On("Context").Return(peer2.NewContext(context.TODO(), p))

					deliverServer.On("Recv").Return(&common.Envelope{
						Payload: protoutil.MarshalOrPanic(config.payload),
					}, nil).Run(func(_ mock.Arguments) {
						// once we are getting new message we need to mock
						// Recv call to get io.EOF to stop the looping for
						// next message and we can assert for the DeliverResponse
						// value we are getting from the deliver server
						deliverServer.Mock = mock.Mock{}
						deliverServer.On("Context").Return(peer2.NewContext(context.TODO(), p))
						deliverServer.On("Recv").Return(&common.Envelope{}, io.EOF)
						deliverServer.On("Send", mock.Anything).Run(func(args mock.Arguments) {
							defer wg.Done()
							response := args.Get(0).(*peer.DeliverResponse)
							switch response.GetType().(type) {
							case *peer.DeliverResponse_Status:
								config.Equal(common.Status_SUCCESS, response.GetStatus())
							case *peer.DeliverResponse_FilteredBlock:
								block := response.GetFilteredBlock()
								config.Equal(uint64(0), block.GetNumber())
								config.Equal(config.channelID, block.GetChannelId())
								config.Len(block.GetFilteredTransactions(), 1)
								tx := block.GetFilteredTransactions()[0]
								config.Equal(config.txID, tx.GetTxid())
								config.Equal(peer.TxValidationCode_VALID, tx.GetTxValidationCode())
								config.Equal(common.HeaderType_ENDORSER_TRANSACTION, tx.GetType())
								transactionActions := tx.GetTransactionActions()
								config.NotNil(transactionActions)
								chaincodeActions := transactionActions.GetChaincodeActions()
								// we're expecting to get zero chaincode action,
								// since provided nil payload
								config.Empty(chaincodeActions)
							default:
								config.FailNow("Unexpected response type")
							}
						}).Return(nil)
					})

					return chainManager, deliverServer
				}
			}(testConfig{
				channelID:     "testChannelID",
				eventName:     "testEvent",
				chaincodeName: "mycc",
				txID:          "testID",
				payload: &common.Payload{
					Header: &common.Header{
						ChannelHeader: protoutil.MarshalOrPanic(&common.ChannelHeader{
							ChannelId: "testChannelID",
							Timestamp: util.CreateUtcTimestamp(),
						}),
						SignatureHeader: protoutil.MarshalOrPanic(&common.SignatureHeader{}),
					},
					Data: protoutil.MarshalOrPanic(&orderer.SeekInfo{
						Start:    &orderer.SeekPosition{Type: &orderer.SeekPosition_Specified{Specified: &orderer.SeekSpecified{Number: 0}}},
						Stop:     &orderer.SeekPosition{Type: &orderer.SeekPosition_Newest{Newest: &orderer.SeekNewest{}}},
						Behavior: orderer.SeekInfo_BLOCK_UNTIL_READY,
					}),
				},
				Assertions: require.New(t),
			}),
		},
		{
			name: "Testing deliver of the filtered block events with nil payload header",
			prepare: func(config testConfig) func(wg *sync.WaitGroup) (deliver.ChainManager, peer.Deliver_DeliverServer) {
				return func(wg *sync.WaitGroup) (deliver.ChainManager, peer.Deliver_DeliverServer) {
					wg.Add(1)
					p := &peer2.Peer{}
					chainManager := createDefaultSupportMamangerMock(config, nil, nil)

					// setup mock deliver server
					deliverServer := &mockDeliverServer{}
					deliverServer.On("Context").Return(peer2.NewContext(context.TODO(), p))

					deliverServer.On("Recv").Return(&common.Envelope{
						Payload: protoutil.MarshalOrPanic(config.payload),
					}, nil).Run(func(_ mock.Arguments) {
						// once we are getting new message we need to mock
						// Recv call to get io.EOF to stop the looping for
						// next message and we can assert for the DeliverResponse
						// value we are getting from the deliver server
						deliverServer.Mock = mock.Mock{}
						deliverServer.On("Context").Return(peer2.NewContext(context.TODO(), p))
						deliverServer.On("Recv").Return(&common.Envelope{}, io.EOF)
						deliverServer.On("Send", mock.Anything).Run(func(args mock.Arguments) {
							defer wg.Done()
							response := args.Get(0).(*peer.DeliverResponse)
							switch response.GetType().(type) {
							case *peer.DeliverResponse_Status:
								config.Equal(common.Status_BAD_REQUEST, response.GetStatus())
							case *peer.DeliverResponse_FilteredBlock:
								config.FailNow("Unexpected response type")
							default:
								config.FailNow("Unexpected response type")
							}
						}).Return(nil)
					})

					return chainManager, deliverServer
				}
			}(testConfig{
				channelID:     "testChannelID",
				eventName:     "testEvent",
				chaincodeName: "mycc",
				txID:          "testID",
				payload: &common.Payload{
					Header: nil,
					Data: protoutil.MarshalOrPanic(&orderer.SeekInfo{
						Start:    &orderer.SeekPosition{Type: &orderer.SeekPosition_Specified{Specified: &orderer.SeekSpecified{Number: 0}}},
						Stop:     &orderer.SeekPosition{Type: &orderer.SeekPosition_Newest{Newest: &orderer.SeekNewest{}}},
						Behavior: orderer.SeekInfo_BLOCK_UNTIL_READY,
					}),
				},
				Assertions: require.New(t),
			}),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			wg := &sync.WaitGroup{}
			chainManager, deliverServer := test.prepare(wg)

			metrics := deliver.NewMetrics(&disabled.Provider{})
			server := &DeliverServer{
				DeliverHandler:        deliver.NewHandler(chainManager, time.Second, false, metrics, false),
				PolicyCheckerProvider: defaultPolicyCheckerProvider,
			}

			err := server.DeliverFiltered(deliverServer)
			wg.Wait()
			// no error expected
			require.NoError(t, err)
		})
	}
}

func TestEventsServer_DeliverWithPrivateData(t *testing.T) {
	fakeDeserializerMgr := &fake.IdentityDeserializerManager{}
	fakeDeserializerMgr.DeserializerReturns(nil, nil)
	fakeCollPolicyChecker := &fake.CollectionPolicyChecker{}
	fakeCollPolicyChecker.CheckCollectionPolicyReturns(true, nil)
	tests := []testCase{
		{
			name: "Testing deliver block with private data events",
			prepare: func(config testConfig) func(wg *sync.WaitGroup) (deliver.ChainManager, peer.Deliver_DeliverServer) {
				return func(wg *sync.WaitGroup) (deliver.ChainManager, peer.Deliver_DeliverServer) {
					wg.Add(2)
					p := &peer2.Peer{}
					chaincodeActionPayload, err := createChaincodeAction(config.chaincodeName, config.eventName, config.txID)
					config.NoError(err)

					pvtData := []*ledger.TxPvtData{
						produceSamplePvtdataOrPanic(0, []string{"ns-0:coll-0", "ns-2:coll-20", "ns-2:coll-21"}),
					}
					chainManager := createDefaultSupportMamangerMock(config, chaincodeActionPayload, pvtData)

					deliverServer := &mockDeliverServer{}
					deliverServer.On("Context").Return(peer2.NewContext(context.TODO(), p))
					deliverServer.On("Recv").Return(&common.Envelope{
						Payload: protoutil.MarshalOrPanic(config.payload),
					}, nil).Run(func(_ mock.Arguments) {
						// mock Recv calls to get io.EOF to stop the looping for next message
						deliverServer.Mock = mock.Mock{}
						deliverServer.On("Context").Return(peer2.NewContext(context.TODO(), p))
						deliverServer.On("Recv").Return(&common.Envelope{}, io.EOF)
						deliverServer.On("Send", mock.Anything).Run(func(args mock.Arguments) {
							defer wg.Done()
							response := args.Get(0).(*peer.DeliverResponse)
							switch response.GetType().(type) {
							case *peer.DeliverResponse_Status:
								config.Equal(common.Status_SUCCESS, response.GetStatus())
							case *peer.DeliverResponse_BlockAndPrivateData:
								blockAndPvtData := response.GetBlockAndPrivateData()
								block := blockAndPvtData.GetBlock()
								config.Equal(uint64(0), block.GetHeader().GetNumber())
								config.Len(blockAndPvtData.GetPrivateDataMap(), 1)
								config.NotNil(blockAndPvtData.GetPrivateDataMap()[uint64(0)])
								txPvtRwset := blockAndPvtData.GetPrivateDataMap()[uint64(0)]
								// expect to have 2 NsPvtRwset (i.e., 2 namespaces)
								config.Len(txPvtRwset.GetNsPvtRwset(), 2)
								// check namespace because the index may be out of order
								for _, nsPvtRwset := range txPvtRwset.GetNsPvtRwset() {
									switch nsPvtRwset.GetNamespace() {
									case "ns-0":
										config.Len(nsPvtRwset.GetCollectionPvtRwset(), 1)
										config.Equal("coll-0", nsPvtRwset.GetCollectionPvtRwset()[0].GetCollectionName())
									case "ns-2":
										config.Len(nsPvtRwset.GetCollectionPvtRwset(), 2)
										config.Equal("coll-20", nsPvtRwset.GetCollectionPvtRwset()[0].GetCollectionName())
										config.Equal("coll-21", nsPvtRwset.GetCollectionPvtRwset()[1].GetCollectionName())
									default:
										config.FailNow("Wrong namespace " + nsPvtRwset.GetNamespace())
									}
								}
							default:
								config.FailNow("Unexpected response type")
							}
						}).Return(nil)
					})

					return chainManager, deliverServer
				}
			}(testConfig{
				channelID:     "testChannelID",
				eventName:     "testEvent",
				chaincodeName: "mycc",
				txID:          "testID",
				payload: &common.Payload{
					Header: &common.Header{
						ChannelHeader: protoutil.MarshalOrPanic(&common.ChannelHeader{
							ChannelId: "testChannelID",
							Timestamp: util.CreateUtcTimestamp(),
						}),
						SignatureHeader: protoutil.MarshalOrPanic(&common.SignatureHeader{}),
					},
					Data: protoutil.MarshalOrPanic(&orderer.SeekInfo{
						Start:    &orderer.SeekPosition{Type: &orderer.SeekPosition_Specified{Specified: &orderer.SeekSpecified{Number: 0}}},
						Stop:     &orderer.SeekPosition{Type: &orderer.SeekPosition_Newest{Newest: &orderer.SeekNewest{}}},
						Behavior: orderer.SeekInfo_BLOCK_UNTIL_READY,
					}),
				},
				Assertions: require.New(t),
			}),
		},
		{
			name: "Testing deliver of block with private data events with nil header",
			prepare: func(config testConfig) func(wg *sync.WaitGroup) (deliver.ChainManager, peer.Deliver_DeliverServer) {
				return func(wg *sync.WaitGroup) (deliver.ChainManager, peer.Deliver_DeliverServer) {
					wg.Add(1)
					p := &peer2.Peer{}
					chainManager := createDefaultSupportMamangerMock(config, nil, nil)

					deliverServer := &mockDeliverServer{}
					deliverServer.On("Context").Return(peer2.NewContext(context.TODO(), p))
					deliverServer.On("Recv").Return(&common.Envelope{
						Payload: protoutil.MarshalOrPanic(config.payload),
					}, nil).Run(func(_ mock.Arguments) {
						// mock Recv calls to get io.EOF to stop the looping for next message
						deliverServer.Mock = mock.Mock{}
						deliverServer.On("Context").Return(peer2.NewContext(context.TODO(), p))
						deliverServer.On("Recv").Return(&common.Envelope{}, io.EOF)
						deliverServer.On("Send", mock.Anything).Run(func(args mock.Arguments) {
							defer wg.Done()
							response := args.Get(0).(*peer.DeliverResponse)
							switch response.GetType().(type) {
							case *peer.DeliverResponse_Status:
								config.Equal(common.Status_BAD_REQUEST, response.GetStatus())
							case *peer.DeliverResponse_BlockAndPrivateData:
								config.FailNow("Unexpected response type")
							default:
								config.FailNow("Unexpected response type")
							}
						}).Return(nil)
					})

					return chainManager, deliverServer
				}
			}(testConfig{
				channelID:     "testChannelID",
				eventName:     "testEvent",
				chaincodeName: "mycc",
				txID:          "testID",
				payload: &common.Payload{
					Header: nil,
					Data: protoutil.MarshalOrPanic(&orderer.SeekInfo{
						Start:    &orderer.SeekPosition{Type: &orderer.SeekPosition_Specified{Specified: &orderer.SeekSpecified{Number: 0}}},
						Stop:     &orderer.SeekPosition{Type: &orderer.SeekPosition_Newest{Newest: &orderer.SeekNewest{}}},
						Behavior: orderer.SeekInfo_BLOCK_UNTIL_READY,
					}),
				},
				Assertions: require.New(t),
			}),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			wg := &sync.WaitGroup{}
			chainManager, deliverServer := test.prepare(wg)

			metrics := deliver.NewMetrics(&disabled.Provider{})
			handler := deliver.NewHandler(chainManager, time.Second, false, metrics, false)
			server := &DeliverServer{
				DeliverHandler:          handler,
				PolicyCheckerProvider:   defaultPolicyCheckerProvider,
				CollectionPolicyChecker: fakeCollPolicyChecker,
				IdentityDeserializerMgr: fakeDeserializerMgr,
			}

			err := server.DeliverWithPrivateData(deliverServer)
			wg.Wait()
			// no error expected
			require.NoError(t, err)
		})
	}
}

func createDefaultSupportMamangerMock(config testConfig, chaincodeActionPayload *peer.ChaincodeActionPayload, pvtData []*ledger.TxPvtData) *mockChainManager {
	chainManager := &mockChainManager{}
	iter := &mockIterator{}
	reader := &mockReader{}
	chain := &mockChainSupport{}
	ldgr := &fake.PeerLedger{}

	payload, err := createEndorsement(config.channelID, config.txID, chaincodeActionPayload)
	config.NoError(err)

	payloadBytes, err := proto.Marshal(payload)
	config.NoError(err)

	block, err := createTestBlock([]*common.Envelope{{
		Payload:   payloadBytes,
		Signature: []byte{},
	}})
	config.NoError(err)

	iter.On("Next").Return(block, common.Status_SUCCESS)
	reader.On("Iterator", mock.Anything).Return(iter, uint64(1))
	reader.On("Height").Return(uint64(1))
	chain.On("Sequence").Return(uint64(0))
	chain.On("Reader").Return(reader)
	chain.On("Ledger").Return(ldgr)
	chainManager.On("GetChain", config.channelID).Return(chain, true)

	ldgr.GetPvtDataByNumReturns(pvtData, nil)

	return chainManager
}

func createEndorsement(channelID string, txID string, chaincodeActionPayload *peer.ChaincodeActionPayload) (*common.Payload, error) {
	var chActionBytes []byte
	var err error
	if chaincodeActionPayload != nil {
		chActionBytes, err = proto.Marshal(chaincodeActionPayload)
		if err != nil {
			return nil, err
		}
	}

	// the transaction
	txBytes, err := proto.Marshal(&peer.Transaction{
		Actions: []*peer.TransactionAction{
			{
				Payload: chActionBytes,
			},
		},
	})
	if err != nil {
		return nil, err
	}
	// channel header
	chdrBytes, err := proto.Marshal(&common.ChannelHeader{
		ChannelId: channelID,
		TxId:      txID,
		Type:      int32(common.HeaderType_ENDORSER_TRANSACTION),
	})
	if err != nil {
		return nil, err
	}

	// the payload
	payload := &common.Payload{
		Header: &common.Header{
			ChannelHeader: chdrBytes,
		},
		Data: txBytes,
	}
	return payload, nil
}

func createChaincodeAction(chaincodeName string, eventName string, txID string) (*peer.ChaincodeActionPayload, error) {
	// chaincode events
	eventsBytes, err := proto.Marshal(&peer.ChaincodeEvent{
		ChaincodeId: chaincodeName,
		EventName:   eventName,
		TxId:        txID,
	})
	if err != nil {
		return nil, err
	}

	// chaincode action
	actionBytes, err := proto.Marshal(&peer.ChaincodeAction{
		ChaincodeId: &peer.ChaincodeID{
			Name: chaincodeName,
		},
		Events: eventsBytes,
	})
	if err != nil {
		return nil, err
	}

	// proposal response
	proposalResBytes, err := proto.Marshal(&peer.ProposalResponsePayload{
		Extension: actionBytes,
	})
	if err != nil {
		return nil, err
	}

	// chaincode action
	chaincodeActionPayload := &peer.ChaincodeActionPayload{
		Action: &peer.ChaincodeEndorsedAction{
			ProposalResponsePayload: proposalResBytes,
			Endorsements:            []*peer.Endorsement{},
		},
	}
	return chaincodeActionPayload, err
}

func createTestBlock(data []*common.Envelope) (*common.Block, error) {
	// block
	block := &common.Block{
		Header: &common.BlockHeader{
			Number:   0,
			DataHash: []byte{},
		},
		Data:     &common.BlockData{},
		Metadata: &common.BlockMetadata{},
	}
	for _, d := range data {
		envBytes, err := proto.Marshal(d)
		if err != nil {
			return nil, err
		}

		block.Data.Data = append(block.Data.Data, envBytes)
	}
	// making up metadata
	block.Metadata.Metadata = make([][]byte, 4)
	block.Metadata.Metadata[common.BlockMetadataIndex_TRANSACTIONS_FILTER] = make([]byte, len(data))
	return block, nil
}

func produceSamplePvtdataOrPanic(txNum uint64, nsColls []string) *ledger.TxPvtData {
	builder := rwsetutil.NewRWSetBuilder()
	for _, nsColl := range nsColls {
		nsCollSplit := strings.Split(nsColl, ":")
		ns := nsCollSplit[0]
		coll := nsCollSplit[1]
		builder.AddToPvtAndHashedWriteSet(ns, coll, fmt.Sprintf("key-%s-%s", ns, coll), fmt.Appendf(nil, "value-%s-%s", ns, coll))
	}
	simRes, err := builder.GetTxSimulationResults()
	if err != nil {
		panic(err)
	}
	return &ledger.TxPvtData{SeqInBlock: txNum, WriteSet: simRes.PvtSimulationResults}
}

// recover() only works when called directly by the deferred function; a
// recover nested in a synchronously-invoked closure returns nil and the panic
// kills the process, since the gRPC server has no recovery interceptor.
func TestDumpStacktraceOnPanicRecovers(t *testing.T) {
	// The recovered panic logs a critical stack trace; discard it to keep
	// the test output readable.
	restore := flogging.SetWriter(io.Discard)
	defer flogging.SetWriter(restore)

	require.NotPanics(t, func() {
		defer dumpStacktraceOnPanic()
		panic("simulated deliver handler panic")
	})
}

// A panic on the handler goroutine (e.g. from policy evaluation) must be
// recovered by the deferred dumpStacktraceOnPanic instead of crashing the
// peer process.
func TestDeliverFilteredRecoversPanickingPolicyChecker(t *testing.T) {
	restore := flogging.SetWriter(io.Discard)
	defer flogging.SetWriter(restore)

	chain := &mockChainSupport{}
	chain.On("Sequence").Return(uint64(0))
	chainManager := &mockChainManager{}
	chainManager.On("GetChain", "testChannelID").Return(chain, true)

	deliverServer := &mockDeliverServer{}
	deliverServer.On("Context").Return(peer2.NewContext(context.TODO(), &peer2.Peer{}))
	deliverServer.On("Recv").Return(&common.Envelope{
		Payload: protoutil.MarshalOrPanic(&common.Payload{
			Header: &common.Header{
				ChannelHeader: protoutil.MarshalOrPanic(&common.ChannelHeader{
					ChannelId: "testChannelID",
					Timestamp: util.CreateUtcTimestamp(),
				}),
				SignatureHeader: protoutil.MarshalOrPanic(&common.SignatureHeader{}),
			},
			Data: protoutil.MarshalOrPanic(&orderer.SeekInfo{
				Start:    &orderer.SeekPosition{Type: &orderer.SeekPosition_Specified{Specified: &orderer.SeekSpecified{Number: 0}}},
				Stop:     &orderer.SeekPosition{Type: &orderer.SeekPosition_Newest{Newest: &orderer.SeekNewest{}}},
				Behavior: orderer.SeekInfo_BLOCK_UNTIL_READY,
			}),
		}),
	}, nil)

	panickingPolicyChecker := func(_ string) deliver.PolicyCheckerFunc {
		return func(_ *common.Envelope, _ string) error {
			panic("policy evaluation panic")
		}
	}

	server := &DeliverServer{
		DeliverHandler: deliver.NewHandler(chainManager, time.Second, false,
			deliver.NewMetrics(&disabled.Provider{}), false),
		PolicyCheckerProvider: panickingPolicyChecker,
	}

	require.NotPanics(t, func() {
		_ = server.DeliverFiltered(deliverServer)
	})
}

// newPvtDataChainManager serves one block at height 5 whose private data covers nsColls,
// with collection config history read from configHistory.
func newPvtDataChainManager(t *testing.T, channelID string, configHistory ledger.ConfigHistoryRetriever, nsColls []string) *mockChainManager {
	payload, err := createEndorsement(channelID, "testID", nil)
	require.NoError(t, err)
	block, err := createTestBlock([]*common.Envelope{{Payload: protoutil.MarshalOrPanic(payload)}})
	require.NoError(t, err)
	block.Header.Number = 5

	iter := &mockIterator{}
	iter.On("Next").Return(block, common.Status_SUCCESS)
	reader := &mockReader{}
	reader.On("Iterator", mock.Anything).Return(iter, uint64(5))
	reader.On("Height").Return(uint64(6))
	ldgr := &fake.PeerLedger{}
	ldgr.GetPvtDataByNumReturns([]*ledger.TxPvtData{produceSamplePvtdataOrPanic(0, nsColls)}, nil)
	ldgr.GetConfigHistoryRetrieverReturns(configHistory, nil)
	chain := &mockChainSupport{}
	chain.On("Sequence").Return(uint64(0))
	chain.On("Reader").Return(reader)
	chain.On("Ledger").Return(ldgr)
	chainManager := &mockChainManager{}
	chainManager.On("GetChain", channelID).Return(chain, true)
	return chainManager
}

func newSeekEnvelope(channelID string) *common.Envelope {
	return &common.Envelope{
		Payload: protoutil.MarshalOrPanic(&common.Payload{
			Header: &common.Header{
				ChannelHeader: protoutil.MarshalOrPanic(&common.ChannelHeader{
					ChannelId: channelID,
					Timestamp: util.CreateUtcTimestamp(),
				}),
				SignatureHeader: protoutil.MarshalOrPanic(&common.SignatureHeader{}),
			},
			Data: protoutil.MarshalOrPanic(&orderer.SeekInfo{
				Start:    &orderer.SeekPosition{Type: &orderer.SeekPosition_Specified{Specified: &orderer.SeekSpecified{Number: 5}}},
				Stop:     &orderer.SeekPosition{Type: &orderer.SeekPosition_Newest{Newest: &orderer.SeekNewest{}}},
				Behavior: orderer.SeekInfo_BLOCK_UNTIL_READY,
			}),
		}),
	}
}

// newRecordingDeliverServer replays one seek envelope, then EOF, and records every response sent.
func newRecordingDeliverServer(envelope *common.Envelope) (*mockDeliverServer, func() []*peer.DeliverResponse) {
	var lock sync.Mutex
	var sent []*peer.DeliverResponse
	deliverServer := &mockDeliverServer{}
	deliverServer.On("Context").Return(peer2.NewContext(context.TODO(), &peer2.Peer{}))
	deliverServer.On("Recv").Return(envelope, nil).Once()
	deliverServer.On("Recv").Return(nil, io.EOF)
	deliverServer.On("Send", mock.Anything).Run(func(args mock.Arguments) {
		lock.Lock()
		defer lock.Unlock()
		sent = append(sent, args.Get(0).(*peer.DeliverResponse))
	}).Return(nil)
	return deliverServer, func() []*peer.DeliverResponse {
		lock.Lock()
		defer lock.Unlock()
		return sent
	}
}

// Private data of a collection without a collection config below the block (no config for the
// chaincode at all, or none for that collection) is withheld; the block is still delivered.
func TestDeliverWithPrivateDataMissingCollectionConfig(t *testing.T) {
	restore := flogging.SetWriter(io.Discard)
	defer flogging.SetWriter(restore)

	configHistoryMgr, err := confighistorytest.NewMgr(t.TempDir(), commonledger.GoLevelDB)
	require.NoError(t, err)
	defer configHistoryMgr.Close()
	require.NoError(t, configHistoryMgr.Setup("testChannelID", "mycc", map[uint64][]*peer.StaticCollectionConfig{
		1: {{Name: "coll1", MemberOrgsPolicy: &peer.CollectionPolicyConfig{}}},
	}))

	chainManager := newPvtDataChainManager(t, "testChannelID", configHistoryMgr.GetRetriever("testChannelID"), []string{
		"mycc:coll1",                     // configured, readable by all
		"mycc:_implicit_org_Org1MSP",     // chaincode has config, collection has none
		"legacycc:_implicit_org_Org1MSP", // chaincode has no config at all
	})
	deserializerMgr := &fake.IdentityDeserializerManager{}
	deserializerMgr.DeserializerReturns(nil, nil)
	server := &DeliverServer{
		DeliverHandler:          deliver.NewHandler(chainManager, time.Second, false, deliver.NewMetrics(&disabled.Provider{}), false),
		PolicyCheckerProvider:   defaultPolicyCheckerProvider,
		IdentityDeserializerMgr: deserializerMgr,
	}

	deliverServer, sent := newRecordingDeliverServer(newSeekEnvelope("testChannelID"))
	require.NoError(t, server.DeliverWithPrivateData(deliverServer))

	responses := sent()
	require.Len(t, responses, 2)
	blockAndPvtData := responses[0].GetBlockAndPrivateData()
	require.NotNil(t, blockAndPvtData)
	require.Equal(t, uint64(5), blockAndPvtData.GetBlock().GetHeader().GetNumber())
	require.Len(t, blockAndPvtData.GetPrivateDataMap(), 1)
	nsRWSets := blockAndPvtData.GetPrivateDataMap()[0].GetNsPvtRwset()
	require.Len(t, nsRWSets, 1)
	require.Equal(t, "mycc", nsRWSets[0].GetNamespace())
	require.Len(t, nsRWSets[0].GetCollectionPvtRwset(), 1)
	require.Equal(t, "coll1", nsRWSets[0].GetCollectionPvtRwset()[0].GetCollectionName())
	require.Equal(t, common.Status_SUCCESS, responses[1].GetStatus())
}

// The server is shared by all streams: concurrent streams use the default collection policy checker
// and identity deserializer manager without writing them to the server (run with -race).
func TestDeliverWithPrivateDataConcurrentDefaults(t *testing.T) {
	restore := flogging.SetWriter(io.Discard)
	defer flogging.SetWriter(restore)

	// the default identity deserializer manager resolves the channel through the msp/mgmt registry
	const channelID = "concurrentDefaultsChannel"
	mgmt.XXXSetMSPManager(channelID, msp.NewMSPManager())

	configHistoryMgr, err := confighistorytest.NewMgr(t.TempDir(), commonledger.GoLevelDB)
	require.NoError(t, err)
	defer configHistoryMgr.Close()
	require.NoError(t, configHistoryMgr.Setup(channelID, "mycc", map[uint64][]*peer.StaticCollectionConfig{
		1: {{Name: "coll1", MemberOrgsPolicy: &peer.CollectionPolicyConfig{}}},
	}))
	chainManager := newPvtDataChainManager(t, channelID, configHistoryMgr.GetRetriever(channelID), []string{"mycc:coll1"})
	server := &DeliverServer{
		DeliverHandler:        deliver.NewHandler(chainManager, time.Second, false, deliver.NewMetrics(&disabled.Provider{}), false),
		PolicyCheckerProvider: defaultPolicyCheckerProvider,
	}

	const streams = 8
	errs := make(chan error, streams)
	responses := make(chan []*peer.DeliverResponse, streams)
	var wg sync.WaitGroup
	for range streams {
		wg.Go(func() {
			deliverServer, sent := newRecordingDeliverServer(newSeekEnvelope(channelID))
			errs <- server.DeliverWithPrivateData(deliverServer)
			responses <- sent()
		})
	}
	wg.Wait()
	close(errs)
	close(responses)

	for err := range errs {
		require.NoError(t, err)
	}
	for sent := range responses {
		require.Len(t, sent, 2)
		nsRWSets := sent[0].GetBlockAndPrivateData().GetPrivateDataMap()[0].GetNsPvtRwset()
		require.Len(t, nsRWSets, 1)
		require.Equal(t, "coll1", nsRWSets[0].GetCollectionPvtRwset()[0].GetCollectionName())
		require.Equal(t, common.Status_SUCCESS, sent[1].GetStatus())
	}
	require.Nil(t, server.CollectionPolicyChecker)
	require.Nil(t, server.IdentityDeserializerMgr)
}
