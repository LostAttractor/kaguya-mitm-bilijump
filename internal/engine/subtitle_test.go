// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
)

func TestSubtitleAttemptProvenancePreservesNewerObservation(t *testing.T) {
	const attempted = "https://aisubtitle.hdslb.com/attempted.json"
	const latest = "https://aisubtitle.hdslb.com/latest.json"
	for _, source := range []string{"observed", "metadata", "metadata-empty", "metadata-failure"} {
		t.Run(source, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			task := &job{video: biliwire.Video{Aid: 100, CID: 200}, entry: &entry{AID: 100, subtitleAttempted: "previous"}}
			if source == "observed" {
				task.entry.subtitleURL = attempted
			}
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				p.mu.Lock()
				if r.URL.Hostname() == "api.bilibili.com" && task.entry.subtitleAttempted != "" || r.URL.Hostname() == "aisubtitle.hdslb.com" && task.entry.subtitleAttempted != attempted {
					t.Error("attempt provenance was not published before the request")
				}
				task.entry.subtitleURL = latest
				p.mu.Unlock()
				if r.URL.Hostname() == "api.bilibili.com" {
					switch source {
					case "metadata-empty":
						return rawASRResponse(`{"code":0,"data":{"aid":100,"cid":200,"subtitle":{"subtitles":[]}}}`), nil
					case "metadata-failure":
						return &http.Response{StatusCode: http.StatusBadGateway, Body: http.NoBody}, nil
					default:
						return rawASRResponse(`{"code":0,"data":{"aid":100,"cid":200,"subtitle":{"subtitles":[{"subtitle_url":"` + attempted + `"}]}}}`), nil
					}
				}
				if r.URL.String() != attempted {
					t.Error("download did not use the selected URL")
				}
				return rawASRResponse(`{"body":[]}`), nil
			})}
			_, err := p.readSubtitles(t.Context(), client, task, 720)
			wantAttempt := attempted
			if source == "metadata-empty" || source == "metadata-failure" {
				wantAttempt = ""
			}
			if err == nil || errors.Is(err, errEmptySubtitle) != (wantAttempt != "") || task.entry.subtitleAttempted != wantAttempt || task.entry.subtitleURL != latest || task.video.SubtitleURL != "" {
				t.Fatalf("wrong provenance: attempted=%q latest=%q video=%q error=%v", task.entry.subtitleAttempted, task.entry.subtitleURL, task.video.SubtitleURL, err)
			}
		})
	}
}

func TestPrepareTranscriptBoundsSubtitleRetryAndTimeout(t *testing.T) {
	for _, mode := range []string{"bounded", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newTestPlugin(t, testConfig(t))
				p.conf.TaskTimeout = time.Second
				task := &job{video: biliwire.Video{Aid: 100, CID: 200}, entry: &entry{AID: 100, Duration: 720, subtitleURL: "https://aisubtitle.hdslb.com/first"}}
				calls := 0
				client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					p.mu.Lock()
					task.entry.subtitleURL = "https://aisubtitle.hdslb.com/second"
					if calls == 2 {
						task.entry.subtitleURL = "https://aisubtitle.hdslb.com/third"
					}
					p.mu.Unlock()
					if mode == "timeout" {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
				})}
				_, err := p.prepareTranscript(t.Context(), client, task)
				wantCalls := 2
				if mode == "timeout" {
					wantCalls = 1
				}
				if err == nil || calls != wantCalls || task.entry.subtitleAttempted == task.entry.subtitleURL {
					t.Fatalf("retry budget/provenance changed: calls=%d attempted=%q latest=%q error=%v", calls, task.entry.subtitleAttempted, task.entry.subtitleURL, err)
				}
			})
		})
	}
}

func TestNativeSubtitlesRequireExplicitTimestamps(t *testing.T) {
	for _, tc := range []struct {
		line string
		ok   bool
	}{
		{`{"from":0,"to":20,"content":"sponsor promotion"}`, true},
		{`{"to":20,"content":"sponsor promotion"}`, false},
		{`{"from":null,"to":20,"content":"sponsor promotion"}`, false},
		{`{"from":0,"content":"sponsor promotion"}`, false},
		{`{"from":0,"to":null,"content":"sponsor promotion"}`, false},
	} {
		t.Run(tc.line, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			task := &job{entry: &entry{AID: 100, subtitleURL: "https://aisubtitle.hdslb.com/fixture.json"}}
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return rawASRResponse(`{"body":[` + tc.line + `]}`), nil
			})}
			lines, err := p.readSubtitles(t.Context(), client, task, 720)
			if (err == nil) != tc.ok || tc.ok && (len(lines) != 1 || lines[0].From != 0 || lines[0].To != 20) {
				t.Fatalf("subtitle timing: lines=%+v err=%v", lines, err)
			}
		})
	}
}
