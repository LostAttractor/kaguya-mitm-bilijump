// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package biliwire

import (
	"bytes"
	"io"
	"net/http"
	"testing"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

func FuzzDanmakuPreservation(f *testing.F) {
	for _, payload := range [][]byte{
		{}, {0xff}, AppendString(nil, 99, "unknown"),
		Airborne(200, 12000, 20000, AutomaticCueText), AppendNumber(nil, 2, 1),
		Airborne(200, 12000, 20000, AdvertisementCueText), Airborne(200, 12000, 20000, ManualCueText),
		AppendNumber(AppendNumber(nil, 2, 0), 2, 1),
	} {
		f.Add(payload, false)
		f.Add(payload, true)
	}
	f.Fuzz(func(t *testing.T, payload []byte, gzip bool) {
		if len(payload) > 64<<10 {
			t.Skip()
		}
		encoded := payload
		if gzip {
			encoded = zipped(payload)
		}
		original := frame(encoded, gzip)
		response := &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/grpc"}},
			Body: io.NopCloser(bytes.NewReader(original)),
		}
		budget := membuffer.NewBudget(4 << 20)
		controlled := plugin.NewHTTPResponse(response, budget)
		decoded, ok := ReadResponse(controlled)
		if !ok {
			t.Fatal("valid fixture frame could not be read")
		}
		defer decoded.Close()
		ads := []timeline.Segment{{Start: 10, End: 20, ProductName: "合成产品", Summary: "合成推广"}}
		var addition []byte
		if message := ParseDanmaku(decoded.Payload(), timeline.SegmentWindow(1)); message != nil {
			if !message.result.Closed {
				if !message.existing["airborne:20000"] {
					addition = append(addition, Airborne(200, 12000, 20000, AutomaticCueText)...)
				}
				if !message.existing["notice:910000000000020000"] {
					addition = append(addition, landingNotice(ads[0], 20000)...)
				}
			}
			message.Inject(controlled, 200, ads, ads, AutomaticCueText, budget)
		}
		wire, _, err := plugin.TakeHTTPResponse(controlled)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(wire.Body)
		wire.Body.Close()
		decoded.Close()
		if err != nil || budget.Status().Used != 0 {
			t.Fatalf("response read or ownership failure: err=%v budget=%+v", err, budget.Status())
		}
		if len(addition) == 0 {
			if !bytes.Equal(got, original) {
				t.Fatal("unmodified response lost its original bytes")
			}
		} else {
			out, err := decodeFixture(t, got, response.Header)
			if err != nil || !bytes.Equal(out, append(bytes.Clone(payload), addition...)) {
				t.Fatal("injection changed original protobuf fields or added unexpected elements")
			}
		}
	})
}
