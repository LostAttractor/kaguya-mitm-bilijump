// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

func cacheDanmakuAds(t *testing.T, p *bilijump, source, cookie string, cid uint64, ads []timeline.Segment) *entry {
	t.Helper()
	e := p.enqueue(source, cookie, biliwire.Video{Aid: 100, CID: cid})
	if e == nil {
		t.Fatal("missing task")
	}
	p.mu.Lock()
	e.State, e.ads, e.Ads = stateSuccess, ads, len(ads)
	e.FinishedAt = time.Now()
	e.expires = e.FinishedAt.Add(p.conf.CacheTTL)
	p.rememberResultLocked(p.taskKey(source, cookie, biliwire.Video{Aid: 100, CID: cid}), e)
	e.finishCacheLookup()
	close(e.done)
	p.mu.Unlock()
	return e
}

func TestMixedDeliveryRequestsRemainIsolated(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	video := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("192.0.2.1", "", video)
	p.results = newTestResultCache(t, p.conf.CacheEntries)
	p.results.publish(key, testCachedResult([]timeline.Segment{{Start: 300, End: 420}}, 720, time.Hour))
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	legacy := make(chan *http.Response, 1)
	go func() {
		r := dmRequest(t.Context(), video.CID, 2)
		r.Header.Set("User-Agent", "bili-universal/91600000")
		legacy <- callMobile(t, p, r, func(r *http.Request) (*http.Response, error) {
			r.Body.Close()
			close(entered)
			<-resume
			return dmResponse(), nil
		})
	}()
	await(t, entered)
	modern := dmRequest(t.Context(), video.CID, 1)
	modern.Header.Set("User-Agent", "bili-universal/91800000")
	if cues := readCues(t, callMobile(t, p, modern, nil)); len(cues) != 0 {
		t.Fatal("chapter client received airborne cues")
	}
	before := p.Report().(report).Tasks[0]
	if before.Danmaku != nil || before.Chapters == nil || len(before.Chapters.Ads) != 0 || before.SkipMode != skipAutomatic {
		t.Fatalf("modern coverage contaminated legacy status/policy: %+v", before)
	}
	p.mu.Lock()
	observations := p.entries[key].danmaku
	p.mu.Unlock()
	observations[0].releaseMu.Lock()
	independent := observations[1].releaseMu.TryLock()
	if independent {
		observations[1].releaseMu.Unlock()
	}
	observations[0].releaseMu.Unlock()
	if !independent {
		t.Fatal("delivery categories share a release lock")
	}
	release()
	if cues := readCues(t, <-legacy); !reflect.DeepEqual(cues, []timeline.Cue{{At: 360000, End: 420000}}) {
		t.Fatalf("modern request suppressed concurrent legacy continuation: %v", cues)
	}
	// Unknown clients are legacy, and must not reuse the modern response's policy.
	if cues := readCues(t, callMobile(t, p, dmRequest(t.Context(), video.CID, 1), nil)); len(cues) != 1 {
		t.Fatalf("unknown client did not receive the legacy original cue: %v", cues)
	}
	status := p.Report().(report)
	if len(p.entries) != 1 || len(status.Tasks) != 1 || status.Cached != 1 || len(p.queue) != 0 || status.Totals.Started != 0 || status.Totals.Injected != 2 || status.BilibiliAPI.Requests != 0 {
		t.Fatalf("delivery modes changed recognition accounting: %+v", status)
	}
}

