// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

func metadataResponse(payload []byte) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}, "Grpc-Encoding": {"gzip"}, "Content-Encoding": {"gzip"}, "Etag": {"keep"}}, Trailer: http.Header{"Grpc-Status": {"0"}, "Fixture": {"keep"}}, Body: io.NopCloser(bytes.NewReader(zipped(frame(zipped(payload), true))))}
}

func observePlaybackForTest(t *testing.T, p *bilijump, path string, ms uint64) {
	t.Helper()
	payload := biliwire.AppendNumber(biliwire.AppendNumber(nil, 1, 100), 2, 200)
	if path == playUnitePath {
		payload = nestedMessage(1, payload)
	}
	request, _ := http.NewRequest("POST", "https://grpc.biliapi.net"+path, bytes.NewReader(frame(payload, false)))
	request.Header.Set("Content-Type", "application/grpc")
	raw := nestedMessage(1, biliwire.AppendNumber(nil, 3, ms))
	response := metadataResponse(raw)
	before, _ := io.ReadAll(response.Body)
	response.Body.Close()
	response.Body = io.NopCloser(bytes.NewReader(before))
	result := callMobile(t, p, request, func(r *http.Request) (*http.Response, error) {
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
		return response, nil
	})
	after, err := io.ReadAll(result.Body)
	result.Body.Close()
	if err != nil || !bytes.Equal(before, after) || result.Header.Get("Etag") != "keep" || result.Trailer.Get("Fixture") != "keep" {
		t.Fatal("playback metadata observation changed response")
	}
}

func viewMetadataFixture(aid uint64) []byte {
	arc := biliwire.AppendString(biliwire.AppendNumber(biliwire.AppendNumber(nil, 1, aid), 16, 9999), 7, "fixture title")
	payload := nestedMessage(1, arc)
	for _, page := range [][2]uint64{{200, 720}, {201, 360}} {
		payload = append(payload, nestedMessage(2, nestedMessage(1, biliwire.AppendNumber(biliwire.AppendNumber(nil, 1, page[0]), 5, page[1])))...)
	}
	return append(payload, biliwire.AppendNumber(nil, 99, 42)...)
}

func observeViewForTest(t *testing.T, p *bilijump, requestPayload, responsePayload []byte) {
	t.Helper()
	r, _ := http.NewRequest("POST", "https://grpc.biliapi.net"+mobileViewPath, bytes.NewReader(frame(requestPayload, false)))
	r.Header.Set("Content-Type", "application/grpc")
	response := metadataResponse(responsePayload)
	before, _ := io.ReadAll(response.Body)
	response.Body.Close()
	response.Body = io.NopCloser(bytes.NewReader(before))
	got, err := callHTTP(t, p, plugin.Flow{Source: netip.MustParseAddrPort("192.0.2.1:1234")}, r, func(r *http.Request) (*http.Response, error) {
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
		return response, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	after, err := io.ReadAll(got.Body)
	got.Body.Close()
	if err != nil || !bytes.Equal(before, after) || got.Header.Get("Etag") != "keep" {
		t.Fatal("View response changed")
	}
}

func TestRequestMessageSurvivesNextAndKeepsDecodedLimit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		size       int
		grpc, http bool
		observed   bool
	}{
		{name: "identity", size: 32 << 10, observed: true},
		{name: "gRPC gzip above snapshot limit", size: 96 << 10, grpc: true, observed: true},
		{name: "HTTP gzip above snapshot limit", size: 96 << 10, http: true, observed: true},
		{name: "identity snapshot limit", size: 96 << 10},
		{name: "gRPC decoded limit", size: biliwire.MaxBody, grpc: true},
		{name: "HTTP decoded limit", size: biliwire.MaxBody, http: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			p.budget = membuffer.NewBudget(32 << 20)
			payload := biliwire.AppendString(biliwire.AppendNumber(nil, 1, 100), 99, strings.Repeat("x", tc.size))
			if tc.grpc {
				payload = zipped(payload)
			}
			raw := frame(payload, tc.grpc)
			if tc.http {
				raw = zipped(raw)
			}
			request, _ := http.NewRequestWithContext(t.Context(), "POST", "https://grpc.biliapi.net"+mobileViewPath, bytes.NewReader(raw))
			request.Header.Set("Content-Type", "application/grpc")
			if tc.http {
				request.Header.Set("Content-Encoding", "gzip")
			}
			responseRaw := frame(viewMetadataFixture(100), false)
			response, err := callHTTP(t, p, plugin.Flow{}, request, func(r *http.Request) (*http.Response, error) {
				forwarded, err := io.ReadAll(r.Body)
				r.Body.Close()
				if err != nil || !bytes.Equal(forwarded, raw) {
					t.Fatalf("request was not replayed: %v", err)
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}}, Body: io.NopCloser(bytes.NewReader(responseRaw))}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || !bytes.Equal(got, responseRaw) {
				t.Fatalf("metadata observation changed response: %v", err)
			}
			want := 0
			if tc.observed {
				want = 2
			}
			if len(p.metadata) != want || len(p.entries) != 0 || p.budget.Status().Used != 0 {
				t.Fatalf("request ownership/limit: metadata=%d want=%d budget=%+v", len(p.metadata), want, p.budget.Status())
			}
		})
	}
}

