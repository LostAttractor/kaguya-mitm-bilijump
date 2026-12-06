// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	log "github.com/sirupsen/logrus"
)

type clientPlayback uint8

const (
	clientUnknown clientPlayback = iota
	clientAirborne
	clientChapters
)

func (c clientPlayback) String() string {
	switch c {
	case clientAirborne:
		return "airborne"
	case clientChapters:
		return "chapters"
	default:
		return "unknown"
	}
}

func deliverySlot(client clientPlayback) int {
	if client == clientChapters {
		return 1
	}
	return 0
}

// iOS universal 9.17+ requires signed Chronos resources. Other editions do not
// share its build numbering; their existing exact resource mappings stay separate.
func playbackClient(userAgent string) clientPlayback {
	mode := clientUnknown
	seen := false
	for token := range strings.FieldsSeq(userAgent) {
		if !strings.HasPrefix(token, "bili-") {
			continue
		}
		if seen {
			return clientUnknown
		}
		seen = true
		variant, build, ok := strings.Cut(token, "/")
		if !ok || build == "" {
			return clientUnknown
		}
		for _, c := range build {
			if c < '0' || c > '9' {
				return clientUnknown
			}
		}
		version, err := strconv.ParseUint(build, 10, 32)
		if err != nil || version == 0 {
			return clientUnknown
		}
		switch variant {
		case "bili-universal":
			mode = clientAirborne
			if version >= 91700000 {
				mode = clientChapters
			}
		case "bili-hd", "bili-hd2", "bili-inter":
			mode = clientAirborne
		default:
			return clientUnknown
		}
	}
	return mode
}

// Caller holds p.mu. Full results expire as a unit; retained partial blocks
// keep their independent lifetimes while a later task is running.
func (e *entry) chapterAds(now time.Time) []timeline.Segment {
	if e == nil || !timeline.ValidDuration(e.Duration) || shortVideo(e.Duration) || e.result != nil && !e.result.Valid() {
		return nil
	}
	if e.State == stateSuccess && !now.Before(e.expires) {
		return nil
	}
	if e.State != stateSuccess && len(e.blocks) == 0 {
		return nil
	}
	ads := e.advertisements()
	if timeline.Validate(ads, e.Duration) != nil {
		return nil
	}
	return ads
}

