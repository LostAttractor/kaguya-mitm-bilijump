// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package timeline

import "testing"

func TestOriginalCueIsIndependentOfResponseWindow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ad     Segment
		window Window
		want   Cue
		ok     bool
	}{
		{"short prefix defers", Segment{Start: 14, End: 90}, Window{End: 15000}, Cue{}, false},
		{"following window", Segment{Start: 14, End: 90}, Window{Start: 15000, End: 30000}, Cue{16000, 90000}, true},
		{"full window", Segment{Start: 14, End: 90}, Window{End: 360000}, Cue{16000, 90000}, true},
		{"origin at right boundary", Segment{Start: 14, End: 90}, Window{End: 16000}, Cue{}, false},
		{"origin at left boundary", Segment{Start: 14, End: 90}, Window{Start: 16000, End: 30000}, Cue{16000, 90000}, true},
		{"later catch-up", Segment{Start: 14, End: 90}, Window{Start: 30000, End: 45000}, Cue{30000, 90000}, true},
		{"ad already ended", Segment{Start: 14, End: 90}, Window{Start: 90000, End: 105000}, Cue{}, false},
		{"short ad", Segment{Start: 14, End: 15}, Window{End: 15000}, Cue{14500, 15000}, true},
		{"legacy prefix defers", Segment{Start: 359, End: 420}, SegmentWindow(1), Cue{}, false},
		{"legacy next window", Segment{Start: 359, End: 420}, SegmentWindow(2), Cue{361000, 420000}, true},
		{"submillisecond collapse", Segment{Start: 10.0001, End: 10.0002}, SegmentWindow(1), Cue{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cue, ok := tc.window.Cue(tc.ad)
			if ok != tc.ok || ok && cue != tc.want {
				t.Fatalf("cue=%+v valid=%t; want %+v valid=%t", cue, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestWindowContinuationKeepsMillisecondBoundary(t *testing.T) {
	for start := uint64(30000); start < 60000; start++ {
		window := Window{Start: start, End: start + 30000}
		cue, ok := window.Cue(Segment{Start: 10, End: 90})
		if !ok || cue.At != start {
			t.Fatalf("lost millisecond boundary %d: %+v %t", start, cue, ok)
		}
	}
}