func TestMixedDeliverySharesRecognition(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	video := biliwire.Video{Aid: 100, CID: 200}
	p.recordMetadata("192.0.2.1", "", video, observedMetadata{Duration: 360})
	request := func(ua string) *http.Response {
		r := rangeRequest(t, video.CID, biliwire.DMRequest{Index: 1, PullMode: 1, PE: 360000})
		r.Header.Set("User-Agent", ua)
		return callMobile(t, p, r, nil)
	}
	for _, ua := range []string{"bili-universal/91800000", "bili-universal/91600000", ""} {
		if cues := readCues(t, request(ua)); len(cues) != 0 {
			t.Fatal("pending recognition returned cues")
		}
	}
	if len(p.queue) != 1 || len(p.entries) != 1 {
		t.Fatal("mixed clients queued separate recognition")
	}
	models := 0
	p.runTask(t.Context(), fixtureClient(t, func(*http.Request) (*http.Response, error) {
		models++
		return modelResponse(`{"ads":[{"start_time":10,"end_time":20}]}`), nil
	}, nil), <-p.queue)
	for _, ua := range []string{"bili-universal/91800000", "bili-universal/91600000"} {
		cues := readCues(t, request(ua))
		if len(cues) != 0 && ua == "bili-universal/91800000" || len(cues) != 1 && ua == "bili-universal/91600000" {
			t.Fatalf("wrong delivery for %s: %v", ua, cues)
		}
	}
	status := p.Report().(report)
	if models != 1 || len(p.queue) != 0 || len(status.Tasks) != 1 || status.Totals.Started != 1 || status.Totals.Succeeded != 1 || status.Totals.Injected != 1 {
		t.Fatalf("mixed modes changed recognition/model/injection counts: models=%d status=%+v", models, status)
	}
}

func TestDanmakuDelayedResponseChecksResultLifetime(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprint("partial=", partial), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newTestPlugin(t, testConfig(t))
				video := biliwire.Video{Aid: 100, CID: 200}
				ads := []timeline.Segment{{Start: 10, End: 20}}
				state := &entry{State: stateSuccess, Duration: 720, ads: ads, expires: time.Now().Add(time.Second), done: make(chan struct{})}
				if partial {
					state.State, state.ads = stateRunning, nil
					state.blocks = []recognitionResult{{window: timeline.Window{End: 360000}, ads: ads, expires: time.Now().Add(time.Hour), complete: true}}
				}
				p.entries[p.taskKey("192.0.2.1", "", video)] = state
				response := callMobile(t, p, rangeRequest(t, video.CID, biliwire.DMRequest{Index: 1, PullMode: 1, PE: 360000}), func(r *http.Request) (*http.Response, error) {
					r.Body.Close()
					response := dmResponse()
					response.Body = &beforeReadBody{ReadCloser: response.Body, before: func() { time.Sleep(2 * time.Second) }}
					return response, nil
				})
				if cues := readCues(t, response); (len(cues) == 1) != partial {
					t.Fatalf("wrong post-read result validity: partial=%t cues=%v", partial, cues)
				}
				if p.conf.CacheFile != "" || p.results != nil || len(p.queue) != 0 || p.totals.Started != 0 || p.budget.Status().Used != 0 {
					t.Fatal("fixture used shared results, started recognition, or leaked memory")
				}
			})
		})
	}
}

func TestDanmakuContinuationIsConsumedOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ads     []timeline.Segment
		indices []uint64
		want    [][]timeline.Cue
	}{
		{"original retries", []timeline.Segment{{Start: 300, End: 420}}, []uint64{1, 2, 1, 2}, [][]timeline.Cue{{{At: 302000, End: 420000}}, nil, {{At: 302000, End: 420000}}, nil}},
		{"continuation retries", []timeline.Segment{{Start: 300, End: 800}}, []uint64{2, 3, 2, 1, 2, 3}, [][]timeline.Cue{{{At: 360000, End: 800000}}, nil, nil, {{At: 302000, End: 800000}}, nil, nil}},
		{"out of order continuation", []timeline.Segment{{Start: 300, End: 800}}, []uint64{3, 2, 3, 1}, [][]timeline.Cue{{{At: 720000, End: 800000}}, nil, nil, {{At: 302000, End: 800000}}}},
		{"independent ads", []timeline.Segment{{Start: 300, End: 390}, {Start: 400, End: 450}}, []uint64{1, 2, 2}, [][]timeline.Cue{{{At: 302000, End: 390000}}, {{At: 402000, End: 450000}}, {{At: 402000, End: 450000}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			cacheDanmakuAds(t, p, "192.0.2.1", "", 200, tc.ads)
			original := dmResponse()
			raw, _ := io.ReadAll(original.Body)
			original.Body.Close()
			var total uint64
			for i, index := range tc.indices {
				response := callMobile(t, p, dmRequest(t.Context(), 200, index), nil)
				if len(tc.want[i]) == 0 {
					view, err := membuffer.Read(response.Body, biliwire.MaxBody, testBodyMemory)
					defer view.Close()
					if err != nil || !bytes.Equal(view.Bytes(), raw) || !reflect.DeepEqual(response.Header, original.Header) || !reflect.DeepEqual(response.Trailer, original.Trailer) {
						t.Fatal("suppression changed the upstream response")
					}
					response.Body.Close()
					response.Body = view.Open()
				}
				if cues := readCues(t, response); !reflect.DeepEqual(cues, tc.want[i]) {
					t.Fatalf("request %d segment %d: cues=%v want=%v", i, index, cues, tc.want[i])
				}
				total += uint64(len(tc.want[i]))
			}
			if got := p.Report().(report).Totals.Injected; got != total {
				t.Fatalf("counted suppressed cues: %d want %d", got, total)
			}
		})
	}
}

