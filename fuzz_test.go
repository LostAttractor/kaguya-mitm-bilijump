// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"bytes"
	"io"
	"math"
	"net/http"
	"testing"

	"github.com/daeuniverse/dae/pkg/membuffer"
)

func FuzzDanmakuPreservation(f *testing.F) {
	for _, payload := range [][]byte{
		{}, {0xff}, appendString(nil, 99, "unknown"),
		airborne(200, 12000, 20000), appendNumber(nil, 2, 1),
		appendNumber(appendNumber(nil, 2, 0), 2, 1),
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
		decoded, view, ok := readGRPCResponse(response, budget)
		if !ok {
			t.Fatal("valid fixture frame could not be read")
		}
		var result danmakuResponse
		if message := parseDanmaku(decoded, 1); message != nil {
			result = message.inject(response, 200, 1, []segment{{10, 20}}, budget)
		}
		got, err := io.ReadAll(response.Body)
		response.Body.Close()
		view.Close()
		if err != nil || budget.Status().Used != 0 {
			t.Fatalf("response read or ownership failure: err=%v budget=%+v", err, budget.Status())
		}
		if result.added == 0 {
			if !bytes.Equal(got, original) {
				t.Fatal("unmodified response lost its original bytes")
			}
		} else {
			out, err := decodeGRPC(got, response.Header)
			if err != nil || !bytes.Equal(out, append(bytes.Clone(payload), airborne(200, 12000, 20000)...)) {
				t.Fatal("injection changed original protobuf fields or added an unexpected cue")
			}
		}
	})
}

func FuzzAdvertisementTimeline(f *testing.F) {
	for _, content := range []string{
		`{"ads":[]}`, `{"ads":[{"start_time":0,"end_time":1}]}`,
		`{"ads":[{"start_time":"10","end_time":"20"},{"start_time":15,"end_time":30}]}`,
		`{"ads":[{"start_time":null,"end_time":20}]}`,
	} {
		f.Add(content)
	}
	f.Fuzz(func(t *testing.T, content string) {
		if len(content) > maxBody {
			t.Skip()
		}
		ads, err := parseSegments(content, maxVideoSeconds)
		if err != nil {
			return
		}
		if ads == nil || len(ads) > maxSegments {
			t.Fatal("successful result must contain a bounded ads array")
		}
		previous := -1.0
		for _, ad := range ads {
			if !(ad.Start >= 0 && ad.Start > previous && ad.End > ad.Start && ad.End <= maxVideoSeconds) {
				t.Fatalf("result is not a sorted, merged video timeline: %+v", ads)
			}
			previous = ad.End
		}
	})
}

func FuzzCueSegmentBounds(f *testing.F) {
	for _, ad := range []segment{{0, 20}, {300, 420}, {359, 360.002}, {10.0001, 10.0002}, {math.Nextafter(360, 0), 370}, {86399, 86400}} {
		for _, index := range []uint64{1, 2, 240} {
			f.Add(ad.Start, ad.End, index)
		}
	}
	f.Fuzz(func(t *testing.T, start, end float64, index uint64) {
		if !(start >= 0 && end > start && end <= maxVideoSeconds && index > 0 && index <= maxVideoSeconds/360) {
			t.Skip()
		}
		cue, ok := segmentCue(segment{start, end}, index)
		if ok && (cue.at < (index-1)*360000 || cue.at >= index*360000 || cue.at >= cue.end || cue.end != uint64(end*1000)) {
			t.Fatalf("cue is outside its requested segment or target: start=%g end=%g index=%d cue=%+v", start, end, index, cue)
		}
		if ok {
			advice := (&danmakuProgress{}).advice(segment{start, end})
			if advice.State == "late_unrecoverable" {
				t.Fatalf("an available cue was reported as unrecoverable: start=%g end=%g index=%d", start, end, index)
			}
		}
	})
}
