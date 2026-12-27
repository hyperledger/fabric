/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package util

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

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

// zap's JSON encoder writes a control byte or an invalid UTF-8 byte as a 6 byte escape.
func TestEncodedLogEntriesAreCapped(t *testing.T) {
	var out bytes.Buffer
	core := zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(&out), zapcore.DebugLevel)
	logger := CapLogEntries(flogging.NewFabricLogger(zap.New(core)))
	escaped := strings.Repeat("\x01\xff\"é\\\n\r\t", 1<<17)

	logger.Zap().Warn(escaped, zap.String("text", escaped), zap.ByteString("bytes", []byte(escaped)), zap.String("small", "\x01kept"))

	entry := map[string]any{}
	require.NoError(t, json.Unmarshal(out.Bytes(), &entry))
	suffix := fmt.Sprintf("...(%d bytes)", len(escaped))
	for _, key := range []string{"msg", "text", "bytes"} {
		require.True(t, strings.HasSuffix(entry[key].(string), suffix), key)
	}
	require.Equal(t, "\x01kept", entry["small"])
	require.LessOrEqual(t, out.Len(), 3*(MaxLogEntryBytes+len(suffix))+512)
}

// The cut never splits a rune and keeps as much as encodes within the cap.
func TestCapStringCutsAtTheEncodedLimit(t *testing.T) {
	encoder := zapcore.NewJSONEncoder(zapcore.EncoderConfig{MessageKey: "m"})
	jsonWidth := func(s string) int {
		buf, err := encoder.EncodeEntry(zapcore.Entry{Message: s}, nil)
		require.NoError(t, err)
		defer buf.Free()
		return buf.Len() - len("{\"m\":\"\"}\n")
	}
	// The group encodes to 28 bytes, so the paddings put the cut before every kind of byte,
	// with room left for part of a multi-byte rune at 15, 18 and 19.
	group := "é\\\n\r\t\"\x01\xff€a"
	for pad := range 28 {
		s := strings.Repeat("a", pad) + strings.Repeat(group, MaxLogEntryBytes/len(group)+1)
		suffix := fmt.Sprintf("...(%d bytes)", len(s))
		capped := capString(s)
		require.True(t, strings.HasSuffix(capped, suffix))
		kept := strings.TrimSuffix(capped, suffix)
		require.True(t, strings.HasPrefix(s, kept))
		require.True(t, utf8.RuneStart(s[len(kept)]), "pad %d", pad)
		require.LessOrEqual(t, jsonWidth(kept), MaxLogEntryBytes)
		_, size := utf8.DecodeRuneInString(s[len(kept):])
		require.Greater(t, jsonWidth(s[:len(kept)+size]), MaxLogEntryBytes, "pad %d", pad)
	}
	// Console fields write DEL and U+FFFD as 6 byte escapes, so they count as such.
	for _, c := range []string{"\x7f", "\uFFFD"} {
		s := strings.Repeat(c, MaxLogEntryBytes)
		kept := strings.TrimSuffix(capString(s), fmt.Sprintf("...(%d bytes)", len(s)))
		require.Len(t, kept, MaxLogEntryBytes/maxEscapedWidth*len(c))
	}
}
