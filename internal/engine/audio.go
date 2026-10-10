// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"

	"example.com/dae-mitm-bilijump/internal/timeline"
	"github.com/daeuniverse/dae/pkg/membuffer"
)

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

// Bilibili DASH AAC is already an M4A file, so no decoder or ffmpeg process is
// needed. Prefer the lowest bandwidth track to bound download/upload cost.
func selectAudio(tracks []audioTrack) string {
	best, bandwidth := "", math.MaxInt
	for _, track := range tracks {
		if track.Codecs != "" && !strings.HasPrefix(track.Codecs, "mp4a") || cmp.Or(track.MimeType, track.MimeV2, "audio/mp4") != "audio/mp4" {
			continue
		}
		if track.Codecs == "" && track.ID != 30216 && track.ID != 30232 && track.ID != 30280 {
			continue
		}
		candidates := append([]string{track.BaseURL, track.BaseURLV2}, track.BackupURL...)
		candidates = append(candidates, track.BackupV2...)
		for _, raw := range candidates {
			if endpoint, ok := allowedAudio(raw); ok {
				rate := track.Bandwidth
				if rate <= 0 {
					rate = math.MaxInt
				}
				if best == "" || rate < bandwidth {
					best, bandwidth = endpoint, rate
				}
				break
			}
		}
	}
	return best
}

func (p *bilijump) audioURL(ctx context.Context, client *http.Client, task *job, duration float64) (string, error) {
	p.stage(task, "audio_metadata")
	p.mu.Lock()
	aid := task.entry.AID
	p.mu.Unlock()
	endpoint := fmt.Sprintf("https://api.bilibili.com/x/player/wbi/playurl?avid=%d&cid=%d&qn=0&fnver=0&fnval=16&fourk=0", aid, task.video.CID)
	var response audioMetadataResponse
	if err := p.fetchBiliJSON(ctx, client, "audio_metadata", endpoint, task.cookie, &response); err != nil {
		return "", err
	}
	d := response.Data
	if response.Code == nil || d == nil || d.AID != 0 && d.AID != aid || d.CID != 0 && d.CID != task.video.CID {
		return "", &failure{kind: "invalid_response", message: "audio metadata is missing or has mismatched video identifiers"}
	}
	if d.IsPreview != 0 || d.TimeLength != nil && (!timeline.ValidDuration(*d.TimeLength/1000) || math.Abs(*d.TimeLength/1000-duration) > 2) {
		return "", &failure{kind: "audio_unavailable", message: "audio metadata contains a preview or a different video duration"}
	}
	if d.Dash != nil {
		if endpoint := selectAudio(d.Dash.Audio); endpoint != "" {
			return endpoint, nil
		}
	}
	return "", &failure{kind: "audio_unavailable", message: "Bilibili returned no supported DASH AAC audio track"}
}

func (p *bilijump) downloadAudio(ctx context.Context, client *http.Client, endpoint string) (*membuffer.View, error) {
	endpoint, ok := allowedAudio(endpoint)
	if !ok {
		return nil, &failure{kind: "audio_unavailable", message: "unsupported audio URL"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("invalid audio request URL")
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Referer", "https://www.bilibili.com/")
	resp, err := client.Do(req)
	if err != nil {
		return nil, transportFailure(ctx, err, "audio HTTP request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, httpStatusError(resp.StatusCode)
	}
	if resp.ContentLength > int64(p.conf.ASRMaxAudioBytes) {
		return nil, &failure{kind: "audio_too_large", message: "audio exceeds asr_max_audio_bytes"}
	}
	view, err := membuffer.Read(resp.Body, int64(p.conf.ASRMaxAudioBytes), p.budget)
	if err != nil {
		view.Close()
		if errors.Is(err, membuffer.ErrTooLarge) {
			return nil, &failure{kind: "audio_too_large", message: "audio exceeds asr_max_audio_bytes"}
		}
		return nil, transportFailure(ctx, err, "audio download failed or body memory budget exhausted")
	}
	if data := view.Bytes(); len(data) < 8 || string(data[4:8]) != "ftyp" {
		view.Close()
		return nil, &failure{kind: "invalid_response", message: "audio response is not an MP4/M4A file"}
	}
	return view, nil
}
