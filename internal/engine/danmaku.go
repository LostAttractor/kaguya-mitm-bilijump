// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"slices"
	"sync"
	"time"

	"example.com/dae-mitm-bilijump/internal/biliwire"
	"example.com/dae-mitm-bilijump/internal/timeline"
	log "github.com/sirupsen/logrus"
)

const danmakuIdleTTL = 10 * time.Minute

// These are responses released by this middleware, not client acknowledgments.
// Observation fields are protected by p.mu. Recognition retries share this
// observation within the same client/Cookie context; nothing is persisted to disk.
type danmakuProgress struct {
	// Serialize cue selection through recording, after upstream body reads finish.
	// Acquire this before p.mu; network reads never hold either lock.
	releaseMu sync.Mutex
	owner     *entry
	seen      time.Time
	returned  map[uint64]bool   // Segment index -> closed state.
	cues      map[uint64]uint64 // Target milliseconds -> earliest observed cue.
	warned    map[timeline.Segment]skipAdvice
}

type danmakuStatus struct {
	ReturnedSegments  []uint64     `json:"returned_segments"`
	ClosedSegments    []uint64     `json:"closed_segments,omitempty"`
	ContiguousThrough float64      `json:"contiguous_through"`
	FurthestThrough   float64      `json:"furthest_through"`
	LastResponseAt    time.Time    `json:"last_response_at"`
	Ads               []skipAdvice `json:"ads,omitempty"`
}

type skipAdvice struct {
	Ad      timeline.Segment `json:"ad"`
	State   string           `json:"state"`
	Segment uint64           `json:"segment,omitzero"`
	CueAt   float64          `json:"cue_at,omitzero"`
}

func (p *bilijump) beginDanmaku(key string) (*entry, *danmakuProgress) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// A fresh subtitle or retry may replace the entry after enqueue returns.
	// Bind the observation to the current attempt under the same lock.
	e := p.entries[key]
	if e == nil {
		return nil, nil
	}
	if e.danmaku == nil || time.Since(e.danmaku.seen) > danmakuIdleTTL {
		e.danmaku = &danmakuProgress{owner: e, seen: time.Now(), returned: make(map[uint64]bool), cues: make(map[uint64]uint64), warned: make(map[timeline.Segment]skipAdvice)}
	}
	return e, e.danmaku
}

// Called with p.mu held. A returned cue in an earlier segment makes a later
// continuation unnecessary. The original segment and repeats of the earliest
// cue's segment remain eligible, including after seeking or reloading.
func (progress *danmakuProgress) pendingAds(ads []timeline.Segment, index uint64) []timeline.Segment {
	if progress.owner.danmaku != progress || index <= 1 {
		return ads
	}
	boundary := (index - 1) * 360000
	pending := make([]timeline.Segment, 0, len(ads))
	for _, ad := range ads {
		at, returned := progress.cues[uint64(ad.End*1000)]
		if ad.Start < float64(boundary)/1000 && returned && at >= uint64(ad.Start*1000) && at < boundary {
			continue
		}
		pending = append(pending, ad)
	}
	return pending
}

func (p *bilijump) recordDanmaku(progress *danmakuProgress, index uint64, response biliwire.DanmakuResult) {
	if !response.Valid {
		return
	}
	p.mu.Lock()
	// An idle expiry can retire an observation while an old request is in flight.
	if p.stopped || progress.owner.danmaku != progress {
		p.mu.Unlock()
		return
	}
	progress.seen = time.Now()
	progress.returned[index] = response.Closed
	for _, cue := range response.Cues {
		if previous, ok := progress.cues[cue.End]; ok {
			progress.cues[cue.End] = min(previous, cue.At)
		} else if len(progress.cues) < timeline.MaxSegments {
			progress.cues[cue.End] = cue.At
		}
	}
	warnings := takeDanmakuWarnings(progress.owner)
	snapshot := progress.owner.taskStatus
	p.mu.Unlock()
	p.logDanmakuWarnings(snapshot, warnings)
}

