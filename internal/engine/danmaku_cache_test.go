// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"io"
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"google.golang.org/protobuf/encoding/protowire"
)

func cachedResponseData(t *testing.T, response *http.Response) ([]uint64, []uint64, []timeline.Cue) {
	t.Helper()
	return cachedPayloadData(t, readProgress(t, response))
}

func cachedPayloadData(t *testing.T, payload []byte) ([]uint64, []uint64, []timeline.Cue) {
	t.Helper()
	if !bytes.Contains(payload, []byte("unknown preserved")) {
		t.Fatal("lost protobuf data")
	}
	var comments []uint64
	biliwire.Fields(payload, func(num protowire.Number, kind protowire.Type, value []byte) {
		if num == 1 && kind == protowire.BytesType {
			elem, _ := protowire.ConsumeBytes(value)
			content, _ := biliwire.Bytes(elem, 7)
			if string(content) == "ordinary comment" {
				at, _, _ := biliwire.OptionalNumber(elem, 2)
				comments = append(comments, at)
			}
		}
	})
	rules, valid := biliwire.SegmentRules(payload)
	if !valid {
		t.Fatal("invalid partition table")
	}
	return rules, comments, parseCues(t, payload)
}

func TestDanmakuCacheReusesOriginalCommentsWithFreshCues(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		for _, firstEnd := range []uint64{120000, 360000} {
			p := newTestPlugin(t, testConfig(t))
			p.budget = membuffer.NewBudget(1 << 20)
			if compressed {
				p.budget = membuffer.NewBudget(4 << 20)
			}
			var requests int
			upstream := func(r *http.Request) (*http.Response, error) {
				requests++
				r.Body.Close()
				var response *http.Response
				if requests == 1 {
					rules := []uint64{0, firstEnd, 360000}
					if firstEnd == 360000 {
						rules = []uint64{0, 360000}
					}
					response = rangeResponse(rules)
				} else {
					// Only the uncached 120..360s tail should reach the server.
					elem := biliwire.AppendString(biliwire.AppendNumber(nil, 2, 350000), 7, "ordinary comment")
					payload := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), elem)
					payload = biliwire.AppendString(payload, 99, "unknown preserved")
					response = &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}}, Body: io.NopCloser(bytes.NewReader(frame(payload, false)))}
				}
				if compressed {
					raw, _ := io.ReadAll(response.Body)
					response.Body.Close()
					payload, err := decodeFixture(t, raw, response.Header)
					if err != nil {
						t.Fatal(err)
					}
					response.Body = io.NopCloser(bytes.NewReader(zipped(frame(zipped(payload), true))))
					response.Header.Set("Content-Encoding", "gzip")
					response.Header.Set("Grpc-Encoding", "gzip")
				}
				response.Header.Set("Set-Cookie", "upstream=first")
				return response, nil
			}
			first := rangeRequest(t, 200, biliwire.DMRequest{Index: 1, PS: 1000, PullMode: 1})
			first.Header.Set("X-Bili-Trace-Id", "first-request")
			plan, comments, cues := cachedResponseData(t, callMobile(t, p, first, upstream))
			if !reflect.DeepEqual(plan, shortPartitionTable()) || !reflect.DeepEqual(comments, []uint64{10000}) || len(cues) != 0 {
				t.Fatalf("first response: plan=%v comments=%v cues=%v", plan, comments, cues)
			}
			for i := 1; i < len(plan)-1; i++ {
				if plan[i] == 45000 {
					cacheDanmakuAds(t, p, "192.0.2.1", "", 200, []timeline.Segment{{Start: 45, End: 65, ProductName: "合成耳机", Summary: "介绍降噪"}})
				}
				request := rangeRequest(t, 200, biliwire.DMRequest{Index: 0, PS: plan[i], PE: plan[i+1], PullMode: 1})
				request.Header.Set("X-Bili-Trace-Id", "later-request")
				response := callMobile(t, p, request, upstream)
				if plan[i+1] <= firstEnd && response.Header.Get("Set-Cookie") != "" {
					t.Fatal("cached response replayed upstream response headers")
				}
				payload := readProgress(t, response)
				wantNotice := plan[i] <= 65000 && 65000 < plan[i+1]
				if bytes.Contains(payload, []byte("广告内容：合成耳机 — 介绍降噪")) != wantNotice {
					t.Fatalf("cached landing notice in %d..%d", plan[i], plan[i+1])
				}
				rules, part, gotCues := cachedPayloadData(t, payload)
				if len(rules) != 0 {
					t.Fatal("cached explicit range returned a stale partition table")
				}
				comments = append(comments, part...)
				var wantCues []timeline.Cue
				if plan[i] == 45000 {
					wantCues = []timeline.Cue{{At: 47000, End: 65000}}
				}
				if !reflect.DeepEqual(gotCues, wantCues) {
					t.Fatalf("window=%d..%d cues=%v want=%v", plan[i], plan[i+1], gotCues, wantCues)
				}
			}
			wantRequests := 1
			if firstEnd == 120000 {
				wantRequests++
			}
			if requests != wantRequests || !reflect.DeepEqual(comments, []uint64{10000, 40000, 70000, 350000}) {
				t.Fatalf("firstEnd=%d upstream=%d comments=%v", firstEnd, requests, comments)
			}
			report := p.Report().(report)
			if report.Totals.Injected != 1 {
				t.Fatalf("landing notice counted as a cue: %+v", report.Totals)
			}
			dm := report.Tasks[0].Danmaku
			if dm.ContiguousThrough != 360 || dm.Ads[0].State != "cue_returned" {
				t.Fatalf("cached delivery not recorded: %+v", dm)
			}
			if p.budget.Status().Used == 0 {
				t.Fatal("cache escaped shared memory accounting")
			}
			p.Close()
			if p.budget.Status().Used != 0 {
				t.Fatalf("cached body leaked: %+v", p.budget.Status())
			}
			t.Logf("compressed=%t firstEnd=%d: %d client replies, %d upstream requests", compressed, firstEnd, len(plan)-1, requests)
		}
	}
}

