// SPDX-License-Identifier: AGPL-3.0-only
package bilijump

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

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
	warned    map[segment]skipAdvice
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
	Ad      segment `json:"ad"`
	State   string  `json:"state"`
	Segment uint64  `json:"segment,omitempty"`
	CueAt   float64 `json:"cue_at,omitempty"`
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
		e.danmaku = &danmakuProgress{owner: e, seen: time.Now(), returned: make(map[uint64]bool), cues: make(map[uint64]uint64), warned: make(map[segment]skipAdvice)}
	}
	return e, e.danmaku
}

// Called with p.mu held. A returned cue in an earlier segment makes a later
// continuation unnecessary. The original segment and repeats of the earliest
// cue's segment remain eligible, including after seeking or reloading.
func (progress *danmakuProgress) pendingAds(ads []segment, index uint64) []segment {
	if progress == nil || progress.owner.danmaku != progress || index <= 1 {
		return ads
	}
	boundary := (index - 1) * 360000
	pending := make([]segment, 0, len(ads))
	for _, ad := range ads {
		at, returned := progress.cues[uint64(math.Floor(ad.End*1000))]
		if ad.Start < float64(boundary)/1000 && returned && at >= uint64(math.Floor(ad.Start*1000)) && at < boundary {
			continue
		}
		pending = append(pending, ad)
	}
	return pending
}

func (p *bilijump) recordDanmaku(progress *danmakuProgress, index uint64, response danmakuResponse) {
	if progress == nil || !response.valid {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// An idle expiry can retire an observation while an old request is in flight.
	if p.stopped || progress.owner.danmaku != progress {
		return
	}
	progress.seen = time.Now()
	progress.returned[index] = response.closed
	for _, cue := range response.cues {
		if previous, ok := progress.cues[cue.end]; ok {
			progress.cues[cue.end] = min(previous, cue.at)
		} else if len(progress.cues) < maxSegments {
			progress.cues[cue.end] = cue.at
		}
	}
	p.warnLateDanmakuLocked(progress.owner)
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

func (progress *danmakuProgress) advice(ad segment) skipAdvice {
	result := skipAdvice{Ad: ad, State: "late_unrecoverable"}
	first := uint64(math.Floor(ad.Start/360)) + 1
	if at, ok := progress.cues[uint64(math.Floor(ad.End*1000))]; ok {
		result.State, result.CueAt, result.Segment = "cue_returned", float64(at)/1000, at/360000+1
		if result.Segment > first {
			result.State = "continuation_returned"
		}
		return result
	}
	for index := first; index <= maxVideoSeconds/360; index++ {
		cue, ok := segmentCue(ad, index)
		if !ok {
			break
		}
		if _, returned := progress.returned[index]; returned {
			continue
		}
		result.State, result.CueAt, result.Segment = "awaiting_segment", float64(cue.at)/1000, index
		if index > first {
			result.State = "late_partial"
		}
		return result
	}
	return result
}

// Called both when recognition completes and when a response is released, so
// completion racing with the handler's readiness snapshot cannot lose a notice.
func (p *bilijump) warnLateDanmakuLocked(e *entry) {
	status := danmakuSnapshot(e, time.Now())
	if status == nil {
		return
	}
	for _, advice := range status.Ads {
		if advice.State != "late_partial" && advice.State != "late_unrecoverable" {
			continue
		}
		if previous, ok := e.danmaku.warned[advice.Ad]; ok && previous == advice {
			continue
		}
		if _, known := e.danmaku.warned[advice.Ad]; !known && len(e.danmaku.warned) >= maxSegments {
			clear(e.danmaku.warned)
		}
		e.danmaku.warned[advice.Ad] = advice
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
		p.logTask(log.WarnLevel, message, e.taskStatus, fields)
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

func segmentNumbers(indices []uint64) string {
	var parts []string
	for i := 0; i < len(indices); i++ {
		first, last := indices[i], indices[i]
		for i+1 < len(indices) && indices[i+1] == last+1 {
			i++
			last = indices[i]
		}
		part := strconv.FormatUint(first, 10)
		if last != first {
			part += "–" + strconv.FormatUint(last, 10)
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ",")
}

func renderDanmaku(tasks []taskReport) string {
	var lines []string
	for _, task := range taskViews(tasks) {
		dm := task.Danmaku
		if dm == nil {
			continue
		}
		line := fmt.Sprintf("%s: returned segments=%s; contiguous through %s", task.identity, segmentNumbers(dm.ReturnedSegments), videoTimestamp(dm.ContiguousThrough))
		if dm.FurthestThrough > dm.ContiguousThrough {
			line += "; furthest boundary " + videoTimestamp(dm.FurthestThrough)
		}
		if len(dm.ClosedSegments) > 0 {
			line += "; closed=" + segmentNumbers(dm.ClosedSegments)
		}
		lines = append(lines, line)
		for _, advice := range dm.Ads {
			var message string
			switch advice.State {
			case "cue_returned":
				message = "cue returned at " + videoTimestamp(advice.CueAt) + "; client execution unconfirmed"
			case "continuation_returned":
				message = "best-effort cue returned at " + videoTimestamp(advice.CueAt) + "; earlier ad portion has no observed cue; client execution unconfirmed"
			case "awaiting_segment":
				message = fmt.Sprintf("waiting for segment %d; cue planned at %s", advice.Segment, videoTimestamp(advice.CueAt))
			case "late_partial":
				message = fmt.Sprintf("start segment already returned without a cue; best effort at %s if segment %d is requested", videoTimestamp(advice.CueAt), advice.Segment)
			case "late_unrecoverable":
				message = "all overlapping segments already returned without a cue; seek manually or request fresh danmaku"
			}
			lines = append(lines, fmt.Sprintf("%s: ad %s–%s: %s", task.identity, videoTimestamp(advice.Ad.Start), videoTimestamp(advice.Ad.End), message))
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "Observed responses only; client playback/cache and jump execution are unknown.\n" + strings.Join(lines, "\n")
}
