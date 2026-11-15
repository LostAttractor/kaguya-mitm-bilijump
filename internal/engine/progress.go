// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"bytes"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"example.com/dae-mitm-bilijump/internal/biliwire"
	"example.com/dae-mitm-bilijump/internal/timeline"
	"github.com/daeuniverse/dae/component/plugin"
)

type clientPlayback uint8

const (
	clientUnknown clientPlayback = iota
	clientAirborne
	clientChapters
)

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
	if state != nil {
		state.beginDelivery(now).chapterOnly = true
		p.applyMetadataLocked(key, state)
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
	p.mu.Lock()
	valid := !p.stopped && r.Context().Err() == nil && p.entries[key] == original && state.Duration == duration && slices.Equal(state.chapterAds(time.Now()), ads)
	p.mu.Unlock()
	// Replacing a body closes its upstream source, which may call back into status.
	if !valid || !bytes.Equal(payload, updated) && !biliwire.WriteResponse(response, p.budget, updated) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped || r.Context().Err() != nil || p.entries[key] != original {
		return
	}
	attach := original == nil || state != original && original.finished()
	var victim string
	if attach {
		var available bool
		victim, available = p.cacheVictimLocked(key)
		if !available {
			return
		}
	}
	if attach {
		state.AID, state.CID, state.BVID = info.video.Aid, info.video.CID, bvidForAid(info.video.Aid)
		if original != nil {
			state.danmaku = original.danmaku
			if state.danmaku != nil {
				state.danmaku.owner = state
			}
		}
		delete(p.entries, victim)
		p.entries[key] = state
		original = state
	}
	now = time.Now()
	progress := original.beginDelivery(now)
	progress.chapterOnly, progress.chaptersReturnedAt = true, now
	original.used = now
}
