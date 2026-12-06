// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/session"
	"github.com/LostAttractor/kaguya/component/plugin"
	"google.golang.org/protobuf/encoding/protowire"
)

// Keep login evidence separate from an empty list. The server can hide subtitles
// for anonymous requests. need_login_subtitle is also checked by yt-dlp:
// https://github.com/yt-dlp/yt-dlp/blob/master/yt_dlp/extractor/bilibili.py
// Pointers distinguish explicit false/zero/[] from missing response fields.
type playerMetadata struct {
	Code *int `json:"code"`
	Data *struct {
		AID       uint64 `json:"aid"`
		BVID      string `json:"bvid"`
		CID       uint64 `json:"cid"`
		Voucher   string `json:"v_voucher"`
		LoginMID  *int64 `json:"login_mid"`
		NeedLogin *bool  `json:"need_login_subtitle"`
		Subtitle  *struct {
			Language  string           `json:"lan"`
			Subtitles *[]subtitleTrack `json:"subtitles"`
		} `json:"subtitle"`
	} `json:"data"`
}

func biliFailure(stage string, code int, cookie string) error {
	if code == -101 {
		return loginFailure(cookie)
	}
	kind := "bilibili_api_error"
	if code == -412 || code == -352 {
		kind = "request_rejected"
	}
	if code == -509 {
		kind = "rate_limited"
	}
	return &failure{kind: kind, retryable: code == -352 || code == -412 || code == -509,
		message: fmt.Sprintf("%s: Bilibili API code %d", stage, code)}
}

func (p playerMetadata) subtitleURL(cookie string) (string, error) {
	if p.Code == nil {
		return "", &failure{kind: "invalid_response", message: "subtitle metadata is missing the API code"}
	}
	if *p.Code != 0 {
		return "", biliFailure("subtitle_metadata", *p.Code, cookie)
	}
	if p.Data == nil {
		return "", &failure{kind: "invalid_response", message: "subtitle metadata is missing data"}
	}
	if p.apiVoucher() != "" {
		return "", verificationFailure("subtitle_metadata")
	}
	data := p.Data
	if data.Subtitle != nil && data.Subtitle.Subtitles != nil && len(*data.Subtitle.Subtitles) > 0 {
		if endpoint := selectSubtitle(*data.Subtitle.Subtitles, data.Subtitle.Language); endpoint != "" {
			return endpoint, nil
		}
		return "", &failure{kind: "invalid_response", message: "subtitle metadata contains no supported subtitle URL"}
	}
	if data.NeedLogin != nil && *data.NeedLogin || data.LoginMID != nil && *data.LoginMID == 0 && session.HasSession(cookie) {
		return "", loginFailure(cookie)
	}
	knownAccess := data.LoginMID != nil && *data.LoginMID > 0 || data.NeedLogin != nil && !*data.NeedLogin
	if knownAccess {
		// The documented player response can omit subtitle entirely when
		// there are no tracks. Require video identity as well as access
		// evidence, so a partial/challenge response is not a negative result.
		if data.Subtitle == nil && data.AID > 0 && data.CID > 0 {
			return "", &failure{kind: stateNoSubtitle, message: "Bilibili returned video metadata without subtitle tracks, with subtitle access confirmed"}
		}
		if data.Subtitle == nil || data.Subtitle.Subtitles == nil {
			return "", &failure{kind: "invalid_response", message: "subtitle metadata is missing the subtitle list"}
		}
		return "", &failure{kind: stateNoSubtitle, message: "Bilibili returned no subtitle tracks with subtitle access confirmed"}
	}
	if !session.HasSession(cookie) {
		return "", loginFailure(cookie)
	}
	return "", &failure{kind: "subtitle_unavailable", message: "empty subtitle metadata without login/access evidence; cannot confirm that the video has no subtitles"}
}

func (p playerMetadata) authenticated(cookie string) bool {
	if !session.HasSession(cookie) || p.Code == nil || *p.Code != 0 || p.Data == nil || p.apiVoucher() != "" {
		return false
	}
	if p.Data.LoginMID != nil {
		return *p.Data.LoginMID > 0
	}
	if p.Data.NeedLogin != nil && *p.Data.NeedLogin {
		return false
	}
	return p.Data.Subtitle != nil && p.Data.Subtitle.Subtitles != nil && len(*p.Data.Subtitle.Subtitles) > 0 &&
		selectSubtitle(*p.Data.Subtitle.Subtitles, p.Data.Subtitle.Language) != ""
}

