// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"context"
	"net/http"
	"time"

	"example.com/dae-mitm-bilijump/internal/biliwire"
	"example.com/dae-mitm-bilijump/internal/timeline"
	log "github.com/sirupsen/logrus"
)

// Match the upstream extension's strict duration < 120 check:
// https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/BilibiliAiSkip/content.js
const shortVideoSeconds = 120

const advertisementVideoFraction = 0.8

const (
	skipAutomatic       = "automatic"
	skipAdvertisement   = "manual_advertisement"
	skipUnknownDuration = "manual_unknown_duration"
	skipShortVideo      = "short_video"
	skipInvalidResult   = "invalid_result"
	skipPartialResult   = "manual_partial"
	skipManualChapters  = "manual_chapters"
)

func shortVideo(duration float64) bool {
	return timeline.ValidDuration(duration) && duration < shortVideoSeconds
}

func (p *bilijump) taskIsShort(task *job) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return shortVideo(task.entry.Duration)
}

type playbackPolicy struct {
	mode     string
	content  string
	fraction float64
}

// Caller holds p.mu. Ads have been normalized and merged at their input boundary.
// Derive delivery policy from the current duration, including late App metadata.
func (e *entry) playbackPolicy() playbackPolicy {
	if e.result != nil && !e.result.Valid() {
		return playbackPolicy{mode: skipInvalidResult}
	}
	if shortVideo(e.Duration) {
		return playbackPolicy{mode: skipShortVideo}
	}
	ads := e.advertisements()
	if e.State != stateSuccess && len(e.blocks) == 0 || len(ads) == 0 {
		return playbackPolicy{}
	}
	if timeline.Validate(ads, e.Duration) != nil {
		return playbackPolicy{mode: skipInvalidResult}
	}
	var fraction float64
	if e.State == stateSuccess && timeline.ValidDuration(e.Duration) {
		for _, ad := range ads {
			fraction += ad.End - ad.Start
		}
		fraction /= e.Duration
	}
	if e.danmaku != nil && e.danmaku.chapterOnly {
		return playbackPolicy{mode: skipManualChapters, fraction: fraction}
	}
	if e.State != stateSuccess {
		return playbackPolicy{mode: skipPartialResult, content: biliwire.ManualCueText}
	}
	if !timeline.ValidDuration(e.Duration) {
		return playbackPolicy{mode: skipUnknownDuration, content: biliwire.ManualCueText}
	}
	if fraction >= advertisementVideoFraction {
		return playbackPolicy{mode: skipAdvertisement, content: biliwire.AdvertisementCueText, fraction: fraction}
	}
	return playbackPolicy{mode: skipAutomatic, content: biliwire.AutomaticCueText, fraction: fraction}
}

// Caller holds p.mu. Reporting and response construction use the same policy.
func (e *entry) snapshot() taskStatus {
	status := e.taskStatus
	if len(e.blocks) > 0 {
		status.Ads = len(e.advertisements())
		for _, block := range e.blocks {
			if block.complete && time.Now().Before(block.expires) && timeline.Validate(block.ads, e.Duration) == nil {
				status.ReadyWindows = append(status.ReadyWindows, block.window)
			}
		}
	}
	policy := e.playbackPolicy()
	status.SkipMode, status.AdFraction = policy.mode, policy.fraction
	return status
}

// A shared or old disk result can lack duration. Resolve it once, reusing App
// metadata first. A failed lookup retains the advertisement result for manual
// delivery; later App metadata can still select automatic or advertisement mode.
func (p *bilijump) resolveResultDuration(ctx context.Context, client *http.Client, task *job, ads []timeline.Segment) []timeline.Segment {
	ctx, cancel := context.WithTimeout(ctx, p.conf.TaskTimeout)
	defer cancel()
	if len(ads) == 0 {
		return ads
	}
	_, err := p.videoMetadata(ctx, client, task)
	p.mu.Lock()
	task.entry.durationChecked = true
	if err != nil {
		task.entry.MetadataError = err.Error()
	}
	snapshot := task.entry.snapshot()
	p.mu.Unlock()
	if err != nil {
		p.logTask(log.WarnLevel, "video duration unavailable; retaining advertisement result for manual skipping", snapshot, log.Fields{"error": err.Error()})
	}
	return ads
}
