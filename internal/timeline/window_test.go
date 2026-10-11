// SPDX-License-Identifier: AGPL-3.0-only

package timeline

import "testing"

func TestWindowContinuationKeepsMillisecondBoundary(t *testing.T) {
	for start := uint64(30000); start < 60000; start++ {
		window := Window{Start: start, End: start + 30000}
		cue, ok := window.Cue(Segment{Start: 10, End: 90})
		if !ok || cue.At != start {
			t.Fatalf("lost millisecond boundary %d: %+v %t", start, cue, ok)
		}
	}
}