func TestDanmakuFailedRewritePreservesContinuation(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	p.budget = membuffer.NewBudget(1 << 20)
	cacheDanmakuAds(t, p, "192.0.2.1", "", 200, []timeline.Segment{{Start: 300, End: 420}})
	restoreBudget := func() {}
	t.Cleanup(func() { restoreBudget() })
	raw := frame(readProgress(t, dmResponse()), false)
	next := func(r *http.Request) (*http.Response, error) {
		r.Body.Close()
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	}
	response := callMobile(t, p, rangeRequest(t, 200, biliwire.DMRequest{Index: 2}), func(r *http.Request) (*http.Response, error) {
		response, _ := next(r)
		view, err := membuffer.Read(response.Body, biliwire.MaxBody, p.budget)
		defer view.Close()
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		response.Body = view.Open()
		before := p.budget.Status().Used
		message, err := biliwire.ReadMessage(r.Context(), view.Clone(), response.Header)
		if err != nil {
			t.Fatal(err)
		}
		decodeMemory := p.budget.Status().Used - before
		message.Close()
		limit := p.budget.UseLimit(before + decodeMemory)
		restoreBudget = sync.OnceFunc(limit.Close)
		return response, nil
	})
	if cues := readCues(t, response); len(cues) != 0 || p.budget.Status().Denied == 0 {
		t.Fatalf("failed rewrite returned cues=%v budget=%+v", cues, p.budget.Status())
	}
	dm := p.Report().(report).Tasks[0].Danmaku
	if dm == nil || !reflect.DeepEqual(dm.ReturnedSegments, []uint64{2}) {
		t.Fatalf("valid original response was not recorded: %+v", dm)
	}
	restoreBudget()
	want := []timeline.Cue{{At: 360000, End: 420000}}
	for range 2 {
		cues := readCues(t, callMobile(t, p, rangeRequest(t, 200, biliwire.DMRequest{Index: 2}), next))
		if !reflect.DeepEqual(cues, want) {
			t.Fatalf("continuation after failed rewrite=%v want=%v", cues, want)
		}
		want = nil
	}
	if p.budget.Status().Used != 0 {
		t.Fatalf("identity rewrite retained body memory: %+v", p.budget.Status())
	}
}

