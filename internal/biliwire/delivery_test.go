// SPDX-License-Identifier: AGPL-3.0-only

package biliwire

import (
	"bytes"
	"io"
	"net/http"
	"reflect"
	"testing"

	"example.com/dae-mitm-bilijump/internal/timeline"
	"github.com/daeuniverse/dae/component/plugin"
	"github.com/daeuniverse/dae/pkg/membuffer"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestManualCuesRetainClickActionWithoutAutomaticMarker(t *testing.T) {
	for _, content := range []string{AdvertisementCueText, ManualCueText} {
		t.Run(content, func(t *testing.T) {
			budget := membuffer.NewBudget(1 << 20)
			original := append(AppendString(nil, 99, "unknown preserved"), windowElement(1000, "ordinary comment")...)
			rawResponse := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}}, Body: io.NopCloser(bytes.NewReader(frame(original, false)))}
			response := plugin.NewResponse(rawResponse, budget)
			ads := []timeline.Segment{{Start: 10, End: 200, ProductName: "合成耳机", Summary: "推广降噪耳机"}}
			message := ParseDanmaku(original, timeline.SegmentWindow(1))
			result := message.Inject(response, 200, ads, content, budget)
			decoded, ok := ReadResponse(response)
			if !ok {
				t.Fatal("injected response could not be read")
			}
			defer decoded.Close()
			payload := decoded.Payload()
			if !bytes.Equal(payload, append(bytes.Clone(original), Airborne(200, 12000, 200000, content)...)) || bytes.Contains(payload, []byte(AutomaticCueText)) || result.Added != 1 {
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
			again := ParseDanmaku(payload, timeline.SegmentWindow(1)).Inject(response, 200, ads, content, budget)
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
		response := plugin.NewResponse(&http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}}, Body: io.NopCloser(bytes.NewReader(frame(nil, false)))}, budget)
		ads := []timeline.Segment{ad}
		result := ParseDanmaku(nil, tc.window).Inject(response, 200, ads, tc.policy, budget)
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
