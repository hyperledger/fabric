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
	"os"
	"os/exec"
	"runtime"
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
	capEntries(flogging.MustGetLogger("gossip.captest")).Zap().Warn("fields",
		zap.String("text", long), zap.ByteString("bytes", []byte(long)), zap.String("small", "kept"),
		zap.Error(errors.New("kept")), zap.Stringer("nil", (*nilStringer)(nil)))

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	require.Len(t, recorder.entries, 5)
	require.Equal(t, "short message", recorder.entries[0].Message)
	// The argument is cut to half the cap, so the message that holds it keeps its length.
	for _, e := range recorder.entries[1:3] {
		require.Equal(t, "long "+long[:maxArgumentBytes]+"...(1048576 bytes)", e.Message)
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
	logger := capEntries(flogging.NewFabricLogger(zap.New(core)))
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

type countingStringer struct{ calls *int }

func (s countingStringer) String() string {
	*s.calls++
	return "described"
}

// flogging formats the arguments of Debug before it checks the level; a gossip logger does not.
func TestLoggerFormatsOnlyEnabledEntries(t *testing.T) {
	defer flogging.ActivateSpec(flogging.Global.Spec())
	// Another logger at debug lowers the level zap checks first for every logger in the process.
	flogging.ActivateSpec("gossip.boundtest=warning:gossip.boundother=debug")
	recorder := &entryRecorder{}
	defer flogging.SetObserver(flogging.SetObserver(recorder))
	logger := CapLogEntries(flogging.MustGetLogger("gossip.boundtest"))
	withChannel := WithFields(logger, "channel", "ch1")

	calls := 0
	arg := countingStringer{&calls}
	for _, l := range []Logger{logger, withChannel} {
		l.Debug("arg", arg)
		l.Debugf("arg %s", arg)
		l.Info("arg", arg)
		l.Infof("arg %s", arg)
		require.False(t, l.IsEnabledFor(zapcore.InfoLevel))
	}
	require.Zero(t, calls, "entries below this logger's level are not formatted")

	withChannel.Warning("arg", arg)
	logger.Errorf("arg %s", arg)
	require.Equal(t, 2, calls)

	flogging.ActivateSpec("gossip.boundtest=error")
	logger.Warningf("arg %s", arg)
	withChannel.Warning("arg", arg)
	require.Equal(t, 2, calls, "a level changed at run time applies at once")
	flogging.ActivateSpec("gossip.boundtest=debug")
	withChannel.Debug("arg", arg)
	require.Equal(t, 3, calls)

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	require.Len(t, recorder.entries, 3)
	for _, e := range recorder.entries {
		require.Equal(t, "arg described", e.Message)
		require.Contains(t, e.Caller.Function, "TestLoggerFormatsOnlyEnabledEntries", "the caller of the gossip logger is reported")
	}
}

func TestWithFieldsKeepsFieldsAndBounds(t *testing.T) {
	var out bytes.Buffer
	core := zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(&out), zapcore.InfoLevel)
	logger := WithFields(CapLogEntries(flogging.NewFabricLogger(zap.New(core))), "channel", "ch1")

	calls := 0
	logger.Debug("arg", countingStringer{&calls})
	require.Zero(t, calls)
	logger.Info("endpoint", strings.Repeat("e", 1<<20))

	entry := map[string]any{}
	require.NoError(t, json.Unmarshal(out.Bytes(), &entry))
	require.Equal(t, "ch1", entry["channel"])
	require.True(t, strings.HasSuffix(entry["msg"].(string), "...(1048576 bytes)"))
	require.Less(t, len(entry["msg"].(string)), MaxLogEntryBytes)
}

// An error argument is cut before it is formatted, and keeps both its ends.
func TestLoggerCutsLongErrorArguments(t *testing.T) {
	measure := measuresAllocations(t)
	defer flogging.ActivateSpec(flogging.Global.Spec())
	flogging.ActivateSpec("gossip.boundtest=debug")
	recorder := &entryRecorder{}
	defer flogging.SetObserver(flogging.SetObserver(recorder))
	logger := CapLogEntries(flogging.MustGetLogger("gossip.boundtest"))
	err := errors.New("dial " + strings.Repeat("e", 8<<20) + ": the reason")

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	logger.Warningf("Failed obtaining connection for %s reason: %v", "peer", err)
	logger.Error("Failed:", err)
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("two entries with an 8 MiB error allocated %d bytes", allocated)
	if measure {
		require.Less(t, allocated, uint64(1<<20))
	}

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	require.Len(t, recorder.entries, 2)
	for _, e := range recorder.entries {
		require.True(t, strings.HasSuffix(e.Message, fmt.Sprintf("...(%d bytes)...", len(err.Error()))+strings.Repeat("e", maxArgumentBytes/2-len(": the reason"))+": the reason"))
		require.Less(t, len(e.Message), MaxLogEntryBytes)
	}
}

