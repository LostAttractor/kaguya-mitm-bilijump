// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"cmp"
	"context"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/terminaltext"
	"google.golang.org/protobuf/encoding/protowire"
)

const mobileViewPath = "/bilibili.app.view.v1.View/View"

type observedMetadata struct {
	Title          string
	Duration       float64
	AudioURLs      []string
	viewSeconds    bool
	sequence       uint64
	expires        time.Time
	cloudMissUntil time.Time
}

// View cannot distinguish two durations within one whole second; PlayView can.
func (m observedMetadata) durationWith(known float64) float64 {
	if m.viewSeconds && m.Duration == math.Trunc(known) {
		return known
	}
	return m.Duration
}

type videoMetadataResponse struct {
	Code *int `json:"code"`
	Data struct {
		Aid      uint64  `json:"aid"`
		CID      uint64  `json:"cid"`
		Voucher  string  `json:"v_voucher"`
		Title    string  `json:"title"`
		Duration float64 `json:"duration"`
		Videos   int     `json:"videos"`
		Pages    []struct {
			CID      uint64  `json:"cid"`
			Duration float64 `json:"duration"`
		} `json:"pages"`
	} `json:"data"`
}

func (v *videoMetadataResponse) apiCode() *int { return v.Code }

func (v *videoMetadataResponse) apiVoucher() string { return v.Data.Voucher }

// Observations are bound to the same source, credential context and AID/CID as
// recognition. A View response can populate metadata without queuing every P.
func (p *bilijump) recordMetadata(source, cookie string, v biliwire.Video, info observedMetadata) {
	if v.Aid == 0 || v.CID == 0 || !timeline.ValidDuration(info.Duration) {
		return
	}
	info.Title = strings.TrimSpace(terminaltext.Line(info.Title))
	if len(info.Title) > 1024 {
		info.Title = ""
	}
	key := p.taskKey(source, cookie, v)
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return
	}
	now := time.Now()
	for k, old := range p.metadata {
		if !now.Before(old.expires) {
			delete(p.metadata, k)
		}
	}
	if previous, exists := p.metadata[key]; exists {
		info.Title = cmp.Or(info.Title, previous.Title)
		info.Duration = info.durationWith(previous.Duration)
		if len(info.AudioURLs) == 0 {
			info.AudioURLs = previous.AudioURLs
		}
		if info.cloudMissUntil.IsZero() {
			info.cloudMissUntil = previous.cloudMissUntil
		}
	}
	if _, exists := p.metadata[key]; !exists && len(p.metadata) >= p.conf.CacheEntries {
		oldest := ""
		for k, old := range p.metadata {
			if oldest == "" || old.expires.Before(p.metadata[oldest].expires) {
				oldest = k
			}
		}
		delete(p.metadata, oldest)
	}
	info.sequence = p.results.observation()
	info.expires = now.Add(min(10*time.Minute, p.conf.CacheTTL))
	p.metadata[key] = info
	retry := false
	if state := p.entries[key]; state != nil {
		previousDuration := state.Duration
		p.applyMetadataLocked(key, state)
		retry = state.failedAt("video_metadata") || state.canRecoverPolicy() || state.canRecoverDuration()
		if state.Duration != previousDuration {
			p.updateResultLocked(state)
		}
	}
	p.mu.Unlock()
	// Newly observed metadata can recover a failed prerequisite without retrying
	// the rejected endpoint, even while the instance's API cooldown is active.
	if retry {
		p.enqueue(source, cookie, v)
	}
}

func (p *bilijump) applyMetadataLocked(key string, state *entry) {
	info, ok := p.metadata[key]
	if !ok || !time.Now().Before(info.expires) {
		return
	}
	// Private observations must not overwrite a result published by a newer generation.
	if state.result == nil || info.sequence > state.result.sequence {
		if duration := info.durationWith(state.Duration); duration != info.Duration && (state.result == nil || state.result.Valid()) {
			info.Duration = duration
			p.metadata[key] = info
		}
		state.Duration = info.Duration
		state.MetadataSource, state.MetadataError = "playback", ""
	}
	if info.Title != "" && (state.Title == "" || !state.finished()) {
		state.Title = info.Title
	}
}

