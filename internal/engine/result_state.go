// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"time"

	"example.com/dae-mitm-bilijump/internal/timeline"
)

// Caller holds p.mu. Local task state never republishes a removed cache record.
func (p *bilijump) cachedEntryLocked(key string, now time.Time) *entry {
	record := p.results.lookup(key, now)
	if record == nil {
		return nil
	}
	value := record.Result()
	state := &entry{done: make(chan struct{}), State: stateSuccess, Source: "cache", Duration: value.Duration,
		Ads: len(value.Ads), ads: value.Ads, expires: value.Expires, used: now, result: record}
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
	if state.State == stateSkipped && !shortVideo(state.Duration) || !state.result.Valid() || state.playbackPolicy().mode == skipInvalidResult {
		return nil
	}
	close(state.done)
	return state
}

// Only a newly completed attempt starts a new result lifetime.
func (p *bilijump) rememberResultLocked(key string, state *entry) {
	if p.results == nil || state.State != stateSuccess && state.State != stateSkipped {
		return
	}
	state.result = p.results.publish(key, cachedResult{Ads: state.ads, CompletedAt: state.FinishedAt, Expires: state.expires, Duration: state.Duration})
}

// Metadata may revise the current result, but cannot recover an evicted or revoked one.
func (p *bilijump) updateResultLocked(state *entry) {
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