func (p *playerMetadata) apiCode() *int { return p.Code }

func (p *playerMetadata) apiVoucher() string {
	if p.Data == nil {
		return ""
	}
	return p.Data.Voucher
}

// Check every returned ID against the requested video. Passive observations
// require a matching CID; background responses without IDs remain supported.
func (p playerMetadata) matchesVideo(v biliwire.Video, observed bool) bool {
	if p.Data == nil {
		return false
	}
	d := p.Data
	bvid := v.BVID
	if bvid == "" {
		bvid = bvidForAid(v.Aid)
	}
	return (!observed || d.CID == v.CID) && (d.CID == 0 || d.CID == v.CID) &&
		(d.AID == 0 || v.Aid != 0 && d.AID == v.Aid || v.Aid == 0 && bvidForAid(d.AID) == bvid) &&
		(d.BVID == "" || d.BVID == bvid)
}

type subtitleTrack struct {
	URL      string `json:"subtitle_url"`
	Language string `json:"lan"`
	Type     uint64 `json:"type"`    // 0: CC, 1: AI.
	AIType   uint64 `json:"ai_type"` // 0: original, 1: translated.
}

// Prefer the video's original language and non-translated CC tracks. Preserve
// server order for ties, and skip unusable URLs instead of stopping at item 0.
func selectSubtitle(tracks []subtitleTrack, original string) string {
	normalize := func(lan string) string {
		return strings.TrimPrefix(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(lan)), "_", "-"), "ai-")
	}
	original = normalize(original)
	best, bestRank := "", 100
	for _, track := range tracks {
		endpoint, ok := allowedSubtitle(track.URL)
		if !ok {
			continue
		}
		rank := 0
		if track.AIType != 0 {
			rank += 4
		}
		if original != "" && normalize(track.Language) != original {
			rank += 2
		}
		if track.Type != 0 {
			rank++
		}
		if rank < bestRank {
			best, bestRank = endpoint, rank
		}
	}
	return best
}

func mobileSubtitleURL(payload []byte) string {
	// DmViewReply.subtitle -> VideoSubtitle; subtitles is repeated field 3.
	info, ok := biliwire.Bytes(payload, 3)
	if !ok {
		return ""
	}
	language, _ := biliwire.Bytes(info, 1)
	var tracks []subtitleTrack
	if !biliwire.Fields(info, func(num protowire.Number, kind protowire.Type, value []byte) {
		if num != 3 || kind != protowire.BytesType {
			return
		}
		item, _ := protowire.ConsumeBytes(value)
		url, urlOK := biliwire.Bytes(item, 5)
		lan, _ := biliwire.Bytes(item, 3)
		typ, _, typeOK := biliwire.OptionalNumber(item, 7)
		aiType, _, aiOK := biliwire.OptionalNumber(item, 9)
		if urlOK && typeOK && aiOK {
			tracks = append(tracks, subtitleTrack{URL: string(url), Language: string(lan), Type: typ, AIType: aiType})
		}
	}) {
		return ""
	}
	return selectSubtitle(tracks, string(language))
}

func (p *bilijump) observePlayer(ctx context.Context, source, cookie string, r *http.Request, response *plugin.HTTPResponse) bool {
	query := r.URL.Query()
	v := biliwire.Video{BVID: query.Get("bvid")}
	v.Aid, _ = strconv.ParseUint(query.Get("aid"), 10, 63)
	v.CID, _ = strconv.ParseUint(query.Get("cid"), 10, 63)
	if v.BVID != "" {
		aid := aidForBVID(v.BVID)
		if aid == 0 || v.Aid != 0 && v.Aid != aid {
			return false
		}
		v.Aid = aid
	}
	if v.CID == 0 || v.Aid == 0 {
		return false
	}
	view, err := response.Body().Snapshot(ctx, biliwire.MaxBody)
	if err != nil {
		view.Close()
		return false
	}
	decoded, err := biliwire.DecodeHTTP(ctx, view, response.Head.Header)
	if err != nil {
		return false
	}
	defer decoded.Close()
	var player playerMetadata
	if json.Unmarshal(decoded.Bytes(), &player) != nil || !player.matchesVideo(v, true) {
		return false
	}
	if player.authenticated(cookie) {
		p.clearInvalidCookie()
	}
	v.SubtitleURL, err = player.subtitleURL(cookie)
	if err == nil {
		p.observeVideo(source, cookie, v)
		return true
	}
	return false
}