// ViewProgress consumes existing results and may perform or await a bounded
// read-only shared cloud cache lookup. It never queues ASR/LLM recognition or
// fetches missing Bilibili video metadata.
func (p *bilijump) rewriteProgress(ctx context.Context, logger *log.Entry, tr *plugin.TraceRecorder, response *plugin.HTTPResponse, info interceptedRequest, source, cookie string, started time.Time) {
	if logger == nil {
		logger = p.log
	}
	decoded, ok := biliwire.ReadResponse(response)
	if !ok {
		p.recordTrace(tr, "view_progress", "pass", "pass", "skip:unreadable_progress")
		return
	}
	defer decoded.Close()

	key := p.taskKey(source, cookie, info.video)
	p.results.load()
	cloudState := p.resolveProgressCloud(ctx, key, info.video, started)

	p.mu.Lock()
	now := time.Now()
	original := p.entries[key]
	state := original
	var progress *danmakuProgress
	var originalDuration float64
	if original != nil {
		p.applyMetadataLocked(key, original)
		originalDuration = original.Duration
	}
	if len(state.chapterAds(now)) == 0 {
		state = p.cachedEntryLocked(key, now)
	}
	if len(state.chapterAds(now)) == 0 && cloudState != nil {
		p.applyMetadataLocked(key, cloudState)
		state = cloudState
	}
	ads := slices.Clone(state.chapterAds(now))
	isShort := state != nil && shortVideo(state.Duration) || original != nil && shortVideo(original.Duration)
	if p.stopped || len(ads) == 0 || ctx.Err() != nil {
		p.mu.Unlock()
		reason := "pass:no_chapters"
		if isShort {
			reason = "skip:short_video"
		}
		p.recordTrace(tr, "view_progress", "pass", "pass", reason)
		return
	}
	if original != nil {
		progress = original.beginDelivery(now, clientChapters)
	}
	duration := state.Duration
	p.mu.Unlock()

	payload := decoded.Payload()
	updated, ok := biliwire.AdvertisementChapters(payload, info.path == viewUniteProgressPath, ads, duration)
	if !ok {
		if logger != nil {
			logger.WithFields(log.Fields{"bvid": bvidForAid(info.video.Aid), "cid": info.video.CID, "unite": info.path == viewUniteProgressPath}).Debug("ViewProgress chapters skipped; payload incompatible or out of budget")
		}
		p.recordTrace(tr, "view_progress", "pass", "pass", "skip:chapters_incompatible")
		return
	}
	if progress != nil {
		progress.releaseMu.Lock()
		defer progress.releaseMu.Unlock()
	}
	var checkpoint *plugin.ResponseCheckpoint
	// Installation is provisional: Close may call status or change result validity.
	if !bytes.Equal(payload, updated) {
		var err error
		checkpoint, err = response.Checkpoint(ctx, biliwire.MaxBody)
		if err != nil {
			p.recordTrace(tr, "view_progress", "pass", "pass", "skip:checkpoint_failed")
			return
		}
		defer checkpoint.Close()
		if !biliwire.WriteResponse(response, p.budget, updated) {
			p.recordTrace(tr, "view_progress", "pass", "pass", "skip:write_failed")
			return
		}
	}
	p.mu.Lock()
	p.applyMetadataLocked(key, state)
	now = time.Now()
	valid := !p.stopped && ctx.Err() == nil && p.entries[key] == original && state.Duration == duration && slices.Equal(state.chapterAds(now), ads)
	if original != nil {
		valid = valid && original.Duration == originalDuration && original.danmaku[deliverySlot(clientChapters)] == progress && progress.owner == original && now.Sub(progress.lastActivity()) <= danmakuIdleTTL
	}
	attach := original == nil || state != original && original.finished()
	var victim string
	if valid && attach {
		victim, valid = p.cacheVictimLocked(key)
	}
	if !valid {
		p.mu.Unlock()
		if checkpoint != nil {
			_ = checkpoint.Restore(response)
			p.recordRollback(tr, "view_progress")
		} else {
			p.recordTrace(tr, "view_progress", "pass", "pass", "skip:validation_race")
		}
		return
	}
	if attach {
		state.AID, state.CID, state.BVID = info.video.Aid, info.video.CID, bvidForAid(info.video.Aid)
		p.installEntryLocked(key, victim, state)
		if state == cloudState {
			p.totals.Succeeded++
			p.outcomes.Record("recognition", "succeeded")
		}
		if state.result == nil && p.results.lookup(key, now) == nil {
			p.rememberResultLocked(key, state)
		}
		original = state
	}
	progress = original.beginDelivery(now, clientChapters)
	progress.chaptersReturnedAt = now
	original.used = now
	snapshot := original.snapshot()
	p.mu.Unlock()
	p.recordTrace(tr, "view_progress", "chapters_injected", "injected", "inject:chapters")
	if tr.Enabled() {
		tr.SetAttr("chapter_ads", strconv.Itoa(len(ads)))
	}
	p.logTaskWith(logger, log.InfoLevel, "advertisement chapters added to ViewProgress", snapshot, log.Fields{"chapters_ads": len(ads), "unite": info.path == viewUniteProgressPath})
}

