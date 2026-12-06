// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package biliwire

import (
	"bytes"
	"io"
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"google.golang.org/protobuf/encoding/protowire"
)

func packedRules(values ...uint64) []byte {
	var raw []byte
	for _, value := range values {
		raw = protowire.AppendVarint(raw, value)
	}
	return protowire.AppendBytes(protowire.AppendTag(nil, 4, protowire.BytesType), raw)
}

func windowElement(at uint64, content string) []byte {
	elem := AppendString(AppendNumber(nil, 2, at), 7, content)
	return protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), elem)
}

func TestSegmentRulesAndRangeRequests(t *testing.T) {
	for _, raw := range [][]byte{packedRules(0, 360000), AppendNumber(AppendNumber(nil, 4, 0), 4, 360000), AppendNumber(packedRules(0), 4, 360000)} {
		rules, ok := SegmentRules(raw)
		window, known := ResponseWindow(DMRequest{Index: 1}, rules)
		if !ok || !known || window != timeline.SegmentWindow(1) {
			t.Fatalf("rules=%v ok=%t range=%+v", rules, ok, window)
		}
	}
	for _, rules := range [][]uint64{{0, 30000, 60000}, {30000, 0}, {0, ^uint64(0)}, {0, 720000}} {
		if _, ok := ResponseWindow(DMRequest{Index: 1}, rules); ok {
			t.Fatalf("accepted ambiguous rules %v", rules)
		}
	}
	for _, raw := range [][]byte{{0x22, 1, 0x80}, AppendNumber(nil, 4, 1<<63), packedRules(make([]uint64, 129)...)} {
		rules, valid := SegmentRules(raw)
		_, known := ResponseWindow(DMRequest{Index: 1}, rules)
		if valid && known {
			t.Fatalf("accepted invalid rules %x", raw)
		}
	}
	base := AppendNumber(AppendNumber(AppendNumber(nil, 1, 100), 2, 200), 3, 1)
	// DmView uses a different schema: its extra fields are not PS/PE/pull_mode.
	if _, _, ok := ParseDMRequest(AppendString(bytes.Clone(base), 7, "unrelated view field"), false); !ok {
		t.Fatal("range parsing was applied to DmView")
	}
	raw := AppendNumber(AppendNumber(AppendNumber(base, 6, 30000), 7, 60000), 8, 2)
	v, request, ok := ParseDMRequest(raw, true)
	if !ok || v.CID != 200 || request.Index != 0 || request.PullMode != 2 || request.Window() != (timeline.Window{Start: 30000, End: 60000}) {
		t.Fatalf("explicit range lost: %+v %+v %t", v, request, ok)
	}
	for _, malformed := range [][]byte{
		AppendNumber(bytes.Clone(raw), 6, 30000),
		AppendString(bytes.Clone(base), 7, "60000"),
		AppendNumber(bytes.Clone(base), 6, 30000),
		AppendNumber(AppendNumber(bytes.Clone(base), 7, 60000), 8, ^uint64(0)),
		// PullMode=0 with Index=0 and PS/PE would underflow SegmentWindow(0).
		AppendNumber(AppendNumber(bytes.Clone(base), 6, 0), 7, 10000),
		// Unknown pull_mode > 2.
		AppendNumber(AppendNumber(bytes.Clone(base), 4, 1), 8, 3),
		// Duplicate or wrongly typed identifier fields.
		AppendNumber(AppendNumber(bytes.Clone(base), 4, 1), 1, 100),
		AppendString(AppendNumber(bytes.Clone(base), 4, 1), 1, "bad"),
	} {
		if _, _, ok := ParseDMRequest(malformed, true); ok {
			t.Fatalf("accepted malformed request %x", malformed)
		}
	}
	if w := timeline.SegmentWindow(0); w.Valid() || w != (timeline.Window{}) {
		t.Fatalf("SegmentWindow(0) underflowed: %+v", w)
	}
}

