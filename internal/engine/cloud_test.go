// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/api"
	"github.com/LostAttractor/kaguya/client/plugincli"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/config_parser"
	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
)

type cacheQuery struct {
	SQL    string            `json:"sql"`
	Params []json.RawMessage `json:"params"`
}

func cloudTestConfig(t *testing.T) config {
	c := testConfig(t)
	c.CloudCache, c.CloudWriteback = true, true
	c.CloudAPIURL, c.CloudAPIKey = "https://cache.test/query", "cloud-secret"
	c.CloudTimeout = time.Second
	return c
}

func d1Response(rows ...any) *http.Response {
	return jsonResponse(map[string]any{"success": true, "result": []any{map[string]any{"success": true, "results": append([]any{}, rows...)}}})
}

func cacheTransport(t *testing.T, cache func(*http.Request, cacheQuery) (*http.Response, error), next http.RoundTripper) http.RoundTripper {
	t.Helper()
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() != "cache.test" {
			if next == nil {
				t.Errorf("cache hit unexpectedly needed %s", r.URL.Hostname())
				return nil, fmt.Errorf("unexpected endpoint")
			}
			if r.Header.Get("Authorization") == "Bearer cloud-secret" {
				t.Error("cloud credential leaked to another service")
			}
			return next.RoundTrip(r)
		}
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer cloud-secret" || r.Header.Get("Cookie") != "" || r.Header.Get("Referer") != "" {
			t.Error("cloud query did not isolate credentials")
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		for _, secret := range []string{"secret-session", "model-secret", "cloud-secret", "192.0.2.1", "aisubtitle.hdslb.com", "sponsor promotion"} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Errorf("cloud payload leaked %s", secret)
			}
		}
		var query cacheQuery
		if err := json.Unmarshal(raw, &query); err != nil {
			t.Error(err)
		}
		return cache(r, query)
	})
}

func waitCloudWrites(t *testing.T, p *bilijump) report {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		r := p.Report().(report)
		if r.CloudCache.Pending == 0 {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatal("cloud write did not finish")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCloudHitsReuseDurationAndSkipSubtitlesAndModel(t *testing.T) {
	// Optional product names and descriptions survive cloud hits and disk restore.
	for _, tc := range []struct{ data, productName, summary string }{
		{`{"ads":[{"start_time":"10.125","end_time":"20"}],"msg":"广告"}`, "", ""},
		{`{"ads":[{"start_time":"10.125","end_time":"20","product_name":" 合成耳机 ","ad_content":" 推广某款耳机，\n介绍降噪 "}],"msg":"广告"}`, "合成耳机", "推广某款耳机， 介绍降噪"},
		{`{"ads":[],"msg":"无广告"}`, "", ""},
	} {
		data := tc.data
		t.Run(data, func(t *testing.T) {
			c := cloudTestConfig(t)
			c.APIURL, c.APIKey, c.Model = "", "", "" // Cloud-only mode, as in Surge.
			c.CacheFile = filepath.Join(t.TempDir(), "cache.json")
			p := newTestPlugin(t, c)
			p.recordMetadata("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200}, observedMetadata{Duration: 720})
			logger, hook := test.NewNullLogger()
			p.log = log.NewEntry(logger)
			var queries atomic.Int32
			client := &http.Client{Transport: cacheTransport(t, func(_ *http.Request, q cacheQuery) (*http.Response, error) {
				queries.Add(1)
				if q.SQL != cloudSelectSQL || len(q.Params) != 1 || string(q.Params[0]) != `"200"` {
					t.Errorf("wrong CID query: %+v", q)
				}
				return d1Response(map[string]any{"data": data, "model": "other-model", "title": "共享结果"}), nil
			}, nil)}
			stop := startWorker(t, p, client)
			state := p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
			await(t, state.done)
			got := p.Report().(report)
			if got.CloudCache.Hits != 1 || got.Totals.Succeeded != 1 || got.Totals.Failed != 0 || got.Tasks[0].Source != "cloud" || got.Tasks[0].Model != "other-model" {
				t.Fatalf("missing cloud success: %+v", got)
			}
			if !strings.Contains(renderTasks(got.Tasks), "success/cloud") {
				t.Fatal("text status hides cloud source")
			}
			for _, ads := range [][]timeline.Segment{state.ads, got.Tasks[0].Segments} {
				if len(ads) > 0 && (ads[0].ProductName != tc.productName || ads[0].Summary != tc.summary) {
					t.Fatalf("cloud descriptions lost: %+v", ads)
				}
			}
			request := dmRequest(context.Background(), 200, 1)
			cue := hasCue(t, callMobile(t, p, request, nil))
			if cue != (got.Tasks[0].Ads > 0) {
				t.Fatal("cloud result did not drive danmaku injection")
			}
			if p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200}) != state || queries.Load() != 1 {
				t.Fatal("local hit repeated cloud work")
			}
			stop()
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}
			restored := newTestPlugin(t, c).enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
			if restored.State != stateSuccess || !reflect.DeepEqual(restored.ads, state.ads) {
				t.Fatal("cloud result was not persisted locally")
			}
			for _, e := range hook.AllEntries() {
				if strings.HasPrefix(e.Message, "shared cache hit") {
					if e.Data["source"] != "cloud" || e.Data["bvid"] != bvidForAid(100) {
						t.Fatal("missing cloud log context")
					}
				}
			}
		})
	}
}

