// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"context"
	"net/http"
	"time"

	"example.com/dae-mitm-bilijump/internal/biliwire"
	"example.com/dae-mitm-bilijump/internal/timeline"
	"github.com/daeuniverse/dae/component/plugin"
	log "github.com/sirupsen/logrus"
)

const (
	danmakuInterval = 15 * time.Second
	danmakuPrefix   = 2 * time.Minute
)

func (p *bilijump) processDanmaku(r *http.Request, response *plugin.Response, info interceptedRequest, started time.Time, progress *danmakuProgress, cacheKey [32]byte) (delivered timeline.Window) {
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
			result := message.Inject(response, info.video.CID, nil, nil, "", p.budget)
			p.recordDanmaku(progress, request.Index, result)
			if !result.Closed {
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
	snapshot := active.snapshot()
	var ads, pending []timeline.Segment
	delivery := active.result
	if policy.content != "" && r.Context().Err() == nil {
		ads = active.advertisements()
		pending = progress.pendingAds(ads, message.Window())
	}
	p.mu.Unlock()
	if r.Context().Err() != nil || delivery != nil && !delivery.Valid() {
		ads, pending = nil, nil
	}
	result := message.Inject(response, info.video.CID, pending, ads, policy.content, p.budget)
	if result.Added > 0 {
		p.mu.Lock()
		p.totals.Injected += uint64(result.Added)
		p.mu.Unlock()
		p.logTask(log.InfoLevel, "airborne cues added to danmaku", snapshot, log.Fields{"segment": request.Index, "start_ms": result.Window.Start, "end_ms": result.Window.End, "cues": result.Added, "continuation_cues": result.Continuations})
	}
	if r.Context().Err() == nil {
		if result.Window.End < window.End {
			p.mu.Lock()
			if !p.stopped {
				p.danmakuCache.put(cacheKey, payload, window, time.Now(), p.conf.CacheEntries, p.budget)
			}
			p.mu.Unlock()
		}
		p.recordDanmaku(progress, request.Index, result)
		if !result.Closed {
			delivered = result.Window
		}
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
