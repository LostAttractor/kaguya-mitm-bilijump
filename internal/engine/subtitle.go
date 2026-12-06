// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

var errEmptySubtitle = &failure{kind: stateNoSubtitle, message: "subtitle track contains no text"}

type subtitle struct {
	From    float64 `json:"from"`
	To      float64 `json:"to"`
	Content string  `json:"content"`
}

// Missing timestamps must not become a valid zero-second subtitle. The same
// subtitle values are later cached and sent to the advertisement model.
func (s *subtitle) UnmarshalJSON(raw []byte) error {
	var line struct {
		From    *float64 `json:"from"`
		To      *float64 `json:"to"`
		Content string   `json:"content"`
	}
	if err := json.Unmarshal(raw, &line); err != nil {
		return err
	}
	if line.From == nil || line.To == nil {
		return errors.New("subtitle timestamps must be explicit numeric seconds")
	}
	*s = subtitle{*line.From, *line.To, line.Content}
	return nil
}

func allowedSubtitle(raw string) (string, bool) {
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || u.Port() != "" && u.Port() != "443" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	for _, domain := range []string{"bilibili.com", "hdslb.com", "biliimg.com"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return u.String(), true
		}
	}
	return "", false
}

func (p *bilijump) readSubtitles(ctx context.Context, client *http.Client, task *job, duration float64) ([]subtitle, error) {
	v, cookie := task.video, task.cookie
	p.mu.Lock()
	v.Aid = task.entry.AID
	v.SubtitleURL = task.entry.subtitleURL
	task.entry.subtitleAttempted = v.SubtitleURL
	task.entry.TranscriptSource = "bilibili"
	task.entry.TranscriptionModel = ""
	p.mu.Unlock()
	if v.SubtitleURL == "" {
		p.stage(task, "subtitle_metadata")
		var player playerMetadata
		endpoint := fmt.Sprintf("https://api.bilibili.com/x/player/wbi/v2?aid=%d&cid=%d", v.Aid, v.CID)
		if err := p.fetchBiliJSON(ctx, client, "subtitle_metadata", endpoint, cookie, &player); err != nil {
			return nil, err
		}
		if !player.matchesVideo(v, false) {
			return nil, &failure{kind: "invalid_response", message: "subtitle metadata identifiers do not match the requested video"}
		}
		if player.authenticated(cookie) {
			p.clearInvalidCookie()
		}
		var err error
		v.SubtitleURL, err = player.subtitleURL(cookie)
		if err != nil {
			return nil, err
		}
	}
	p.stage(task, "subtitle_download")
	endpoint, ok := allowedSubtitle(v.SubtitleURL)
	if !ok {
		return nil, errors.New("unsupported subtitle URL")
	}
	p.mu.Lock()
	task.entry.subtitleAttempted = v.SubtitleURL
	if task.entry.subtitleURL == "" {
		// Remember a background lookup too, so observing this same failed URL
		// does not count as fresh metadata. Keep any newer observation intact.
		task.entry.subtitleURL = v.SubtitleURL
	}
	p.mu.Unlock()
	var transcript struct {
		Body []subtitle `json:"body"`
	}
	if err := fetchJSON(ctx, client, "GET", endpoint, "", "", nil, &transcript); err != nil {
		return nil, requestFailure("subtitle_download", err, "")
	}
	if transcript.Body == nil || len(transcript.Body) > 20000 {
		return nil, errors.New("missing or oversized transcript")
	}
	if len(transcript.Body) == 0 {
		return nil, errEmptySubtitle
	}
	textBytes := 0
	for _, line := range transcript.Body {
		if line.From < 0 || line.To <= line.From || line.To > duration+1 {
			return nil, errors.New("invalid subtitle timestamps")
		}
		textBytes += len(strings.TrimSpace(line.Content))
	}
	if textBytes == 0 {
		return nil, errEmptySubtitle
	}
	return transcript.Body, nil
}