// Cut string and error arguments keep whole runes, so the written entry stays valid UTF-8.
func TestLoggerCutsArgumentsOnRuneBoundaries(t *testing.T) {
	defer flogging.ActivateSpec(flogging.Global.Spec())
	flogging.ActivateSpec("gossip.boundtest=debug")
	recorder := &entryRecorder{}
	defer flogging.SetObserver(flogging.SetObserver(recorder))
	logger := CapLogEntries(flogging.MustGetLogger("gossip.boundtest"))
	// 32 KiB and 16 KiB are not multiples of 3, so each cut point falls inside a rune.
	long := strings.Repeat("€", 20000)

	logger.Infof("endpoint %s", long)
	logger.Warning("failed:", errors.New(long))

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	require.Len(t, recorder.entries, 2)
	for _, e := range recorder.entries {
		require.Contains(t, e.Message, "...(60000 bytes)")
		require.True(t, utf8.ValidString(e.Message))
	}
}

type panickingError struct{ reason *string }

func (e *panickingError) Error() string { return *e.reason }

// An error whose Error method panics is reported by fmt, as a plain logger does, instead of panicking the caller.
func TestLoggerReportsPanickingErrorArguments(t *testing.T) {
	defer flogging.ActivateSpec(flogging.Global.Spec())
	flogging.ActivateSpec("gossip.boundtest=debug")
	recorder := &entryRecorder{}
	defer flogging.SetObserver(flogging.SetObserver(recorder))
	logger := CapLogEntries(flogging.MustGetLogger("gossip.boundtest"))
	var typedNil *panickingError

	require.NotPanics(t, func() {
		logger.Warningf("failed: %v", error(typedNil))
		logger.Warning("failed:", &panickingError{})
	})

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	require.Len(t, recorder.entries, 2)
	require.Equal(t, "failed: <nil>", recorder.entries[0].Message)
	require.Contains(t, recorder.entries[1].Message, "PANIC=Error method")
}

// A long string or byte slice argument is cut before it is formatted, not only in the written entry.
func TestLoggerCutsLongArgumentsBeforeFormatting(t *testing.T) {
	measure := measuresAllocations(t)
	defer flogging.ActivateSpec(flogging.Global.Spec())
	flogging.ActivateSpec("gossip.boundtest=debug")
	recorder := &entryRecorder{}
	defer flogging.SetObserver(flogging.SetObserver(recorder))
	logger := CapLogEntries(flogging.MustGetLogger("gossip.boundtest"))
	long := strings.Repeat("e", 12<<20)
	longBytes := []byte(long)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	logger.Debug("endpoint", long)
	logger.Warningf("endpoint %s, %x", long, longBytes)
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("two entries with 12 MiB arguments allocated %d bytes", allocated)
	if measure {
		require.Less(t, allocated, uint64(3<<20), "formatting must not depend on the size of the arguments")
	}

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	require.Len(t, recorder.entries, 2)
	for _, e := range recorder.entries {
		require.LessOrEqual(t, len(e.Message), MaxLogEntryBytes+len("...(18446744073709551615 bytes)"))
	}
}

func TestErrorAndStringerFieldsAreCapped(t *testing.T) {
	recorder := &entryRecorder{}
	defer flogging.SetObserver(flogging.SetObserver(recorder))
	long := strings.Repeat("r", 1<<20)
	capEntries(flogging.MustGetLogger("gossip.captest")).Zap().Warn("fields",
		zap.Error(errors.New(long)), zap.Stringer("stringer", stringOf(long)), zap.Stringer("nil", (*nilStringer)(nil)))

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	fields := recorder.fields[len(recorder.fields)-1]
	for _, f := range fields[:2] {
		require.Equal(t, zapcore.StringType, f.Type, f.Key)
		require.True(t, strings.HasSuffix(f.String, "...(1048576 bytes)"), f.Key)
		require.Less(t, len(f.String), MaxLogEntryBytes+32)
	}
	require.Equal(t, zapcore.StringerType, fields[2].Type)
}

type stringOf string

func (s stringOf) String() string { return string(s) }

const isolatedTestEnv = "GOSSIP_UTIL_ISOLATED_TEST"

// measuresAllocations reruns the test in a child process and reports whether t is that child, which alone asserts
// allocation bounds: the counters are process-wide and would include goroutines other tests leave running.
func measuresAllocations(t *testing.T) bool {
	t.Helper()
	if os.Getenv(isolatedTestEnv) == t.Name() {
		return true
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
	cmd.Env = append(os.Environ(), isolatedTestEnv+"="+t.Name())
	if output, err := cmd.CombinedOutput(); err != nil {
		// The failed assertion is at the end; a test's own log lines can exceed what testify prints.
		t.Fatalf("isolated run: %v\n%s", err, output[max(0, len(output)-4<<10):])
	}
	return false
}
