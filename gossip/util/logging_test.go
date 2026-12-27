/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package util

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

type entryRecorder struct {
	mu      sync.Mutex
	entries []zapcore.Entry
	fields  [][]zapcore.Field
}

func (r *entryRecorder) Check(zapcore.Entry, *zapcore.CheckedEntry) {}

func (r *entryRecorder) WriteEntry(e zapcore.Entry, fields []zapcore.Field) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, e)
	r.fields = append(r.fields, fields)
}

func TestLogEntriesAreCapped(t *testing.T) {
	recorder := &entryRecorder{}
	defer flogging.SetObserver(flogging.SetObserver(recorder))
	defer flogging.ActivateSpec(flogging.Global.Spec())
	flogging.ActivateSpec("gossip.captest=debug")
	logger := GetLogger("gossip.captest", "")
	long := strings.Repeat("a", 1<<20)

	logger.Warningf("short %s", "message")
	logger.Warning("long", long)
	logger.Debugf("long %s", long)
	logger.Info("short info")
	CapLogEntries(flogging.MustGetLogger("gossip.captest")).Zap().Warn("fields",
		zap.String("text", long), zap.ByteString("bytes", []byte(long)), zap.String("small", "kept"),
		zap.Error(errors.New("kept")), zap.Stringer("nil", (*nilStringer)(nil)))

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	require.Len(t, recorder.entries, 5)
	require.Equal(t, "short message", recorder.entries[0].Message)
	for _, e := range recorder.entries[1:3] {
		require.Len(t, e.Message, MaxLogEntryBytes+len("...(1048581 bytes)"))
		require.True(t, strings.HasSuffix(e.Message, "...(1048581 bytes)"))
	}
	require.Equal(t, "short info", recorder.entries[3].Message)
	fields := recorder.fields[4]
	require.Len(t, fields, 5)
	for _, f := range fields[:2] {
		require.Equal(t, zapcore.StringType, f.Type)
		require.True(t, strings.HasSuffix(f.String, "...(1048576 bytes)"))
		require.Less(t, len(f.String), MaxLogEntryBytes+32)
	}
	require.Equal(t, "kept", fields[2].String)
	// Other field types are passed on untouched, so zap's own handling of them applies.
	require.Equal(t, zapcore.ErrorType, fields[3].Type)
	require.Equal(t, zapcore.StringerType, fields[4].Type)
}

type nilStringer struct{}

func (*nilStringer) String() string { return "" }
