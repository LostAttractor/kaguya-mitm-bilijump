// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"math"
	"testing"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
)

func FuzzAdvertisementTimeline(f *testing.F) {
	for _, content := range []string{
		`{"ads":[]}`, `{"ads":[{"start_time":0,"end_time":1}]}`,
		`{"ads":[{"start_time":"10","end_time":"20"},{"start_time":15,"end_time":30}]}`,
		`{"ads":[{"start_time":null,"end_time":20}]}`,
		`{"ads":[],"need_context":"after"}`, `{"ads":[],"need_context":null}`, `{"ads":[],"need_context":true}`,
	} {
		f.Add(content)
	}
	f.Fuzz(func(t *testing.T, content string) {
		if len(content) > 4<<20 {
			t.Skip()
		}
		ads, _, err := parseRecognitionResponse(content)
		if err != nil {
			return
		}
		if ads == nil || len(ads) > timeline.MaxSegments {
			t.Fatal("successful result must contain a bounded ads array")
		}
		previous := -1.0
		for _, ad := range ads {
			if !(ad.Start >= 0 && ad.Start > previous && ad.End > ad.Start && ad.End <= timeline.MaxVideoSeconds) {
				t.Fatalf("result is not a sorted, merged video timeline: %+v", ads)
			}
			previous = ad.End
		}
	})
}

func FuzzCueSegmentBounds(f *testing.F) {
	for _, ad := range []timeline.Segment{{Start: 0, End: 20}, {Start: 300, End: 420}, {Start: 359, End: 360.002}, {Start: 10.0001, End: 10.0002}, {Start: math.Nextafter(360, 0), End: 370}, {Start: 86399, End: 86400}} {
		for _, index := range []uint64{1, 2, 240} {
			f.Add(ad.Start, ad.End, index)
		}
	}
	f.Fuzz(func(t *testing.T, start, end float64, index uint64) {
		if !(start >= 0 && end > start && end <= timeline.MaxVideoSeconds && index > 0 && index <= timeline.MaxVideoSeconds/360) {
			t.Skip()
		}
		cue, ok := timeline.SegmentWindow(index).Cue(timeline.Segment{Start: start, End: end})
		if ok && (cue.At < (index-1)*360000 || cue.At >= index*360000 || cue.At >= cue.End || cue.End != uint64(end*1000)) {
			t.Fatalf("cue is outside its requested segment or target: start=%g end=%g index=%d cue=%+v", start, end, index, cue)
		}
		if ok {
			advice := (&danmakuProgress{}).advice(timeline.Segment{Start: start, End: end})
			if advice.State == "late_unrecoverable" {
				t.Fatalf("an available cue was reported as unrecoverable: start=%g end=%g index=%d", start, end, index)
			}
		}
	})
}

func FuzzCueWindowBounds(f *testing.F) {
	for _, window := range []timeline.Window{{Start: 0, End: 30000}, {Start: 33785, End: 63785}, {Start: 359999, End: 360001}} {
		f.Add(10.0, 70.0, window.Start, window.End)
	}
	for _, window := range []timeline.Window{{End: 15000}, {Start: 15000, End: 30000}, {End: 360000}} {
		f.Add(14.0, 90.0, window.Start, window.End)
	}
	f.Fuzz(func(t *testing.T, start, end float64, left, right uint64) {
		window := timeline.Window{Start: left, End: right}
		if !(start >= 0 && end > start && end <= timeline.MaxVideoSeconds) || !window.Valid() {
			t.Skip()
		}
		ad := timeline.Segment{Start: start, End: end}
		cue, ok := window.Cue(ad)
		if ok && (cue.At < left || cue.At < timeline.OriginalCue(ad).At || cue.At >= right || cue.At >= cue.End || cue.End != uint64(end*1000)) {
			t.Fatalf("cue escaped window: %+v %+v %+v", ad, window, cue)
		}
		// A hypothetical client can still request this window. Mark only its
		// complement as returned and ensure advice does not hide this opportunity.
		if ok {
			var returned []timeline.Window
			if left > 0 {
				returned = append(returned, timeline.Window{End: left})
			}
			if right < timeline.MaxVideoSeconds*1000 {
				returned = append(returned, timeline.Window{Start: right, End: timeline.MaxVideoSeconds * 1000})
			}
			advice := (&danmakuProgress{ranges: returned}).advice(ad)
			if advice.State == "late_unrecoverable" {
				t.Fatalf("available window lost: ad=%+v window=%+v cue=%+v", ad, window, cue)
			}
		}
	})
}
