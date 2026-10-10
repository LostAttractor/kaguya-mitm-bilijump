// SPDX-License-Identifier: AGPL-3.0-only

package timeline

// Cue pairs the display time and seek destination, both in milliseconds.
type Cue struct{ At, End uint64 }

// SegmentCue requires a normalized ad and a segment index validated at the request boundary.
// A continuation cue belongs at the boundary of each overlapping segment.
// Keep the usual short delay for the original cue, bounded by this segment.
func SegmentCue(ad Segment, index uint64) (Cue, bool) {
	boundary, limit := float64((index-1)*360), float64(index*360)
	if ad.End <= boundary || ad.Start >= limit {
		return Cue{}, false
	}
	start := boundary
	if ad.Start >= boundary {
		start = ad.Start + min(2, (min(ad.End, limit)-ad.Start)/2)
	}
	cue := Cue{uint64(start * 1000), uint64(ad.End * 1000)}
	// Rounding can collapse an interval or move its cue into the next segment.
	return cue, cue.End > cue.At && cue.At < index*360000
}
