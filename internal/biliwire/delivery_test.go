// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package biliwire

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestManualCuesRetainClickActionWithoutAutomaticMarker(t *testing.T) {
	for _, content := range []string{AdvertisementCueText, ManualCueText} {
		t.Run(content, func(t *testing.T) {
			budget := membuffer.NewBudget(1 << 20)
			original := append(AppendString(nil, 99, "unknown preserved"), windowElement(1000, "ordinary comment")...)
			rawResponse := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}}, Body: io.NopCloser(bytes.NewReader(frame(original, false)))}
			response := plugin.NewHTTPResponse(rawResponse, budget)
			ads := []timeline.Segment{{Start: 10, End: 200, ProductName: "合成耳机", Summary: "推广降噪耳机"}}
			message := ParseDanmaku(original, timeline.SegmentWindow(1))
			result := message.Inject(response, 200, ads, ads, content, budget)
			decoded, ok := ReadResponse(response)
			if !ok {
				t.Fatal("injected response could not be read")
			}
			defer decoded.Close()
			payload := decoded.Payload()
			want := append(bytes.Clone(original), Airborne(200, 12000, 200000, content)...)
			want = append(want, landingNotice(ads[0], 200000)...)
			if !bytes.Equal(payload, want) || bytes.Contains(payload, []byte(AutomaticCueText)) || result.Added != 1 {
				t.Fatalf("manual injection lost original data or enabled automatic seeking: %+v", result)
			}
			var gotText, action string
			Fields(payload, func(n protowire.Number, kind protowire.Type, raw []byte) {
				if n != 1 || kind != protowire.BytesType {
					return
				}
				elem, _ := protowire.ConsumeBytes(raw)
				if value, ok := Bytes(elem, 10); ok {
					action = string(value)
					value, _ = Bytes(elem, 7)
					gotText = string(value)
					for field, want := range map[protowire.Number]uint64{2: 12000, 3: 5, 4: 50, 13: 1310724, 25: 1, 26: 200, 27: 1} {
						if got, ok := Number(elem, field); !ok || got != want {
							t.Errorf("clickable cue field %d=%d want=%d", field, got, want)
						}
					}
				}
			})
			if gotText != content || action != "airborne:200000" {
				t.Fatalf("manual action=%q text=%q", action, gotText)
			}
			// A second pass must observe the manual cue and avoid duplication.
			again := ParseDanmaku(payload, timeline.SegmentWindow(1)).Inject(response, 200, ads, ads, content, budget)
			if again.Added != 0 || !reflect.DeepEqual(again.Cues, []timeline.Cue{{At: 12000, End: 200000}}) {
				t.Fatalf("manual cue was not recognized on reread: %+v", again)
			}
			decoded.Close()
			response.Close()
			if budget.Status().Used != 0 {
				t.Fatal("manual response retained body memory")
			}
		})
	}
}

func TestOriginalAndCatchUpCueContent(t *testing.T) {
	ad := timeline.Segment{Start: 14, End: 90}
	for _, tc := range []struct {
		window       timeline.Window
		policy, text string
		at           uint64
		continuation int
	}{
		{timeline.Window{Start: 15000, End: 30000}, AutomaticCueText, AutomaticCueText, 16000, 0},
		{timeline.Window{End: 360000}, AutomaticCueText, AutomaticCueText, 16000, 0},
		{timeline.Window{Start: 30000, End: 45000}, AutomaticCueText, ManualCueText, 30000, 1},
		{timeline.Window{Start: 30000, End: 45000}, AdvertisementCueText, AdvertisementCueText, 30000, 1},
	} {
		budget := membuffer.NewBudget(1 << 20)
		response := plugin.NewHTTPResponse(&http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}}, Body: io.NopCloser(bytes.NewReader(frame(nil, false)))}, budget)
		ads := []timeline.Segment{ad}
		result := ParseDanmaku(nil, tc.window).Inject(response, 200, ads, ads, tc.policy, budget)
		decoded, ok := ReadResponse(response)
		if !ok || result.Added != 1 || result.Continuations != tc.continuation || !bytes.Equal(decoded.Payload(), Airborne(200, tc.at, 90000, tc.text)) {
			t.Fatalf("window=%+v policy=%s result=%+v", tc.window, tc.policy, result)
		}
		decoded.Close()
		response.Close()
		if budget.Status().Used != 0 {
			t.Fatal("cue retained body memory")
		}
	}
}