func TestDefaultCloudUsesUpstreamResult(t *testing.T) {
	// Read-only upstream response captured on 2026-09-08 for the reported video.
	raw, err := os.ReadFile("testdata/cloud/BV1y5gP61E6m.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, settings := range []string{"", `api_url:'https://model.test/v1/chat/completions' model:'k3'`} {
		t.Run(settings, func(t *testing.T) {
			sections, err := config_parser.Parse("bilijump { " + settings + " }")
			if err != nil {
				t.Fatal(err)
			}
			conf, err := parseConfig(sections[0])
			if err != nil {
				t.Fatal(err)
			}
			p := newTestPlugin(t, conf)
			if !p.conf.CloudCache || p.conf.CloudWriteback || p.conf.CloudAPIURL != defaultCloudAPIURL || p.conf.CloudAPIKey != defaultCloudAPIKey || p.conf.CloudAPIKey == "" {
				t.Fatal("default shared-cache configuration is incomplete")
			}
			const aid, cid = 117093173434507, 40904820280
			p.recordMetadata("client", "", biliwire.Video{Aid: aid, CID: cid}, observedMetadata{Duration: 720})
			if bvidForAid(aid) != "BV1y5gP61E6m" {
				t.Fatal("fixture video identifiers do not agree")
			}
			var queries atomic.Int32
			stop := startWorker(t, p, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				queries.Add(1)
				if r.URL.String() != defaultCloudAPIURL || r.Method != http.MethodPost {
					t.Error("cloud hit must use the default endpoint without metadata or model requests")
					return nil, fmt.Errorf("unexpected endpoint")
				}
				if r.Header.Get("Authorization") != "Bearer "+defaultCloudAPIKey || r.Header.Get("Cookie") != "" {
					t.Error("default query credential mismatch")
				}
				var query cacheQuery
				if err := json.NewDecoder(r.Body).Decode(&query); err != nil || query.SQL != cloudSelectSQL || len(query.Params) != 1 || string(query.Params[0]) != `"40904820280"` {
					t.Error("default query must select only the requested CID")
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
			})})
			state := p.enqueue("client", "", biliwire.Video{Aid: aid, CID: cid})
			await(t, state.done)
			stop()
			got := p.Report().(report)
			if queries.Load() != 1 || got.CloudCache.Hits != 1 || got.CloudCache.Written != 0 || state.Source != "cloud" || state.Model != "gemini-2.5-flash" || !reflect.DeepEqual(state.ads, []timeline.Segment{{Start: 255.28, End: 358.289, ProductName: "吉普小金锤往复式剃须刀", Summary: "详细介绍吉普小金锤往复式剃须刀的特点、优惠价格、购买方式及售后保障，并鼓励用户评论领取优惠券购买。"}}) {
				t.Fatalf("default cloud result was not used: %+v", got)
			}
			response := dmResponse()
			controlled := plugin.NewHTTPResponse(response, testBodyMemory)
			if injectResponse(controlled, cid, 1, state.ads) != 1 {
				t.Fatal("reported video's cloud result did not produce an airborne cue")
			}
			response = takeResponse(t, controlled)
			body, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			payload, err := decodeFixture(t, body, response.Header)
			if err != nil || !bytes.Contains(payload, []byte("airborne:358289")) || !bytes.Contains(payload, []byte("ordinary danmaku")) {
				t.Fatalf("cloud interval was not preserved in the mobile response: %v", err)
			}
		})
	}
}