func TestDanmakuPullModeDeterminesResponseWindow(t *testing.T) {
	for _, tc := range []struct {
		mode  uint64
		rules []uint64
		want  timeline.Window
		known bool
	}{
		// The live server ignores ps/pe in legacy mode, and omits rules in
		// range modes. Unknown modes must not fabricate response coverage.
		{0, []uint64{0, 360000}, timeline.SegmentWindow(1), true},
		{0, nil, timeline.SegmentWindow(1), true},
		{1, nil, timeline.Window{Start: 30000, End: 60000}, true},
		{2, nil, timeline.Window{Start: 30000, End: 60000}, true},
		{3, nil, timeline.Window{}, false},
		{3, []uint64{30000, 60000}, timeline.Window{}, false},
	} {
		request := DMRequest{Index: 1, PS: 30000, PE: 60000, PullMode: tc.mode}
		window, known := ResponseWindow(request, tc.rules)
		if known != tc.known || known && window != tc.want {
			t.Errorf("mode=%d rules=%v: window=%+v known=%t", tc.mode, tc.rules, window, known)
		}
	}
	for _, mode := range []uint64{1, 2} {
		// iOS also sends its playback position in ps with pe=0. The live
		// server accepts this and still selects the segment by index.
		for _, ps := range []uint64{0, 1000, 120000} {
			request := DMRequest{Index: 1, PS: ps, PullMode: mode}
			for _, rules := range [][]uint64{nil, {0, 360000}} {
				window, known := ResponseWindow(request, rules)
				if !known || window != timeline.SegmentWindow(1) {
					t.Errorf("request=%+v lost its indexed segment: %+v %t", request, window, known)
				}
			}
			payload := AppendNumber(AppendNumber(AppendNumber(nil, 1, 100), 2, 200), 3, 1)
			payload = AppendNumber(AppendNumber(AppendNumber(payload, 4, 1), 6, ps), 8, mode)
			_, parsed, valid := ParseDMRequest(payload, true)
			if !valid || parsed != request {
				t.Errorf("rejected iOS position hint: %+v %t", parsed, valid)
			}
		}
	}
}

func TestRangeRulesSeparateCoverageAndRemainder(t *testing.T) {
	for _, mode := range []uint64{1, 2} {
		request := DMRequest{Index: 1, PS: 1000, PullMode: mode}
		window, known := ResponseWindow(request, []uint64{0, 120000, 360000})
		if !known || window != (timeline.Window{End: 120000}) {
			t.Fatalf("remainder counted as delivered: %+v %t", window, known)
		}
		request.PS, request.PE = 30000, 360000
		window, known = ResponseWindow(request, []uint64{30000, 60000, 360000})
		if !known || window != (timeline.Window{Start: 30000, End: 60000}) {
			t.Fatalf("continuation range lost: %+v %t", window, known)
		}
		for _, rules := range [][]uint64{{0, 60000, 360000}, {60000, 30000, 360000}, {30000, 60000, 60000}, {30000, 60000, 720000}} {
			if _, known := ResponseWindow(request, rules); known {
				t.Fatalf("accepted inconsistent boundaries: %v", rules)
			}
		}
	}
}

func TestShortWindowFiltersAndInjectsAtomically(t *testing.T) {
	unknown := AppendString(nil, 99, "preserve unknown field")
	payload := append(bytes.Clone(unknown), packedRules(0, 360000)...)
	for _, at := range []uint64{0, 29999, 30000, 60000} {
		payload = append(payload, windowElement(at, "ordinary")...)
	}
	payload = append(payload, Airborne(200, 45000, 65000, AutomaticCueText)...)
	for _, budgetSize := range []int64{1, 1 << 20} {
		t.Run(map[bool]string{true: "budget failure", false: "rewrite"}[budgetSize == 1], func(t *testing.T) {
			budget := membuffer.NewBudget(budgetSize)
			original := frame(payload, false)
			rawResponse := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}}, Body: io.NopCloser(bytes.NewReader(original))}
			response := plugin.NewHTTPResponse(rawResponse, budget)
			originalMessage := ParseDanmaku(payload, timeline.SegmentWindow(1))
			message := originalMessage.SubdividePrefix(30000, 60000, []uint64{0, 360000})
			if message == originalMessage || originalMessage.Window() != timeline.SegmentWindow(1) {
				t.Fatal("prefix was not prepared")
			}
			ads := []timeline.Segment{{Start: 20, End: 40}, {Start: 45, End: 65}}
			result := message.Inject(response, 200, ads, ads, AutomaticCueText, budget)
			wire, _, err := plugin.TakeHTTPResponse(response)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := io.ReadAll(wire.Body)
			wire.Body.Close()
			if err != nil || budget.Status().Used != 0 {
				t.Fatalf("body ownership: err=%v budget=%+v", err, budget.Status())
			}
			if budgetSize == 1 {
				if !bytes.Equal(raw, original) || result.Window != timeline.SegmentWindow(1) || result.Added != 0 || len(result.Cues) != 1 {
					t.Fatalf("failed rewrite changed delivery: %+v", result)
				}
				return
			}
			decoded, err := decodeFixture(t, raw, response.Head.Header)
			if err != nil || !bytes.Contains(decoded, unknown) || result.Window != (timeline.Window{End: 30000}) || result.Added != 1 {
				t.Fatalf("rewrite: %+v err=%v", result, err)
			}
			rules, ok := SegmentRules(decoded)
			if !ok || !reflect.DeepEqual(rules, []uint64{0, 30000, 60000, 360000}) {
				t.Fatalf("old rules retained: %v", rules)
			}
			var times []uint64
			Fields(decoded, func(num protowire.Number, kind protowire.Type, value []byte) {
				if num == 1 && kind == protowire.BytesType {
					elem, _ := protowire.ConsumeBytes(value)
					at, _, _ := OptionalNumber(elem, 2)
					times = append(times, at)
				}
			})
			if !reflect.DeepEqual(times, []uint64{0, 29999, 22000}) {
				t.Fatalf("unexpected elements %v", times)
			}
		})
	}
}

