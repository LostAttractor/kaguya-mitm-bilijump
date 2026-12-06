// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"cmp"
	"slices"
	"sync"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	log "github.com/sirupsen/logrus"
)

const danmakuIdleTTL = 10 * time.Minute

// These are responses released by this middleware, not client acknowledgments.
// Observation fields are protected by p.mu. Recognition retries share this
// observation within the same client/Cookie context; nothing is persisted to disk.
type danmakuProgress struct {
	// Serialize cue selection through recording, after upstream body reads finish.
	// Acquire this before p.mu; network reads never hold either lock.
	releaseMu          sync.Mutex
	owner              *entry
	seen               time.Time
	closed             map[uint64]bool   // Full legacy segments whose latest response was closed.
	cues               map[uint64]uint64 // Target milliseconds -> earliest observed cue.
	warned             map[timeline.Segment]skipAdvice
	ranges             []timeline.Window // Sorted, merged response coverage.
	coverageIncomplete bool
	slot               int
	chaptersReturnedAt time.Time
	reminders          int
}

type danmakuStatus struct {
	ReturnedSegments   []uint64          `json:"returned_segments"`
	ClosedSegments     []uint64          `json:"closed_segments,omitempty"`
	ContiguousThrough  float64           `json:"contiguous_through"`
	FurthestThrough    float64           `json:"furthest_through"`
	LastResponseAt     time.Time         `json:"last_response_at,omitzero"`
	ChapterOnly        bool              `json:"chapter_only,omitzero"`
	ChaptersReturnedAt time.Time         `json:"chapters_returned_at,omitzero"`
	RemindersReturned  int               `json:"reminders_returned,omitzero"`
	Ads                []skipAdvice      `json:"ads,omitempty"`
	ReturnedRanges     []timeline.Window `json:"returned_ranges,omitempty"`
	CoverageIncomplete bool              `json:"coverage_incomplete,omitzero"`
}

type skipAdvice struct {
	Ad      timeline.Segment `json:"ad"`
	State   string           `json:"state"`
	Segment uint64           `json:"segment,omitzero"`
	CueAt   float64          `json:"cue_at,omitzero"`
}

func (p *bilijump) beginDanmaku(key string, client clientPlayback) *danmakuProgress {
	p.mu.Lock()
	defer p.mu.Unlock()
	// A fresh subtitle or retry may replace the entry after enqueue returns.
	// Bind the observation to the current attempt under the same lock.
	e := p.entries[key]
	if e == nil {
		return nil
	}
	return e.beginDelivery(time.Now(), client)
}

// Caller holds p.mu. Each delivery category has an independent observation lifetime.
func (e *entry) beginDelivery(now time.Time, client clientPlayback) *danmakuProgress {
	slot := deliverySlot(client)
	progress := e.danmaku[slot]
	if progress == nil || now.Sub(progress.lastActivity()) > danmakuIdleTTL {
		progress = &danmakuProgress{owner: e, slot: slot, seen: now, closed: make(map[uint64]bool), cues: make(map[uint64]uint64), warned: make(map[timeline.Segment]skipAdvice)}
		e.danmaku[slot] = progress
	}
	return progress
}

func (progress *danmakuProgress) lastActivity() time.Time {
	if progress.chaptersReturnedAt.After(progress.seen) {
		return progress.chaptersReturnedAt
	}
	return progress.seen
}

// Called with p.mu held. Any returned cue consumes further continuations for
// that ad, including retries and out-of-order requests. Windows containing the
// stable original cue remain eligible after seeking or reloading.
func (progress *danmakuProgress) pendingAds(ads []timeline.Segment, window timeline.Window) []timeline.Segment {
	if progress.owner.playbackPolicy().content == "" {
		return nil
	}
	if progress.owner.danmaku[progress.slot] != progress || window.Start == 0 {
		return ads
	}
	boundary := window.Start
	pending := make([]timeline.Segment, 0, len(ads))
	for _, ad := range ads {
		at, returned := progress.cues[uint64(ad.End*1000)]
		if timeline.OriginalCue(ad).At < boundary && returned && at >= uint64(ad.Start*1000) {
			continue
		}
		pending = append(pending, ad)
	}
	return pending
}

