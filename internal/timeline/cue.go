// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package timeline

// Cue pairs the display time and seek destination, both in milliseconds.
type Cue struct{ At, End uint64 }

// Window is a half-open interval of video time in milliseconds.
type Window struct {
	Start uint64 `json:"start_ms"`
	End   uint64 `json:"end_ms"`
}

const (
	// SegmentSeconds is the duration of one legacy danmaku segment.
	SegmentSeconds = 6 * 60
	SegmentMillis  = SegmentSeconds * 1000
)

// SegmentIndex returns the one-based legacy segment containing a position in milliseconds.
func SegmentIndex(position uint64) uint64 {
	return position/SegmentMillis + 1
}

// SegmentWindow describes the legacy six-minute segment requested by index.
func SegmentWindow(index uint64) Window {
	return Window{Start: (index - 1) * SegmentMillis, End: index * SegmentMillis}
}

func (w Window) Valid() bool {
	return w.Start < w.End && w.End <= MaxVideoSeconds*1000
}

// OriginalCue keeps a normalized ad's trigger independent of response windows.
func OriginalCue(ad Segment) Cue {
	at := ad.Start + min(2, (ad.End-ad.Start)/2)
	return Cue{At: uint64(at * 1000), End: uint64(ad.End * 1000)}
}

// SegmentCue requires a normalized ad and a segment index validated at the request boundary.
func SegmentCue(ad Segment, index uint64) (Cue, bool) {
	return SegmentWindow(index).Cue(ad)
}

// Cue defers a future origin and offers a catch-up at a later window's boundary.
func (w Window) Cue(ad Segment) (Cue, bool) {
	cue := OriginalCue(ad)
	// Preserve integer boundaries; a seconds round trip can lose a millisecond.
	cue.At = max(cue.At, w.Start)
	return cue, cue.End > cue.At && cue.At < w.End
}
