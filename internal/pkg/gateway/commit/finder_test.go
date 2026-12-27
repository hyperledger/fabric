/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package commit

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/core/ledger"
	"github.com/hyperledger/fabric/internal/pkg/gateway/ledger/mocks"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
)

func TestFinder(t *testing.T) {
	sendUntilDone := func(commitSend chan<- *ledger.CommitNotification, msg *ledger.CommitNotification) chan struct{} {
		done := make(chan struct{})

		go func() {
			for ; ; time.Sleep(10 * time.Millisecond) {
				select {
				case commitSend <- msg:
				case <-done:
					return
				}
			}
		}()

		return done
	}

	newMocks := func(code peer.TxValidationCode, blockNumber uint64, err error) (*mocks.Provider, *mocks.Ledger) {
		provider, ledger := newLedgerMocks()
		ledger.GetTxValidationCodeByTxIDReturns(code, blockNumber, err)

		return provider, ledger
	}

	t.Run("passes channel name to provider", func(t *testing.T) {
		provider, _ := newMocks(peer.TxValidationCode_MVCC_READ_CONFLICT, 101, nil)
		finder := NewFinder(provider, newTestNotifier(nil))

		finder.TransactionStatus(context.Background(), "CHANNEL", "TX_ID")

		require.Equal(t, 1, provider.LedgerCallCount())

		actual := provider.LedgerArgsForCall(0)
		require.Equal(t, "CHANNEL", actual)
	})

	t.Run("passes transaction ID to ledger", func(t *testing.T) {
		provider, ledger := newMocks(peer.TxValidationCode_MVCC_READ_CONFLICT, 101, nil)
		finder := NewFinder(provider, newTestNotifier(nil))

		finder.TransactionStatus(context.Background(), "CHANNEL", "TX_ID")

		require.Equal(t, 1, ledger.GetTxValidationCodeByTxIDCallCount())

		actual := ledger.GetTxValidationCodeByTxIDArgsForCall(0)
		require.Equal(t, "TX_ID", actual)
	})

	t.Run("returns previously committed transaction status", func(t *testing.T) {
		provider, _ := newMocks(peer.TxValidationCode_MVCC_READ_CONFLICT, 101, nil)
		finder := NewFinder(provider, newTestNotifier(nil))

		actual, err := finder.TransactionStatus(context.Background(), "CHANNEL", "TX_ID")
		require.NoError(t, err)

		expected := &Status{
			Code:          peer.TxValidationCode_MVCC_READ_CONFLICT,
			BlockNumber:   101,
			TransactionID: "TX_ID",
		}
		require.Equal(t, expected, actual)
	})

	t.Run("returns notified transaction status when no previous commit", func(t *testing.T) {
		provider, _ := newMocks(peer.TxValidationCode_MVCC_READ_CONFLICT, 101, nil)
		commitSend := make(chan *ledger.CommitNotification)
		finder := NewFinder(provider, newTestNotifier(commitSend))

		msg := &ledger.CommitNotification{
			BlockNumber: 101,
			TxsInfo: []*ledger.CommitNotificationTxInfo{
				{
					TxID:           "TX_ID",
					ValidationCode: peer.TxValidationCode_MVCC_READ_CONFLICT,
				},
			},
		}
		defer close(sendUntilDone(commitSend, msg))

		actual, err := finder.TransactionStatus(context.Background(), "CHANNEL", "TX_ID")
		require.NoError(t, err)

		expected := &Status{
			Code:          peer.TxValidationCode_MVCC_READ_CONFLICT,
			BlockNumber:   101,
			TransactionID: "TX_ID",
		}
		require.Equal(t, expected, actual)
	})

	t.Run("returns error from notifier", func(t *testing.T) {
		provider, ledger := newMocks(0, 0, errors.New("NOT_FOUND"))
		ledger.CommitNotificationsChannelReturns(nil, errors.New("MY_ERROR"))
		finder := NewFinder(provider, NewNotifier(provider))

		_, err := finder.TransactionStatus(context.Background(), "CHANNEL", "TX_ID")
		require.ErrorContains(t, err, "MY_ERROR")
	})

	t.Run("returns context error when context cancelled", func(t *testing.T) {
		provider, _ := newMocks(0, 0, errors.New("NOT_FOUND"))
		finder := NewFinder(provider, newTestNotifier(nil))

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := finder.TransactionStatus(ctx, "CHANNEL", "TX_ID")

		require.Equal(t, context.Canceled, err)
	})

	t.Run("returns error when notification supplier fails", func(t *testing.T) {
		provider, _ := newMocks(0, 0, errors.New("NOT_FOUND"))
		commitSend := make(chan *ledger.CommitNotification)
		close(commitSend)
		finder := NewFinder(provider, newTestNotifier(commitSend))

		_, err := finder.TransactionStatus(context.Background(), "CHANNEL", "TX_ID")

		require.ErrorContains(t, err, "unexpected close of commit notification channel")
	})
}

