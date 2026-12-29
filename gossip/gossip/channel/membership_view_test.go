/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package channel

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/hyperledger/fabric/gossip/api"
	"github.com/hyperledger/fabric/gossip/common"
	"github.com/hyperledger/fabric/gossip/discovery"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Members advertise their endpoints, and the membership view is reported at info level.
func TestMembershipViewReportBoundsEndpoints(t *testing.T) {
	defer flogging.ActivateSpec(flogging.Global.Spec())
	flogging.ActivateSpec("info")
	adapter := new(gossipAdapterMock)
	conf := conf
	conf.RequestStateInfoInterval = time.Hour
	conf.PullInterval = time.Hour
	conf.TimeForMembershipTracker = 10 * time.Millisecond
	adapter.On("Gossip", mock.Anything)
	adapter.On("Forward", mock.Anything)
	adapter.On("Send", mock.Anything, mock.Anything)
	adapter.On("DeMultiplex", mock.Anything)
	adapter.On("GetConf").Return(conf)
	adapter.On("GetOrgOfPeer", pkiIDInOrg1).Return(orgInChannelA)
	adapter.On("GetOrgOfPeer", mock.Anything).Return(api.OrgIdentityType(nil))
	long := strings.Repeat("e", 3<<20)
	adapter.On("GetMembership").Return([]discovery.NetworkMember{}).Once()
	adapter.On("GetMembership").Return([]discovery.NetworkMember{{PKIid: pkiIDInOrg1, Endpoint: long, InternalEndpoint: long + "i"}})

	var reported atomic.Int64
	logger := flogging.MustGetLogger("gossip.channel.viewtest").WithOptions(zap.Hooks(func(e zapcore.Entry) error {
		if strings.Contains(e.Message, "Membership view has changed") {
			reported.CompareAndSwap(0, int64(len(e.Message)))
		}
		return nil
	}))
	gc := NewGossipChannel(common.PKIidType("1"), orgInChannelA, &cryptoService{}, channelA, adapter, &joinChanMsg{}, disabledMetrics, logger)
	defer gc.Stop()
	gc.HandleMessage(&receivedMsg{PKIID: pkiIDInOrg1, msg: createStateInfoMsg(1, pkiIDInOrg1, channelA)})

	require.Eventually(t, func() bool { return reported.Load() > 0 }, 30*time.Second, 10*time.Millisecond)
	require.Less(t, reported.Load(), int64(4096), "the report is built with bounded endpoints")
}
