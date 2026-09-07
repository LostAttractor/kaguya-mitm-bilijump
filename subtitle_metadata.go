// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import "fmt"

// Keep login evidence separate from an empty list. The server can hide subtitles
// for anonymous requests. need_login_subtitle is also checked by yt-dlp:
// https://github.com/yt-dlp/yt-dlp/blob/master/yt_dlp/extractor/bilibili.py
// Pointers distinguish explicit false/zero/[] from missing response fields.
type playerMetadata struct {
	Code *int `json:"code"`
	Data *struct {
		LoginMID  *int64 `json:"login_mid"`
		NeedLogin *bool  `json:"need_login_subtitle"`
		Subtitle  *struct {
			Subtitles *[]struct {
				URL string `json:"subtitle_url"`
			} `json:"subtitles"`
		} `json:"subtitle"`
	} `json:"data"`
}

func biliFailure(stage string, code int, cookie string) error {
	if code == -101 {
		return loginFailure(cookie)
	}
	return &failure{kind: "bilibili_api_error", retryable: code == -352 || code == -412 || code == -509,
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
	data := p.Data
	if data.Subtitle != nil && data.Subtitle.Subtitles != nil && len(*data.Subtitle.Subtitles) > 0 {
		for _, subtitle := range *data.Subtitle.Subtitles {
			if endpoint, ok := allowedSubtitle(subtitle.URL); ok {
				return endpoint, nil
			}
		}
		return "", &failure{kind: "invalid_response", message: "subtitle metadata contains no supported subtitle URL"}
	}
	if data.NeedLogin != nil && *data.NeedLogin || data.LoginMID != nil && *data.LoginMID == 0 && hasSession(cookie) {
		return "", loginFailure(cookie)
	}
	knownAccess := data.LoginMID != nil && *data.LoginMID > 0 || data.NeedLogin != nil && !*data.NeedLogin
	if knownAccess {
		if data.Subtitle == nil || data.Subtitle.Subtitles == nil {
			return "", &failure{kind: "invalid_response", message: "subtitle metadata is missing the subtitle list"}
		}
		return "", &failure{kind: stateNoSubtitle, message: "Bilibili returned no subtitle tracks with subtitle access confirmed"}
	}
	if !hasSession(cookie) {
		return "", loginFailure(cookie)
	}
	return "", &failure{kind: "subtitle_unavailable", message: "empty subtitle metadata without login/access evidence; cannot confirm that the video has no subtitles"}
}