func TestLandingNoticeFieldsAndDeduplication(t *testing.T) {
	for _, tc := range []struct {
		name, product, summary, text string
		window                       timeline.Window
		closed                       bool
	}{
		{"at window start", "耳机", "介绍降噪", "广告内容：耳机 — 介绍降噪", timeline.Window{Start: 20000, End: 30000}, false},
		{"name only", "耳机", "", "广告内容：耳机", timeline.SegmentWindow(1), false},
		{"description only", "", "介绍降噪", "广告内容：介绍降噪", timeline.SegmentWindow(1), false},
		{"no metadata", "", "", "", timeline.SegmentWindow(1), false},
		{"right boundary", "耳机", "", "", timeline.Window{End: 20000}, false},
		{"already passed", "耳机", "", "", timeline.Window{Start: 30000, End: 45000}, false},
		{"closed", "耳机", "介绍降噪", "", timeline.SegmentWindow(1), true},
		{"bounded text", strings.Repeat("品", 160), strings.Repeat("广", 160), "广告内容：" + strings.Repeat("品", timeline.MaxSummaryRunes-6) + "…", timeline.SegmentWindow(1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budget := membuffer.NewBudget(1 << 20)
			original := append(AppendString(nil, 99, "unknown preserved"), windowElement(1000, "ordinary comment")...)
			if tc.closed {
				original = AppendNumber(original, 2, 1)
			}
			response := plugin.NewHTTPResponse(&http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}}, Body: io.NopCloser(bytes.NewReader(frame(original, false)))}, budget)
			ads := []timeline.Segment{{Start: 10, End: 20, ProductName: tc.product, Summary: tc.summary}}
			result := ParseDanmaku(original, tc.window).Inject(response, 200, nil, ads, AutomaticCueText, budget)
			decoded, ok := ReadResponse(response)
			if !ok || result.Added != 0 || result.Continuations != 0 || len(result.Cues) != 0 || !bytes.HasPrefix(decoded.Payload(), original) {
				t.Fatalf("notice changed cues or original fields: %+v", result)
			}
			addition := decoded.Payload()[len(original):]
			if tc.text == "" {
				if len(addition) != 0 {
					t.Fatal("unexpected notice")
				}
			} else {
				elem, found := Bytes(addition, 1)
				text, _ := Bytes(elem, 7)
				id, _ := Bytes(elem, 12)
				if !found || string(text) != tc.text || utf8.RuneCount(text) > timeline.MaxSummaryRunes || string(id) != "910000000000020000" {
					t.Fatalf("invalid notice text=%q id=%q", text, id)
				}
				for field, want := range map[protowire.Number]uint64{1: landingNoticeIDBase + 20000, 2: 20000, 3: 1, 4: 25} {
					if got, ok := Number(elem, field); !ok || got != want {
						t.Fatalf("notice field %d=%d, want %d", field, got, want)
					}
				}
				for _, field := range []protowire.Number{10, 13, 25, 27} {
					Fields(elem, func(number protowire.Number, _ protowire.Type, _ []byte) {
						if number == field {
							t.Fatalf("notice has action/command field %d", field)
						}
					})
				}
			}
			again := ParseDanmaku(decoded.Payload(), tc.window).Inject(response, 200, nil, ads, AutomaticCueText, budget)
			repeated, ok := ReadResponse(response)
			if !ok || again.Added != 0 || !bytes.Equal(repeated.Payload(), decoded.Payload()) {
				t.Fatal("repeated processing duplicated a notice")
			}
			repeated.Close()
			decoded.Close()
			response.Close()
			if budget.Status().Used != 0 {
				t.Fatal("notice retained body memory")
			}
		})
	}
}

func TestLandingNoticeBudgetFallback(t *testing.T) {
	for _, tc := range []struct {
		name                                    string
		subdivide, pending, exhausted, canceled bool
	}{
		{"cue only", false, true, false, false},
		{"subdivision and cue", true, true, false, false},
		{"subdivision only", true, false, false, false},
		{"all writes fail", true, true, true, false},
		{"notice only fails", false, false, true, false},
		{"canceled", true, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := append(packedRules(0, 360000), windowElement(40000, "ordinary comment")...)
			message := ParseDanmaku(original, timeline.SegmentWindow(1))
			if tc.subdivide {
				message = message.SubdividePrefix(30000, 60000, []uint64{0, 360000})
			}
			ads := []timeline.Segment{{Start: 10, End: 20, Summary: "合成推广"}}
			var pending []timeline.Segment
			want := bytes.Clone(message.payload)
			if tc.pending {
				pending = ads
				want = append(want, Airborne(200, 12000, 20000, AutomaticCueText)...)
			}
			limit := int64(len(frame(want, false)))
			if tc.exhausted {
				limit = 1
			}
			budget := membuffer.NewBudget(limit)
			response := plugin.NewHTTPResponse(&http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}}, Body: io.NopCloser(bytes.NewReader(frame(original, false)))}, budget)
			if tc.canceled {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				response.Head.Request, _ = http.NewRequestWithContext(ctx, "POST", "https://fixture.test", nil)
			}
			result := message.Inject(response, 200, pending, ads, AutomaticCueText, budget)
			wire, _, err := plugin.TakeHTTPResponse(response)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := io.ReadAll(wire.Body)
			wire.Body.Close()
			wantWindow, wantAdded := message.Window(), len(pending)
			if tc.exhausted || tc.canceled {
				want, wantWindow, wantAdded = original, timeline.SegmentWindow(1), 0
			}
			if err != nil || !bytes.Equal(raw, frame(want, false)) || result.Window != wantWindow || result.Added != wantAdded || budget.Status().Used != 0 {
				t.Fatalf("fallback=%+v err=%v budget=%+v", result, err, budget.Status())
			}
			if !tc.canceled && budget.Status().Denied == 0 {
				t.Fatal("fixture did not exhaust notice budget")
			}
		})
	}
}
