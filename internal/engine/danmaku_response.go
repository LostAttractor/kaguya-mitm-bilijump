// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	log "github.com/sirupsen/logrus"
)

const (
	danmakuInterval = 15 * time.Second
	danmakuPrefix   = 2 * time.Minute
)

func (p *bilijump) processDanmaku(r *http.Request, response *plugin.Response, info interceptedRequest, started time.Time, key string, progress *danmakuProgress, cacheKey [32]byte) (delivered timeline.Window, owner *entry) {
	if r.Context().Err() != nil {
		return
	}
	decoded, ok := biliwire.ReadResponse(response)
	if !ok {
		return
	}
	defer decoded.Close()
	payload := decoded.Payload()
	request := info.danmaku
	rules, valid := biliwire.SegmentRules(payload)
	window, known := biliwire.ResponseWindow(request, rules)
	if !valid || !known {
		return
	}
	message := biliwire.ParseDanmaku(payload, window)
	if message == nil {
		return
	}
	if info.client == clientChapters {
		progress.releaseMu.Lock()
		defer progress.releaseMu.Unlock()
		if r.Context().Err() == nil {
			result := message.OriginalResult()
			owner = p.recordDanmaku(progress, request.Index, result)
			if owner != nil && !result.Closed {
				delivered = result.Window
			}
		}
		return
	}
	initial := request.PullMode != 0 && request.PE == 0 && len(rules) > 0
	if request.PullMode == 0 {
		p.mu.Lock()
		done := progress.owner.done
		p.mu.Unlock()
		// Fixed six-minute segments cannot use the adaptive partition table.
		waitDanmaku(r.Context(), started.Add(p.conf.WaitTimeout), done)
	} else if initial {
		p.mu.Lock()
		cacheReady := progress.owner.cacheReady
		p.mu.Unlock()
		// Give the shared lookup its own bounded opportunity, without waiting
		// for a model on cache misses. The budget includes upstream latency.
		waitDanmaku(r.Context(), started.Add(p.conf.CloudTimeout), cacheReady)
	}
	if r.Context().Err() != nil {
		return
	}
	original := message
	if initial {
		p.mu.Lock()
		pending := !progress.owner.finished() && !shortVideo(progress.owner.Duration)
		p.mu.Unlock()
		if pending {
			// iOS chooses all later intervals from the first partition table.
			// Add only a short prefix; explicit PS/PE requests remain complete.
			message = message.SubdividePrefix(uint64(danmakuInterval.Milliseconds()), uint64(danmakuPrefix.Milliseconds()), rules)
		}
	}
	progress.releaseMu.Lock()
	defer progress.releaseMu.Unlock()
	p.mu.Lock()
	active := progress.owner
	policy := active.playbackPolicy()
	if active.finished() || policy.mode == skipShortVideo {
		// Recognition can finish while preparing a different table. Prefer
		// the original response and its full cue range whenever it is ready.
		message = original
	}
	duration := active.Duration
	var ads, pending []timeline.Segment
	record := active.result
	if policy.content != "" {
		ads = slices.Clone(active.advertisements())
		pending = progress.pendingAds(ads, message.Window())
	}
	p.mu.Unlock()
	result := original.OriginalResult()
	var backup *responseBackup
	if (message != original || len(ads) > 0) && r.Context().Err() == nil {
		backup = backupResponse(response)
		if backup != nil {
			defer backup.raw.Close()
			result = message.Inject(response, info.video.CID, pending, ads, policy.content, p.budget)
		}
	}
	// Replace closes upstream without p.mu. Decide what was delivered only after its callbacks.
	p.mu.Lock()
	now := time.Now()
	live := !p.stopped && r.Context().Err() == nil && p.entries[key] == active && progress.owner == active &&
		active.danmaku[progress.slot] == progress && now.Sub(progress.lastActivity()) <= danmakuIdleTTL
	if result.Rewritten {
		valid := live && active.Duration == duration && active.result == record && (record == nil || record.Valid()) &&
			(message == original || !active.finished()) && active.playbackPolicy().content == policy.content &&
			(policy.content == "" || slices.Equal(active.advertisements(), ads))
		if !valid {
			backup.restore(response)
			result = original.OriginalResult()
		}
	}
	if !live {
		p.mu.Unlock()
		return
	}
	p.totals.Injected += uint64(result.Added)
	if result.Window.End < window.End {
		p.danmakuCache.put(cacheKey, payload, window, now, p.conf.CacheEntries, p.budget)
	}
	snapshot, warnings := p.recordDanmakuLocked(progress, request.Index, result)
	p.mu.Unlock()
	p.logDanmakuWarnings(snapshot, warnings)
	if result.Added > 0 {
		p.logTask(log.InfoLevel, "airborne cues added to danmaku", snapshot, log.Fields{"segment": request.Index, "start_ms": result.Window.Start, "end_ms": result.Window.End, "cues": result.Added, "continuation_cues": result.Continuations})
	}
	if !result.Closed {
		delivered, owner = result.Window, active
	}
	return
}

func waitDanmaku(ctx context.Context, deadline time.Time, ready <-chan struct{}) {
	if ready == nil || ctx.Err() != nil {
		return
	}
	if wait := time.Until(deadline); wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ready:
		case <-timer.C:
		case <-ctx.Done():
		}
	}
}