func TestShortWindowRefusesClosedOrAmbiguousElements(t *testing.T) {
	duplicateProgress := AppendNumber(AppendNumber(nil, 2, 100), 2, 40000)
	for _, payload := range [][]byte{AppendNumber(nil, 2, 1), protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), duplicateProgress)} {
		message := ParseDanmaku(payload, timeline.SegmentWindow(1))
		if message == nil || message.SubdividePrefix(15000, 60000, []uint64{0, 360000}) != message {
			t.Fatal("rewrote a closed or ambiguous response")
		}
	}
}

func TestPrefixPartitionPreservesServerBoundaries(t *testing.T) {
	for _, tc := range []struct {
		upstream []uint64
		want     []uint64
	}{
		{[]uint64{0, 120000, 360000}, []uint64{0, 15000, 30000, 45000, 60000, 120000, 360000}},
		{[]uint64{0, 360000}, []uint64{0, 15000, 30000, 45000, 60000, 360000}},
		{[]uint64{0, 10000, 120000, 360000}, []uint64{0, 10000, 15000, 30000, 45000, 60000, 120000, 360000}},
		{[]uint64{0, 5000, 20000, 80000, 360000}, []uint64{0, 5000, 15000, 20000, 30000, 45000, 60000, 80000, 360000}},
		{[]uint64{0, 45000}, []uint64{0, 15000, 30000, 45000}},
		{[]uint64{360000, 480000, 720000}, []uint64{360000, 375000, 390000, 405000, 420000, 480000, 720000}},
		{[]uint64{0, 15000, 30000, 45000, 60000, 120000}, []uint64{0, 15000, 30000, 45000, 60000, 120000}},
	} {
		payload := packedRules(tc.upstream...)
		original := ParseDanmaku(payload, timeline.Window{Start: tc.upstream[0], End: tc.upstream[1]})
		message := original.SubdividePrefix(15000, 60000, tc.upstream)
		got, valid := SegmentRules(message.payload)
		if !valid || !slices.Equal(got, tc.want) || message.Window().End != tc.want[1] {
			t.Fatalf("upstream=%v got=%v window=%+v", tc.upstream, got, message.Window())
		}
		if original.Window().End != tc.upstream[1] || !bytes.Equal(original.payload, payload) {
			t.Fatal("preparation changed the original response")
		}
	}
}

func TestPrefixPartitionRespectsRuleLimit(t *testing.T) {
	upstream := make([]uint64, maxSegmentRules)
	for i := range upstream {
		upstream[i] = uint64(i) * 2000
	}
	payload := packedRules(upstream...)
	message := ParseDanmaku(payload, timeline.Window{End: upstream[1]})
	if message.SubdividePrefix(15000, 120000, upstream) != message || !bytes.Equal(message.payload, payload) {
		t.Fatal("expanded an already full partition table")
	}
	if message.SubdividePrefix(0, 120000, upstream) != message || message.SubdividePrefix(15000, 120000, nil) != message {
		t.Fatal("SubdividePrefix did not guard invalid step or empty upstream")
	}
}
