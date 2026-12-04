// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	kaguyalog "github.com/LostAttractor/kaguya/pkg/logger"
	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
)

func TestBVIDBeforeMetadata(t *testing.T) {
	for aid, want := range map[uint64]string{170001: "BV17x411w7KC", 455017605: "BV1Q541167Qg", 111298867365120: "BV1L9Uoa9EUx"} {
		if got := bvidForAid(aid); got != want {
			t.Fatalf("aid %d: %s != %s", aid, got, want)
		}
		if got := aidForBVID(want); got != aid {
			t.Fatalf("%s decoded as %d, want %d", want, got, aid)
		}
	}
	if bvidForAid(0) != "" || bvidForAid(1<<51) != "" {
		t.Fatal("out of range AID produced a BV")
	}
	for _, aid := range []uint64{1, aidLimit - 1} {
		if aidForBVID(bvidForAid(aid)) != aid {
			t.Fatalf("AID %d did not round trip", aid)
		}
	}
	for _, bad := range []string{"", "AV17x411w7KC", "BV17x411w7K0", "BV1FFFFFFFFF", "BV1fffffffff"} {
		if got := aidForBVID(bad); got != 0 {
			t.Fatalf("noncanonical BVID %q decoded as %d", bad, got)
		}
	}
}

func TestSubtitleOutcomesAndSeverity(t *testing.T) {
	for _, tc := range []struct {
		name, payload, cookie, state string
		level                        log.Level
	}{
		{"no subtitles logged in", `{"code":0,"data":{"login_mid":1,"subtitle":{"subtitles":[]}}}`, "SESSDATA=session", stateNoSubtitle, log.InfoLevel},
		{"no login required", `{"code":0,"data":{"need_login_subtitle":false,"subtitle":{"subtitles":[]}}}`, "", stateNoSubtitle, log.InfoLevel},
		{"no subtitle object with video identity", `{"code":0,"data":{"aid":100,"cid":200,"need_login_subtitle":false}}`, "", stateNoSubtitle, log.InfoLevel},
		{"incomplete subtitle object", `{"code":0,"data":{"aid":100,"cid":200,"need_login_subtitle":false,"subtitle":{}}}`, "", stateFailed, log.WarnLevel},
		{"no Cookie", `{"code":0,"data":{"need_login_subtitle":true,"subtitle":{"subtitles":[]}}}`, "buvid3=device", stateMissingCookie, log.WarnLevel},
		{"expired Cookie", `{"code":-101}`, "SESSDATA=expired", stateInvalidCookie, log.WarnLevel},
		{"not logged in", `{"code":0,"data":{"login_mid":0,"subtitle":{"subtitles":[]}}}`, "SESSDATA=expired", stateInvalidCookie, log.WarnLevel},
		{"unknown availability", `{"code":0,"data":{"subtitle":{"subtitles":[]}}}`, "SESSDATA=session", stateFailed, log.WarnLevel},
		{"malformed response", `{}`, "", stateFailed, log.WarnLevel},
		{"missing list", `{"code":0,"data":{"need_login_subtitle":false}}`, "SESSDATA=session", stateFailed, log.WarnLevel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, hook := test.NewNullLogger()
			p := newTestPlugin(t, testConfig(t))
			p.log = log.NewEntry(logger)
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
				t.Error("model called without subtitles")
				return modelResponse(`{"ads":[]}`), nil
			}, nil)
			original := client.Transport
			client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/x/player/wbi/v2" {
					return jsonResponse(json.RawMessage(tc.payload)), nil
				}
				return original.RoundTrip(r)
			})
			startWorker(t, p, client)
			state := p.enqueue("client", tc.cookie, biliwire.Video{Aid: 100, CID: 200})
			await(t, state.done)
			if state.State != tc.state {
				t.Fatalf("got %s (%s), want %s", state.State, state.Error, tc.state)
			}
			last := hook.LastEntry()
			if last.Level != tc.level {
				t.Fatalf("severity %v: %s", last.Level, last.Message)
			}
			if tc.state == stateNoSubtitle {
				rendered, err := kaguyalog.NewTextFormatter(true).Format(last)
				if err != nil {
					t.Fatal(err)
				}
				line := string(rendered)
				for _, field := range []string{" error=", " ads=", " state=", " stage=", " event=", " reason="} {
					if strings.Contains(line, field) {
						t.Fatalf("normal skip has misleading details: %s", line)
					}
				}
				if !strings.Contains(line, `msg=no subtitles available; recognition skipped`) || !strings.Contains(line, " elapsed=") {
					t.Fatalf("skip does not explain the outcome: %s", line)
				}
				t.Log(strings.TrimSpace(line))
			}
			snapshot := p.Report().(report)
			if tc.state != stateFailed && (snapshot.Failed != 0 || snapshot.RetryWait != 0 || snapshot.Totals.Failed != 0 || snapshot.Totals.Retries != 0) {
				t.Fatalf("skip/credentials counted as failure: %+v", snapshot)
			}
		})
	}
}

