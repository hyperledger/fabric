/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package util

import (
	"fmt"
	"sync"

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

// MaxLogEntryBytes caps the message and each string field of a gossip log entry, so a remote peer
// cannot make an entry larger. A longer entry keeps its head, which states counts, and its length.
const MaxLogEntryBytes = 64 << 10

// CapLogEntries returns a logger that writes what l writes, with the message and the string and
// byte string fields of every entry cut to MaxLogEntryBytes. Other field types are left as they are.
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

func capString(s string) string {
	if len(s) <= MaxLogEntryBytes {
		return s
	}
	return fmt.Sprintf("%s...(%d bytes)", s[:MaxLogEntryBytes], len(s))
}

func capFields(fields []zapcore.Field) []zapcore.Field {
	var capped []zapcore.Field
	for i, f := range fields {
		var value string
		switch b, _ := f.Interface.([]byte); {
		case f.Type == zapcore.StringType && len(f.String) > MaxLogEntryBytes:
			value = capString(f.String)
		case f.Type == zapcore.ByteStringType && len(b) > MaxLogEntryBytes:
			value = fmt.Sprintf("%s...(%d bytes)", b[:MaxLogEntryBytes], len(b))
		default:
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
