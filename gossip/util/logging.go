/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package util

import (
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Logger names for logger initialization.
const (
	ChannelLogger     = "gossip.channel"
	CommLogger        = "gossip.comm"
	DiscoveryLogger   = "gossip.discovery"
	ElectionLogger    = "gossip.election"
	GossipLogger      = "gossip.gossip"
	CommMockLogger    = "gossip.comm.mock"
	PullLogger        = "gossip.pull"
	ServiceLogger     = "gossip.service"
	StateLogger       = "gossip.state"
	PrivateDataLogger = "gossip.privdata"
)

var (
	loggers  = make(map[string]Logger)
	lock     = sync.Mutex{}
	testMode bool
)

// defaultTestSpec is the default logging level for gossip tests
var defaultTestSpec = "WARNING"

type Logger interface {
	Debug(args ...any)
	Debugf(format string, args ...any)
	Error(args ...any)
	Errorf(format string, args ...any)
	Fatal(args ...any)
	Fatalf(format string, args ...any)
	Info(args ...any)
	Infof(format string, args ...any)
	Panic(args ...any)
	Panicf(format string, args ...any)
	Warning(args ...any)
	Warningf(format string, args ...any)
	IsEnabledFor(l zapcore.Level) bool
	With(args ...any) *flogging.FabricLogger
}

// GetLogger returns a logger for given gossip logger name and peerID
func GetLogger(name string, peerID string) Logger {
	if peerID != "" && testMode {
		name = name + "#" + peerID
	}

	lock.Lock()
	defer lock.Unlock()

	if lgr, ok := loggers[name]; ok {
		return lgr
	}

	// Logger doesn't exist, create a new one
	lgr := CapLogEntries(flogging.MustGetLogger(name))
	loggers[name] = lgr
	return lgr
}

// MaxLogEntryBytes caps the encoded size of the message, and of each string, error and stringer field,
// of a gossip log entry, each on its own; a longer one keeps its head and its length.
const MaxLogEntryBytes = 64 << 10

// CapLogEntries returns a logger that writes what l writes. It formats an entry only if l would write it,
// cuts string, byte slice and error arguments before formatting them, and cuts the message and string,
// byte string, error and stringer fields to encode in MaxLogEntryBytes.
func CapLogEntries(l *flogging.FabricLogger) Logger {
	return newBoundedLogger(capEntries(l))
}

func capEntries(l *flogging.FabricLogger) *flogging.FabricLogger {
	return l.WithOptions(zap.WrapCore(func(core zapcore.Core) zapcore.Core {
		return &cappedCore{Core: core}
	}))
}

// WithFields returns l with the given fields added to every entry.
func WithFields(l Logger, args ...any) Logger {
	return newBoundedLogger(l.With(args...))
}

// boundedLogger keeps a remote value that is an argument of a log call from being formatted whole.
// flogging formats the arguments of Debug, Info, Warning and Error before it checks the level, and
// checks only the lowest level of any logger before it formats those of Debugf and the others.
type boundedLogger struct {
	base *flogging.FabricLogger
	zap  *zap.Logger // base, reporting the caller of boundedLogger
}

func newBoundedLogger(l *flogging.FabricLogger) boundedLogger {
	return boundedLogger{base: l, zap: l.Zap().WithOptions(zap.AddCallerSkip(1))}
}

// log formats args as flogging's Debug and others do, once zap decided the entry is written.
func (l boundedLogger) log(level zapcore.Level, args ...any) {
	if ce := l.zap.Check(level, ""); ce != nil {
		ce.Message = strings.TrimSuffix(fmt.Sprintln(boundArgs(args)...), "\n")
		ce.Write()
	}
}

// logf formats args as zap's sugared logger does, once zap decided the entry is written.
func (l boundedLogger) logf(level zapcore.Level, format string, args ...any) {
	if ce := l.zap.Check(level, ""); ce != nil {
		switch {
		case len(args) == 0:
			ce.Message = format
		case format != "":
			ce.Message = fmt.Sprintf(format, boundArgs(args)...)
		default:
			ce.Message = fmt.Sprint(boundArgs(args)...)
		}
		ce.Write()
	}
}

func (l boundedLogger) Debug(args ...any) { l.log(zapcore.DebugLevel, args...) }
func (l boundedLogger) Debugf(format string, args ...any) {
	l.logf(zapcore.DebugLevel, format, args...)
}
func (l boundedLogger) Info(args ...any)                 { l.log(zapcore.InfoLevel, args...) }
func (l boundedLogger) Infof(format string, args ...any) { l.logf(zapcore.InfoLevel, format, args...) }
func (l boundedLogger) Warning(args ...any)              { l.log(zapcore.WarnLevel, args...) }
func (l boundedLogger) Warningf(format string, args ...any) {
	l.logf(zapcore.WarnLevel, format, args...)
}
func (l boundedLogger) Error(args ...any) { l.log(zapcore.ErrorLevel, args...) }
func (l boundedLogger) Errorf(format string, args ...any) {
	l.logf(zapcore.ErrorLevel, format, args...)
}
func (l boundedLogger) Panic(args ...any) { l.log(zapcore.PanicLevel, args...) }
func (l boundedLogger) Panicf(format string, args ...any) {
	l.logf(zapcore.PanicLevel, format, args...)
}
func (l boundedLogger) Fatal(args ...any) { l.log(zapcore.FatalLevel, args...) }
func (l boundedLogger) Fatalf(format string, args ...any) {
	l.logf(zapcore.FatalLevel, format, args...)
}

// IsEnabledFor reports whether this logger writes entries of the given level.
func (l boundedLogger) IsEnabledFor(level zapcore.Level) bool { return l.zap.Check(level, "") != nil }

func (l boundedLogger) With(args ...any) *flogging.FabricLogger { return l.base.With(args...) }

// maxArgumentBytes leaves room in the message for the rest of it, so a cut argument keeps its length.
const maxArgumentBytes = MaxLogEntryBytes / 2

// boundArgs cuts string, byte slice and error arguments to maxArgumentBytes; an error keeps both ends,
// where the reason usually is. Other arguments are formatted as they are, and the entry is cut by cappedCore.
func boundArgs(args []any) []any {
	var bounded []any
	for i, arg := range args {
		var cut any
		switch v := arg.(type) {
		case string:
			if len(v) > maxArgumentBytes {
				cut = fmt.Sprintf("%s...(%d bytes)", v[:runeStartBefore(v, maxArgumentBytes)], len(v))
			}
		case []byte:
			if len(v) > maxArgumentBytes {
				cut = v[:maxArgumentBytes]
			}
		case error:
			if text, ok := errorText(v); ok && len(text) > maxArgumentBytes {
				half := maxArgumentBytes / 2
				cut = fmt.Sprintf("%s...(%d bytes)...%s", text[:runeStartBefore(text, half)], len(text), text[runeStartAfter(text, len(text)-half):])
			}
		}
		if cut == nil {
			continue
		}
		if bounded == nil {
			bounded = append([]any(nil), args...)
		}
		bounded[i] = cut
	}
	if bounded == nil {
		return args
	}
	return bounded
}

type cappedCore struct {
	zapcore.Core
}

func (c *cappedCore) With(fields []zapcore.Field) zapcore.Core {
	return &cappedCore{Core: c.Core.With(capFields(fields))}
}

func (c *cappedCore) Check(e zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	// The wrapped core decides whether the entry is enabled; this core must do the writing.
	if c.Core.Check(e, nil) == nil {
		return ce
	}
	return ce.AddCore(e, c)
}

func (c *cappedCore) Write(e zapcore.Entry, fields []zapcore.Field) error {
	e.Message = capString(e.Message)
	return c.Core.Write(e, capFields(fields))
}

// maxEscapedWidth is the longest escape zap's encoders write for one byte (`\u00XX`, `\ufffd`).
const maxEscapedWidth = len(`\ufffd`)

// Values up to this size cannot encode to more than MaxLogEntryBytes, so they are not scanned.
const maxUnscannedBytes = MaxLogEntryBytes / maxEscapedWidth

// Each byte encodes to at least one byte, so no longer prefix can be kept.
const maxScannedBytes = MaxLogEntryBytes + utf8.UTFMax

func capString(s string) string {
	if len(s) <= maxUnscannedBytes {
		return s
	}
	if capped, cut := capPrefix(s[:min(len(s), maxScannedBytes)], len(s)); cut {
		return capped
	}
	return s
}

// capPrefix cuts head, the start of a value of size bytes, so that its encoding stays within
// MaxLogEntryBytes, and reports whether it cut anything.
func capPrefix(head string, size int) (string, bool) {
	n := encodedPrefixLen(head)
	if n == size {
		return head, false
	}
	return fmt.Sprintf("%s...(%d bytes)", head[:n], size), true
}

// encodedPrefixLen returns the length of the longest prefix of s that zap writes in at most MaxLogEntryBytes,
// escaping as its JSON encoder does and, like console fields, DEL and U+FFFD.
func encodedPrefixLen(s string) int {
	n, width := 0, 0
	for n < len(s) {
		w, size := 1, 1
		switch c := s[n]; {
		case c >= utf8.RuneSelf:
			r, rs := utf8.DecodeRuneInString(s[n:])
			if size = rs; r == utf8.RuneError {
				w = maxEscapedWidth
			} else {
				w = rs
			}
		case c == '\\' || c == '"' || c == '\n' || c == '\r' || c == '\t':
			w = 2
		case c < 0x20 || c == 0x7f:
			w = maxEscapedWidth
		}
		if width+w > MaxLogEntryBytes {
			break
		}
		width += w
		n += size
	}
	return n
}

func capFields(fields []zapcore.Field) []zapcore.Field {
	var capped []zapcore.Field
	for i, f := range fields {
		var value string
		var cut bool
		switch b, _ := f.Interface.([]byte); {
		case f.Type == zapcore.StringType && len(f.String) > maxUnscannedBytes:
			value, cut = capPrefix(f.String[:min(len(f.String), maxScannedBytes)], len(f.String))
		case f.Type == zapcore.ByteStringType && len(b) > maxUnscannedBytes:
			// Only the bytes that can be kept are converted, so a large value is never copied whole.
			value, cut = capPrefix(string(b[:min(len(b), maxScannedBytes)]), len(b))
		case f.Type == zapcore.ErrorType || f.Type == zapcore.StringerType:
			if text, ok := fieldText(f); ok && len(text) > maxUnscannedBytes {
				value, cut = capPrefix(text[:min(len(text), maxScannedBytes)], len(text))
			}
		}
		if !cut {
			continue
		}
		if capped == nil {
			capped = append([]zapcore.Field(nil), fields...)
		}
		capped[i] = zap.String(f.Key, value)
	}
	if capped == nil {
		return fields
	}
	return capped
}

// errorText returns the text of err, unless producing it panics, which fmt reports when it formats err.
func errorText(err error) (text string, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	return err.Error(), true
}

// runeStartBefore returns the last index up to i at which a rune of s starts.
func runeStartBefore(s string, i int) int {
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

// runeStartAfter returns the first index from i at which a rune of s starts.
func runeStartAfter(s string, i int) int {
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return i
}

// fieldText returns the text of an error or stringer field, unless producing it panics, which zap reports itself.
func fieldText(f zapcore.Field) (text string, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	if err, isErr := f.Interface.(error); isErr {
		return err.Error(), true
	}
	if stringer, isStringer := f.Interface.(fmt.Stringer); isStringer {
		return stringer.String(), true
	}
	return "", false
}

// SetupTestLogging sets the default log levels for gossip unit tests to defaultTestSpec
func SetupTestLogging() {
	SetupTestLoggingWithLevel(defaultTestSpec)
}

// SetupTestLoggingWithLevel sets the default log levels for gossip unit tests to level
func SetupTestLoggingWithLevel(level string) {
	testMode = true
	flogging.ActivateSpec(level)
}
