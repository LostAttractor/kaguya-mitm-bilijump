// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"math"
	"slices"
	"time"

	"example.com/dae-mitm-bilijump/internal/biliwire"
	"example.com/dae-mitm-bilijump/internal/timeline"
)

const (
	recognitionSpan       = 6 * time.Minute // Match legacy danmaku segments.
	noRecognitionPosition = ^uint64(0)
)

type recognitionResult struct {
	window          timeline.Window
	ads             []timeline.Segment
	expires         time.Time
	complete        bool
	failed          bool // Non-retryable failure of this block, independent of the latest task.
	durationFailure *durationRequirement
}

func recognitionPosition(request biliwire.DMRequest) uint64 {
	window := request.Window()
	if !window.Valid() {
		return noRecognitionPosition
	}
	if request.PullMode != 0 && request.PE == 0 && request.PS > 0 {
		if request.PS < window.Start || request.PS >= window.End {
			return noRecognitionPosition
		}
		return request.PS
	}
	return window.Start
}

func recognitionWindow(position uint64, duration float64) timeline.Window {
	span := uint64(recognitionSpan.Milliseconds())
	window := timeline.Window{Start: position / span * span, End: (position/span + 1) * span}
	if timeline.ValidDuration(duration) {
		window.End = min(window.End, uint64(math.Ceil(duration*1000)))
	}
	return window
}

// Caller holds p.mu. Only the latest current/next demand is retained, not a queue of seeks.
func (e *entry) nextRecognition(now time.Time, refresh bool) (uint64, bool) {
	for at := e.demand.Start; at < e.demand.End; at += uint64(recognitionSpan.Milliseconds()) {
		window := recognitionWindow(at, e.Duration)
		if !window.Valid() {
			break
		}
		if e.recognitionReady(window, now, refresh) {
			continue
		}
		return at, true
	}
	return 0, false
}

// Caller holds p.mu. Each result keeps its own age when the next task starts.
func (e *entry) advertisements() []timeline.Segment {
	if e.result != nil && !e.result.Valid() || e.State == stateSuccess && !time.Now().Before(e.expires) {
		return nil
	}
	if len(e.blocks) == 0 && (e.State == stateSuccess || !e.RecognitionWindow.Valid()) {
		return e.ads
	}
	var ads []timeline.Segment
	now := time.Now()
	for _, result := range e.blocks {
		if now.Before(result.expires) {
			ads = append(ads, result.ads...)
		}
	}
	if len(ads) == 0 {
		return []timeline.Segment{}
	}
	// Two adjacent blocks may report the same passage in their context.
	merged, err := timeline.Normalize(ads, e.Duration)
	if err != nil {
		return ads // playbackPolicy rejects invalid intervals rather than hiding them.
	}
	return merged
}

// 调用方持有 p.mu；只为最新需求的当前与下一块保留结果及已尝试标记。
func (e *entry) recordRecognition(ads []timeline.Segment, expires time.Time, complete bool) {
	if !e.demand.Valid() {
		e.demand = e.RecognitionWindow
	}
	previous := e.blocks
	e.blocks = nil
	for at := e.demand.Start; at < e.demand.End; at += uint64(recognitionSpan.Milliseconds()) {
		window := recognitionWindow(at, e.Duration)
		if !window.Valid() {
			break
		}
		attempted := at >= e.RecognitionWindow.Start && at < e.RecognitionWindow.End
		if attempted {
			window.End = min(window.End, e.RecognitionWindow.End)
		}
		block := recognitionResult{window: window, expires: expires}
		old := slices.IndexFunc(previous, func(result recognitionResult) bool { return result.window.Start == at })
		if old >= 0 && (!attempted || e.FinishedAt.Before(previous[old].expires)) {
			block = previous[old]
			if !e.FinishedAt.Before(block.expires) {
				block.ads = nil // 只留已尝试标记，不能让后台任务刷新过期内容。
			}
		}
		incoming := make([]timeline.Segment, 0)
		for _, ad := range ads {
			if ad.Start < float64(window.End)/1000 && ad.End > float64(window.Start)/1000 {
				incoming = append(incoming, ad)
			}
		}
		if attempted && complete {
			block = recognitionResult{window: window, ads: incoming, expires: expires, complete: true}
		} else {
			if attempted {
				block.failed = e.State == stateFailed
				block.durationFailure = e.durationFailure
			}
			if len(incoming) > 0 {
				if merged, err := timeline.Normalize(append(slices.Clone(block.ads), incoming...), e.Duration); err == nil {
					block.ads = merged
				}
			}
			if expires.Before(block.expires) {
				block.expires = expires
			}
		}
		if block.complete || block.failed || block.durationFailure != nil || len(block.ads) > 0 {
			e.blocks = append(e.blocks, block)
		}
	}
}

func (p *bilijump) advanceRecognition(key, cookie string, video biliwire.Video, owner *entry, delivered timeline.Window) {
	p.mu.Lock()
	state := p.entries[key]
	if state == nil || state != owner || !delivered.Valid() || state.demand.Start != recognitionWindow(delivered.Start, 0).Start || shortVideo(state.Duration) || state.State == stateSuccess || p.stopped {
		p.mu.Unlock()
		return
	}
	state.demand = recognitionWindow(delivered.Start, 0)
	state.demand.End += uint64(recognitionSpan.Milliseconds())
	p.mu.Unlock()
	p.enqueueKey(key, cookie, video, noRecognitionPosition)
}

func (e *entry) recognitionReady(window timeline.Window, now time.Time, refresh bool) bool {
	inAttempt := e.RecognitionWindow.Valid() && window.Start >= e.RecognitionWindow.Start && window.Start < e.RecognitionWindow.End
	if inAttempt && (e.State == stateFailed || e.State == stateRetryWait) && e.durationFailure.satisfied(e.Duration) {
		return false
	}
	if slices.ContainsFunc(e.blocks, func(result recognitionResult) bool {
		return result.window.Start == window.Start && result.durationFailure.satisfied(e.Duration)
	}) {
		return false
	}
	return slices.ContainsFunc(e.blocks, func(result recognitionResult) bool {
		if result.window.Start != window.Start {
			return false
		}
		if !refresh {
			// 后续任务只消费一次授权；只有新请求可刷新已尝试的块。
			return result.complete || result.failed
		}
		return now.Before(result.expires) && (result.failed || result.complete && result.window == window && timeline.Validate(result.ads, e.Duration) == nil)
	}) || e.State == stateFailed && inAttempt && now.Before(e.expires)
}

func (p *bilijump) recognitionTarget(task *job, duration float64) (timeline.Window, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	window := recognitionWindow(task.entry.position, duration)
	if !window.Valid() {
		return timeline.Window{}, &failure{kind: "recognition_position", message: "requested recognition position exceeds video duration"}
	}
	task.entry.RecognitionWindow = window
	return window, nil
}