// listenerCount returns the number of status listeners registered on the notifier for channel CHANNEL.
func listenerCount(t *testing.T, notifier *Notifier) int {
	notifiers, err := notifier.notifiersForChannel("CHANNEL")
	require.NoError(t, err)
	notifiers.status.lock.Lock()
	defer notifiers.status.lock.Unlock()
	count := 0
	for _, listeners := range notifiers.status.listenersByTxID {
		count += len(listeners)
	}
	return count
}

// Every TransactionStatus call must leave no status listener behind, however it returns.
func TestFinderReleasesStatusListeners(t *testing.T) {
	t.Run("cancelled calls on a channel without new blocks", func(t *testing.T) {
		provider, ldgr := newLedgerMocks()
		ldgr.GetTxValidationCodeByTxIDReturns(0, 0, errors.New("NOT_FOUND"))
		ldgr.CommitNotificationsChannelReturns(make(chan *ledger.CommitNotification), nil)
		notifier := NewNotifier(provider)
		defer notifier.close()
		finder := NewFinder(provider, notifier)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		for i := range 1000 {
			_, err := finder.TransactionStatus(ctx, "CHANNEL", fmt.Sprintf("TX_ID_%d", i))
			require.ErrorIs(t, err, context.Canceled)
		}

		require.Zero(t, listenerCount(t, notifier))
	})

	t.Run("calls cancelled while waiting", func(t *testing.T) {
		provider, ldgr := newLedgerMocks()
		ldgr.GetTxValidationCodeByTxIDReturns(0, 0, errors.New("NOT_FOUND"))
		ldgr.CommitNotificationsChannelReturns(make(chan *ledger.CommitNotification), nil)
		notifier := NewNotifier(provider)
		defer notifier.close()
		finder := NewFinder(provider, notifier)

		ctx, cancel := context.WithCancel(context.Background())
		results := make(chan error, 50)
		for i := range 50 {
			go func() {
				_, err := finder.TransactionStatus(ctx, "CHANNEL", fmt.Sprintf("TX_ID_%d", i%5))
				results <- err
			}()
		}
		require.Eventually(t, func() bool { return listenerCount(t, notifier) == 50 }, time.Second, time.Millisecond)
		cancel()
		for range 50 {
			require.ErrorIs(t, <-results, context.Canceled)
		}

		require.Zero(t, listenerCount(t, notifier))
	})

	t.Run("previously committed transaction", func(t *testing.T) {
		provider, ldgr := newLedgerMocks()
		ldgr.GetTxValidationCodeByTxIDReturns(peer.TxValidationCode_VALID, 101, nil)
		ldgr.CommitNotificationsChannelReturns(make(chan *ledger.CommitNotification), nil)
		notifier := NewNotifier(provider)
		defer notifier.close()

		_, err := NewFinder(provider, notifier).TransactionStatus(context.Background(), "CHANNEL", "TX_ID")
		require.NoError(t, err)

		require.Zero(t, listenerCount(t, notifier))
	})

	t.Run("ledger lookup failure after registration", func(t *testing.T) {
		provider, ldgr := newLedgerMocks()
		ldgr.CommitNotificationsChannelReturns(make(chan *ledger.CommitNotification), nil)
		provider.LedgerReturnsOnCall(1, nil, errors.New("LEDGER_ERROR"))
		notifier := NewNotifier(provider)
		defer notifier.close()

		_, err := NewFinder(provider, notifier).TransactionStatus(context.Background(), "CHANNEL", "TX_ID")
		require.ErrorContains(t, err, "LEDGER_ERROR")

		require.Zero(t, listenerCount(t, notifier))
	})

	t.Run("transaction committed while waiting", func(t *testing.T) {
		provider, ldgr := newLedgerMocks()
		ldgr.GetTxValidationCodeByTxIDReturns(0, 0, errors.New("NOT_FOUND"))
		commitSend := make(chan *ledger.CommitNotification)
		ldgr.CommitNotificationsChannelReturns(commitSend, nil)
		notifier := NewNotifier(provider)
		defer notifier.close()
		finder := NewFinder(provider, notifier)

		result := make(chan error, 1)
		go func() {
			_, err := finder.TransactionStatus(context.Background(), "CHANNEL", "TX_ID")
			result <- err
		}()
		require.Eventually(t, func() bool { return listenerCount(t, notifier) == 1 }, time.Second, time.Millisecond)
		commitSend <- &ledger.CommitNotification{
			BlockNumber: 1,
			TxsInfo:     []*ledger.CommitNotificationTxInfo{{TxID: "TX_ID", ValidationCode: peer.TxValidationCode_VALID}},
		}
		require.NoError(t, <-result)

		require.Zero(t, listenerCount(t, notifier))
	})
}

