/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package comm

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRemotePeerStringIsBounded(t *testing.T) {
	require.Equal(t, "peer0:7051, PKIid:0102", (&RemotePeer{Endpoint: "peer0:7051", PKIID: []byte{1, 2}}).String())
	// Endpoints come from alive messages of remote peers.
	require.Less(t, len((&RemotePeer{Endpoint: strings.Repeat("a", 1<<20)}).String()), 1024)
}
