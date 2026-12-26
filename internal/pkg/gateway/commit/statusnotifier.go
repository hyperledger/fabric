/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package commit

import (
	"sync"

	"github.com/hyperledger/fabric/core/ledger"
)

type statusListenerSet map[*statusListener]struct{}

type statusNotifier struct {
	lock            sync.Mutex
	listenersByTxID map[string]statusListenerSet
	closed          bool
}

func newStatusNotifier() *statusNotifier {
	return &statusNotifier{
		listenersByTxID: make(map[string]statusListenerSet),
	}
}

func (notifier *statusNotifier) ReceiveBlock(blockEvent *ledger.CommitNotification) {
	for _, txInfo := range blockEvent.TxsInfo {
		statusEvent := &Status{
			BlockNumber:   blockEvent.BlockNumber,
			TransactionID: txInfo.TxID,
			Code:          txInfo.ValidationCode,
		}
		notifier.notify(statusEvent)
	}
}

func (notifier *statusNotifier) notify(event *Status) {
	notifier.lock.Lock()
	defer notifier.lock.Unlock()

	for listener := range notifier.listenersByTxID[event.TransactionID] {
		listener.receive(event)
		notifier.removeListener(event.TransactionID, listener)
	}
}

// registerListener returns the channel on which the transaction's status is delivered, and a
// function that deregisters the listener; the caller must invoke it once it stops waiting.
func (notifier *statusNotifier) registerListener(transactionID string) (<-chan *Status, func()) {
	notifyChannel := make(chan *Status, 1) // Avoid blocking and only expect one notification per channel

	notifier.lock.Lock()
	defer notifier.lock.Unlock()

	if notifier.closed {
		close(notifyChannel)
		return notifyChannel, func() {}
	}

	listener := &statusListener{notifyChannel: notifyChannel}
	notifier.listenersForTxID(transactionID)[listener] = struct{}{}
	return notifyChannel, func() { notifier.cancelListener(transactionID, listener) }
}

// cancelListener removes the listener unless a notification or Close already did.
func (notifier *statusNotifier) cancelListener(transactionID string, listener *statusListener) {
	notifier.lock.Lock()
	defer notifier.lock.Unlock()

	if _, ok := notifier.listenersByTxID[transactionID][listener]; ok {
		notifier.removeListener(transactionID, listener)
	}
}

func (notifier *statusNotifier) listenersForTxID(transactionID string) statusListenerSet {
	listeners, exists := notifier.listenersByTxID[transactionID]
	if !exists {
		listeners = make(statusListenerSet)
		notifier.listenersByTxID[transactionID] = listeners
	}

	return listeners
}

func (notifier *statusNotifier) removeListener(transactionID string, listener *statusListener) {
	listener.close()

	listeners := notifier.listenersByTxID[transactionID]
	delete(listeners, listener)

	if len(listeners) == 0 {
		delete(notifier.listenersByTxID, transactionID)
	}
}

func (notifier *statusNotifier) Close() {
	notifier.lock.Lock()
	defer notifier.lock.Unlock()

	for _, listeners := range notifier.listenersByTxID {
		for listener := range listeners {
			listener.close()
		}
	}

	notifier.listenersByTxID = nil
	notifier.closed = true
}

type statusListener struct {
	notifyChannel chan<- *Status
}

func (listener *statusListener) close() {
	close(listener.notifyChannel)
}

func (listener *statusListener) receive(event *Status) {
	listener.notifyChannel <- event
}