// recordDanmaku records the validated interval actually returned by Inject.
func (p *bilijump) recordDanmaku(key string, progress *danmakuProgress, index uint64, response biliwire.DanmakuResult) *entry {
	p.mu.Lock()
	now := time.Now()
	// An idle expiry or entry replacement can retire an observation while an old request is in flight.
	if p.stopped || p.entries[key] != progress.owner || progress.owner.danmaku[progress.slot] != progress || now.Sub(progress.lastActivity()) > danmakuIdleTTL {
		p.mu.Unlock()
		return nil
	}
	owner := progress.owner
	snapshot, warnings := p.recordDanmakuLocked(progress, index, response)
	p.mu.Unlock()
	p.logDanmakuWarnings(snapshot, warnings)
	return owner
}

func (p *bilijump) recordDanmakuLocked(progress *danmakuProgress, index uint64, response biliwire.DanmakuResult) (taskStatus, *danmakuStatus) {
	progress.seen = time.Now()
	window := response.Window
	if index > 0 && window == timeline.SegmentWindow(index) {
		if response.Closed {
			progress.closed[index] = true
		} else {
			delete(progress.closed, index)
		}
	}
	merged := mergeWindows(append(slices.Clone(progress.ranges), window))
	if len(merged) <= 1024 {
		progress.ranges = merged
	} else {
		// Do not invent coverage when fragmented observations exhaust the bound.
		progress.coverageIncomplete = true
	}
	for _, cue := range response.Cues {
		if previous, ok := progress.cues[cue.End]; ok {
			progress.cues[cue.End] = min(previous, cue.At)
		} else if len(progress.cues) < timeline.MaxSegments {
			progress.cues[cue.End] = cue.At
		}
	}
	progress.reminders += response.Reminders
	var warnings *danmakuStatus
	if progress.slot == deliverySlot(clientAirborne) {
		warnings = takeDanmakuWarnings(progress.owner)
	}
	return progress.owner.snapshot(), warnings
}

func danmakuSnapshot(e *entry, now time.Time, client clientPlayback) *danmakuStatus {
	progress := e.danmaku[deliverySlot(client)]
	if progress == nil || len(progress.ranges) == 0 && progress.chaptersReturnedAt.IsZero() || now.Sub(progress.lastActivity()) > danmakuIdleTTL {
		return nil
	}
	status := &danmakuStatus{ReturnedRanges: slices.Clone(progress.ranges), CoverageIncomplete: progress.coverageIncomplete, ChapterOnly: client == clientChapters, ChaptersReturnedAt: progress.chaptersReturnedAt, RemindersReturned: progress.reminders}
	if len(progress.ranges) > 0 {
		status.LastResponseAt = progress.seen
	}
	for _, window := range status.ReturnedRanges {
		status.FurthestThrough = float64(window.End) / 1000
		if window.Start == 0 {
			status.ContiguousThrough = float64(window.End) / 1000
		}
		for index := timeline.SegmentIndex(window.Start + timeline.SegmentMillis - 1); index <= window.End/timeline.SegmentMillis; index++ {
			status.ReturnedSegments = append(status.ReturnedSegments, index)
			if progress.closed[index] {
				status.ClosedSegments = append(status.ClosedSegments, index)
			}
		}
	}
	if client != clientChapters && e.playbackPolicy().content != "" {
		for _, ad := range e.advertisements() {
			status.Ads = append(status.Ads, progress.advice(ad))
		}
	}
	return status
}

func (progress *danmakuProgress) advice(ad timeline.Segment) skipAdvice {
	result := skipAdvice{Ad: ad, State: "late_unrecoverable"}
	original := timeline.OriginalCue(ad)
	first := timeline.SegmentIndex(original.At)
	if at, ok := progress.cues[original.End]; ok {
		result.State, result.CueAt, result.Segment = "cue_returned", float64(at)/1000, timeline.SegmentIndex(at)
		if at > original.At {
			result.State = "continuation_returned"
		}
		return result
	}
	missedCue := false
	for index := first; float64((index-1)*timeline.SegmentSeconds) < ad.End; index++ {
		window := timeline.SegmentWindow(index)
		for _, part := range partitionWindow(window, progress.ranges) {
			cue, ok := part.window.Cue(ad)
			if !ok {
				continue
			}
			if part.returned {
				missedCue = true
				continue
			}
			result.State, result.CueAt, result.Segment = "awaiting_segment", float64(cue.At)/1000, index
			if missedCue {
				result.State = "late_partial"
			}
			if progress.coverageIncomplete {
				result.State = "coverage_unknown"
			}
			return result
		}
	}
	return result
}