func TestPlaybackMetadataAvoidsRejectedWebLookup(t *testing.T) {
	for _, path := range []string{playViewPath, playUnitePath} {
		t.Run(path, func(t *testing.T) {
			conf := testConfig(t)
			p := newTestPlugin(t, conf)
			beforePlan := plan()
			observeViewForTest(t, p, biliwire.AppendNumber(nil, 1, 100), viewMetadataFixture(100))
			if len(p.queue) != 0 {
				t.Fatal("observing View enqueued unplayed pages")
			}
			observePlaybackForTest(t, p, path, fixtureDuration*1000)
			observeMobileSubtitle(t, p)
			var apiCalls, models atomic.Int32
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
				models.Add(1)
				return modelResponse(`{"ads":[{"start_time":10,"end_time":20}]}`), nil
			}, nil)
			original := client.Transport
			client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Hostname() == "api.bilibili.com" {
					apiCalls.Add(1)
					return &http.Response{StatusCode: 412, Header: make(http.Header), Body: http.NoBody}, nil
				}
				return original.RoundTrip(r)
			})
			startWorker(t, p, client)
			state := p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
			await(t, state.done)
			if state.State != stateSuccess || state.Title != "fixture title" || state.MetadataSource != "playback" || apiCalls.Load() != 0 || models.Load() != 1 {
				t.Fatalf("redundant API still required: %+v api=%d model=%d", state.taskStatus, apiCalls.Load(), models.Load())
			}
			if !hasCue(t, callMobile(t, p, dmRequest(context.Background(), 200, 1), nil)) {
				t.Fatal("metadata reuse failed to deliver normal airborne cue")
			}
			if !reflect.DeepEqual(beforePlan, plan()) {
				t.Fatal("metadata reuse changed capture plan")
			}
		})
	}
}

func TestObservedViewMetadataIsPageAndContextBound(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	observeViewForTest(t, p, biliwire.AppendNumber(nil, 1, 100), viewMetadataFixture(101))
	if len(p.metadata) != 0 {
		t.Fatal("accepted another video's metadata")
	}
	observeViewForTest(t, p, biliwire.AppendString(nil, 2, bvidForAid(100)), viewMetadataFixture(100))
	first := p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
	second := p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 201})
	if first.Duration != 720 || second.Duration != 360 {
		t.Fatal("archive total or wrong page used as duration")
	}
	for _, tc := range []struct {
		source, cookie string
		v              biliwire.Video
	}{
		{"another-client", "", biliwire.Video{Aid: 100, CID: 200}},
		{"192.0.2.1", "SESSDATA=another-login", biliwire.Video{Aid: 100, CID: 200}},
		{"192.0.2.1", "", biliwire.Video{Aid: 100, CID: 202}},
	} {
		if state := p.enqueue(tc.source, tc.cookie, tc.v); state.Duration != 0 || state.Title != "" {
			t.Fatal("metadata crossed page/client/credential boundary")
		}
	}
}

