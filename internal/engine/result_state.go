// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
)

// Only ASR has bounded coverage. Legacy results and native subtitles carry no endpoint.
func (e *entry) asrEndMS() uint64 {
	if e.Source == "cache" || e.Source == "cloud" || e.TranscriptSource != "" && e.TranscriptSource != "bilibili" {
		return e.RecognitionWindow.End
	}
	return 0
}

func asrCoversDuration(endMS uint64, duration float64) bool {
	return endMS == 0 || endMS <= timeline.SegmentMillis && timeline.ValidDuration(duration) && duration <= float64(endMS)/1000
}

// Caller holds p.mu. Local task state never republishes a removed cache record.
func (p *bilijump) cachedEntryLocked(key string, now time.Time) *entry {
	record := p.results.lookup(key, now)
	if record == nil {
		return nil
	}
	value := record.Result()
	state := &entry{done: make(chan struct{}), State: stateSuccess, Source: "cache", Duration: value.Duration,
		Ads: len(value.Ads), ads: value.Ads, expires: value.Expires, used: now, result: record, RecognitionWindow: timeline.Window{End: value.ASREndMS}}
	if value.Duration != 0 {
		state.MetadataSource = "local_cache"
	}
	if shortVideo(value.Duration) {
		state.State, state.Reason = stateSkipped, "short_video"
		state.ads, state.Ads = []timeline.Segment{}, 0
	}
	p.applyMetadataLocked(key, state)
	if state.Duration != value.Duration {
		p.updateResultLocked(state)
	}
	if state.State == stateSkipped && !shortVideo(state.Duration) || state.State != statePartial && !state.result.Valid() || state.playbackPolicy().mode == skipInvalidResult {
		return nil
	}
	close(state.done)
	return state
}

// Only a newly completed attempt starts a new result lifetime.
func (p *bilijump) rememberResultLocked(key string, state *entry) {
	if p.results == nil || state.State != stateSuccess && state.State != stateSkipped || state.Source == "cache" && state.result != nil {
		return
	}
	result := cachedResult{Ads: state.ads, CompletedAt: state.FinishedAt, Expires: state.expires, Duration: state.Duration}
	if state.State == stateSuccess {
		result.ASREndMS = state.asrEndMS()
	}
	state.result = p.results.publish(key, result)
}

// Metadata may revise the current result, but cannot recover an evicted or revoked one.
func (p *bilijump) updateResultLocked(state *entry) {
	if state.State == stateSuccess && !asrCoversDuration(state.asrEndMS(), state.Duration) {
		if state.result != nil && !p.results.invalidate(state.result) {
			return // Another generation already revoked it; do not revive even its prefix.
		}
		state.State, state.result = statePartial, nil
		state.recordRecognition(state.ads, state.expires, true)
		return
	}
	if state.result == nil || state.State != stateSuccess && state.State != stateSkipped {
		return
	}
	if state.State == stateSkipped && !shortVideo(state.Duration) {
		p.results.invalidate(state.result)
		return
	}
	if next := p.results.revise(state.result, state.Duration); next != nil {
		state.result = next
	}
}