func TestCloudMissWritesCompatibleResultsAfterPublishingSuccess(t *testing.T) {
	// Shared results retain both text fields, including empty strings when absent.
	for _, tc := range []struct{ data, productName, summary string }{
		{`{"ads":[{"start_time":10,"end_time":20,"product_name":"合成耳机","ad_content":"推广某款耳机"}]}`, "合成耳机", "推广某款耳机"},
		{`{"ads":[{"start_time":10,"end_time":20,"ad_content":"推广某款耳机"}]}`, "", "推广某款耳机"},
		{`{"ads":[{"start_time":10,"end_time":20}]}`, "", ""},
		{`{"ads":[]}`, "", ""},
	} {
		data := tc.data
		t.Run(data, func(t *testing.T) {
			c := cloudTestConfig(t)
			p := newTestPlugin(t, c)
			entered, release := make(chan struct{}), make(chan struct{})
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
				return jsonResponse(map[string]any{"model": "resolved-model", "choices": []any{map[string]any{"message": map[string]string{"content": data}}}, "usage": map[string]int{"total_tokens": 73}}), nil
			}, nil)
			var writes atomic.Int32
			client.Transport = cacheTransport(t, func(r *http.Request, q cacheQuery) (*http.Response, error) {
				if q.SQL == cloudSelectSQL {
					return d1Response(), nil
				}
				writes.Add(1)
				if q.SQL != cloudUpsertSQL || len(q.Params) != 9 {
					t.Errorf("incompatible upsert: %+v", q)
					return d1Response(), nil
				}
				for i, want := range map[int]string{0: `"100"`, 1: fmt.Sprintf("%q", bvidForAid(100)), 2: `"200"`, 4: `""`, 5: `"fixture video"`, 6: `"字幕"`, 7: `"resolved-model"`, 8: `73`} {
					if string(q.Params[i]) != want {
						t.Errorf("upsert param %d = %s, want %s", i, q.Params[i], want)
					}
				}
				var raw string
				_ = json.Unmarshal(q.Params[3], &raw)
				t.Logf("shared result fixture: %s", raw)
				var result struct {
					Ads []timeline.Segment
					Msg string
				}
				if json.Unmarshal([]byte(raw), &result) != nil || result.Ads == nil || result.Msg == "" {
					t.Errorf("browser-incompatible result: %s", raw)
				}
				for _, ad := range result.Ads {
					if ad.ProductName != tc.productName || ad.Summary != tc.summary ||
						!strings.Contains(raw, `"product_name":`+fmt.Sprintf("%q", tc.productName)) || !strings.Contains(raw, `"ad_content":`+fmt.Sprintf("%q", tc.summary)) {
						t.Errorf("shared result lost descriptions: %s", raw)
					}
				}
				close(entered)
				select {
				case <-release:
					return d1Response(), nil
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}, client.Transport)
			startWorker(t, p, client)
			state := p.enqueue("192.0.2.1", "SESSDATA=secret-session", biliwire.Video{Aid: 100, CID: 200})
			await(t, entered)
			await(t, state.done)
			pending := p.Report().(report)
			if pending.Totals.Succeeded != 1 || pending.CloudCache.Pending != 1 || pending.Tasks[0].CloudWrite != "pending" {
				t.Fatalf("success waited for upload: %+v", pending)
			}
			responseReady := make(chan struct{})
			go func() {
				defer close(responseReady)
				r := dmRequest(context.Background(), 200, 1)
				r.Header.Set("Cookie", "SESSDATA=secret-session")
				if hasCue(t, callMobile(t, p, r, nil)) != strings.Contains(data, "start_time") {
					t.Error("pending upload blocked recognition result")
				}
			}()
			await(t, responseReady)
			close(release)
			got := waitCloudWrites(t, p)
			if got.CloudCache.Misses != 1 || got.CloudCache.Written != 1 || got.CloudCache.WriteFailed != 0 || got.Tasks[0].CloudWrite != "saved" || got.Tasks[0].Source != "model" || writes.Load() != 1 {
				t.Fatalf("wrong upload outcome: %+v", got)
			}
		})
	}
}