func TestViewPreservesMatchingPlayViewPrecision(t *testing.T) {
	for _, restored := range []bool{false, true} {
		p := newTestPlugin(t, testConfig(t))
		p.results = newTestResultCache(t, p.conf.CacheEntries)
		v := biliwire.Video{Aid: 100, CID: 200}
		key := p.taskKey("192.0.2.1", "", v)
		observePlaybackForTest(t, p, playViewPath, 720450)
		state := cacheDanmakuAds(t, p, "192.0.2.1", "", v.CID, []timeline.Segment{{Start: 705, End: 720.4}})
		record := state.result
		if restored {
			delete(p.entries, key)
			delete(p.metadata, key)
		}
		observeViewForTest(t, p, biliwire.AppendNumber(nil, 1, 100), viewMetadataFixture(100))
		state = p.enqueue("192.0.2.1", "", v)
		if state.Duration != 720.45 || state.result != record || !record.Valid() || state.Title != "fixture title" {
			t.Fatalf("restored=%t: View lost the precise result or page title: %+v", restored, state.taskStatus)
		}
		if p.metadata[key].Duration != state.Duration {
			t.Fatal("a subsequent task would inherit only the whole-second estimate")
		}
		// Unlike View, a PlayView that says exactly 720 s is an actual correction.
		observePlaybackForTest(t, p, playViewPath, 720000)
		if state.Duration != 720 || record.Valid() {
			t.Fatalf("restored=%t: precise correction ignored", restored)
		}
		observePlaybackForTest(t, p, playViewPath, 719450)
		observeViewForTest(t, p, biliwire.AppendNumber(nil, 1, 100), viewMetadataFixture(100))
		if state.Duration != 720 {
			t.Fatal("View correction to a different second ignored")
		}
	}
}

func TestMergedViewPrecisionSurvivesOlderCachedResult(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	p.results = newTestResultCache(t, p.conf.CacheEntries)
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("192.0.2.1", "", v)
	p.results.publish(key, testCachedResult([]timeline.Segment{}, 720.15, time.Hour))

	observePlaybackForTest(t, p, playViewPath, 720450)
	observeViewForTest(t, p, biliwire.AppendNumber(nil, 1, 100), viewMetadataFixture(100))
	state := p.enqueue("192.0.2.1", "", v)
	if state == nil || state.Source != "cache" {
		t.Fatal("expected to restore the older cached result")
	}
	if got := p.metadata[key].Duration; got != 720.45 || state.Duration != 720.45 {
		t.Fatalf("restoring older result changed merged precision: metadata=%v task=%v", got, state.Duration)
	}
}

func TestLatePlaybackMetadataRescues412(t *testing.T) {
	for _, when := range []string{"in-flight", "after-failure"} {
		t.Run(when, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			entered, release := make(chan struct{}), make(chan struct{})
			var web, models atomic.Int32
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) { models.Add(1); return modelResponse(`{"ads":[]}`), nil }, nil)
			original := client.Transport
			client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/x/web-interface/view" {
					if web.Add(1) == 1 {
						close(entered)
					}
					select {
					case <-release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					return &http.Response{StatusCode: 412, Header: make(http.Header), Body: http.NoBody}, nil
				}
				if r.URL.Path == "/x/player/wbi/v2" {
					t.Error("lost previously observed subtitle URL")
				}
				return original.RoundTrip(r)
			})
			startWorker(t, p, client)
			v := biliwire.Video{Aid: 100, CID: 200, SubtitleURL: "https://aisubtitle.hdslb.com/fixture.json"}
			state := p.enqueue("192.0.2.1", "", v)
			await(t, entered)
			if when == "after-failure" {
				close(release)
				await(t, state.done)
				if state.Reason != "request_rejected" {
					t.Fatal("fixture did not fail with 412")
				}
			}
			observePlaybackForTest(t, p, playViewPath, fixtureDuration*1000)
			if when == "in-flight" {
				close(release)
			}
			recovered := p.enqueue("192.0.2.1", "", v)
			await(t, recovered.done)
			if recovered.State != stateSuccess || recovered.MetadataSource != "playback" || web.Load() != 1 || models.Load() != 1 {
				t.Fatalf("late metadata did not rescue: %+v web=%d model=%d", recovered.taskStatus, web.Load(), models.Load())
			}
			if p.Report().(report).BilibiliAPI.Rejected != 1 {
				t.Fatal("real rejection counter lost during recovery")
			}
		})
	}
}