func (p *bilijump) playbackMetadata(task *job) (observedMetadata, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	state := task.entry
	if !timeline.ValidDuration(state.Duration) {
		return observedMetadata{}, false
	}
	if state.MetadataSource == "playback" {
		p.api.MetadataReused++
	}
	return observedMetadata{Title: state.Title, Duration: state.Duration}, true
}

func (p *bilijump) videoMetadata(ctx context.Context, client *http.Client, task *job) (observedMetadata, error) {
	if info, ok := p.playbackMetadata(task); ok {
		p.stage(task, "playback_metadata")
		return info, nil
	}
	p.stage(task, "video_metadata")
	v := task.video
	query := url.Values{}
	if v.Aid != 0 {
		query.Set("aid", strconv.FormatUint(v.Aid, 10))
	} else {
		query.Set("bvid", v.BVID)
	}
	var view videoMetadataResponse
	if err := p.fetchBiliJSON(ctx, client, "video_metadata", "https://api.bilibili.com/x/web-interface/view?"+query.Encode(), task.cookie, &view); err != nil {
		// The App's response may have arrived while the redundant web lookup was
		// in flight. Reuse it; never issue an immediate second HTTP request.
		if info, ok := p.playbackMetadata(task); ok && ctx.Err() == nil {
			p.stage(task, "playback_metadata")
			return info, nil
		}
		return observedMetadata{}, err
	}
	if view.Code == nil || view.Data.Aid == 0 || v.Aid != 0 && view.Data.Aid != v.Aid || v.Aid == 0 && v.BVID != bvidForAid(view.Data.Aid) {
		return observedMetadata{}, errors.New("video metadata unavailable or identifiers do not match")
	}
	duration := float64(0)
	for _, page := range view.Data.Pages {
		if page.CID == v.CID {
			duration = page.Duration
			break
		}
	}
	// The archive's duration is the sum of all Ps. Never use it for a missing
	// page in a multi-part response.
	if len(view.Data.Pages) == 0 && view.Data.CID == v.CID && view.Data.Videos <= 1 {
		duration = view.Data.Duration
	}
	if !timeline.ValidDuration(duration) {
		return observedMetadata{}, errors.New("video page or duration unavailable")
	}
	p.mu.Lock()
	task.entry.AID = view.Data.Aid
	task.entry.BVID = bvidForAid(view.Data.Aid)
	// An App response can supply a more precise duration while this request is
	// in flight. Keep it, including across the short-video threshold.
	if !timeline.ValidDuration(task.entry.Duration) {
		task.entry.Title = terminaltext.Line(view.Data.Title)
		task.entry.MetadataSource = "web_api"
		task.entry.Duration = duration
	} else if task.entry.MetadataSource == "playback" {
		p.api.MetadataReused++
	}
	if task.entry.Title == "" {
		task.entry.Title = terminaltext.Line(view.Data.Title)
	}
	task.entry.MetadataError = ""
	info := observedMetadata{Title: task.entry.Title, Duration: task.entry.Duration}
	p.mu.Unlock()
	return info, nil
}

// A known singular field must not be duplicated or encoded with another wire
// type. Unknown fields are retained by the response snapshot, not re-encoded.
func (p *bilijump) observePlayback(source, cookie string, v biliwire.Video, path string, response *plugin.HTTPResponse) bool {
	message, ok := biliwire.ReadResponse(response)
	if !ok {
		return false
	}
	defer message.Close()
	payload := message.Payload()
	// PlayViewReply.video_info and PlayViewUniteReply.vod_info both use
	// timelength=3, in milliseconds. This is the requested CID's media length.
	info, ok := biliwire.Bytes(payload, 1)
	if !ok {
		return false
	}
	ms, ok := biliwire.Number(info, 3)
	if !ok || ms == 0 || ms > timeline.MaxVideoSeconds*1000 {
		return false
	}
	if path == playUnitePath {
		raw, found, valid := biliwire.Field(payload, 6, protowire.BytesType)
		if !valid {
			return false
		}
		if found {
			arc, _ := protowire.ConsumeBytes(raw)
			aid, hasAid, validAid := biliwire.OptionalNumber(arc, 2)
			cid, hasCID, validCID := biliwire.OptionalNumber(arc, 3)
			preview, _, validPreview := biliwire.OptionalNumber(arc, 9)
			if !validAid || !validCID || !validPreview || hasAid && aid != v.Aid || hasCID && cid != v.CID || preview != 0 {
				return false
			}
		}
	} else {
		raw, found, valid := biliwire.Field(payload, 8, protowire.BytesType)
		if !valid {
			return false
		}
		if found {
			if limit, _ := protowire.ConsumeBytes(raw); len(limit) > 0 {
				return false
			}
		}
	}
	p.recordMetadata(source, cookie, v, observedMetadata{
		Duration:  float64(ms) / 1000,
		AudioURLs: playbackAudioURLs(info),
	})
	return true
}