func TestDanmakuCacheConsumesContinuationOnce(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	requests := 0
	upstream := func(r *http.Request) (*http.Response, error) {
		requests++
		r.Body.Close()
		return rangeResponse([]uint64{0, 120000, 360000}), nil
	}
	cachedResponseData(t, callMobile(t, p, rangeRequest(t, 200, biliwire.DMRequest{Index: 1, PullMode: 1}), upstream))
	cacheDanmakuAds(t, p, "192.0.2.1", "", 200, []timeline.Segment{{Start: 20, End: 80}})
	for i, tc := range []struct {
		start uint64
		want  []timeline.Cue
	}{
		{30000, []timeline.Cue{{At: 30000, End: 80000}}},
		{30000, nil},
		{45000, nil},
		{15000, []timeline.Cue{{At: 22000, End: 80000}}},
		{15000, []timeline.Cue{{At: 22000, End: 80000}}},
	} {
		request := biliwire.DMRequest{PS: tc.start, PE: tc.start + 15000, PullMode: 1}
		_, _, cues := cachedResponseData(t, callMobile(t, p, rangeRequest(t, 200, request), upstream))
		if !reflect.DeepEqual(cues, tc.want) {
			t.Fatalf("request %d at %d: cues=%v want=%v", i, tc.start, cues, tc.want)
		}
	}
	if requests != 1 {
		t.Fatalf("cached ranges reached upstream: %d requests", requests)
	}
}

