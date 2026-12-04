// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
)

func TestAudioURLAndTrackSelection(t *testing.T) {
	for _, endpoint := range []string{
		"https://127.0.0.1/audio", "https://bilivideo.com.evil.test/audio", "https://evil.test/audio",
		"https://user:secret@audio.bilivideo.com/audio", "https://audio.bilivideo.com:8080/audio",
		"https://audio.bilivideo.com/audio#fragment", "file:///audio", "http://audio.bilivideo.com:80/audio",
	} {
		if _, ok := allowedAudio(endpoint); ok {
			t.Errorf("accepted unsupported audio URL %s", endpoint)
		}
	}
	if got, ok := allowedAudio("http://audio.bilivideo.cn/audio?token=signed"); !ok || got != "https://audio.bilivideo.cn/audio?token=signed" {
		t.Fatal("did not upgrade Bilibili audio to HTTPS")
	}
	tracks := []audioTrack{
		{ID: 30280, BaseURL: "https://audio.bilivideo.com/high", Bandwidth: 192000},
		{ID: 30216, BaseURL: "https://unsupported.test/low", BackupV2: []string{"//audio.bilivideo.cn/low"}, Bandwidth: 64000},
		{ID: 30250, BaseURL: "https://audio.bilivideo.com/dolby", Codecs: "ec-3", Bandwidth: 1000},
	}
	if got := selectAudio(tracks); got != "https://audio.bilivideo.cn/low" {
		t.Fatalf("incorrect audio track: %s", got)
	}
}

func TestASROnlyFallsBackForUnavailableSubtitles(t *testing.T) {
	for _, tc := range []struct {
		name, response, want     string
		status                   int
		enabled, fallback, model bool
	}{
		{"subtitles available", "", stateSuccess, 200, true, false, true},
		{"disabled", `{"code":0,"data":{"need_login_subtitle":false,"subtitle":{"subtitles":[]}}}`, stateNoSubtitle, 200, false, false, false},
		{"missing login", `{"code":-101}`, stateFailed, 200, true, true, false},
		{"ambiguous subtitles", `{"code":0,"data":{"subtitle":{"subtitles":[]}}}`, stateFailed, 200, true, true, false},
		{"rejected", `{}`, stateRetryWait, 412, true, false, false},
		{"malformed", `{"code":0,"data":{"need_login_subtitle":false,"subtitle":{}}}`, stateFailed, 200, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testConfig(t)
			if tc.enabled {
				c = asrTestConfig(t, "openai")
			}
			p := newTestPlugin(t, c)
			var audio, model atomic.Int32
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
				model.Add(1)
				return modelResponse(`{"ads":[]}`), nil
			}, nil)
			original := client.Transport
			client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/x/player/wbi/v2" && tc.response != "" {
					response := rawASRResponse(tc.response)
					response.StatusCode = tc.status
					return response, nil
				}
				if r.URL.Path == "/x/player/wbi/playurl" {
					audio.Add(1)
					// Audio unavailable must never become a successful no-ad result.
					return rawASRResponse(`{"code":0,"data":{"dash":{"audio":[]}}}`), nil
				}
				return original.RoundTrip(r)
			})
			startWorker(t, p, client)
			state := p.enqueue("client", "SESSDATA=secret-session", biliwire.Video{Aid: 100, CID: 200})
			await(t, state.done)
			if state.State != tc.want || (audio.Load() > 0) != tc.fallback || (model.Load() > 0) != tc.model {
				t.Fatalf("unexpected fallback: status=%+v audio=%d model=%d", state.taskStatus, audio.Load(), model.Load())
			}
		})
	}
}

func TestAudioMetadataRejectsWrongVideoAndPreview(t *testing.T) {
	fixture := audioMetadataFixture()
	raw, err := io.ReadAll(fixture.Body)
	fixture.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	timelength := fmt.Sprintf(`"timelength":%d`, fixtureDuration*1000)
	// Every case keeps a usable audio track. Otherwise a later "no audio"
	// failure would hide broken identifier, preview or duration validation.
	for _, tc := range []struct {
		name, from, to string
		ok             bool
	}{
		{"missing code", `"code":0,`, "", false},
		{"wrong AID", `"aid":100`, `"aid":101`, false},
		{"wrong CID", `"cid":200`, `"cid":201`, false},
		{"preview", `"dash":`, `"is_preview":1,"dash":`, false},
		{"wrong duration", timelength, `"timelength":30000`, false},
		{"zero duration", timelength, `"timelength":0`, false},
		{"negative duration", timelength, `"timelength":-1`, false},
		{"valid", timelength, timelength, true},
		{"omitted duration", timelength + ",", ``, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := strings.Replace(string(raw), tc.from, tc.to, 1)
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			task := &job{video: biliwire.Video{Aid: 100, CID: 200}, entry: &entry{AID: 100, CID: 200}}
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return rawASRResponse(response), nil })}
			if _, err := p.audioURL(t.Context(), client, task, fixtureDuration); (err == nil) != tc.ok {
				t.Errorf("metadata validation: err=%v want success=%t", err, tc.ok)
			}
		})
	}
}
