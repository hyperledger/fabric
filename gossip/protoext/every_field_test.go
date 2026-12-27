/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package protoext_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric/gossip/protoext"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const largeField = 64 << 10

// fillEveryField sets every field of m and its nested messages: byte and string fields to largeField
// bytes if large, else small values plus an unknown field of largeField bytes, as the receive path keeps.
func fillEveryField(m protoreflect.Message, large bool, depth int) {
	if depth > 5 {
		return
	}
	scalar := func(fd protoreflect.FieldDescriptor) protoreflect.Value {
		size := 1
		if large {
			size = largeField
		}
		switch fd.Kind() {
		case protoreflect.BytesKind:
			return protoreflect.ValueOfBytes(bytes.Repeat([]byte{0xab}, size))
		case protoreflect.StringKind:
			return protoreflect.ValueOfString(strings.Repeat("s", size))
		case protoreflect.BoolKind:
			return protoreflect.ValueOfBool(true)
		case protoreflect.EnumKind:
			return protoreflect.ValueOfEnum(1)
		case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
			return protoreflect.ValueOfUint64(7)
		case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
			return protoreflect.ValueOfUint32(7)
		case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
			return protoreflect.ValueOfInt64(7)
		case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
			return protoreflect.ValueOfInt32(7)
		}
		return protoreflect.Value{}
	}
	fields := m.Descriptor().Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		if oneof := fd.ContainingOneof(); oneof != nil && m.WhichOneof(oneof) != nil {
			continue
		}
		switch {
		case fd.IsMap():
		case fd.IsList():
			list := m.Mutable(fd).List()
			for range 3 {
				if fd.Kind() == protoreflect.MessageKind {
					element := list.NewElement()
					fillEveryField(element.Message(), large, depth+1)
					list.Append(element)
				} else if v := scalar(fd); v.IsValid() {
					list.Append(v)
				}
			}
		case fd.Kind() == protoreflect.MessageKind:
			fillEveryField(m.Mutable(fd).Message(), large, depth+1)
		default:
			if v := scalar(fd); v.IsValid() {
				m.Set(fd, v)
			}
		}
	}
	if !large {
		unknown := protowire.AppendTag(nil, 1000, protowire.BytesType)
		m.SetUnknown(protowire.AppendBytes(unknown, bytes.Repeat([]byte{0xee}, largeField)))
	}
}

func TestStringOfEveryMessageTypeIsBounded(t *testing.T) {
	content := (&gossip.GossipMessage{}).ProtoReflect().Descriptor().Oneofs().ByName("content")
	for _, large := range []bool{true, false} {
		for i := range content.Fields().Len() {
			fd := content.Fields().Get(i)
			name := string(fd.Name()) + map[bool]string{true: " with large fields", false: " with unknown fields"}[large]
			t.Run(name, func(t *testing.T) {
				gm := &gossip.GossipMessage{Tag: gossip.GossipMessage_EMPTY, Channel: []byte("A")}
				fillEveryField(gm.ProtoReflect().Mutable(fd).Message(), large, 0)
				signed, err := protoext.NoopSign(gm)
				require.NoError(t, err)
				received, err := protoext.EnvelopeToGossipMessage(signed.Envelope)
				require.NoError(t, err)
				require.Less(t, len(received.String()), 4096)
			})
		}
	}
}
