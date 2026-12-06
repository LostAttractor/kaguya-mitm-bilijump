// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"google.golang.org/protobuf/encoding/protowire"
)

func policyMetadata(duration float64) *http.Response {
	// The archive total and other P must not override the requested CID.
	return jsonResponse(map[string]any{"code": 0, "data": map[string]any{
		"aid": 100, "title": "fixture video", "duration": 999,
		"pages": []any{map[string]any{"cid": 200, "duration": duration}, map[string]any{"cid": 201, "duration": 600}},
	}})
}

func cueTexts(t *testing.T, response *http.Response) []string {
	t.Helper()
	payload := readProgress(t, response)
	var texts []string
	if !biliwire.Fields(payload, func(n protowire.Number, kind protowire.Type, raw []byte) {
		if n != 1 || kind != protowire.BytesType {
			return
		}
		elem, _ := protowire.ConsumeBytes(raw)
		action, _ := biliwire.Bytes(elem, 10)
		if strings.HasPrefix(string(action), "airborne:") {
			content, _ := biliwire.Bytes(elem, 7)
			texts = append(texts, string(content))
		}
	}) {
		t.Fatal("invalid danmaku response")
	}
	return texts
}

func TestKnownShortVideoSkipsQueueAndPreservesDanmaku(t *testing.T) {
	c := cloudTestConfig(t)
	c.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	p := newTestPlugin(t, c)
	v := biliwire.Video{Aid: 100, CID: 200}
	p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 119.999})
	state := p.enqueue("192.0.2.1", "", v)
	await(t, state.done)
	if state.State != stateSkipped || state.Reason != "short_video" || len(p.queue) != 0 {
		t.Fatalf("short video entered recognition: %+v", state.snapshot())
	}
	original := []uint64{0, 120000, 360000}
	rules, cues := readRange(t, callRange(t, p, 200, biliwire.DMRequest{Index: 1, PullMode: 1}, original))
	if !reflect.DeepEqual(rules, original) || len(cues) != 0 || len(p.danmakuCache.entries) != 0 {
		t.Fatalf("short video response rewritten: rules=%v cues=%v", rules, cues)
	}
	status := p.Report().(report)
	if status.Totals.Started != 0 || status.Totals.Succeeded != 0 || status.Totals.Skipped != 1 || status.CloudCache.Hits != 0 || status.CloudCache.Pending != 0 {
		t.Fatalf("short video was counted as recognized or queued for upload: %+v", status)
	}
	if !strings.Contains(renderReport(status), "skipped/short_video") {
		t.Fatal("short-video decision missing from status")
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	restored := newTestPlugin(t, c)
	if e := restored.enqueue("192.0.2.1", "", v); e.State != stateSkipped || e.Duration != 119.999 || len(restored.queue) != 0 {
		t.Fatalf("short-video duration not restored: %+v", e.snapshot())
	}
}

func TestShortVideoMetadataBoundary(t *testing.T) {
	for _, duration := range []float64{119.999, 120, 120.001} {
		for _, provider := range []string{"", "openai", "cloudflare"} {
			t.Run(fmt.Sprintf("duration=%g/provider=%s", duration, provider), func(t *testing.T) {
				c := testConfig(t)
				if provider != "" {
					c = asrTestConfig(t, provider)
				}
				p := newTestPlugin(t, c)
				var metadata, transcripts, models atomic.Int32
				client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
					models.Add(1)
					return modelResponse(`{"ads":[]}`), nil
				}, nil)
				next := client.Transport
				client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch {
					case r.URL.Path == "/x/web-interface/view":
						metadata.Add(1)
						return policyMetadata(duration), nil
					case r.URL.Hostname() == "aisubtitle.hdslb.com":
						transcripts.Add(1)
						return jsonResponse(map[string]any{"body": []subtitle{{0, duration, "sponsor promotion"}}}), nil
					}
					return next.RoundTrip(r)
				})
				startWorker(t, p, client)
				state := p.enqueue("client", "SESSDATA=fixture", biliwire.Video{Aid: 100, CID: 200})
				await(t, state.done)
				wantState, wantCalls := stateSkipped, int32(0)
				if duration >= 120 {
					wantState, wantCalls = stateSuccess, 1
				}
				if state.State != wantState || state.Duration != duration || metadata.Load() != 1 || transcripts.Load() != wantCalls || models.Load() != wantCalls {
					t.Fatalf("duration boundary: %+v metadata=%d transcripts=%d models=%d", state.snapshot(), metadata.Load(), transcripts.Load(), models.Load())
				}
			})
		}
	}
}