func TestDanmakuCacheIsolationAndRefresh(t *testing.T) {
	for _, change := range []string{"none", "source", "cookie", "auth metadata", "request option", "video", "host", "legacy mode", "unknown mode", "range outside cache", "fresh table"} {
		t.Run(change, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			calls := 0
			next := func(r *http.Request) (*http.Response, error) {
				calls++
				r.Body.Close()
				return rangeResponse([]uint64{0, 120000, 360000}), nil
			}
			source := "192.0.2.1:1234"
			call := func(r *http.Request) *http.Response {
				response, err := callHTTP(t, p, plugin.Flow{Source: netip.MustParseAddrPort(source)}, r, next)
				if err != nil {
					t.Fatal(err)
				}
				return response
			}
			initial := rangeRequest(t, 200, biliwire.DMRequest{Index: 1, PullMode: 1})
			initial.Header.Set("X-Bili-Metadata-Bin", "account-one")
			cachedResponseData(t, call(initial))
			request := rangeRequest(t, 200, biliwire.DMRequest{Index: 1, PS: 30000, PE: 45000, PullMode: 1})
			request.Header.Set("X-Bili-Metadata-Bin", "account-one")
			switch change {
			case "source":
				source = "192.0.2.2:1234"
			case "cookie":
				request.Header.Set("Cookie", "SESSDATA=account-two")
			case "auth metadata":
				request.Header.Set("X-Bili-Metadata-Bin", "account-two")
			case "request option":
				raw, _ := io.ReadAll(request.Body)
				request.Body.Close()
				payload, _ := decodeFixture(t, raw, request.Header)
				request.Body = io.NopCloser(bytes.NewReader(frame(biliwire.AppendNumber(payload, 99, 1), false)))
			case "video":
				request = rangeRequest(t, 201, biliwire.DMRequest{PS: 30000, PE: 45000, PullMode: 1})
				request.Header.Set("X-Bili-Metadata-Bin", "account-one")
			case "host":
				request.URL.Host, request.Host = "app.bilibili.com", "app.bilibili.com"
			case "legacy mode", "unknown mode":
				mode := uint64(0)
				if change == "unknown mode" {
					mode = 99
				}
				request = rangeRequest(t, 200, biliwire.DMRequest{Index: 1, PS: 30000, PE: 45000, PullMode: mode})
				request.Header.Set("X-Bili-Metadata-Bin", "account-one")
			case "range outside cache":
				request = rangeRequest(t, 200, biliwire.DMRequest{PS: 105000, PE: 135000, PullMode: 1})
				request.Header.Set("X-Bili-Metadata-Bin", "account-one")
			case "fresh table":
				request = rangeRequest(t, 200, biliwire.DMRequest{Index: 1, PullMode: 1})
				request.Header.Set("X-Bili-Metadata-Bin", "account-one")
			}
			cachedResponseData(t, call(request))
			want := 2
			if change == "none" {
				want = 1
			}
			if calls != want {
				t.Fatalf("upstream calls=%d want=%d", calls, want)
			}
		})
	}
}

func TestDanmakuCacheRefreshAndExpiry(t *testing.T) {
	for _, refresh := range []bool{false, true} {
		p := newTestPlugin(t, testConfig(t))
		calls := 0
		next := func(r *http.Request) (*http.Response, error) {
			calls++
			r.Body.Close()
			return rangeResponse([]uint64{0, 120000, 360000}), nil
		}
		initial := biliwire.DMRequest{Index: 1, PullMode: 1}
		cachedResponseData(t, callMobile(t, p, rangeRequest(t, 200, initial), next))
		wantCalls := 2
		if refresh {
			// A completed result keeps the next server table intact, so there
			// is no new shortened body to overwrite the older cached snapshot.
			cacheDanmakuAds(t, p, "192.0.2.1", "", 200, nil)
			cachedResponseData(t, callMobile(t, p, rangeRequest(t, 200, initial), next))
			wantCalls++
		} else {
			p.mu.Lock()
			for key, entry := range p.danmakuCache.entries {
				entry.expires = time.Now().Add(-time.Second)
				p.danmakuCache.entries[key] = entry
			}
			p.mu.Unlock()
		}
		request := rangeRequest(t, 200, biliwire.DMRequest{PS: 30000, PE: 45000, PullMode: 1})
		cachedResponseData(t, callMobile(t, p, request, next))
		if calls != wantCalls {
			t.Fatalf("refresh=%t: reused stale comments, upstream=%d want=%d", refresh, calls, wantCalls)
		}
	}
}

func TestDanmakuCacheBudgetFallback(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	p.budget = membuffer.NewBudget(1 << 20)
	upstream := 0
	next := func(r *http.Request) (*http.Response, error) {
		upstream++
		r.Body.Close()
		return rangeResponse([]uint64{0, 120000, 360000}), nil
	}
	cachedResponseData(t, callMobile(t, p, rangeRequest(t, 200, biliwire.DMRequest{Index: 1, PullMode: 1}), next))
	request := rangeRequest(t, 200, biliwire.DMRequest{PS: 30000, PE: 45000, PullMode: 1})
	raw, err := io.ReadAll(request.Body)
	if err != nil {
		t.Fatal(err)
	}
	// The incoming request is already buffered by the host. Exhaust only the
	// budget for a new response, leaving request decoding and cache lookup valid.
	view, err := membuffer.Copy(raw, p.budget)
	if err != nil {
		t.Fatal(err)
	}
	request.Body.Close()
	request.Body = view.Open()
	view.Close()
	limit := p.budget.UseLimit(p.budget.Status().Used)
	defer limit.Close()
	cachedResponseData(t, callMobile(t, p, request, next))
	if upstream != 2 || p.budget.Status().Denied == 0 {
		t.Fatalf("response allocation did not fall back upstream: calls=%d budget=%+v", upstream, p.budget.Status())
	}
}

