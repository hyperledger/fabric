/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package common

import (
	"bytes"
	"encoding/hex"
	"fmt"
)

// Remote peers choose the size of the fields we print, so printing is bounded.
const (
	// PKI-IDs, channel MACs and TLS certificate hashes are SHA-256 digests.
	maxPrintedHashBytes = 32
	// Longer than any channel name (249 bytes) or host:port endpoint (259 bytes).
	maxPrintedTextBytes = 512
)

// MaxDescribedBytes is the size up to which a structured field of a remote message, such as an
// identity, is described in full. It is larger than any identity or self-information an honest peer sends.
const MaxDescribedBytes = 16 << 10

// HexPrefix hex-encodes at most the first 32 bytes of b and appends the length of a longer b.
func HexPrefix(b []byte) string {
	if len(b) <= maxPrintedHashBytes {
		return hex.EncodeToString(b)
	}
	return fmt.Sprintf("%s...(%d bytes)", hex.EncodeToString(b[:maxPrintedHashBytes]), len(b))
}

// TextPrefix returns at most the first 512 bytes of s and appends the length of a longer s.
func TextPrefix[T ~string | ~[]byte](s T) string {
	if len(s) <= maxPrintedTextBytes {
		return string(s)
	}
	return fmt.Sprintf("%s...(%d bytes)", string(s[:maxPrintedTextBytes]), len(s))
}

// TextEnds returns at most the first and the last 256 bytes of s, with the length of a longer s
// between them, so the reason at the end of an error about a long remote value stays visible.
func TextEnds(s string) string {
	if len(s) <= maxPrintedTextBytes {
		return s
	}
	half := maxPrintedTextBytes / 2
	return fmt.Sprintf("%s...(%d bytes)...%s", s[:half], len(s), s[len(s)-half:])
}

// ErrorEnds prints Err as TextEnds does, only when it is formatted, so a debug call costs
// nothing while debug logging is off.
type ErrorEnds struct{ Err error }

func (e ErrorEnds) String() string {
	return TextEnds(e.Err.Error())
}

// PKIidType defines the type that holds the PKI-id
// which is the security identifier of a peer
type PKIidType []byte

func (p PKIidType) String() string {
	if p == nil {
		return "<nil>"
	}
	return HexPrefix(p)
}

// IsNotSameFilter generate filter function which
// provides a predicate to identify whenever current id
// equals to another one.
func (id PKIidType) IsNotSameFilter(that PKIidType) bool {
	return !bytes.Equal(id, that)
}

// MessageAcceptor is a predicate that is used to
// determine in which messages the subscriber that created the
// instance of the MessageAcceptor is interested in.
type MessageAcceptor func(any) bool

// Payload defines an object that contains a ledger block
type Payload struct {
	ChannelID ChannelID // The channel's ID of the block
	Data      []byte    // The content of the message, possibly encrypted or signed
	Hash      string    // The message hash
	SeqNum    uint64    // The message sequence number
}

// ChannelID defines the identity representation of a chain
type ChannelID []byte

func (c ChannelID) String() string {
	return string(c)
}

// MessageReplacingPolicy Returns:
// MESSAGE_INVALIDATES if this message invalidates that
// MESSAGE_INVALIDATED if this message is invalidated by that
// MESSAGE_NO_ACTION otherwise
type MessageReplacingPolicy func(this any, that any) InvalidationResult

// InvalidationResult determines how a message affects another message
// when it is put into gossip message store
type InvalidationResult int

const (
	// MessageNoAction means messages have no relation
	MessageNoAction InvalidationResult = iota
	// MessageInvalidates means message invalidates the other message
	MessageInvalidates
	// MessageInvalidated means message is invalidated by the other message
	MessageInvalidated
)