// Both VideoInfo and VodInfo place repeated DashItem audio tracks at field 6
// (id=1, base_url=2, backup_url=3, bandwidth=4).
func playbackAudioURLs(info []byte) []string {
	var tracks []audioTrack
	biliwire.Fields(info, func(num protowire.Number, kind protowire.Type, raw []byte) {
		if num != 6 || kind != protowire.BytesType || len(tracks) >= 16 {
			return
		}
		item, _ := protowire.ConsumeBytes(raw)
		id, idOK := biliwire.Number(item, 1)
		if !idOK {
			return
		}
		bw, _, bwOK := biliwire.OptionalNumber(item, 4)
		if !bwOK || id > math.MaxInt || bw > math.MaxInt {
			return
		}
		baseURL, _ := biliwire.Bytes(item, 2)
		var backups []string
		biliwire.Fields(item, func(n protowire.Number, k protowire.Type, val []byte) {
			if n == 3 && k == protowire.BytesType && len(backups) < 8 {
				if u, size := protowire.ConsumeString(val); size >= 0 {
					backups = append(backups, u)
				}
			}
		})
		tracks = append(tracks, audioTrack{
			ID:        int(id),
			BaseURL:   string(baseURL),
			BackupURL: backups,
			Bandwidth: int(bw),
		})
	})
	return selectAudioCandidates(tracks)
}

func (p *bilijump) observeMobileView(source, cookie string, request []byte, response *plugin.HTTPResponse) bool {
	message, ok := biliwire.ReadResponse(response)
	if !ok {
		return false
	}
	defer message.Close()
	payload := message.Payload()
	arc, ok := biliwire.Bytes(payload, 1)
	if !ok {
		return false
	}
	aid, ok := biliwire.Number(arc, 1)
	if !ok || aid == 0 || bvidForAid(aid) == "" {
		return false
	}
	requestAid, _, validRequest := biliwire.OptionalNumber(request, 1)
	if !validRequest {
		return false
	}
	if requestAid != 0 {
		if requestAid != aid {
			return false
		}
	} else if bvid, ok := biliwire.Bytes(request, 2); !ok || string(bvid) != bvidForAid(aid) {
		return false
	}
	title, _ := biliwire.Bytes(arc, 7)
	// ViewReply.pages[].page.duration is in seconds and belongs to that CID;
	// Arc.duration is an archive total and must not be substituted here.
	type pageInfo struct {
		cid      uint64
		duration float64
	}
	pages := make([]pageInfo, 0)
	seen := make(map[uint64]bool)
	ambiguous := false
	valid := biliwire.Fields(payload, func(n protowire.Number, kind protowire.Type, raw []byte) {
		if n != 2 || kind != protowire.BytesType || len(pages) >= 128 {
			return
		}
		wrapper, _ := protowire.ConsumeBytes(raw)
		page, ok := biliwire.Bytes(wrapper, 1)
		if !ok {
			return
		}
		cid, ok := biliwire.Number(page, 1)
		duration, durationOK := biliwire.Number(page, 5)
		if ok && cid > 0 && cid <= math.MaxInt64 && durationOK && duration > 0 && duration <= timeline.MaxVideoSeconds {
			if seen[cid] {
				ambiguous = true
				return
			}
			seen[cid] = true
			pages = append(pages, pageInfo{cid, float64(duration)})
		}
	})
	if !valid || ambiguous || len(pages) == 0 {
		return false
	}
	for _, page := range pages {
		p.recordMetadata(source, cookie, biliwire.Video{Aid: aid, CID: page.cid}, observedMetadata{Title: string(title), Duration: page.duration, viewSeconds: true})
	}
	return true
}
