// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package biliwire

import (
	"bytes"
	"io"
	"net/http"
	"slices"
	"testing"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"google.golang.org/protobuf/encoding/protowire"
)

func FuzzDanmakuWindow(f *testing.F) {
	for _, payload := range [][]byte{nil, {0xff}, append(packedRules(0, 360000), windowElement(40000, "comment")...), append(AppendString(nil, 99, "unknown"), Airborne(200, 45000, 65000, AutomaticCueText)...)} {
		f.Add(payload, uint64(120000))
	}
	f.Add([]byte(nil), uint64(5000))
	f.Fuzz(func(t *testing.T, payload []byte, firstEnd uint64) {
		if len(payload) > 64<<10 || firstEnd == 0 || firstEnd >= 360000 {
			t.Skip()
		}
		upstream := []uint64{0, firstEnd, 360000}
		original := ParseDanmaku(payload, timeline.Window{End: firstEnd})
		if original == nil {
			return
		}
		message := original.SubdividePrefix(15000, 60000, upstream)
		if message == original {
			return
		}
		budget := membuffer.NewBudget(512 << 10)
		rawResponse := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}}, Body: io.NopCloser(bytes.NewReader(frame(payload, false)))}
		response := plugin.NewHTTPResponse(rawResponse, budget)
		ads := []timeline.Segment{{Start: 20, End: 65}}
		result := message.Inject(response, 200, ads, ads, AutomaticCueText, budget)
		wire, _, err := plugin.TakeHTTPResponse(response)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(wire.Body)
		wire.Body.Close()
		if err != nil || budget.Status().Used != 0 {
			t.Fatalf("body ownership %v %+v", err, budget.Status())
		}
		out, err := decodeFixture(t, raw, response.Head.Header)
		if err != nil || result.Window != (timeline.Window{End: min(firstEnd, 15000)}) {
			t.Fatalf("invalid shortened response %+v %v", result, err)
		}
		rules, ok := SegmentRules(out)
		if !ok || len(rules) < 2 || len(rules) > 7 || rules[0] != 0 || rules[1] != result.Window.End || rules[len(rules)-1] != 360000 {
			t.Fatalf("invalid returned rules %v", rules)
		}
		for _, at := range upstream {
			if !slices.Contains(rules, at) {
				t.Fatalf("lost server boundary %d: %v", at, rules)
			}
		}
		for i := 1; i < len(rules); i++ {
			at := rules[i]
			if at <= rules[i-1] || !slices.Contains(upstream, at) && (at > 60000 || at%15000 != 0) {
				t.Fatalf("changed boundaries outside the prefix: %v", rules)
			}
		}
		Fields(out, func(num protowire.Number, kind protowire.Type, value []byte) {
			if num != 1 {
				return
			}
			elem, _ := protowire.ConsumeBytes(value)
			at, _, valid := OptionalNumber(elem, 2)
			if kind != protowire.BytesType || !valid || at >= result.Window.End {
				t.Fatalf("comment outside declared window: %d", at)
			}
		})
		if !bytes.Equal(unrelatedFields(payload), unrelatedFields(out)) {
			t.Fatal("shortening changed unrelated field values")
		}
	})
}

func unrelatedFields(payload []byte) []byte {
	var result []byte
	Fields(payload, func(num protowire.Number, kind protowire.Type, value []byte) {
		if num != 1 && num != 4 {
			result = append(protowire.AppendTag(result, num, kind), value...)
		}
	})
	return result
}