func (p *bilijump) resolveProgressCloud(ctx context.Context, key string, video biliwire.Video, started time.Time) *entry {
	if !p.conf.CloudCache || ctx.Err() != nil {
		return nil
	}
	deadline := started.Add(p.conf.CloudTimeout)
	if time.Until(deadline) <= 0 {
		return nil
	}
	p.mu.Lock()
	now := time.Now()
	original := p.entries[key]
	var cacheReady <-chan struct{}
	var knownDuration float64
	if original != nil {
		p.applyMetadataLocked(key, original)
		knownDuration = original.Duration
		cacheReady = original.cacheReady
	} else if meta, ok := p.metadata[key]; ok && now.Before(meta.expires) {
		knownDuration = meta.Duration
	}
	if p.stopped || reusableProgressResult(original, now) || len(original.chapterAds(now)) > 0 || p.cachedEntryLocked(key, now) != nil {
		p.mu.Unlock()
		return nil
	}
	if lookup := p.progressCloud[key]; lookup != nil {
		p.mu.Unlock()
		waitDanmaku(ctx, deadline, lookup.done)
		select {
		case <-lookup.done:
			return lookup.state
		default:
			return nil
		}
	}
	if cacheReady != nil {
		p.mu.Unlock()
		waitDanmaku(ctx, deadline, cacheReady)
		return nil
	}
	if original != nil && !original.finished() || p.recentCloudMissLocked(key, original, now) || !timeline.ValidDuration(knownDuration) || shortVideo(knownDuration) {
		p.mu.Unlock()
		return nil
	}
	lookup := &progressCloudLookup{done: make(chan struct{})}
	if p.progressCloud == nil {
		p.progressCloud = make(map[string]*progressCloudLookup)
	}
	p.progressCloud[key] = lookup
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		delete(p.progressCloud, key)
		close(lookup.done)
		p.mu.Unlock()
	}()
	cloudCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	lookup.ads, lookup.row, lookup.hit, lookup.err = p.lookupCloud(cloudCtx, p.isolatedClient(), video.CID)

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		lookup.hit, lookup.err = false, context.Canceled
		return nil
	}
	ads, row, hit, err := lookup.ads, lookup.row, lookup.hit, lookup.err
	if err != nil && ctx.Err() != nil {
		return nil
	}
	now = time.Now()
	original = p.entries[key]
	var duration float64
	var title, metaSource string
	if original != nil {
		p.applyMetadataLocked(key, original)
		duration, title, metaSource = original.Duration, original.Title, original.MetadataSource
	} else if meta, ok := p.metadata[key]; ok && now.Before(meta.expires) {
		duration, title, metaSource = meta.Duration, meta.Title, "playback"
	}
	if hit && (shortVideo(duration) || !timeline.ValidDuration(duration)) {
		return nil
	}
	hit, err = p.finishCloudLookupLocked(ads, row, duration, hit, err)
	if err != nil {
		return nil
	}
	if !hit {
		missUntil := now.Add(p.conf.RetryAfter)
		if meta, ok := p.metadata[key]; ok && now.Before(meta.expires) {
			meta.cloudMissUntil = missUntil
			p.metadata[key] = meta
		}
		if original != nil {
			original.cloudMissUntil = missUntil
		}
		return nil
	}
	if reusableProgressResult(original, now) || p.cachedEntryLocked(key, now) != nil {
		return nil
	}
	done := make(chan struct{})
	close(done)
	cloudState := &entry{
		State:             stateSuccess,
		Stage:             "cloud_cache",
		Attempt:           1,
		Source:            "cloud",
		Model:             row.Model,
		AID:               video.Aid,
		BVID:              bvidForAid(video.Aid),
		CID:               video.CID,
		Title:             cmp.Or(title, row.Title),
		MetadataSource:    metaSource,
		Duration:          duration,
		Ads:               len(ads),
		RecognitionWindow: timeline.Window{End: row.asrEndMS},
		FinishedAt:        now,
		ads:               ads,
		expires:           now.Add(p.conf.CacheTTL),
		used:              now,
		done:              done,
	}
	lookup.state = cloudState
	if original == nil || original.finished() {
		// An active worker will publish the same result through its normal completion path.
		p.rememberResultLocked(key, cloudState)
		if victim, ok := p.cacheVictimLocked(key); ok {
			p.installEntryLocked(key, victim, cloudState)
			p.totals.Succeeded++
			p.outcomes.Record("recognition", "succeeded")
		}
	}
	return cloudState
}

// A valid empty result also suppresses a cloud refresh.
func reusableProgressResult(state *entry, now time.Time) bool {
	return state != nil && state.State == stateSuccess && now.Before(state.expires) &&
		asrCoversDuration(state.asrEndMS(), state.Duration) && state.playbackPolicy().mode != skipInvalidResult
}