func TestInvalidPlaybackMetadataIsIgnored(t *testing.T) {
	for _, payload := range [][]byte{
		nestedMessage(1, biliwire.AppendNumber(nil, 3, 0)),
		nestedMessage(1, biliwire.AppendNumber(nil, 3, timeline.MaxVideoSeconds*1000+1)),
		nestedMessage(1, biliwire.AppendNumber(biliwire.AppendNumber(nil, 3, 720000), 3, 1000)),
		append(nestedMessage(1, biliwire.AppendNumber(nil, 3, 720000)), nestedMessage(1, biliwire.AppendNumber(nil, 3, 1000))...),
		append(nestedMessage(1, biliwire.AppendNumber(nil, 3, 720000)), nestedMessage(6, biliwire.AppendNumber(biliwire.AppendNumber(nil, 3, 200), 3, 999))...),
		append(nestedMessage(1, biliwire.AppendNumber(nil, 3, 720000)), nestedMessage(6, biliwire.AppendNumber(biliwire.AppendNumber(nil, 2, 101), 3, 200))...),
		append(nestedMessage(1, biliwire.AppendNumber(nil, 3, 720000)), nestedMessage(6, biliwire.AppendNumber(nil, 9, 1))...),
	} {
		p := newTestPlugin(t, testConfig(t))
		response := metadataResponse(payload)
		controlled := plugin.NewHTTPResponse(response, p.budget)
		p.observePlayback("client", "", biliwire.Video{Aid: 100, CID: 200}, playUnitePath, controlled)
		response = takeResponse(t, controlled)
		response.Body.Close()
		if len(p.metadata) != 0 {
			t.Fatal("accepted invalid, wrong-video or preview duration")
		}
	}
	p := newTestPlugin(t, testConfig(t))
	response := metadataResponse(nestedMessage(1, biliwire.AppendNumber(nil, 3, 720000)))
	response.Trailer.Set("Grpc-Status", "7")
	controlled := plugin.NewHTTPResponse(response, p.budget)
	p.observePlayback("client", "", biliwire.Video{Aid: 100, CID: 200}, playViewPath, controlled)
	response = takeResponse(t, controlled)
	response.Body.Close()
	if len(p.metadata) != 0 {
		t.Fatal("accepted rejected gRPC reply")
	}
}

func TestObservedMetadataBoundAndExpiry(t *testing.T) {
	conf := testConfig(t)
	conf.Workers, conf.QueueSize, conf.CacheEntries = 1, 1, 2
	p := newTestPlugin(t, conf)
	for cid := uint64(1); cid < 8; cid++ {
		p.recordMetadata("client", "", biliwire.Video{Aid: 100, CID: cid}, observedMetadata{Title: "fixture", Duration: 720})
	}
	if len(p.metadata) != 2 || len(p.entries) != 0 {
		t.Fatal("unbounded metadata or unsolicited recognition")
	}
	p.mu.Lock()
	for k, m := range p.metadata {
		m.expires = time.Now().Add(-time.Second)
		p.metadata[k] = m
	}
	p.mu.Unlock()
	state := p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 7})
	if state.Duration != 0 {
		t.Fatal("expired metadata reused")
	}
	for _, duration := range []float64{-1, 0, timeline.MaxVideoSeconds + 1} {
		if timeline.ValidDuration(duration) {
			t.Fatal("invalid duration accepted")
		}
	}
	if strings.Contains(renderBiliAPI(p.Report().(report).BilibiliAPI), "SESSDATA") {
		t.Fatal("API diagnostics leaked credentials")
	}
}

func TestAmbiguousViewPagesAreNotCached(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	payload := viewMetadataFixture(100)
	duplicate := nestedMessage(2, nestedMessage(1, biliwire.AppendNumber(biliwire.AppendNumber(nil, 1, 200), 5, 1)))
	observeViewForTest(t, p, biliwire.AppendNumber(nil, 1, 100), append(payload, duplicate...))
	if len(p.metadata) != 0 {
		t.Fatal("ambiguous duplicate CID accepted")
	}
}