func TestHTTPRejectionAndActualRetry(t *testing.T) {
	for _, tc := range []struct {
		name, path, reason, state string
		code                      int
	}{
		{"metadata rejected", "/x/web-interface/view", "request_rejected", stateRetryWait, 412},
		{"subtitle limited", "/x/player/wbi/v2", "rate_limited", stateRetryWait, 429},
		{"model key", "/v1/chat/completions", "model_auth", stateFailed, 401},
		{"subtitle CDN authentication", "/fixture.json", "subtitle_auth", stateFailed, 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			logger, hook := test.NewNullLogger()
			p.log = log.NewEntry(logger)
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) { return modelResponse(`{"ads":[]}`), nil }, nil)
			original := client.Transport
			client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == tc.path {
					return &http.Response{StatusCode: tc.code, Header: make(http.Header), Body: http.NoBody}, nil
				}
				return original.RoundTrip(r)
			})
			startWorker(t, p, client)
			v := biliwire.Video{Aid: 100, CID: 200}
			state := p.enqueue("client", "", v)
			await(t, state.done)
			if state.State != tc.state || state.Reason != tc.reason || state.BVID == "" || !strings.Contains(state.Error, "HTTP status") {
				t.Fatalf("lost HTTP diagnostic: %+v", state.taskStatus)
			}
			last := hook.LastEntry()
			if last.Data["service"] != stageService(state.Stage) || last.Data["step_elapsed"] == nil {
				t.Fatalf("failure did not identify service and step duration: %+v", last)
			}
			if tc.reason != "http_error" && last.Data["hint"] == nil {
				t.Fatalf("actionable failure has no recovery hint: %+v", last)
			}
			if tc.state == stateRetryWait && (last.Data["retry_at"] == nil || !strings.Contains(last.Message, "new matching request")) {
				t.Fatalf("retry behavior is unclear: %+v", last)
			}
			if got := p.Report().(report); got.Totals.Failed != 1 || got.Totals.Retries != 0 || got.NoSubtitle != 0 || got.MissingCookie != 0 {
				t.Fatalf("wrong counters: %+v", got)
			}
			if p.enqueue("client", "", v) != state {
				t.Fatal("retried before cooldown")
			}
			p.mu.Lock()
			state.expires = time.Now().Add(-time.Second)
			for i := range state.blocks {
				state.blocks[i].expires = state.expires
			}
			p.api.CooldownUntil = time.Now().Add(-time.Second)
			p.mu.Unlock()
			retried := p.enqueueKey(p.taskKey("client", "", v), "", v, 0)
			await(t, retried.done)
			if got := p.Report().(report); got.Totals.Retries != 1 || got.Totals.Failed != 2 || retried.Attempt != 2 {
				t.Fatalf("missing actual retry: %+v", got)
			}
		})
	}
}

func TestObservedSubtitlesDoNotRequireCookie(t *testing.T) {
	var metadata playerMetadata
	if err := json.Unmarshal([]byte(`{"code":0,"data":{"need_login_subtitle":true,"subtitle":{"subtitles":[{"subtitle_url":"//aisubtitle.hdslb.com/ok.json"}]}}}`), &metadata); err != nil {
		t.Fatal(err)
	}
	if endpoint, err := metadata.subtitleURL(""); err != nil || endpoint == "" {
		t.Fatalf("available subtitle rejected: %v", err)
	}
}
