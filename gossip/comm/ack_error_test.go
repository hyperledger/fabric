/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package comm

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/stretchr/testify/require"
)

// The receiving peer chooses the error text of an acknowledgement, and callers log the error.
func TestAckErrorFromRemotePeerIsBounded(t *testing.T) {
	comm1, _ := newCommInstance(t, naiveSec)
	comm2, port2 := newCommInstance(t, naiveSec)
	defer comm1.Stop()
	defer comm2.Stop()

	inc2 := comm2.Accept(func(o any) bool {
		return protoext.IsDataMsg(o.(protoext.ReceivedMessage).GetGossipMessage().GossipMessage)
	})
	go func() {
		for msg := range inc2 {
			msg.Ack(errors.New(strings.Repeat("A", 3<<20) + " the reason"))
		}
	}()

	results := comm1.SendWithAck(createGossipMsg(), 5*time.Second, 1, remotePeer(port2))
	require.Len(t, results, 1)
	require.Less(t, len(results[0].Error()), 1024)
	require.True(t, strings.HasSuffix(results[0].Error(), " the reason"))
	require.Less(t, len(results.String()), 2048)
}
