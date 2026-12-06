// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/api"
	"github.com/LostAttractor/kaguya/client/plugincli"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/component/plugin/plugintest"
	"github.com/LostAttractor/kaguya/pkg/config_parser"
)

func outcomeCount(rec *plugin.OutcomeRecorder, op, outcome string) uint64 {
	for _, entry := range rec.Snapshot() {
		if entry.Operation == op && entry.Outcome == outcome {
			return entry.Count
		}
	}
	return 0
}

func buildTestInstance(t *testing.T, settings string) (*plugin.Instance, *bilijump, plugin.RuntimeServices) {
	t.Helper()
	sections, err := config_parser.Parse("bilijump { " + settings + " }")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Configure(plugin.Spec{ID: "test", Type: "bilijump", Config: sections[0]})
	if err != nil {
		t.Fatal(err)
	}
	services := plugintest.NewServices(t)
	inst, err := cfg.BuildFunc()(t.Context(), services)
	if err != nil {
		t.Fatal(err)
	}
	p, ok := plugin.InstanceState[*bilijump](inst)
	if !ok {
		t.Fatal("bilijump instance missing private state")
	}
	t.Cleanup(func() { _ = inst.Close() })
	return inst, p, services
}

func TestObservabilityTraceAndOutcomes(t *testing.T) {
	inst, p, services := buildTestInstance(t, `cloud_cache: false api_url: 'https://model.test/v1/chat/completions' model: 'fixture'`)
	for _, capName := range []string{"health", "http", "report", "worker"} {
		if !slices.Contains(inst.Capabilities(), capName) {
			t.Fatalf("missing capability %q in %v", capName, inst.Capabilities())
		}
	}

	flow := plugin.Flow{Host: "grpc.biliapi.net", Port: 443, Source: netip.MustParseAddrPort("192.0.2.1:1234")}
	const testCookie = "DedeUserID=42; SESSDATA=super-secret-cookie"
	newReq := func(method, target string, body io.Reader, hdrs map[string]string) *http.Request {
		r, _ := http.NewRequestWithContext(t.Context(), method, target, body)
		for k, v := range hdrs {
			r.Header.Set(k, v)
		}
		return r
	}
	run := func(r *http.Request, next plugin.HTTPHandler) *plugintest.HTTPResult {
		ex := plugintest.NewHTTPExchange(r, services.BodyMemory)
		ex.Flow = flow
		res, err := plugintest.RunHTTP(t.Context(), inst, ex, next)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	respond := func(resp *http.Response) plugin.HTTPHandler {
		return func(_ context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
			return e.NewResponse(resp), nil
		}
	}

	// Pre-populate entries for chapters injection and short-video skip.
	chapVid := biliwire.Video{Aid: 100, CID: 200}
	done := make(chan struct{})
	close(done)
	p.mu.Lock()
	p.entries[p.taskKey("192.0.2.1", testCookie, chapVid)] = &entry{
		State: stateSuccess, AID: chapVid.Aid, CID: chapVid.CID, Duration: 720,
		ads: []timeline.Segment{{Start: 10, End: 25, Summary: "sponsor"}}, expires: time.Now().Add(time.Hour), done: done,
	}
	p.mu.Unlock()
	p.recordMetadata("192.0.2.1", testCookie, biliwire.Video{Aid: 100, CID: 202}, observedMetadata{Duration: 60})

	dmReq := func(cid uint64, dm biliwire.DMRequest) *http.Request {
		r := rangeRequest(t, cid, dm)
		r.Header.Set("User-Agent", "bili-universal/91600000")
		return r
	}

	for _, tc := range []struct {
		name        string
		setup       func()
		req         func() *http.Request
		next        plugin.HTTPHandler
		wantRule    string
		wantReason  string
		wantOutcome string
		wantAttrs   map[string]string
		wantEvent   string
		wantOp      [2]string
		forbid      string
	}{
		{
			name: "cookie_only_no_secret_leak",
			req: func() *http.Request {
				return newReq(http.MethodGet, "https://www.bilibili.com/video/BV1xx", http.NoBody, map[string]string{"Cookie": "SESSDATA=super-secret-cookie; DedeUserID=42"})
			},
			wantReason: "skip:cookie_only", wantOutcome: "pass", forbid: "super-secret-cookie",
		},
		{
			name: "unmatched_host_ignores_cookie",
			req: func() *http.Request {
				return newReq(http.MethodGet, "https://evil.example/video/BV1xx", http.NoBody, map[string]string{"Cookie": "SESSDATA=evil; DedeUserID=999"})
			},
			wantRule: "/video/BV1xx", wantReason: "skip:unmatched_host", wantOutcome: "pass", forbid: "evil",
		},
		{
			name: "non_grpc",
			req: func() *http.Request {
				return newReq(http.MethodPost, "https://grpc.biliapi.net"+viewProgressPath, strings.NewReader("{}"), map[string]string{"Content-Type": "application/json"})
			},
			wantReason: "skip:non_grpc", wantOutcome: "pass",
		},
		{
			name: "chronos_patched",
			req: func() *http.Request {
				return newReq(http.MethodPost, "https://grpc.biliapi.net"+viewProgressPath, bytes.NewReader([]byte("opaque")), map[string]string{"Content-Type": "application/grpc", "User-Agent": "bili-universal/91600000"})
			},
			next:     respond(progressResponse(nestedMessage(2, chronosFixture("45b564f5ba1fdd3746406937059addd8")))),
			wantRule: viewProgressPath, wantReason: "patch:chronos", wantOutcome: "patched",
			wantAttrs: map[string]string{"client_edition": "airborne", "chronos_md5": chronosUniversal},
			wantOp:    [2]string{"view_progress", "chronos_patched"},
		},
		{
			name: "chronos_unknown",
			req: func() *http.Request {
				return newReq(http.MethodPost, "https://grpc.biliapi.net"+viewProgressPath, bytes.NewReader([]byte("opaque")), map[string]string{"Content-Type": "application/grpc", "User-Agent": "bili-universal/91600000"})
			},
			next:       respond(progressResponse(nestedMessage(2, chronosFixture("af31f8279eeb6299c85e0c9131aa0881")))),
			wantReason: "skip:unknown_chronos", wantOutcome: "pass",
			wantOp: [2]string{"view_progress", "chronos_unknown"},
		},
		{
			name: "chapters_injected",
			req: func() *http.Request {
				return progressRequest(t, viewUniteProgressPath, chapVid, "bili-universal/91800000")
			},
			next:     respond(progressResponse(nestedMessage(2, chronosFixture("45b564f5ba1fdd3746406937059addd8")))),
			wantRule: viewUniteProgressPath, wantReason: "inject:chapters", wantOutcome: "injected",
			wantAttrs: map[string]string{"client_edition": "chapters", "chapter_ads": "1"},
			wantOp:    [2]string{"view_progress", "chapters_injected"},
		},
		{
			name:     "danmaku_subdivide",
			req:      func() *http.Request { return dmReq(201, biliwire.DMRequest{Index: 1, PullMode: 1}) },
			next:     respond(rangeResponse([]uint64{0, 120000, 360000})),
			wantRule: dmSegmentPath, wantReason: "rewrite:subdivide", wantOutcome: "subdivided",
		},
		{
			name: "danmaku_cache_hit_airborne",
			setup: func() {
				cacheDanmakuAds(t, p, "192.0.2.1", testCookie, 201, []timeline.Segment{{Start: 30, End: 42}})
			},
			req: func() *http.Request { return dmReq(201, biliwire.DMRequest{PS: 30000, PE: 45000, PullMode: 1}) },
			next: func(context.Context, *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
				t.Error("danmaku cache hit unexpectedly called upstream")
				return nil, http.ErrHandlerTimeout
			},
			wantReason: "inject:airborne", wantOutcome: "injected",
			wantAttrs: map[string]string{"danmaku_source": "cache", "cues": "1"},
			wantEvent: "danmaku_cache_hit",
			wantOp:    [2]string{"danmaku", "injected_airborne"},
		},
		{
			name:       "short_video_skip",
			req:        func() *http.Request { return dmReq(202, biliwire.DMRequest{Index: 1, PullMode: 1}) },
			next:       respond(rangeResponse([]uint64{0, 120000, 360000})),
			wantReason: "skip:short_video", wantOutcome: "pass",
			wantOp: [2]string{"recognition", "skipped_short"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setup != nil {
				tc.setup()
			}
			res := run(tc.req(), tc.next)
			if (tc.wantRule != "" && res.Trace.Rule != tc.wantRule) || res.Trace.Reason != tc.wantReason || res.Trace.Outcome != tc.wantOutcome {
				t.Fatalf("unexpected trace: %+v", res.Trace)
			}
			for k, v := range tc.wantAttrs {
				if res.Trace.Attributes[k] != v {
					t.Fatalf("attr %s = %q, want %q (%+v)", k, res.Trace.Attributes[k], v, res.Trace)
				}
			}
			if tc.wantEvent != "" && !slices.ContainsFunc(res.Trace.Events, func(ev plugin.TraceEvent) bool { return ev.Name == tc.wantEvent }) {
				t.Fatalf("missing event %q: %+v", tc.wantEvent, res.Trace.Events)
			}
			if tc.wantOp[0] != "" && outcomeCount(services.Outcomes, tc.wantOp[0], tc.wantOp[1]) != 1 {
				t.Fatalf("%s/%s count != 1: %+v", tc.wantOp[0], tc.wantOp[1], services.Outcomes.Snapshot())
			}
			if tc.forbid != "" {
				if raw, _ := json.Marshal(res.Trace); bytes.Contains(raw, []byte(tc.forbid)) {
					t.Fatalf("trace leaked %q: %s", tc.forbid, raw)
				}
			}
		})
	}
	if outcomeCount(services.Outcomes, "danmaku", "cache_hit") != 1 {
		t.Fatalf("missing danmaku/cache_hit outcome: %+v", services.Outcomes.Snapshot())
	}

	// Validation-race rollback via Checkpoint/Restore records rollback trace & outcome.
	rbVid := biliwire.Video{Aid: 100, CID: 203}
	rbState := &entry{State: stateSuccess, Duration: 720, ads: []timeline.Segment{{Start: 10, End: 20}}, expires: time.Now().Add(time.Hour)}
	p.mu.Lock()
	p.entries[p.taskKey("client", "", rbVid)] = rbState
	p.mu.Unlock()
	rbReq := progressRequest(t, viewProgressPath, rbVid, "bili-universal/91800000")
	defer rbReq.Body.Close()
	raw := zipped(frame(zipped(biliwire.AppendString(nil, 99, "original")), true))
	probe := &chapterCloseProbe{ReadCloser: io.NopCloser(bytes.NewReader(raw)), plugin: p, onClose: func() {
		p.mu.Lock()
		rbState.Duration = 60 // invalidate during provisional write
		p.mu.Unlock()
	}}
	rbResp := plugin.NewHTTPResponse(&http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/grpc"}, "Content-Encoding": {"gzip"}, "Grpc-Encoding": {"gzip"}},
		Trailer:    http.Header{"Grpc-Status": {"0"}},
		Body:       probe,
		Request:    rbReq,
	}, p.budget)
	tr := plugin.NewTraceRecorder()
	p.rewriteProgress(rbReq.Context(), nil, tr, rbResp, interceptedRequest{path: viewProgressPath, video: rbVid, client: clientChapters}, "client", "", time.Now())
	_ = rbResp.Close()
	snap := tr.Snapshot()
	if snap.Reason != "rollback:validation_race" || snap.Outcome != "rollback" ||
		!slices.ContainsFunc(snap.Events, func(ev plugin.TraceEvent) bool { return ev.Name == "rollback" }) ||
		outcomeCount(services.Outcomes, "view_progress", "rollback") != 1 {
		t.Fatalf("unexpected rollback trace/outcome: %+v %+v", snap, services.Outcomes.Snapshot())
	}

	// Non-Bilibili r.URL must leave cached cookies and cookie counters untouched.
	selectTestCookie(p, "192.0.2.9", "SESSDATA=good-session; DedeUserID=7")
	beforeCookies := p.Report().(report).Cookies
	for _, cookieHeader := range []string{"SESSDATA=evil; DedeUserID=999", "SESSDATA="} {
		evilReq := newReq(http.MethodGet, "https://evil.example/rewritten", http.NoBody, map[string]string{"Cookie": cookieHeader})
		evilEx := plugintest.NewHTTPExchange(evilReq, services.BodyMemory)
		evilEx.Flow = plugin.Flow{Host: "www.bilibili.com", Port: 443, Source: netip.MustParseAddrPort("192.0.2.9:4321")}
		evilRes, err := plugintest.RunHTTP(t.Context(), inst, evilEx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if evilRes.Trace.Reason != "skip:unmatched_host" || evilRes.Trace.Outcome != "pass" {
			t.Fatalf("unmatched host trace = %+v", evilRes.Trace)
		}
	}
	afterCookies := p.Report().(report).Cookies
	if afterCookies != beforeCookies {
		t.Fatalf("unmatched host mutated cookie diagnostics: before=%+v after=%+v", beforeCookies, afterCookies)
	}
	if got := selectTestCookie(p, "192.0.2.9", "buvid3=device"); got != "DedeUserID=7; SESSDATA=good-session" {
		t.Fatalf("unmatched host poisoned or wiped cached cookie: got %q", got)
	}
}

func TestHealthReporting(t *testing.T) {
	expect := func(inst *plugin.Instance, state plugin.HealthState, substr string) {
		t.Helper()
		h := inst.Health()
		if h.State != state || (substr != "" && !strings.Contains(h.Reason, substr)) || (substr == "" && state == plugin.HealthHealthy && h.Reason != "") {
			t.Fatalf("health = %+v, want state=%s substr=%q", h, state, substr)
		}
	}
	inst, p, _ := buildTestInstance(t, `cloud_cache: false api_url: 'https://model.test/v1/chat/completions' model: 'fixture'`)
	expect(inst, plugin.HealthHealthy, "")

	p.mu.Lock()
	p.api.CooldownUntil, p.api.LastRejection = time.Now().Add(time.Minute), "HTTP status 412"
	p.mu.Unlock()
	expect(inst, plugin.HealthDegraded, "HTTP status 412")
	p.mu.Lock()
	p.api.CooldownUntil = time.Now().Add(-time.Second)
	p.mu.Unlock()
	expect(inst, plugin.HealthHealthy, "")

	p.mu.Lock()
	p.entries["missing"] = &entry{State: stateMissingCookie, expires: time.Now().Add(time.Hour)}
	p.mu.Unlock()
	expect(inst, plugin.HealthDegraded, "missing")
	selectTestCookie(p, "192.0.2.1", "SESSDATA=valid-session")
	expect(inst, plugin.HealthHealthy, "")

	// Invalid cookie degrades health and recovers on authenticated Bilibili API
	// success even while the old 24h-cached invalid_cookie entry remains present.
	invalidEntry := &entry{AID: 100, CID: 200, State: stateRunning}
	p.mu.Lock()
	p.entries["invalid"] = invalidEntry
	p.finishTaskLocked(invalidEntry, nil, loginFailure("SESSDATA=expired"), false)
	p.mu.Unlock()
	expect(inst, plugin.HealthDegraded, "invalid")

	// Unauthenticated or login_mid=0 API responses must not clear invalid cookie.
	authTask := &job{video: biliwire.Video{Aid: 100, CID: 201}, cookie: "SESSDATA=expired", entry: &entry{AID: 100, CID: 201}}
	expiredClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return rawASRResponse(`{"code":0,"data":{"aid":100,"cid":201,"login_mid":0,"subtitle":{"subtitles":[]}}}`), nil
	})}
	if _, err := p.readSubtitles(t.Context(), expiredClient, authTask, 720); err == nil {
		t.Fatal("expected invalid cookie error for login_mid=0")
	}
	expect(inst, plugin.HealthDegraded, "invalid")

	// A playable DASH track can be served to an anonymous client.
	audioClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return rawASRResponse(`{"code":0,"data":{"aid":100,"cid":201,"timelength":720000,"dash":{"audio":[{"id":30216,"base_url":"https://audio.bilivideo.com/fixture"}]}}}`), nil
	})}
	if _, err := p.audioURLs(t.Context(), audioClient, authTask, 720); err != nil {
		t.Fatal(err)
	}
	expect(inst, plugin.HealthDegraded, "invalid")

	// Fresh authenticated Bilibili API success clears degradation despite the cached entry.
	freshTask := &job{video: biliwire.Video{Aid: 100, CID: 202}, cookie: "SESSDATA=fresh", entry: &entry{AID: 100, CID: 202}}
	freshClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return rawASRResponse(`{"code":0,"data":{"aid":100,"cid":202,"login_mid":42,"subtitle":{"subtitles":[]}}}`), nil
	})}
	_, _ = p.readSubtitles(t.Context(), freshClient, freshTask, 720)
	expect(inst, plugin.HealthHealthy, "")

	// Cookie persistence error degrades health while saveErr is active, clears
	// once Flush succeeds, and does not flap on later pending saves.
	storage := &failingCookieStorage{Storage: cookieTestStorage(t)}
	persistP := setupCookiePlugin(t, storage, `cloud_cache: false api_url: 'https://model.test/v1/chat/completions' model: 'fixture'`, nil)
	persistInst := persistP.instance()
	expect(persistInst, plugin.HealthHealthy, "")
	selectTestCookie(persistP, "192.0.2.1", "SESSDATA=persist-1")
	storage.fail.Store(true)
	if err := persistP.cookies.Flush(); err == nil {
		t.Fatal("expected cookie flush error")
	}
	expect(persistInst, plugin.HealthDegraded, "cookie persistence failing")
	storage.fail.Store(false)
	if err := persistP.cookies.Flush(); err != nil {
		t.Fatalf("cookie flush recovery failed: %v", err)
	}
	expect(persistInst, plugin.HealthHealthy, "")
	selectTestCookie(persistP, "192.0.2.1", "SESSDATA=persist-2")
	if status := persistP.Report().(report).Cookies; !status.PersistencePending || status.PersistenceErrors == 0 {
		t.Fatalf("expected pending save with historical error count: %+v", status)
	}
	expect(persistInst, plugin.HealthHealthy, "")

	cloudInst, cloudP, _ := buildTestInstance(t, `cloud_cache: true`)
	expect(cloudInst, plugin.HealthHealthy, "")
	cloudP.mu.Lock()
	cloudP.finishCloudLookupLocked(nil, cloudRow{}, 720, false, http.ErrHandlerTimeout)
	cloudP.mu.Unlock()
	expect(cloudInst, plugin.HealthDegraded, "cloud cache")
	cloudP.mu.Lock()
	cloudP.finishCloudLookupLocked(nil, cloudRow{}, 720, false, nil)
	cloudP.mu.Unlock()
	expect(cloudInst, plugin.HealthHealthy, "")

	_ = p.Close()
	expect(inst, plugin.HealthDegraded, "stopped")
}

func TestStatusCommandDisplaysDegradedHealth(t *testing.T) {
	services := plugincli.Services{Status: func(context.Context) (api.PluginStatus, error) {
		return api.PluginStatus{Plugins: []api.PluginInstanceStatus{{
			ID: "personal", Type: "bilijump", Enabled: true, State: "active",
			Health: "degraded", HealthReason: "bilibili api cooldown: HTTP status 412",
			Details: []byte(`{"configured_model":"fixture"}`),
		}}}, nil
	}}
	cmd := Commands(services)[0]
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Health: degraded: bilibili api cooldown: HTTP status 412") {
		t.Fatalf("degraded health missing from CLI status:\n%s", out.String())
	}
}