func TestCloudReadFailuresFallBackToModel(t *testing.T) {
	for _, failure := range []string{"http", "sql", "malformed", "missing-ads", "invalid-time", "timeout"} {
		t.Run(failure, func(t *testing.T) {
			c := cloudTestConfig(t)
			c.CloudWriteback = false
			c.CloudTimeout = 20 * time.Millisecond
			p := newTestPlugin(t, c)
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
				return modelResponse(`{"ads":[{"start_time":10,"end_time":20}]}`), nil
			}, nil)
			client.Transport = cacheTransport(t, func(r *http.Request, q cacheQuery) (*http.Response, error) {
				if q.SQL != cloudSelectSQL {
					t.Error("read-only cache attempted a write")
				}
				switch failure {
				case "http":
					return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
				case "sql":
					return jsonResponse(map[string]any{"success": true, "result": []any{map[string]any{"success": false, "results": []any{}}}}), nil
				case "malformed":
					return jsonResponse(map[string]bool{"success": true}), nil
				case "missing-ads":
					return d1Response(map[string]string{"data": `{"msg":"failure"}`}), nil
				case "invalid-time":
					return d1Response(map[string]string{"data": `{"ads":[{"start_time":null,"end_time":20}]}`}), nil
				default:
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
			}, client.Transport)
			startWorker(t, p, client)
			state := p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 200})
			await(t, state.done)
			got := p.Report().(report)
			if got.CloudCache.ReadFailed != 1 || got.CloudCache.Hits != 0 || got.Totals.Failed != 0 || got.Totals.Succeeded != 1 || got.Tasks[0].Source != "model" {
				t.Fatalf("cache failure affected model result: %+v", got)
			}
		})
	}
}

func TestCloudWriteFailureAndCancellationKeepSuccess(t *testing.T) {
	for _, mode := range []string{"failure", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			c := cloudTestConfig(t)
			p := newTestPlugin(t, c)
			entered := make(chan struct{})
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) { return modelResponse(`{"ads":[]}`), nil }, nil)
			client.Transport = cacheTransport(t, func(r *http.Request, q cacheQuery) (*http.Response, error) {
				if q.SQL == cloudSelectSQL {
					return d1Response(), nil
				}
				close(entered)
				if mode == "cancel" {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				return jsonResponse(map[string]any{"success": false, "errors": []any{map[string]string{"message": "do not expose reflected-secret"}}}), nil
			}, client.Transport)
			stop := startWorker(t, p, client)
			state := p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 200})
			await(t, entered)
			await(t, state.done)
			if mode == "cancel" {
				stop()
			}
			got := waitCloudWrites(t, p)
			if got.Totals.Succeeded != 1 || got.Totals.Failed != 0 || got.Tasks[0].State != stateSuccess {
				t.Fatalf("upload failure discarded recognition: %+v", got)
			}
			if mode == "failure" && (got.CloudCache.WriteFailed != 1 || got.Tasks[0].CloudWrite != "failed" || strings.Contains(got.Tasks[0].CloudError, "reflected-secret")) {
				t.Fatalf("bad upload diagnostic: %+v", got)
			}
			if mode == "cancel" && (got.CloudCache.WriteFailed != 0 || got.Tasks[0].CloudWrite != "canceled") {
				t.Fatalf("cancellation miscounted: %+v", got)
			}
		})
	}
}

func TestCloudNeverPublishesFailedOrMissingSubtitleTasks(t *testing.T) {
	for _, noSubtitle := range []bool{true, false} {
		c := cloudTestConfig(t)
		p := newTestPlugin(t, c)
		client := fixtureClient(t, func(*http.Request) (*http.Response, error) { return modelResponse(`{"error":"bad output"}`), nil }, nil)
		next := client.Transport
		client.Transport = cacheTransport(t, func(_ *http.Request, q cacheQuery) (*http.Response, error) {
			if q.SQL != cloudSelectSQL {
				t.Error("unsuccessful recognition was published")
			}
			return d1Response(), nil
		}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if noSubtitle && r.URL.Hostname() == "aisubtitle.hdslb.com" {
				return jsonResponse(map[string]any{"body": []any{}}), nil
			}
			return next.RoundTrip(r)
		}))
		stop := startWorker(t, p, client)
		state := p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 200})
		await(t, state.done)
		stop()
		got := p.Report().(report)
		if got.Totals.Succeeded != 0 || got.CloudCache.Written != 0 || got.CloudCache.Pending != 0 {
			t.Fatalf("unexpected cache write: %+v", got)
		}
	}
}

