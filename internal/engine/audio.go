// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
)

const maxAudioCandidates = 4

type audioTrack struct {
	ID        int      `json:"id"`
	BaseURL   string   `json:"base_url"`
	BaseURLV2 string   `json:"baseUrl"`
	BackupURL []string `json:"backup_url"`
	BackupV2  []string `json:"backupUrl"`
	Bandwidth int      `json:"bandwidth"`
	Codecs    string   `json:"codecs"`
	MimeType  string   `json:"mime_type"`
	MimeV2    string   `json:"mimeType"`
}

type audioMetadataResponse struct {
	Code *int `json:"code"`
	Data *struct {
		AID        uint64   `json:"aid"`
		CID        uint64   `json:"cid"`
		Voucher    string   `json:"v_voucher"`
		TimeLength *float64 `json:"timelength"`
		IsPreview  int      `json:"is_preview"`
		Dash       *struct {
			Audio []audioTrack `json:"audio"`
		} `json:"dash"`
	} `json:"data"`
}

func (a *audioMetadataResponse) apiCode() *int { return a.Code }

func (a *audioMetadataResponse) apiVoucher() string {
	if a.Data == nil {
		return ""
	}
	return a.Data.Voucher
}

func allowedAudio(raw string) (string, bool) {
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" || u.Port() != "" && u.Port() != "443" || u.Scheme != "https" && u.Scheme != "http" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	for _, domain := range []string{"bilivideo.com", "bilivideo.cn"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			u.Scheme = "https"
			return u.String(), true
		}
	}
	return "", false
}

// 优先选择最低码率 AAC，并保留同音轨及备用音轨的合法镜像地址，由 ffmpeg 按需解码目标窗口。
func selectAudio(tracks []audioTrack) string {
	candidates := selectAudioCandidates(tracks)
	if len(candidates) == 0 {
		return ""
	}
	return candidates[0]
}

func selectAudioCandidates(tracks []audioTrack) []string {
	type rankedTrack struct {
		bandwidth int
		urls      []string
	}
	var ranked []rankedTrack
	for _, track := range tracks {
		if track.Codecs != "" && !strings.HasPrefix(track.Codecs, "mp4a") || cmp.Or(track.MimeType, track.MimeV2, "audio/mp4") != "audio/mp4" {
			continue
		}
		if track.Codecs == "" && track.ID != 30216 && track.ID != 30232 && track.ID != 30280 {
			continue
		}
		candidates := append([]string{track.BaseURL, track.BaseURLV2}, track.BackupURL...)
		candidates = append(candidates, track.BackupV2...)
		var valid []string
		for _, raw := range candidates {
			if endpoint, ok := allowedAudio(raw); ok && !slices.Contains(valid, endpoint) {
				valid = append(valid, endpoint)
			}
		}
		if len(valid) == 0 {
			continue
		}
		rate := track.Bandwidth
		if rate <= 0 {
			rate = math.MaxInt
		}
		ranked = append(ranked, rankedTrack{bandwidth: rate, urls: valid})
	}
	slices.SortStableFunc(ranked, func(a, b rankedTrack) int { return cmp.Compare(a.bandwidth, b.bandwidth) })
	var out []string
	for _, track := range ranked {
		for _, endpoint := range track.urls {
			if slices.Contains(out, endpoint) {
				continue
			}
			out = append(out, endpoint)
			if len(out) == maxAudioCandidates {
				return out
			}
		}
	}
	return out
}

func (p *bilijump) observedAudioURLs(task *job) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	info, ok := p.metadata[task.key]
	if !ok || !time.Now().Before(info.expires) || len(info.AudioURLs) == 0 {
		return nil
	}
	return slices.Clone(info.AudioURLs)
}

func (p *bilijump) audioURL(ctx context.Context, client *http.Client, task *job, duration float64) (string, error) {
	candidates, err := p.audioURLs(ctx, client, task, duration)
	if err != nil {
		return "", err
	}
	return candidates[0], nil
}

func (p *bilijump) audioURLs(ctx context.Context, client *http.Client, task *job, duration float64) ([]string, error) {
	p.stage(task, "audio_metadata")
	p.mu.Lock()
	aid := task.entry.AID
	p.mu.Unlock()
	endpoint := fmt.Sprintf("https://api.bilibili.com/x/player/wbi/playurl?avid=%d&cid=%d&qn=0&fnver=0&fnval=16&fourk=0", aid, task.video.CID)
	var response audioMetadataResponse
	if err := p.fetchBiliJSON(ctx, client, "audio_metadata", endpoint, task.cookie, &response); err != nil {
		return nil, err
	}
	d := response.Data
	if response.Code == nil || d == nil || d.AID != 0 && d.AID != aid || d.CID != 0 && d.CID != task.video.CID {
		return nil, &failure{kind: "invalid_response", message: "audio metadata is missing or has mismatched video identifiers"}
	}
	if d.IsPreview != 0 || d.TimeLength != nil && (!timeline.ValidDuration(*d.TimeLength/1000) || math.Abs(*d.TimeLength/1000-duration) > 2) {
		return nil, &failure{kind: "audio_unavailable", message: "audio metadata contains a preview or a different video duration"}
	}
	if d.Dash != nil {
		if candidates := selectAudioCandidates(d.Dash.Audio); len(candidates) > 0 {
			return candidates, nil
		}
	}
	return nil, &failure{kind: "audio_unavailable", message: "Bilibili returned no supported DASH AAC audio track"}
}