func TestDanmakuCacheCloseDuringUpstream(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	p.budget = membuffer.NewBudget(1 << 20)
	request := rangeRequest(t, 200, biliwire.DMRequest{Index: 1, PullMode: 1})
	cachedResponseData(t, callMobile(t, p, request, func(r *http.Request) (*http.Response, error) {
		r.Body.Close()
		p.Close()
		return rangeResponse([]uint64{0, 120000, 360000}), nil
	}))
	if p.budget.Status().Used != 0 {
		t.Fatalf("in-flight response retained a cache after shutdown: %+v", p.budget.Status())
	}
}

func TestDanmakuCacheBudgetEvictionAndReaderOwnership(t *testing.T) {
	var cache danmakuCache
	budget := membuffer.NewBudget(32 << 20)
	now := time.Now()
	window := timeline.Window{Start: 30000, End: 120000}
	payload := biliwire.AppendString(nil, 99, strings.Repeat("x", biliwire.MaxBody-32))
	for i := range 4 {
		cache.put([32]byte{byte(i)}, payload, window, now.Add(time.Duration(i)*time.Second), 100, budget)
	}
	if reader := cache.get([32]byte{0}, timeline.Window{Start: 15000, End: 45000}, now); reader != nil {
		reader.Close()
		t.Fatal("served an interval starting before the cached comments")
	}
	reader := cache.get([32]byte{0}, window, now.Add(5*time.Second))
	cache.put([32]byte{4}, payload, window, now.Add(6*time.Second), 100, budget)
	if len(cache.entries) != 4 || cache.bytes > maxDanmakuCacheBytes || cache.entries[[32]byte{1}].payload != nil {
		t.Fatal("cache did not evict the least recently used body")
	}
	cache.clear()
	if !bytes.Equal(reader.Bytes(), payload) || budget.Status().Used != int64(len(payload)) {
		t.Fatal("eviction invalidated an in-flight reader")
	}
	reader.Close()
	if budget.Status().Used != 0 {
		t.Fatal("cached memory was not released")
	}
	for i := range 3 {
		cache.put([32]byte{byte(i)}, []byte{0x10, 0}, window, now, 2, budget)
	}
	if len(cache.entries) != 2 {
		t.Fatal("ignored the instance entry limit")
	}
	cache.expire(now.Add(danmakuIdleTTL))
	if len(cache.entries) != 0 || budget.Status().Used != 0 {
		t.Fatal("expired cache retained body memory")
	}
	tiny := membuffer.NewBudget(1)
	cache.put([32]byte{}, payload, window, now, 2, tiny)
	if len(cache.entries) != 0 || tiny.Status().Used != 0 {
		t.Fatal("cache ignored the host memory budget")
	}
}

func TestDanmakuCacheConcurrentReaders(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	var upstream atomic.Int32
	next := func(r *http.Request) (*http.Response, error) {
		upstream.Add(1)
		r.Body.Close()
		return rangeResponse([]uint64{0, 120000, 360000}), nil
	}
	cachedResponseData(t, callMobile(t, p, rangeRequest(t, 200, biliwire.DMRequest{Index: 1, PullMode: 1}), next))
	var requests sync.WaitGroup
	for range 16 {
		requests.Go(func() {
			request := rangeRequest(t, 200, biliwire.DMRequest{PS: 30000, PE: 45000, PullMode: 1})
			_, comments, _ := cachedResponseData(t, callMobile(t, p, request, next))
			if !reflect.DeepEqual(comments, []uint64{40000}) {
				t.Errorf("concurrent cache reply lost comments: %v", comments)
			}
		})
	}
	requests.Wait()
	if upstream.Load() != 1 {
		t.Fatalf("cache hits forwarded upstream: %d", upstream.Load())
	}
}
