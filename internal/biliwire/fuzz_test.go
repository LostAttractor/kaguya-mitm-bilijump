// SPDX-License-Identifier: AGPL-3.0-only

package biliwire

import (
	"bytes"
	"io"
	"net/http"
	"testing"

	"example.com/dae-mitm-bilijump/internal/timeline"
	"github.com/daeuniverse/dae/pkg/membuffer"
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
		budget := membuffer.NewBudget(512 << 10)
		decoded, view, ok := ReadResponse(response, budget)
		if !ok {
			t.Fatal("valid fixture frame could not be read")
		}
		var result DanmakuResult
		if message := ParseDanmaku(decoded, timeline.SegmentWindow(1)); message != nil {
			result = message.Inject(response, 200, []timeline.Segment{{Start: 10, End: 20}}, AutomaticCueText, budget)
		}
		got, err := io.ReadAll(response.Body)
		response.Body.Close()
		view.Close()
		if err != nil || budget.Status().Used != 0 {
			t.Fatalf("response read or ownership failure: err=%v budget=%+v", err, budget.Status())
		}
		if result.Added == 0 {
			if !bytes.Equal(got, original) {
				t.Fatal("unmodified response lost its original bytes")
			}
		} else {
			out, err := DecodeGRPC(got, response.Header)
			if err != nil || !bytes.Equal(out, append(bytes.Clone(payload), Airborne(200, 12000, 20000, AutomaticCueText)...)) {
				t.Fatal("injection changed original protobuf fields or added an unexpected cue")
			}
		}
	})
}