func TestDanmakuCueSuppressionContextAndExpiry(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	for _, tc := range []struct {
		source, cookie string
		cid            uint64
	}{
		{"192.0.2.1", "SESSDATA=one", 200},
		{"192.0.2.2", "SESSDATA=one", 200},
		{"192.0.2.1", "SESSDATA=two", 200},
		{"192.0.2.1", "SESSDATA=one", 201},
	} {
		cacheDanmakuAds(t, p, tc.source, tc.cookie, tc.cid, []timeline.Segment{{Start: 300, End: 420}})
	}
	request := func(source, cookie string, cid, index uint64) []timeline.Cue {
		r := dmRequest(context.Background(), cid, index)
		r.Header.Set("Cookie", cookie)
		response, err := callHTTP(t, p, plugin.Flow{Source: netip.MustParseAddrPort(source + ":1234")}, r, func(r *http.Request) (*http.Response, error) {
			r.Body.Close()
			return dmResponse(), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return readCues(t, response)
	}
	if cues := request("192.0.2.1", "SESSDATA=one", 200, 1); len(cues) != 1 {
		t.Fatal("missing original cue")
	}
	for _, tc := range []struct {
		source, cookie string
		cid            uint64
		want           []timeline.Cue
	}{
		{"192.0.2.2", "SESSDATA=one", 200, []timeline.Cue{{At: 360000, End: 420000}}},
		{"192.0.2.1", "SESSDATA=two", 200, []timeline.Cue{{At: 360000, End: 420000}}},
		{"192.0.2.1", "SESSDATA=one", 201, []timeline.Cue{{At: 360000, End: 420000}}},
		{"192.0.2.1", "SESSDATA=one", 200, nil},
	} {
		if cues := request(tc.source, tc.cookie, tc.cid, 2); !reflect.DeepEqual(cues, tc.want) {
			t.Fatalf("suppression leaked between contexts: %v want %v", cues, tc.want)
		}
	}
	p.mu.Lock()
	p.entries[p.taskKey("192.0.2.1", "SESSDATA=one", biliwire.Video{Aid: 100, CID: 200})].danmaku[0].seen = time.Now().Add(-danmakuIdleTTL - time.Second)
	p.mu.Unlock()
	if cues := request("192.0.2.1", "SESSDATA=one", 200, 2); !reflect.DeepEqual(cues, []timeline.Cue{{At: 360000, End: 420000}}) {
		t.Fatal("expired observation suppressed recovery")
	}
}

func TestDanmakuConcurrentCueSelectionAndRecording(t *testing.T) {
	for _, firstIndex := range []uint64{1, 2, 3} {
		for _, cancelOriginal := range []bool{false, true} {
			t.Run(fmt.Sprintf("first=%d/canceled=%t", firstIndex, cancelOriginal), func(t *testing.T) {
				p := newTestPlugin(t, testConfig(t))
				e := cacheDanmakuAds(t, p, "192.0.2.1", "", 200, []timeline.Segment{{Start: 300, End: 800}})
				progress := beginDanmakuForTest(t, p, e)
				entered, resume := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(resume) })
				t.Cleanup(release)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				first, second := make(chan *http.Response, 1), make(chan *http.Response, 1)
				go func() {
					first <- callMobile(t, p, dmRequest(ctx, 200, firstIndex), func(r *http.Request) (*http.Response, error) {
						r.Body.Close()
						upstream := dmResponse()
						upstream.Body = &chapterCloseProbe{ReadCloser: upstream.Body, plugin: p, onClose: func() { close(entered); <-resume }}
						return upstream, nil
					})
				}()
				await(t, entered)
				// The earlier response has selected its cue but has not recorded it.
				// Selection by another handler must remain serialized until recording.
				if progress.releaseMu.TryLock() {
					progress.releaseMu.Unlock()
					t.Fatal("cue selection was unlocked before recording")
				}
				read := make(chan struct{})
				go func() {
					second <- callMobile(t, p, dmRequest(t.Context(), 200, 2), func(r *http.Request) (*http.Response, error) {
						r.Body.Close()
						response := dmResponse()
						response.Body = &beforeReadBody{ReadCloser: response.Body, before: func() { close(read) }}
						return response, nil
					})
				}()
				await(t, read) // Body reads remain independent of cue serialization.
				if cancelOriginal {
					cancel()
				}
				release()
				for i, done := range []chan *http.Response{first, second} {
					select {
					case response := <-done:
						cues := readCues(t, response)
						if i == 0 && (cancelOriginal && len(cues) != 0 || !cancelOriginal && len(cues) != 1) {
							t.Fatalf("first response canceled=%t, cues=%v", cancelOriginal, cues)
						}
						if i == 1 {
							var want []timeline.Cue
							if cancelOriginal {
								want = []timeline.Cue{{At: 360000, End: 800000}}
							}
							if !reflect.DeepEqual(cues, want) {
								t.Fatalf("concurrent continuation=%v want=%v", cues, want)
							}
						}
					case <-time.After(3 * time.Second):
						t.Fatal("response blocked")
					}
				}
				if p.Report().(report).Totals.Injected != 1 {
					t.Fatal("only the committed cue should count")
				}
			})
		}
	}
}

