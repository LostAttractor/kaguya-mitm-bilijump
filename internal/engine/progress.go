// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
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

// ViewProgress only consumes existing results. It never queues recognition,
// fetches duration, or waits for a model to populate this response.
func (p *bilijump) rewriteProgress(r *http.Request, response *plugin.Response, info interceptedRequest, source, cookie string) {
	decoded, ok := biliwire.ReadResponse(response)
	if !ok {
		return
	}
	defer decoded.Close()

	key := p.taskKey(source, cookie, info.video)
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
	defer p.mu.Unlock()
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
		original = state
	}
	progress = original.beginDelivery(now, clientChapters)
	progress.chaptersReturnedAt = now
	original.used = now
}