func TestAdvertisementVideoUsesManualCues(t *testing.T) {
	for _, tc := range []struct {
		name, result, text, mode string
		cues                     int // Normalized intervals starting in the first danmaku segment.
	}{
		{"below threshold", `{"ads":[{"start_time":0,"end_time":287.999}]}`, biliwire.AutomaticCueText, skipAutomatic, 1},
		{"exact threshold", `{"ads":[{"start_time":0,"end_time":288}]}`, biliwire.AdvertisementCueText, skipAdvertisement, 1},
		{"whole video", `{"ads":[{"start_time":0,"end_time":360}]}`, biliwire.AdvertisementCueText, skipAdvertisement, 1},
		{"merged overlap", `{"ads":[{"start_time":0,"end_time":150},{"start_time":50,"end_time":200}]}`, biliwire.AutomaticCueText, skipAutomatic, 1},
		{"separate intervals", `{"ads":[{"start_time":0,"end_time":144},{"start_time":216,"end_time":360}]}`, biliwire.AdvertisementCueText, skipAdvertisement, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			// The longest video that one block still covers completely.
			p.recordMetadata("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200}, observedMetadata{Duration: 360})
			startWorker(t, p, fixtureClient(t, func(*http.Request) (*http.Response, error) {
				return modelResponse(tc.result), nil
			}, nil))
			state := p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
			await(t, state.done)
			status := p.Report().(report).Tasks[0]
			if status.State != stateSuccess || status.Duration != 360 || status.SkipMode != tc.mode {
				t.Fatalf("wrong playback decision: %+v", status)
			}
			texts := cueTexts(t, callMobile(t, p, dmRequest(t.Context(), 200, 1), nil))
			if !reflect.DeepEqual(texts, slices.Repeat([]string{tc.text}, tc.cues)) {
				t.Fatalf("cue text=%v want %d of %q", texts, tc.cues, tc.text)
			}
		})
	}
}

func TestAppDurationWinsOverInFlightWebLookup(t *testing.T) {
	for _, tc := range []struct {
		app, web float64
		state    string
		models   int32
	}{
		{119.999, 120, stateSkipped, 0},
		{120, 119, stateSuccess, 1},
	} {
		t.Run(fmt.Sprintf("app=%g/web=%g", tc.app, tc.web), func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			v := biliwire.Video{Aid: 100, CID: 200}
			var models atomic.Int32
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
				models.Add(1)
				return modelResponse(`{"ads":[]}`), nil
			}, nil)
			next := client.Transport
			client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/x/web-interface/view" {
					p.recordMetadata("client", "", v, observedMetadata{Duration: tc.app})
					return policyMetadata(tc.web), nil
				}
				if r.URL.Hostname() == "aisubtitle.hdslb.com" {
					return jsonResponse(map[string]any{"body": []subtitle{{0, tc.app, "sponsor promotion"}}}), nil
				}
				return next.RoundTrip(r)
			})
			startWorker(t, p, client)
			state := p.enqueue("client", "", v)
			await(t, state.done)
			if state.State != tc.state || state.Duration != tc.app || state.MetadataSource != "playback" || models.Load() != tc.models {
				t.Fatalf("web lookup replaced App duration: %+v models=%d", state.snapshot(), models.Load())
			}
		})
	}
}

