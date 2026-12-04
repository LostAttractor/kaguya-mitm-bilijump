// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
)

func TestBiliAPIRejectionPausesOtherVideos(t *testing.T) {
	conf := testConfig(t)
	conf.Workers = 4
	p := newTestPlugin(t, conf)
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() != "api.bilibili.com" {
			t.Error("unexpected service")
		}
		calls.Add(1)
		return &http.Response{StatusCode: 412, Header: make(http.Header), Body: http.NoBody}, nil
	})}
	startWorker(t, p, client)
	var states []*entry
	for cid := uint64(200); cid < 208; cid++ {
		states = append(states, p.enqueue("client", "", biliwire.Video{Aid: 100, CID: cid}))
	}
	for _, state := range states {
		await(t, state.done)
	}
	s := p.Report().(report)
	if calls.Load() != 1 || s.BilibiliAPI.Requests != 1 || s.BilibiliAPI.Rejected != 1 || s.BilibiliAPI.Suppressed != 7 {
		t.Fatalf("other videos kept hitting rejected API: calls=%d status=%+v", calls.Load(), s.BilibiliAPI)
	}
	if s.Totals.Failed != 1 || s.Cached != 0 || s.NoSubtitle != 0 || s.RetryWait != 8 {
		t.Fatalf("cooldown confused with failure/no ads: %+v", s)
	}
	for _, state := range states {
		if !state.RetryAt.Equal(s.BilibiliAPI.CooldownUntil) {
			t.Fatal("new video extended the shared cooldown")
		}
	}
	p.mu.Lock()
	p.api.CooldownUntil = time.Now().Add(-time.Second)
	p.mu.Unlock()
	final := p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 999})
	await(t, final.done)
	if calls.Load() != 2 {
		t.Fatal("cooldown never released API access")
	}
}

func TestBiliCooldownDoesNotBlockCloud(t *testing.T) {
	p := newTestPlugin(t, cloudTestConfig(t))
	p.api.CooldownUntil = time.Now().Add(time.Minute)
	p.api.LastRejection = "HTTP status 412"
	client := &http.Client{Transport: cacheTransport(t, func(*http.Request, cacheQuery) (*http.Response, error) {
		return d1Response(map[string]any{"data": `{"ads":[{"start_time":10,"end_time":20}]}`, "model": "cloud-model", "title": "cloud title"}), nil
	}, nil)}
	startWorker(t, p, client)
	state := p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 200})
	await(t, state.done)
	s := p.Report().(report)
	if state.State != stateSuccess || state.Source != "cloud" || s.BilibiliAPI.Requests != 0 || s.BilibiliAPI.Suppressed != 1 || s.Tasks[0].SkipMode != skipUnknownDuration {
		t.Fatalf("API cooldown blocked shared cache: %+v", s)
	}
}

func TestBiliCooldownDoesNotBlockObservedPlayback(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	p.api.CooldownUntil = time.Now().Add(time.Minute)
	p.api.LastRejection = "HTTP status 412"
	p.recordMetadata("client", "", biliwire.Video{Aid: 100, CID: 200}, observedMetadata{Title: "fixture", Duration: fixtureDuration})
	client := fixtureClient(t, func(*http.Request) (*http.Response, error) { return modelResponse(`{"ads":[]}`), nil }, func(r *http.Request) {
		if r.URL.Hostname() == "api.bilibili.com" {
			t.Error("attempted API during cooldown")
		}
	})
	startWorker(t, p, client)
	state := p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 200, SubtitleURL: "https://aisubtitle.hdslb.com/fixture.json"})
	await(t, state.done)
	if state.State != stateSuccess || p.Report().(report).BilibiliAPI.Requests != 0 {
		t.Fatalf("observed playback failed in cooldown: %+v", state.taskStatus)
	}
}

func TestBiliAPICooldownOnlyOnRelevantFailures(t *testing.T) {
	for _, tc := range []struct {
		name             string
		httpStatus, code int
		reject           bool
	}{
		{"HTTP412", 412, 0, true}, {"HTTP429", 429, 0, true}, {"code412", 200, -412, true}, {"code352", 200, -352, true}, {"code509", 200, -509, true},
		{"HTTP500", 500, 0, false}, {"login", 200, -101, false}, {"HTTP401", 401, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				r := jsonResponse(map[string]any{"code": tc.code})
				r.StatusCode = tc.httpStatus
				return r, nil
			})}
			var response videoMetadataResponse
			err := p.fetchBiliJSON(t.Context(), client, "video_metadata", "https://api.bilibili.com/x/web-interface/view?aid=100", "", &response)
			if err == nil {
				t.Fatal("lost failure")
			}
			detail, ok := errors.AsType[*failure](err)
			if !ok {
				t.Fatalf("unclassified error %v", err)
			}
			active := time.Now().Before(p.Report().(report).BilibiliAPI.CooldownUntil)
			if active != tc.reject || !detail.retryAt.IsZero() != tc.reject {
				t.Fatalf("unexpected cooldown for %v: %+v", err, p.api)
			}
		})
	}
}

func TestBiliAPIGateHonorsCancellation(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	p.apiGate <- struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		var response videoMetadataResponse
		err := p.fetchBiliJSON(ctx, &http.Client{}, "video_metadata", "https://api.bilibili.com/", "", &response)
		if err == nil || !strings.Contains(err.Error(), "context canceled") {
			t.Errorf("wrong cancel result: %v", err)
		}
	}()
	cancel()
	await(t, done)
	<-p.apiGate
	if p.Report().(report).BilibiliAPI.Requests != 0 {
		t.Fatal("canceled gate sent API request")
	}
}

func TestBiliCooldownDiagnostics(t *testing.T) {
	until := time.Now().Add(time.Minute)
	s := biliAPIStatus{Requests: 1, Rejected: 1, Suppressed: 2, CooldownUntil: until, LastRejection: "HTTP status 412"}
	output := renderBiliAPI(s)
	for _, want := range []string{"rejected=1", "suppressed=2", "cooldown until", "HTTP status 412"} {
		if !strings.Contains(output, want) {
			t.Fatalf("missing %q: %s", want, output)
		}
	}
	task := taskReport{State: stateRetryWait, Reason: "bilibili_cooldown", Stage: "video_metadata", Error: "video_metadata: additional Bilibili API requests paused after HTTP status 412", RetryAt: until}
	output = renderTaskDetails([]taskReport{task})
	if strings.Contains(output, "Failed while") || !strings.Contains(output, "Waiting before fetching video info") || !strings.Contains(output, "No automatic retry is scheduled") {
		t.Fatalf("misleading suppressed-request diagnostic: %s", output)
	}
}
