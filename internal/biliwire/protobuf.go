// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package biliwire

import (
	"google.golang.org/protobuf/encoding/protowire"
)

// Fields visits encoded field values without round-tripping a partial schema.
func Fields(raw []byte, visit func(protowire.Number, protowire.Type, []byte)) bool {
	for len(raw) > 0 {
		num, kind, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return false
		}
		raw = raw[n:]
		length := protowire.ConsumeFieldValue(num, kind, raw)
		if length < 0 {
			return false
		}
		visit(num, kind, raw[:length])
		raw = raw[length:]
	}
	return true
}

// BytesField follows nested bytes fields, selecting the first occurrence at each level.
func BytesField(payload []byte, path ...protowire.Number) ([]byte, bool) {
	for _, number := range path {
		var found []byte
		if !Fields(payload, func(num protowire.Number, kind protowire.Type, value []byte) {
			if num == number && kind == protowire.BytesType && found == nil {
				found, _ = protowire.ConsumeBytes(value)
			}
		}) || found == nil {
			return nil, false
		}
		payload = found
	}
	return payload, true
}

// AppendNumber appends one protobuf varint field.
func AppendNumber(raw []byte, number protowire.Number, value uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(raw, number, protowire.VarintType), value)
}

// AppendString appends one protobuf string field.
func AppendString(raw []byte, number protowire.Number, value string) []byte {
	return protowire.AppendString(protowire.AppendTag(raw, number, protowire.BytesType), value)
}

// Field returns the encoded value, presence and validity of a singular typed field.
// Duplicate fields, wrong wire types and malformed messages are invalid.
func Field(raw []byte, number protowire.Number, expected protowire.Type) ([]byte, bool, bool) {
	var value []byte
	found, valid := false, true
	parsed := Fields(raw, func(n protowire.Number, kind protowire.Type, b []byte) {
		if n != number {
			return
		}
		if found || kind != expected {
			valid = false
		}
		found, value = true, b
	})
	return value, found, parsed && valid
}

// OptionalNumber distinguishes a missing varint from a malformed or duplicate field.
func OptionalNumber(raw []byte, number protowire.Number) (uint64, bool, bool) {
	value, found, valid := Field(raw, number, protowire.VarintType)
	if !valid || !found {
		return 0, found, valid
	}
	n, used := protowire.ConsumeVarint(value)
	return n, true, used >= 0
}

// Number reads a required singular varint field.
func Number(raw []byte, number protowire.Number) (uint64, bool) {
	n, found, valid := OptionalNumber(raw, number)
	return n, found && valid
}

// Bytes reads a required singular bytes field.
func Bytes(raw []byte, number protowire.Number) ([]byte, bool) {
	value, found, valid := Field(raw, number, protowire.BytesType)
	if !valid || !found {
		return nil, false
	}
	value, used := protowire.ConsumeBytes(value)
	return value, used >= 0
}

// ReplaceBytesFields accepts complete encoded replacements; nil removes a field. Preserve
// every other field byte-for-byte, including its original tag encoding. Reject
// duplicate or wrongly typed target fields rather than misreading message merges.
func ReplaceBytesFields(raw []byte, replacements map[protowire.Number][]byte) ([]byte, bool) {
	out := make([]byte, 0, len(raw))
	seen := make(map[protowire.Number]bool)
	for len(raw) > 0 {
		num, kind, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return nil, false
		}
		size := protowire.ConsumeFieldValue(num, kind, raw[n:])
		if size < 0 {
			return nil, false
		}
		if replacement, ok := replacements[num]; ok {
			if kind != protowire.BytesType || seen[num] {
				return nil, false
			}
			seen[num] = true
			out = append(out, replacement...)
		} else {
			out = append(out, raw[:n+size]...)
		}
		raw = raw[n+size:]
	}
	return out, true
}
