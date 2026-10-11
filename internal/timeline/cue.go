// SPDX-License-Identifier: AGPL-3.0-only

package timeline

// Cue pairs the display time and seek destination, both in milliseconds.
type Cue struct{ At, End uint64 }

// Window is a half-open interval of video time in milliseconds.
type Window struct {
	Start uint64 `json:"start_ms"`
	End   uint64 `json:"end_ms"`
}

// SegmentWindow describes the legacy six-minute segment requested by index.
func SegmentWindow(index uint64) Window {
	return Window{Start: (index - 1) * 360000, End: index * 360000}
}

func (w Window) Valid() bool {
	return w.Start < w.End && w.End <= MaxVideoSeconds*1000
}

// SegmentCue requires a normalized ad and a segment index validated at the request boundary.
// A continuation cue belongs at the boundary of each overlapping segment.
// Keep the usual short delay for the original cue, bounded by this segment.
func SegmentCue(ad Segment, index uint64) (Cue, bool) {
	return SegmentWindow(index).Cue(ad)
}

// Cue selects a cue within a validated window, including a continuation of an
// advertisement whose original cue belonged to an earlier response.
func (w Window) Cue(ad Segment) (Cue, bool) {
	boundary, limit := float64(w.Start)/1000, float64(w.End)/1000
	if ad.End <= boundary || ad.Start >= limit {
		return Cue{}, false
	}
	at := w.Start
	if ad.Start >= boundary {
		start := ad.Start + min(2, (min(ad.End, limit)-ad.Start)/2)
		at = uint64(start * 1000)
	}
	// Retain integer boundaries exactly when continuing an earlier advertisement.
	// A milliseconds -> seconds -> milliseconds round trip can lose a millisecond.
	cue := Cue{at, uint64(ad.End * 1000)}
	// Rounding can collapse an interval or move its cue into the next segment.
	return cue, cue.End > cue.At && cue.At >= w.Start && cue.At < w.End
}
