// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"context"
	"slices"
	"strconv"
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

func (p *bilijump) processDanmaku(ctx context.Context, logger *log.Entry, tr *plugin.TraceRecorder, response *plugin.HTTPResponse, info interceptedRequest, started time.Time, key string, progress *danmakuProgress, cacheKey [32]byte, cached bool) (delivered timeline.Window, owner *entry) {
	if logger == nil {
		logger = p.log
	}
	if ctx.Err() != nil {
		return
	}
	decoded, ok := biliwire.ReadResponse(response)
	if !ok {
		p.recordTrace(tr, "danmaku", "decode_error", "pass", "skip:unreadable_danmaku")
		return
	}
	defer decoded.Close()
	payload := decoded.Payload()
	request := info.danmaku
	rules, valid := biliwire.SegmentRules(payload)
	window, known := biliwire.ResponseWindow(request, rules)
	if !valid || !known {
		p.recordTrace(tr, "danmaku", "decode_error", "pass", "skip:invalid_danmaku_window")
		return
	}
	message := biliwire.ParseDanmaku(payload, window)
	if message == nil {
		p.recordTrace(tr, "danmaku", "decode_error", "pass", "skip:malformed_danmaku")
		return
	}
	if p.chaptersDelivered(progress) {
		progress.releaseMu.Lock()
		defer progress.releaseMu.Unlock()
		if ctx.Err() == nil {
			result := message.OriginalResult()
			owner = p.recordDanmaku(key, progress, request.Index, result)
			if owner != nil && !result.Closed {
				delivered = result.Window
			}
		}
		p.recordTrace(tr, "danmaku", "pass", "pass", "skip:chapters_delivered")
		return
	}
	initial := request.PullMode != 0 && request.PE == 0 && len(rules) > 0
	if request.PullMode == 0 || request.PE == 0 {
		p.mu.Lock()
		done, cacheReady := progress.owner.done, progress.owner.cacheReady
		p.mu.Unlock()
		if request.PullMode == 0 && p.conf.WaitTimeout > 0 {
			// Fixed six-minute segments cannot use the adaptive partition table.
			waitDanmaku(ctx, started.Add(p.conf.WaitTimeout), done)
		} else {
			// Give shared cloud hits a bounded wait without waiting for a model.
			waitDanmaku(ctx, started.Add(p.conf.CloudTimeout), cacheReady)
		}
	}
	if ctx.Err() != nil {
		return
	}
	original := message
	if initial {
		p.mu.Lock()
		pending := !progress.owner.finished() && !shortVideo(progress.owner.Duration) && progress.chaptersReturnedAt.IsZero()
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
	chaptersReturned := !progress.chaptersReturnedAt.IsZero()
	if active.finished() || policy.mode == skipShortVideo || chaptersReturned {
		// Recognition can finish while preparing a different table. Prefer
		// the original response and its full cue range whenever it is ready.
		message = original
	}
	duration := active.Duration
	var ads, pending []timeline.Segment
	record := active.result
	if policy.content != "" && !chaptersReturned {
		ads = slices.Clone(active.advertisements())
		pending = progress.pendingAds(ads, message.Window())
	}
	p.mu.Unlock()
	result := original.OriginalResult()
	var checkpoint *plugin.ResponseCheckpoint
	reminderOnly := info.client == clientChapters
	needsRewrite := message != original || len(pending) > 0 || !reminderOnly && len(ads) > 0
	if needsRewrite && ctx.Err() == nil {
		var err error
		checkpoint, err = response.Checkpoint(ctx, biliwire.MaxBody)
		if err == nil {
			defer checkpoint.Close()
			if reminderOnly {
				result = message.InjectReminders(response, pending, p.budget)
			} else {
				result = message.Inject(response, info.video.CID, pending, ads, policy.content, p.budget)
			}
		}
	}
	// Replace closes upstream without p.mu. Decide what was delivered only after its callbacks.
	p.mu.Lock()
	now := time.Now()
	live := !p.stopped && ctx.Err() == nil && p.entries[key] == active && progress.owner == active &&
		active.danmaku[progress.slot] == progress && now.Sub(progress.lastActivity()) <= danmakuIdleTTL
	restore := false
	if result.Rewritten {
		valid := live && active.Duration == duration && active.result == record && (record == nil || record.Valid()) &&
			(message == original || !active.finished()) && active.playbackPolicy().content == policy.content &&
			progress.chaptersReturnedAt.IsZero() &&
			(policy.content == "" || slices.Equal(active.advertisements(), ads))
		if !valid {
			restore = true
			result = original.OriginalResult()
		}
	}
	if !live {
		p.mu.Unlock()
		if restore && checkpoint != nil {
			_ = checkpoint.Restore(response)
			p.recordRollback(tr, "danmaku")
		}
		return
	}
	p.totals.Injected += uint64(result.Added)
	if result.Window.End < window.End {
		p.danmakuCache.put(cacheKey, payload, window, now, p.conf.CacheEntries, p.budget)
	}
	snapshot, warnings := p.recordDanmakuLocked(progress, request.Index, result)
	p.mu.Unlock()
	if restore && checkpoint != nil {
		_ = checkpoint.Restore(response)
		p.recordRollback(tr, "danmaku")
	}
	p.logDanmakuWarningsWith(logger, snapshot, warnings)
	switch {
	case restore:
	case result.Added > 0:
		p.recordTrace(tr, "danmaku", "injected_airborne", "injected", "inject:airborne")
		if tr.Enabled() {
			tr.SetAttr("cues", strconv.Itoa(result.Added))
			if result.Continuations > 0 {
				tr.SetAttr("continuations", strconv.Itoa(result.Continuations))
			}
		}
		p.logTaskWith(logger, log.InfoLevel, "airborne cues added to danmaku", snapshot, log.Fields{"segment": request.Index, "start_ms": result.Window.Start, "end_ms": result.Window.End, "cues": result.Added, "continuation_cues": result.Continuations})
	case result.Reminders > 0:
		p.recordTrace(tr, "danmaku", "injected_reminder", "injected", "inject:reminder")
		if tr.Enabled() {
			tr.SetAttr("reminders", strconv.Itoa(result.Reminders))
		}
		p.logTaskWith(logger, log.InfoLevel, "ad reminder danmaku added for chapter client", snapshot, log.Fields{"segment": request.Index, "start_ms": result.Window.Start, "end_ms": result.Window.End, "reminders": result.Reminders})
	case result.Rewritten:
		p.recordTrace(tr, "danmaku", "subdivided", "subdivided", "rewrite:subdivide")
	case !cached:
		reason := "pass:no_ads"
		if result.Closed {
			reason = "skip:danmaku_closed"
		} else if policy.mode == skipShortVideo {
			reason = "skip:short_video"
		}
		p.recordTrace(tr, "danmaku", "pass", "pass", reason)
	}
	if !result.Closed {
		delivered, owner = result.Window, active
	}
	return
}

func (p *bilijump) chaptersDelivered(progress *danmakuProgress) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return progress != nil && !progress.chaptersReturnedAt.IsZero()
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
