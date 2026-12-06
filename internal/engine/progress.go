// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"cmp"
	"context"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	log "github.com/sirupsen/logrus"
)

type clientPlayback uint8

const (
	clientUnknown clientPlayback = iota
	clientAirborne
	clientChapters
)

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

func progressVideo(payload []byte) (biliwire.Video, bool) {
	aid, aidOK := biliwire.Number(payload, 1)
	cid, cidOK := biliwire.Number(payload, 2)
	return biliwire.Video{Aid: aid, CID: cid}, aidOK && cidOK && aid > 0 && aid <= math.MaxInt64 && cid > 0 && cid <= math.MaxInt64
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

type responseBackup struct {
	raw      *membuffer.View
	head     http.Response
	delivery plugin.Delivery
}

// After ReadResponse the body is replayable and the upstream trailers are complete.
func backupResponse(response *plugin.Response) *responseBackup {
	ctx := context.Background()
	if response.Head.Request != nil {
		ctx = response.Head.Request.Context()
	}
	raw, err := response.Body().Snapshot(ctx, biliwire.MaxBody)
	if err != nil {
		raw.Close()
		return nil
	}
	head := *response.Head
	head.Header, head.Trailer = head.Header.Clone(), head.Trailer.Clone()
	head.TransferEncoding = slices.Clone(head.TransferEncoding)
	return &responseBackup{raw: raw, head: head, delivery: response.Delivery()}
}

func (b *responseBackup) restore(response *plugin.Response) {
	// Only the provisional memory body is closed; upstream is already closed.
	_ = response.Body().Replace(b.raw)
	*response.Head = b.head
	_ = response.SetDelivery(b.delivery)
}

// ViewProgress consumes existing results and may perform or await a bounded
// read-only shared cloud cache lookup. It never queues ASR/LLM recognition or
// fetches missing Bilibili video metadata.
func (p *bilijump) rewriteProgress(r *http.Request, response *plugin.Response, info interceptedRequest, source, cookie string, started time.Time) {
	decoded, ok := biliwire.ReadResponse(response)
	if !ok {
		return
	}
	defer decoded.Close()

	key := p.taskKey(source, cookie, info.video)
	p.results.load()
	cloudState := p.resolveProgressCloud(r.Context(), key, info.video, started)

	p.mu.Lock()
	now := time.Now()
	original := p.entries[key]
	state := original
	var progress *danmakuProgress
	var originalDuration float64
	if original != nil {
		progress = original.beginDelivery(now, clientChapters)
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
	if p.stopped || len(ads) == 0 || r.Context().Err() != nil {
		p.mu.Unlock()
		return
	}
	duration := state.Duration
	p.mu.Unlock()

	payload := decoded.Payload()
	updated, ok := biliwire.AdvertisementChapters(payload, info.path == viewUniteProgressPath, ads, duration)
	if !ok {
		if p.log != nil {
			p.log.WithFields(log.Fields{"bvid": bvidForAid(info.video.Aid), "cid": info.video.CID, "unite": info.path == viewUniteProgressPath}).Debug("ViewProgress chapters skipped; payload incompatible or out of budget")
		}
		return
	}
	if progress != nil {
		progress.releaseMu.Lock()
		defer progress.releaseMu.Unlock()
	}
	var backup *responseBackup
	// Installation is provisional: Close may call status or change result validity.
	if !bytes.Equal(payload, updated) {
		backup = backupResponse(response)
		if backup == nil {
			return
		}
		defer backup.raw.Close()
		if !biliwire.WriteResponse(response, p.budget, updated) {
			return
		}
	}
	p.mu.Lock()
	p.applyMetadataLocked(key, state)
	now = time.Now()
	valid := !p.stopped && r.Context().Err() == nil && p.entries[key] == original && state.Duration == duration && slices.Equal(state.chapterAds(now), ads)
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
		if backup != nil {
			backup.restore(response)
		}
		return
	}
	if attach {
		state.AID, state.CID, state.BVID = info.video.Aid, info.video.CID, bvidForAid(info.video.Aid)
		if original != nil {
			state.danmaku = original.danmaku
			for _, observation := range state.danmaku {
				if observation != nil {
					observation.owner = state
				}
			}
		}
		delete(p.entries, victim)
		p.entries[key] = state
		if state.result == nil {
			p.rememberResultLocked(key, state)
		}
		original = state
	}
	progress = original.beginDelivery(now, clientChapters)
	progress.chaptersReturnedAt = now
	original.used = now
	snapshot := original.snapshot()
	p.mu.Unlock()
	p.logTask(log.InfoLevel, "advertisement chapters added to ViewProgress", snapshot, log.Fields{"chapters_ads": len(ads), "unite": info.path == viewUniteProgressPath})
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
	state := original
	var cacheReady <-chan struct{}
	var knownDuration float64
	if original != nil {
		p.applyMetadataLocked(key, original)
		knownDuration = original.Duration
		cacheReady = original.cacheReady
	} else if meta, ok := p.metadata[key]; ok && now.Before(meta.expires) {
		knownDuration = meta.Duration
	}
	var cached *entry
	if len(state.chapterAds(now)) == 0 {
		cached = p.cachedEntryLocked(key, now)
		state = cached
	}
	hasAds := len(state.chapterAds(now)) > 0
	stopped := p.stopped
	canQuery := !stopped && !hasAds && cached == nil && cacheReady == nil && (original == nil || original.State == stateObserved) && !shortVideo(knownDuration)
	p.mu.Unlock()
	if stopped || hasAds {
		return nil
	}
	if cacheReady != nil {
		waitDanmaku(ctx, deadline, cacheReady)
		return nil
	}
	if !canQuery {
		return nil
	}
	client := p.isolatedClient()
	cloudCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	ads, row, hit, err := p.lookupCloud(cloudCtx, client, video.CID)

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped || ctx.Err() != nil {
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
	if hit && shortVideo(duration) {
		return nil
	}
	if hit && !timeline.ValidDuration(duration) {
		// Leave full duration resolution to the danmaku worker without making
		// extra Bilibili API calls from ViewProgress.
		return nil
	}
	if hit && !asrCoversDuration(row.asrEndMS, duration) {
		hit = false
	}
	if hit {
		if validationErr := validateAdvertisementDuration(ads, duration); validationErr != nil {
			hit, err = false, validationErr
		}
	}
	switch {
	case err != nil:
		p.cloud.ReadFailed++
		return nil
	case !hit:
		p.cloud.Misses++
		return nil
	default:
		p.cloud.Hits++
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
	if len(ads) == 0 && (original == nil || original.State == stateObserved) {
		if victim, ok := p.cacheVictimLocked(key); ok {
			if original != nil {
				cloudState.danmaku = original.danmaku
				for _, observation := range cloudState.danmaku {
					if observation != nil {
						observation.owner = cloudState
					}
				}
			}
			delete(p.entries, victim)
			p.entries[key] = cloudState
			p.rememberResultLocked(key, cloudState)
		}
	}
	return cloudState
}
