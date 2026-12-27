/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package util

import (
	"fmt"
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

// MaxLogEntryBytes caps the JSON-encoded size of the message and each string field of a gossip
// log entry, so a remote peer cannot make an entry larger. A longer entry keeps its head, which
// states counts, and its length.
const MaxLogEntryBytes = 64 << 10

// CapLogEntries returns a logger that writes what l writes, with the message and the string and
// byte string fields of every entry cut to encode in MaxLogEntryBytes. Other field types are left
// as they are.
func CapLogEntries(l *flogging.FabricLogger) *flogging.FabricLogger {
	return l.WithOptions(zap.WrapCore(func(core zapcore.Core) zapcore.Core {
		return &cappedCore{Core: core}
	}))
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

// SetupTestLogging sets the default log levels for gossip unit tests to defaultTestSpec
func SetupTestLogging() {
	SetupTestLoggingWithLevel(defaultTestSpec)
}

// SetupTestLoggingWithLevel sets the default log levels for gossip unit tests to level
func SetupTestLoggingWithLevel(level string) {
	testMode = true
	flogging.ActivateSpec(level)
}