func TestDanmakuCloseRollback(t *testing.T) {
	for _, change := range []string{"revoked", "duration", "ads", "expired", "canceled", "stopped", "replaced", "transferred", "notice-only", "partition-only"} {
		t.Run(change, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			p.results = newTestResultCache(t, p.conf.CacheEntries)
			video := biliwire.Video{Aid: 100, CID: 200}
			key := p.taskKey("client", "", video)
			ads := []timeline.Segment{{Start: 30, End: 45, Summary: "fixture"}}
			state := &entry{State: stateSuccess, Duration: 720, ads: ads, expires: time.Now().Add(time.Hour)}
			state.result = p.results.publish(key, testCachedResult(ads, state.Duration, time.Hour))
			p.entries[key] = state
			request := biliwire.DMRequest{Index: 1, PullMode: 1}
			rules := []uint64{0, 360000}
			if change == "notice-only" {
				request.PS, request.PE = 45000, 60000
				rules = []uint64{request.PS, request.PE}
			}
			if change == "partition-only" {
				state.State, state.result, state.ads = stateRunning, nil, nil
			}
			progress := p.beginDanmaku(key, clientAirborne)
			r := rangeRequest(t, video.CID, request)
			defer r.Body.Close()
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			r = r.WithContext(ctx)
			raw := zipped(frame(zipped(readProgress(t, rangeResponse(rules))), true))
			probe := &chapterCloseProbe{ReadCloser: io.NopCloser(bytes.NewReader(raw)), plugin: p, onClose: func() {
				_ = p.Report()
				switch change {
				case "revoked", "notice-only":
					p.results.invalidate(state.result)
				case "duration":
					state.Duration++ // Still a valid ad with the same skip policy.
				case "ads":
					state.ads[0].End++
				case "expired":
					state.expires = time.Now()
				case "canceled":
					cancel()
				case "stopped":
					p.stopped = true
				case "replaced", "transferred":
					next := &entry{State: stateRunning}
					p.entries[key] = next
					if change == "transferred" {
						next.danmaku, progress.owner = state.danmaku, next
					}
				case "partition-only":
					state.State = stateSuccess
				}
			}}
			head := &http.Response{StatusCode: 200, Request: r, Body: probe, ContentLength: -1, TransferEncoding: []string{"chunked"},
				Header:  http.Header{"Content-Type": {"application/grpc"}, "Content-Encoding": {"gzip"}, "Grpc-Encoding": {"gzip"}, "Etag": {"original"}},
				Trailer: http.Header{"Grpc-Status": {"0"}, "Digest": {"keep"}}}
			response := plugin.NewHTTPResponse(head, p.budget)
			if err := response.SetDelivery(plugin.DeliveryStreaming); err != nil {
				t.Fatal(err)
			}
			original := *head
			original.Header, original.Trailer, original.TransferEncoding = head.Header.Clone(), head.Trailer.Clone(), slices.Clone(head.TransferEncoding)
			delivered, owner := p.processDanmaku(r.Context(), nil, nil, response, interceptedRequest{video: video, danmaku: request}, time.Now(), key, progress, [32]byte{}, false)
			if probe.closes != 1 || probe.closedWithLock || !reflect.DeepEqual(*response.Head, original) || response.Delivery() != plugin.DeliveryStreaming {
				t.Fatal("provisional write did not close upstream unlocked and restore all response metadata")
			}
			body := takeResponse(t, response).Body
			got, err := io.ReadAll(body)
			body.Close()
			if err != nil || !bytes.Equal(got, raw) || p.budget.Status().Used != 0 || probe.closes != 1 {
				t.Fatal("rollback changed compressed bytes or leaked body resources")
			}
			if p.totals.Injected != 0 || len(progress.cues) != 0 || len(p.danmakuCache.entries) != 0 {
				t.Fatal("rollback retained a synthetic cue or partition")
			}
			if change == "canceled" || change == "stopped" || p.entries[key] != state {
				if delivered.Valid() || owner != nil || len(progress.ranges) != 0 {
					t.Fatal("inactive request claimed coverage")
				}
			} else if want := (timeline.Window{Start: rules[0], End: rules[1]}); owner != state || delivered != want || !slices.Equal(progress.ranges, []timeline.Window{want}) {
				t.Fatalf("original segment not recorded: delivered=%v ranges=%v", delivered, progress.ranges)
			}
			if change == "revoked" {
				// A task can also be replaced after coverage commits but before lookahead.
				demand := timeline.SegmentWindow(1)
				next := &entry{State: stateRunning, demand: demand}
				p.entries[key] = next
				p.advanceRecognition(key, "", video, owner, delivered)
				if next.demand != demand || len(p.queue) != 0 {
					t.Fatal("a committed old window authorized a replacement task")
				}
			}
		})
	}
}

