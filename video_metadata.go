// SPDX-License-Identifier: AGPL-3.0-only
package bilijump

import (
	"context"
	"errors"
	"github.com/daeuniverse/dae/pkg/membuffer"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/daeuniverse/dae/component/mitm/plugin"
	"google.golang.org/protobuf/encoding/protowire"
)

const mobileViewPath = "/bilibili.app.view.v1.View/View"

type observedMetadata struct {
	Title    string
	Duration float64
	expires  time.Time
}

type videoMetadataResponse struct {
	Code *int `json:"code"`
	Data struct {
		Aid, CID uint64
		Voucher  string `json:"v_voucher"`
		Title    string
		Duration float64
		Videos   int
		Pages    []struct {
			CID      uint64
			Duration float64
		}
	}
}

func (v *videoMetadataResponse) apiCode() *int      { return v.Code }
func (v *videoMetadataResponse) apiVoucher() string { return v.Data.Voucher }
func validDuration(n float64) bool {
	return n > 0 && n <= maxVideoSeconds && !math.IsNaN(n) && !math.IsInf(n, 0)
}

// Observations are bound to the same source, credential context and AID/CID as
// recognition. A View response can populate metadata without queuing every P.
func (p *bilijump) recordMetadata(source, cookie string, v video, info observedMetadata) {
	if v.Aid == 0 || v.CID == 0 || !validDuration(info.Duration) {
		return
	}
	info.Title = strings.TrimSpace(safeTitle(info.Title))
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
	if previous, exists := p.metadata[key]; exists && info.Title == "" {
		info.Title = previous.Title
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
	info.expires = now.Add(min(10*time.Minute, p.conf.CacheTTL))
	p.metadata[key] = info
	retry := false
	if state := p.entries[key]; state != nil {
		p.applyMetadataLocked(key, state)
		retry = state.finished() && state.needsMetadata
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
	state.duration = info.Duration
	if info.Title != "" && (state.Title == "" || !state.finished()) {
		state.Title = info.Title
	}
}

func (p *bilijump) playbackMetadata(task *job) (observedMetadata, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	state := task.entry
	if !validDuration(state.duration) {
		return observedMetadata{}, false
	}
	state.MetadataSource = "playback"
	p.api.MetadataReused++
	return observedMetadata{Title: state.Title, Duration: state.duration}, true
}

func (p *bilijump) videoMetadata(ctx context.Context, client *http.Client, task *job) (observedMetadata, error) {
	if info, ok := p.playbackMetadata(task); ok {
		p.stage(task, "playback_metadata")
		return info, nil
	}
	if task.metadata != nil {
		return *task.metadata, nil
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
	if !validDuration(duration) {
		return observedMetadata{}, errors.New("video page or duration unavailable")
	}
	p.mu.Lock()
	task.entry.AID = view.Data.Aid
	task.entry.BVID = bvidForAid(view.Data.Aid)
	task.entry.Title = safeTitle(view.Data.Title)
	task.entry.MetadataSource = "web_api"
	p.mu.Unlock()
	task.metadata = &observedMetadata{Title: view.Data.Title, Duration: duration}
	return *task.metadata, nil
}

// A known singular field must not be duplicated or encoded with another wire
// type. Unknown fields are retained by the response snapshot, not re-encoded.
func metadataField(raw []byte, number protowire.Number, expected protowire.Type) ([]byte, bool, bool) {
	var value []byte
	found, valid := false, true
	parsed := fields(raw, func(n protowire.Number, kind protowire.Type, b []byte) {
		if n != number {
			return
		}
		if found || kind != expected {
			valid = false
		}
		found, value = true, b
	})
	return value, found, parsed && valid
}

func optionalMetadataNumber(raw []byte, number protowire.Number) (uint64, bool, bool) {
	value, found, valid := metadataField(raw, number, protowire.VarintType)
	if !valid || !found {
		return 0, found, valid
	}
	n, used := protowire.ConsumeVarint(value)
	return n, true, used >= 0
}

func metadataNumber(raw []byte, number protowire.Number) (uint64, bool) {
	n, found, valid := optionalMetadataNumber(raw, number)
	return n, found && valid
}

func metadataBytes(raw []byte, number protowire.Number) ([]byte, bool) {
	value, found, valid := metadataField(raw, number, protowire.BytesType)
	if !valid || !found {
		return nil, false
	}
	value, used := protowire.ConsumeBytes(value)
	return value, used >= 0
}

func metadataPayload(response *http.Response) ([]byte, *membuffer.View, bool) {
	if response == nil || response.StatusCode != 200 || !isGRPC(response.Header) || !grpcSuccess(response) {
		return nil, nil, false
	}
	view, err := plugin.SnapshotBody(&response.Body, maxBody, plugin.BodyMemory)
	if err != nil || !grpcSuccess(response) {
		view.Close()
		return nil, nil, false
	}
	payload, err := decodeGRPC(view.Bytes(), response.Header)
	if err != nil {
		view.Close()
		return nil, nil, false
	}
	return payload, view, true
}

func (p *bilijump) observePlayback(source, cookie string, v video, path string, response *http.Response) {
	payload, view, ok := metadataPayload(response)
	defer view.Close()
	if !ok {
		return
	}
	// PlayViewReply.video_info and PlayViewUniteReply.vod_info both use
	// timelength=3, in milliseconds. This is the requested CID's media length.
	info, ok := metadataBytes(payload, 1)
	if !ok {
		return
	}
	ms, ok := metadataNumber(info, 3)
	if !ok || ms == 0 || ms > maxVideoSeconds*1000 {
		return
	}
	if path == playUnitePath {
		raw, found, valid := metadataField(payload, 6, protowire.BytesType)
		if !valid {
			return
		}
		if found {
			arc, _ := protowire.ConsumeBytes(raw)
			aid, hasAid, validAid := optionalMetadataNumber(arc, 2)
			cid, hasCID, validCID := optionalMetadataNumber(arc, 3)
			preview, _, validPreview := optionalMetadataNumber(arc, 9)
			if !validAid || !validCID || !validPreview || hasAid && aid != v.Aid || hasCID && cid != v.CID || preview != 0 {
				return
			}
		}
	} else {
		raw, found, valid := metadataField(payload, 8, protowire.BytesType)
		if !valid {
			return
		}
		if found {
			if limit, _ := protowire.ConsumeBytes(raw); len(limit) > 0 {
				return
			}
		}
	}
	p.recordMetadata(source, cookie, v, observedMetadata{Duration: float64(ms) / 1000})
}

func (p *bilijump) observeMobileView(source, cookie string, request []byte, response *http.Response) {
	payload, view, ok := metadataPayload(response)
	defer view.Close()
	if !ok {
		return
	}
	arc, ok := metadataBytes(payload, 1)
	if !ok {
		return
	}
	aid, ok := metadataNumber(arc, 1)
	if !ok || aid == 0 || bvidForAid(aid) == "" {
		return
	}
	requestAid, _, validRequest := optionalMetadataNumber(request, 1)
	if !validRequest {
		return
	}
	if requestAid != 0 {
		if requestAid != aid {
			return
		}
	} else if bvid, ok := metadataBytes(request, 2); !ok || string(bvid) != bvidForAid(aid) {
		return
	}
	title, _ := metadataBytes(arc, 7)
	// ViewReply.pages[].page.duration is in seconds and belongs to that CID;
	// Arc.duration is an archive total and must not be substituted here.
	type pageInfo struct {
		cid      uint64
		duration float64
	}
	pages := make([]pageInfo, 0)
	seen := make(map[uint64]bool)
	ambiguous := false
	valid := fields(payload, func(n protowire.Number, kind protowire.Type, raw []byte) {
		if n != 2 || kind != protowire.BytesType || len(pages) >= 128 {
			return
		}
		wrapper, _ := protowire.ConsumeBytes(raw)
		page, ok := metadataBytes(wrapper, 1)
		if !ok {
			return
		}
		cid, ok := metadataNumber(page, 1)
		duration, durationOK := metadataNumber(page, 5)
		if ok && cid > 0 && cid <= math.MaxInt64 && durationOK && duration > 0 && duration <= maxVideoSeconds {
			if seen[cid] {
				ambiguous = true
				return
			}
			seen[cid] = true
			pages = append(pages, pageInfo{cid, float64(duration)})
		}
	})
	if !valid || ambiguous {
		return
	}
	for _, page := range pages {
		p.recordMetadata(source, cookie, video{Aid: aid, CID: page.cid}, observedMetadata{Title: string(title), Duration: page.duration})
	}
}
