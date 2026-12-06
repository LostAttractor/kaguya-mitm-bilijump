// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package biliwire

import (
	"slices"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"google.golang.org/protobuf/encoding/protowire"
)

const maxSegmentRules = 128

// SegmentRules reads field 4 in both packed and unpacked protobuf encodings.
// The mobile protocol class calls this field segment_rules. Legacy replies
// carry an interval; range-mode replies can carry a complete partition table.
// https://github.com/BiliRoamingX/BiliRoamingX/blob/ae58109f3acdd53ec2d2b3fb439c2a2ef1886221/integrations/dummy/libs/grpc_apis.jar
func SegmentRules(payload []byte) ([]uint64, bool) {
	var rules []uint64
	valid := true
	parsed := Fields(payload, func(num protowire.Number, kind protowire.Type, value []byte) {
		if num != 4 || !valid {
			return
		}
		if kind == protowire.BytesType {
			value, _ = protowire.ConsumeBytes(value)
		} else if kind != protowire.VarintType {
			valid = false
			return
		}
		for len(value) > 0 {
			n, size := protowire.ConsumeVarint(value)
			if size < 0 || len(rules) == maxSegmentRules {
				valid = false
				return
			}
			rules = append(rules, n)
			value = value[size:]
		}
	})
	return rules, parsed && valid
}

// ResponseWindow separates the first returned interval from the rest of the
// range-mode partition table. Later boundaries have not been delivered yet.
func ResponseWindow(request DMRequest, rules []uint64) (timeline.Window, bool) {
	requested := request.Window()
	if len(rules) == 0 {
		return requested, requested.Valid()
	}
	if len(rules) >= 3 && (request.PullMode == 1 || request.PullMode == 2) {
		for i := 2; i < len(rules); i++ {
			if rules[i-1] >= rules[i] || rules[i] > requested.End {
				return timeline.Window{}, false
			}
		}
	} else if len(rules) != 2 {
		return timeline.Window{}, false
	}
	window := timeline.Window{Start: rules[0], End: rules[1]}
	return window, window.Valid() && window.Start >= requested.Start && window.End <= requested.End
}

// SubdividePrefix adds boundaries only within the prefix of a validated table.
// Existing boundaries remain intact, including when the first interval is
// already shorter than the requested step. The original message stays usable
// if recognition finishes before Inject commits the prepared response.
func (m *DanmakuMessage) SubdividePrefix(step, span uint64, upstream []uint64) *DanmakuMessage {
	window := m.result.Window
	if m.result.Closed || step == 0 || len(upstream) < 2 {
		return m
	}
	end := min(window.Start+span, upstream[len(upstream)-1])
	rules := slices.Clone(upstream)
	for at := window.Start + step; at < end; at += step {
		rules = append(rules, at)
	}
	rules = append(rules, end)
	slices.Sort(rules)
	rules = slices.Compact(rules)
	if len(rules) > maxSegmentRules || slices.Equal(rules, upstream) {
		return m
	}
	window.End = rules[1]
	payload, ok := SliceDanmaku(m.payload, window, rules)
	if !ok {
		return m
	}
	// Slicing only removes validated elements and replaces the boundary table.
	next := ParseDanmaku(payload, window)
	next.original = new(m.result)
	return next
}

// SliceDanmaku selects elements in a validated window, preserving unrelated
// fields byte-for-byte. It replaces field 4 with rules, or removes it when rules
// is empty, as in explicit-range replies. Ambiguous progress cancels the rewrite.
func SliceDanmaku(raw []byte, window timeline.Window, rules []uint64) ([]byte, bool) {
	out := make([]byte, 0, len(raw))
	for len(raw) > 0 {
		num, kind, tagSize := protowire.ConsumeTag(raw)
		if tagSize < 0 {
			return nil, false
		}
		fieldSize := protowire.ConsumeFieldValue(num, kind, raw[tagSize:])
		if fieldSize < 0 {
			return nil, false
		}
		field := raw[:tagSize+fieldSize]
		keep := num != 4
		if num == 1 {
			if kind != protowire.BytesType {
				return nil, false
			}
			elem, _ := protowire.ConsumeBytes(raw[tagSize:])
			progress, _, valid := OptionalNumber(elem, 2)
			if !valid {
				return nil, false
			}
			keep = progress >= window.Start && progress < window.End
		}
		if keep {
			out = append(out, field...)
		}
		raw = raw[len(field):]
	}
	var encoded []byte
	for _, at := range rules {
		encoded = protowire.AppendVarint(encoded, at)
	}
	if len(rules) > 0 {
		out = protowire.AppendBytes(protowire.AppendTag(out, 4, protowire.BytesType), encoded)
	}
	return out, true
}