func TestDanmakuStableOriginalCueAcrossWindows(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	video := biliwire.Video{Aid: 100, CID: 200}
	p.recordMetadata("192.0.2.1", "", video, observedMetadata{Duration: 720})
	cacheDanmakuAds(t, p, "192.0.2.1", "", video.CID, []timeline.Segment{{Start: 14, End: 90}})
	for i, tc := range []struct {
		window timeline.Window
		want   []timeline.Cue
	}{
		{timeline.Window{End: 15000}, nil},
		{timeline.Window{Start: 15000, End: 30000}, []timeline.Cue{{At: 16000, End: 90000}}},
		{timeline.Window{End: 360000}, []timeline.Cue{{At: 16000, End: 90000}}},
		{timeline.Window{Start: 30000, End: 45000}, nil},
	} {
		request := biliwire.DMRequest{PS: tc.window.Start, PE: tc.window.End, PullMode: 1}
		response := callRange(t, p, video.CID, request, nil)
		payload := readProgress(t, response)
		if bytes.Contains(payload, []byte(biliwire.AutomaticCueText)) != (len(tc.want) > 0) {
			t.Fatalf("wrong automatic cue in window %+v", tc.window)
		}
		if cues := parseCues(t, payload); !reflect.DeepEqual(cues, tc.want) {
			t.Fatalf("window=%+v cues=%+v want=%+v", tc.window, cues, tc.want)
		}
		dm := p.Report().(report).Tasks[0].Danmaku
		if i == 0 && dm.Ads[0].State != "awaiting_segment" || i > 0 && (dm.Ads[0].State != "cue_returned" || dm.Ads[0].CueAt != 16) {
			t.Fatalf("stable origin misclassified: %+v", dm)
		}
	}
}

func TestPartialDanmakuLandingNoticeAfterReturnedCue(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	video := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "", video)
	state := p.enqueueKey(key, "", video, 0)
	p.mu.Lock()
	state.State, state.Duration = statePartial, 720
	state.RecognitionWindow = timeline.Window{End: 360000}
	state.FinishedAt, state.expires = time.Now(), time.Now().Add(time.Hour)
	state.recordRecognition([]timeline.Segment{{Start: 300, End: 420, ProductName: "合成耳机", Summary: "介绍降噪"}}, state.expires, true)
	close(state.done)
	p.mu.Unlock()
	progress := p.beginDanmaku(key, clientAirborne)
	for _, window := range []timeline.Window{{Start: 300000, End: 315000}, {Start: 420000, End: 435000}} {
		request := biliwire.DMRequest{PS: window.Start, PE: window.End, PullMode: 1}
		r := rangeRequest(t, video.CID, request)
		response := plugin.NewHTTPResponse(rangeResponse(nil), p.budget)
		info := interceptedRequest{video: video, danmaku: request}
		if got, owner := p.processDanmaku(r.Context(), nil, nil, response, info, time.Now(), key, progress, [32]byte{}, false); got != window || owner != state {
			t.Fatalf("wrong returned window: %+v", got)
		}
		payload := readProgress(t, takeResponse(t, response))
		landing := window.Start == 420000
		if bytes.Contains(payload, []byte(biliwire.AutomaticCueText)) ||
			bytes.Contains(payload, []byte(biliwire.ManualCueText)) == landing ||
			bytes.Contains(payload, []byte("广告内容：合成耳机 — 介绍降噪")) != landing {
			t.Fatalf("partial cue/notice mismatch in %+v", window)
		}
		if p.Report().(report).Totals.Injected != 1 || len(progress.cues) != 1 {
			t.Fatal("landing notice counted as another jump opportunity")
		}
	}
}