func danmakuSnapshot(e *entry, now time.Time) *danmakuStatus {
	progress := e.danmaku
	if progress == nil || len(progress.returned) == 0 || now.Sub(progress.seen) > danmakuIdleTTL {
		return nil
	}
	status := &danmakuStatus{LastResponseAt: progress.seen}
	for index, closed := range progress.returned {
		status.ReturnedSegments = append(status.ReturnedSegments, index)
		if closed {
			status.ClosedSegments = append(status.ClosedSegments, index)
		}
		status.FurthestThrough = max(status.FurthestThrough, float64(index*360))
	}
	slices.Sort(status.ReturnedSegments)
	slices.Sort(status.ClosedSegments)
	for index := uint64(1); ; index++ {
		if _, ok := progress.returned[index]; !ok {
			break
		}
		status.ContiguousThrough = float64(index * 360)
	}
	if e.State == stateSuccess {
		for _, ad := range e.ads {
			status.Ads = append(status.Ads, progress.advice(ad))
		}
	}
	return status
}

func (progress *danmakuProgress) advice(ad timeline.Segment) skipAdvice {
	result := skipAdvice{Ad: ad, State: "late_unrecoverable"}
	first := uint64(ad.Start/360) + 1
	if at, ok := progress.cues[uint64(ad.End*1000)]; ok {
		result.State, result.CueAt, result.Segment = "cue_returned", float64(at)/1000, at/360000+1
		if result.Segment > first {
			result.State = "continuation_returned"
		}
		return result
	}
	missedCue := false
	for index := first; float64((index-1)*360) < ad.End; index++ {
		cue, ok := timeline.SegmentCue(ad, index)
		if !ok {
			// Millisecond rounding can make just the first overlapping segment
			// unusable. A later segment can still carry a continuation cue.
			continue
		}
		if _, returned := progress.returned[index]; returned {
			missedCue = true
			continue
		}
		result.State, result.CueAt, result.Segment = "awaiting_segment", float64(cue.At)/1000, index
		if missedCue {
			result.State = "late_partial"
		}
		return result
	}
	return result
}

// Caller holds p.mu. Both completion and response release consume notices here,
// so their race cannot lose or duplicate a notice. Logging uses the owned result
// after unlocking; log hooks may themselves request a status snapshot.
func takeDanmakuWarnings(e *entry) *danmakuStatus {
	status := danmakuSnapshot(e, time.Now())
	if status == nil {
		return nil
	}
	warnings := status.Ads[:0]
	for _, advice := range status.Ads {
		if advice.State != "late_partial" && advice.State != "late_unrecoverable" {
			continue
		}
		if previous, ok := e.danmaku.warned[advice.Ad]; ok && previous == advice {
			continue
		}
		if _, known := e.danmaku.warned[advice.Ad]; !known && len(e.danmaku.warned) >= timeline.MaxSegments {
			clear(e.danmaku.warned)
		}
		e.danmaku.warned[advice.Ad] = advice
		warnings = append(warnings, advice)
	}
	status.Ads = warnings
	return status
}

func (p *bilijump) logDanmakuWarnings(task taskStatus, status *danmakuStatus) {
	if status == nil {
		return
	}
	for _, advice := range status.Ads {
		fields := log.Fields{"ad_start": videoTimestamp(advice.Ad.Start), "ad_end": videoTimestamp(advice.Ad.End), "returned_segments": segmentNumbers(status.ReturnedSegments), "playback": "unknown"}
		if len(status.ClosedSegments) > 0 {
			fields["closed_segments"] = segmentNumbers(status.ClosedSegments)
		}
		message := "all overlapping danmaku segments already returned without a skip cue; cannot update those responses"
		if advice.State == "late_partial" {
			message = "ad start segment already returned without a skip cue; waiting for a later overlapping segment"
			fields["next_segment"], fields["cue_at"] = advice.Segment, videoTimestamp(advice.CueAt)
		} else {
			fields["hint"] = "Seek to " + videoTimestamp(advice.Ad.End) + " manually if needed; fresh danmaku requests can still receive cues"
		}
		p.logTask(log.WarnLevel, message, task, fields)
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
	return &copy
}