func TestCloudConfigurationAndNamespace(t *testing.T) {
	t.Setenv("BILIJUMP_CLOUD_TEST_KEY", "cloud-env-secret")
	t.Setenv("BILIJUMP_CLOUD_TEST_EMPTY", "")
	for _, settings := range []string{
		`cloud_cache:false`,
		`cloud_cache:true cloud_api_url:'https://user:secret@cache.test/query'`,
		`cloud_cache:false cloud_writeback:true api_url:'https://model.test/v1/chat/completions' model:'fixture'`,
		`cloud_timeout:0s`,
		`cloud_timeout:31s`,
		`cloud_api_key_env:'BILIJUMP_CLOUD_TEST_EMPTY'`,
	} {
		sections, err := config_parser.Parse("bilijump { " + settings + " }")
		if err != nil {
			t.Fatal(err)
		}
		c, err := parseConfig(sections[0])
		if err != nil {
			t.Fatal(err)
		}
		if err = c.validate(); err == nil || strings.Contains(err.Error(), "user:secret") {
			t.Fatalf("invalid/unsafe configuration diagnostic: %v", err)
		}
	}
	c := testConfig(t)
	if c.CloudCache || c.CloudWriteback || c.CloudAPIKey != "" {
		t.Fatal("explicit cloud opt-out was ignored")
	}
	for _, tc := range []struct{ settings, key string }{
		{`cloud_api_key:'custom-token'`, "custom-token"},
		{`cloud_api_key_env:'BILIJUMP_CLOUD_TEST_KEY'`, "cloud-env-secret"},
		{`cloud_api_url:'https://cache.test/query'`, ""},
		{`cloud_api_url:'` + defaultCloudAPIURL + `?custom=true'`, ""},
	} {
		sections, err := config_parser.Parse("bilijump { " + tc.settings + " }")
		if err != nil {
			t.Fatal(err)
		}
		conf, err := parseConfig(sections[0])
		if err != nil {
			t.Fatal(err)
		}
		if p := newTestPlugin(t, conf); p.conf.CloudAPIKey != tc.key {
			t.Fatal("custom endpoint or credentials inherited the public default token")
		}
	}
	c = cloudTestConfig(t)
	c.APIURL, c.Model, c.APIKey = "", "", ""
	c.CloudAPIKey = ""
	c.CloudAPIKeyEnv = "BILIJUMP_CLOUD_TEST_KEY"
	t.Setenv(c.CloudAPIKeyEnv, "cloud-env-secret")
	p := newTestPlugin(t, c)
	if p.conf.CloudAPIKey != "cloud-env-secret" {
		t.Fatal("cloud credential environment not resolved")
	}
	base := cloudTestConfig(t)
	for _, change := range []func(*config){func(c *config) { c.CloudAPIURL = "https://other.test/query" }, func(c *config) { c.CloudAPIKey = "another-token" }, func(c *config) { c.CloudCache = false; c.CloudWriteback = false }} {
		changed := base
		change(&changed)
		if changed.cloudNamespace() == base.cloudNamespace() {
			t.Fatal("cloud contexts share local cache identity")
		}
	}
	// Reports must expose counters and provenance, never service credentials.
	raw, _ := json.Marshal(p.Report())
	if bytes.Contains(raw, []byte("cloud-env-secret")) {
		t.Fatal("cloud credential leaked into status")
	}
	var output bytes.Buffer
	command := Commands(plugincli.Services{Status: func(context.Context) (api.PluginStatus, error) {
		return api.PluginStatus{Plugins: []api.PluginInstanceStatus{{ID: "test", Details: raw}}}, nil
	}})[0]
	command.SetOut(&output)
	if err := command.Execute(); err != nil || !strings.Contains(output.String(), "Cloud: hit=") {
		t.Fatalf("cloud status not rendered: %v %s", err, output.String())
	}
}