func TestCloudDurationLookupAndManualFallback(t *testing.T) {
	for _, scenario := range []string{"known", "lookup", "failure", "short"} {
		t.Run(scenario, func(t *testing.T) {
			p := newTestPlugin(t, cloudTestConfig(t))
			v := biliwire.Video{Aid: 100, CID: 200}
			if scenario == "known" {
				p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 720})
			}
			var lookups, queries atomic.Int32
			client := &http.Client{Transport: cacheTransport(t, func(_ *http.Request, q cacheQuery) (*http.Response, error) {
				queries.Add(1)
				if q.SQL != cloudSelectSQL {
					t.Error("cached result was uploaded again")
				}
				return d1Response(map[string]any{"data": `{"ads":[{"start_time":0,"end_time":600}]}`}), nil
			}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/x/web-interface/view" {
					t.Errorf("unexpected recognition request: %s", r.URL.Path)
				}
				lookups.Add(1)
				if scenario == "failure" {
					return &http.Response{StatusCode: 412, Body: http.NoBody}, nil
				}
				if scenario == "short" {
					return policyMetadata(90), nil
				}
				return policyMetadata(720), nil
			}))}
			startWorker(t, p, client)
			state := p.enqueue("192.0.2.1", "", v)
			await(t, state.done)
			var wantTexts []string
			if scenario != "short" {
				wantTexts = []string{biliwire.AdvertisementCueText}
			}
			if scenario == "failure" {
				wantTexts = []string{biliwire.ManualCueText}
			}
			for range 2 {
				texts := cueTexts(t, callMobile(t, p, dmRequest(t.Context(), 200, 1), nil))
				if !reflect.DeepEqual(texts, wantTexts) {
					t.Fatalf("cloud cue=%v want=%v", texts, wantTexts)
				}
			}
			wantLookups := int32(1)
			if scenario == "known" {
				wantLookups = 0
			}
			if queries.Load() != 1 || lookups.Load() != wantLookups || p.Report().(report).Totals.Failed != 0 {
				t.Fatalf("repeated or failed cached recognition: queries=%d metadata=%d", queries.Load(), lookups.Load())
			}
			if scenario == "failure" {
				p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 1000})
				texts := cueTexts(t, callMobile(t, p, dmRequest(t.Context(), 200, 1), nil))
				if !reflect.DeepEqual(texts, []string{biliwire.AutomaticCueText}) || p.Report().(report).Tasks[0].MetadataError != "" {
					t.Fatal("late App duration did not update the playback policy")
				}
			}
		})
	}
}

func TestCachedResultGetsOneDurationLookupWithoutBlockingDelivery(t *testing.T) {
	c := testConfig(t)
	c.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	p := newTestPlugin(t, c)
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("192.0.2.1", "", v)
	now := time.Now()
	raw := fmt.Sprintf(`{%q:{"ads":[{"start_time":0,"end_time":600}],"completed_at":%q,"expires":%q}}`, key, now.Format(time.RFC3339Nano), now.Add(time.Hour).Format(time.RFC3339Nano))
	if err := os.WriteFile(c.CacheFile, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	p = newTestPlugin(t, c)
	state := p.enqueue("192.0.2.1", "", v)
	for range 3 {
		if next := p.enqueue("192.0.2.1", "", v); next != state || !next.finished() {
			t.Fatal("duration enrichment replaced the completed advertisement result")
		}
		texts := cueTexts(t, callMobile(t, p, dmRequest(t.Context(), 200, 1), nil))
		if !reflect.DeepEqual(texts, []string{biliwire.ManualCueText}) {
			t.Fatalf("cached result unavailable before metadata lookup: %v", texts)
		}
	}
	if len(p.queue) != 1 {
		t.Fatalf("queued %d duration lookups", len(p.queue))
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/x/web-interface/view" {
			t.Errorf("metadata enrichment reran recognition: %s", r.URL.Path)
		}
		return policyMetadata(720), nil
	})}
	p.runTask(t.Context(), client, <-p.queue)
	if len(p.queue) != 0 || p.enqueue("192.0.2.1", "", v) != state || state.Duration != 720 {
		t.Fatal("duration enrichment failed or queued another lookup")
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	restored := newTestPlugin(t, c)
	entry := restored.enqueue("192.0.2.1", "", v)
	if entry.Duration != 720 || len(restored.queue) != 0 || entry.playbackPolicy().mode != skipAdvertisement {
		t.Fatalf("duration lost across restart: %+v", entry.snapshot())
	}
}

func TestShortVideoFinishWhileCanceledSkipsInsteadOfPublishingAds(t *testing.T) {
	c := testConfig(t)
	c.CacheFile = filepath.Join(t.TempDir(), "results.json")
	p := newTestPlugin(t, c)
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "", v)
	state := p.enqueue("client", "", v)
	p.mu.Lock()
	state.Duration = 90
	p.finishTaskLocked(state, []timeline.Segment{{Start: 10, End: 200}}, nil, true)
	p.rememberResultLocked(key, state)
	p.mu.Unlock()
	if state.State != stateSkipped || state.Reason != "short_video" || len(state.advertisements()) != 0 {
		t.Fatalf("canceled short video published ads or wrong state: %+v ads=%v", state.snapshot(), state.advertisements())
	}
	if rec := p.results.lookup(key, time.Now()); rec != nil && len(rec.Ads) != 0 {
		t.Fatalf("canceled short video cached ads: %+v", rec)
	}
}
