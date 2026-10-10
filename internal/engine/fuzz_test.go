// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"math"
	"testing"

	"example.com/dae-mitm-bilijump/internal/timeline"
)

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
		cue, ok := timeline.SegmentCue(timeline.Segment{Start: start, End: end}, index)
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