// Caller holds p.mu. Both completion and response release consume notices here,
// so their race cannot lose or duplicate a notice. Logging uses the owned result
// after unlocking; log hooks may themselves request a status snapshot.
func takeDanmakuWarnings(e *entry) *danmakuStatus {
	status := danmakuSnapshot(e, time.Now(), clientAirborne)
	if status == nil {
		return nil
	}
	warnings := status.Ads[:0]
	for _, advice := range status.Ads {
		if advice.State != "late_partial" && advice.State != "late_unrecoverable" {
			continue
		}
		if previous, ok := e.danmaku[deliverySlot(clientAirborne)].warned[advice.Ad]; ok && previous == advice {
			continue
		}
		if _, known := e.danmaku[deliverySlot(clientAirborne)].warned[advice.Ad]; !known && len(e.danmaku[deliverySlot(clientAirborne)].warned) >= timeline.MaxSegments {
			clear(e.danmaku[deliverySlot(clientAirborne)].warned)
		}
		e.danmaku[deliverySlot(clientAirborne)].warned[advice.Ad] = advice
		warnings = append(warnings, advice)
	}
	status.Ads = warnings
	return status
}

func (p *bilijump) logDanmakuWarnings(task taskStatus, status *danmakuStatus) {
	p.logDanmakuWarningsWith(p.log, task, status)
}

func (p *bilijump) logDanmakuWarningsWith(logger *log.Entry, task taskStatus, status *danmakuStatus) {
	if status == nil {
		return
	}
	for _, advice := range status.Ads {
		fields := log.Fields{"ad_start": videoTimestamp(advice.Ad.Start), "ad_end": videoTimestamp(advice.Ad.End), "returned_segments": segmentNumbers(status.ReturnedSegments), "contiguous_through": videoTimestamp(status.ContiguousThrough), "playback": "unknown"}
		if len(status.ClosedSegments) > 0 {
			fields["closed_segments"] = segmentNumbers(status.ClosedSegments)
		}
		message := "all overlapping danmaku segments already returned without a skip cue; cannot update those responses"
		if advice.State == "late_partial" {
			message = "original cue interval already returned without a skip cue; waiting for an unreturned overlapping interval"
			fields["next_segment"], fields["cue_at"] = advice.Segment, videoTimestamp(advice.CueAt)
		} else {
			fields["hint"] = "Seek to " + videoTimestamp(advice.Ad.End) + " manually if needed; fresh danmaku requests can still receive cues"
		}
		p.logTaskWith(logger, log.WarnLevel, message, task, fields)
	}
}

func cloneDanmaku(status *danmakuStatus) *danmakuStatus {
	if status == nil {
		return nil
	}
	copy := *status
	copy.ReturnedSegments = slices.Clone(status.ReturnedSegments)
	copy.ClosedSegments = slices.Clone(status.ClosedSegments)
	copy.Ads = slices.Clone(status.Ads)
	copy.ReturnedRanges = slices.Clone(status.ReturnedRanges)
	return &copy
}

func mergeWindows(windows []timeline.Window) []timeline.Window {
	slices.SortFunc(windows, func(a, b timeline.Window) int { return cmp.Compare(a.Start, b.Start) })
	merged := windows[:0]
	for _, window := range windows {
		if len(merged) == 0 || window.Start > merged[len(merged)-1].End {
			merged = append(merged, window)
		} else {
			merged[len(merged)-1].End = max(merged[len(merged)-1].End, window.End)
		}
	}
	return merged
}

type windowPart struct {
	window   timeline.Window
	returned bool
}

// Partition at observed response boundaries, preserving gaps as future injection
// opportunities. Two replies with the same segment index can cover different gaps.
func partitionWindow(window timeline.Window, coverage []timeline.Window) []windowPart {
	var parts []windowPart
	start := window.Start
	for _, covered := range coverage {
		if covered.End <= start {
			continue
		}
		if covered.Start >= window.End {
			break
		}
		if covered.Start > start {
			parts = append(parts, windowPart{window: timeline.Window{Start: start, End: covered.Start}})
		}
		end := min(window.End, covered.End)
		parts = append(parts, windowPart{window: timeline.Window{Start: max(start, covered.Start), End: end}, returned: true})
		start = end
	}
	if start < window.End {
		parts = append(parts, windowPart{window: timeline.Window{Start: start, End: window.End}})
	}
	return parts
}