// A call cancelled while its transaction is being notified must neither close its notification
// channel twice nor leave a listener behind (run with -race).
func TestFinderCancelRacesNotification(t *testing.T) {
	provider, ldgr := newLedgerMocks()
	ldgr.GetTxValidationCodeByTxIDReturns(0, 0, errors.New("NOT_FOUND"))
	commitSend := make(chan *ledger.CommitNotification)
	ldgr.CommitNotificationsChannelReturns(commitSend, nil)
	notifier := NewNotifier(provider)
	defer notifier.close()
	finder := NewFinder(provider, notifier)

	const waiters = 4
	for i := range 1000 {
		// a fresh ID per round: the block notifier may still be delivering the previous round's block
		txID := fmt.Sprintf("TX_ID_%d", i)
		ctx, cancel := context.WithCancel(context.Background())
		results := make(chan error, waiters)
		for range waiters {
			go func() {
				_, err := finder.TransactionStatus(ctx, "CHANNEL", txID)
				results <- err
			}()
		}
		require.Eventually(t, func() bool { return listenerCount(t, notifier) == waiters }, time.Second, 10*time.Microsecond)

		var wg sync.WaitGroup
		wg.Go(cancel)
		wg.Go(func() {
			commitSend <- &ledger.CommitNotification{
				BlockNumber: uint64(i),
				TxsInfo:     []*ledger.CommitNotificationTxInfo{{TxID: txID, ValidationCode: peer.TxValidationCode_VALID}},
			}
		})
		for range waiters {
			if err := <-results; err != nil {
				require.ErrorIs(t, err, context.Canceled)
			}
		}
		wg.Wait()

		require.Zero(t, listenerCount(t, notifier))
	}
}

// A call cancelled while the notifier shuts down must neither close its notification channel twice
// nor leave a listener behind (run with -race).
func TestFinderCancelRacesClose(t *testing.T) {
	const waiters = 4
	for i := range 500 {
		provider, ldgr := newLedgerMocks()
		ldgr.GetTxValidationCodeByTxIDReturns(0, 0, errors.New("NOT_FOUND"))
		commitSend := make(chan *ledger.CommitNotification)
		ldgr.CommitNotificationsChannelReturns(commitSend, nil)
		notifier := NewNotifier(provider)
		finder := NewFinder(provider, notifier)
		notifiers, err := notifier.notifiersForChannel("CHANNEL")
		require.NoError(t, err)
		registered := func() int {
			notifiers.status.lock.Lock()
			defer notifiers.status.lock.Unlock()
			return len(notifiers.status.listenersByTxID["TX_ID"])
		}

		ctx, cancel := context.WithCancel(context.Background())
		results := make(chan error, waiters)
		for range waiters {
			go func() {
				_, err := finder.TransactionStatus(ctx, "CHANNEL", "TX_ID")
				results <- err
			}()
		}
		require.Eventually(t, func() bool { return registered() == waiters }, time.Second, 10*time.Microsecond)

		var wg sync.WaitGroup
		wg.Go(cancel)
		wg.Go(func() {
			// shutdown either through the notifier or through the ledger closing its commit channel
			if i%2 == 0 {
				notifier.close()
			} else {
				close(commitSend)
			}
		})
		for range waiters {
			require.Error(t, <-results)
		}
		wg.Wait()
		notifier.close()

		require.Zero(t, registered())
	}
}
