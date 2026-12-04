// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"google.golang.org/protobuf/encoding/protowire"
)

type chapterCloseProbe struct {
	io.ReadCloser
	plugin         *bilijump
	closedWithLock bool
	onClose        func()
	closes         int
}

func (b *chapterCloseProbe) Close() error {
	if b.plugin.mu.TryLock() {
		b.plugin.mu.Unlock()
	} else {
		b.closedWithLock = true
	}
	b.closes++
	if !b.closedWithLock && b.onClose != nil {
		b.onClose()
	}
	return b.ReadCloser.Close()
}

func progressRequest(t *testing.T, path string, video biliwire.Video, ua string) *http.Request {
	t.Helper()
	payload := biliwire.AppendNumber(biliwire.AppendNumber(nil, 1, video.Aid), 2, video.CID)
	r, err := http.NewRequestWithContext(t.Context(), "POST", "https://grpc.biliapi.net"+path, bytes.NewReader(frame(payload, false)))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/grpc")
	r.Header.Set("User-Agent", ua)
	return r
}

func TestPlaybackClient(t *testing.T) {
	for _, tc := range []struct {
		ua   string
		want clientPlayback
	}{
		{"bili-universal/91699999", clientAirborne},
		{"bili-universal/91700000", clientChapters},
		{"bili-universal/91700001", clientChapters},
		{"bili-universal/91800000 CFNetwork/fixture Darwin/fixture", clientChapters},
		{"bili-hd/91800000", clientAirborne},
		{"bili-hd2/20000000", clientAirborne},
		{"bili-inter/30000000", clientAirborne},
		{"", clientUnknown},
		{"other-bili-universal/91800000", clientUnknown},
		{"bili-unknown/91800000", clientUnknown},
		{"bili-universal/9.18.0", clientUnknown},
		{"bili-universal/+91800000", clientUnknown},
		{"bili-universal/91800000x", clientUnknown},
		{"bili-universal/4294967296", clientUnknown},
		{"bili-universal/0", clientUnknown},
		{"bili-universal/", clientUnknown},
		{"bili-universal/91800000 bili-universal/91800000", clientUnknown},
		{"bili-universal/91800000 bili-hd/20000000", clientUnknown},
	} {
		t.Run(tc.ua, func(t *testing.T) {
			if got := playbackClient(tc.ua); got != tc.want {
				t.Fatalf("mode=%d, want %d", got, tc.want)
			}
		})
	}
}

func TestProgressVideoIdentifiers(t *testing.T) {
	valid := biliwire.AppendNumber(biliwire.AppendNumber(nil, 1, 100), 2, 200)
	for _, payload := range [][]byte{
		nil, {0xff}, biliwire.AppendNumber(nil, 1, 100),
		biliwire.AppendNumber(bytes.Clone(valid), 1, 100),
		biliwire.AppendString(bytes.Clone(valid), 2, "200"),
		biliwire.AppendNumber(biliwire.AppendNumber(nil, 1, 0), 2, 200),
		biliwire.AppendNumber(biliwire.AppendNumber(nil, 1, math.MaxUint64), 2, 200),
	} {
		if _, ok := progressVideo(payload); ok {
			t.Fatalf("accepted malformed IDs: %x", payload)
		}
	}
	if got, ok := progressVideo(valid); !ok || got.Aid != 100 || got.CID != 200 {
		t.Fatal("valid progress IDs rejected")
	}
}

func TestProgressChaptersReuseExistingResults(t *testing.T) {
	for _, path := range []string{viewProgressPath, viewUniteProgressPath} {
		for _, source := range []string{"cache", "observed-cache", "local", "partial-running", "arrived-upstream"} {
			t.Run(path+source, func(t *testing.T) {
				p := newTestPlugin(t, testConfig(t))
				p.results = newTestResultCache(t, p.conf.CacheEntries)
				video := biliwire.Video{Aid: 100, CID: 200}
				key := p.taskKey("192.0.2.1", "", video)
				ads := []timeline.Segment{{Start: 10, End: 20, ProductName: "合成产品", Summary: "测试推广"}}
				result := testCachedResult(ads, 720, time.Hour)
				switch source {
				case "cache", "observed-cache":
					p.results.publish(key, result)
					if source == "observed-cache" {
						p.observeVideo("192.0.2.1", "", video)
					}
				case "local", "partial-running":
					state := &entry{State: stateSuccess, AID: 100, CID: 200, Duration: 720, Ads: 1, ads: ads, expires: result.Expires, done: make(chan struct{})}
					if source == "partial-running" {
						state.State = stateRunning
						state.RecognitionWindow = timeline.Window{Start: 360000, End: 720000}
						state.ads = nil
						state.blocks = []recognitionResult{{window: timeline.Window{End: 360000}, ads: ads, expires: result.Expires, complete: true}}
					} else {
						close(state.done)
					}
					p.entries[key] = state
				}
				chronos := chronosFixture("45b564f5ba1fdd3746406937059addd8")
				payload := biliwire.AppendString(nestedMessage(2, chronos), 99, "preserve")
				var probe *chapterCloseProbe
				response := callMobile(t, p, progressRequest(t, path, video, "bili-universal/91800000"), func(r *http.Request) (*http.Response, error) {
					r.Body.Close()
					if source == "arrived-upstream" {
						p.results.publish(key, result)
					}
					upstream := progressResponse(payload)
					probe = &chapterCloseProbe{ReadCloser: upstream.Body, plugin: p}
					upstream.Body = probe
					return upstream, nil
				})
				got := readProgress(t, response)
				if probe.closedWithLock {
					t.Fatal("chapter replacement closed upstream under the state lock")
				}
				resource, _ := biliwire.BytesField(got, 2)
				unknown, _ := biliwire.BytesField(got, 99)
				if !bytes.Equal(resource, chronos) || string(unknown) != "preserve" {
					t.Fatal("chapters changed official Chronos or unrelated metadata")
				}
				container, field := got, protowire.Number(4)
				if path == viewUniteProgressPath {
					container, _ = biliwire.BytesField(got, 1, 2)
					field = 1
				}
				var starts []uint64
				var titles []string
				biliwire.Fields(container, func(n protowire.Number, kind protowire.Type, value []byte) {
					if n == field && kind == protowire.BytesType {
						point, _ := protowire.ConsumeBytes(value)
						start, _, _ := biliwire.OptionalNumber(point, 2)
						title, _ := biliwire.BytesField(point, 4)
						starts, titles = append(starts, start), append(titles, string(title))
					}
				})
				if !reflect.DeepEqual(starts, []uint64{0, 10, 20}) || !strings.Contains(titles[1], "合成产品") {
					t.Fatalf("wrong chapters: %v %v", starts, titles)
				}
				status := p.Report().(report)
				if len(p.queue) != 0 || status.Totals.Started != 0 || status.Totals.Injected != 0 || status.BilibiliAPI.Requests != 0 || len(status.Tasks) != 1 {
					t.Fatalf("chapter lookup created work or cues: %+v", status)
				}
				task := status.Tasks[0]
				if task.SkipMode != skipAutomatic && task.SkipMode != skipPartialResult || task.Chapters == nil || !task.Chapters.ChapterOnly || task.Chapters.ChaptersReturnedAt.IsZero() || !task.Chapters.LastResponseAt.IsZero() || len(task.Chapters.ReturnedRanges) != 0 || len(task.Chapters.Ads) != 0 {
					t.Fatalf("misleading delivery status: %+v", task)
				}
				text := strings.Join(danmakuDetail(task.Chapters), "\n")
				if !strings.Contains(text, "selection unconfirmed") || !strings.Contains(text, "manual chapters") {
					t.Fatal("missing manual chapter explanation")
				}
			})
		}
	}
}

func TestProgressChaptersPreserveUnavailableResponse(t *testing.T) {
	for _, name := range []string{"absent", "expired", "revoked", "partial-expired", "duration-missing", "duration-invalid", "short", "other-video", "other-client", "other-cookie", "canceled", "budget", "grpc-error", "malformed"} {
		t.Run(name, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			p.results = newTestResultCache(t, p.conf.CacheEntries)
			video := biliwire.Video{Aid: 100, CID: 200}
			key := p.taskKey("192.0.2.1", "", video)
			ads := []timeline.Segment{{Start: 130, End: 140}}
			state := &entry{State: stateSuccess, AID: 100, CID: 200, Duration: 720, ads: ads, expires: time.Now().Add(time.Hour), done: make(chan struct{})}
			close(state.done)
			switch name {
			case "absent":
				state.ads = nil
			case "expired":
				state.expires = time.Now().Add(-time.Second)
			case "revoked":
				state.result = p.results.publish(key, testCachedResult(ads, 720, time.Hour))
				p.results.invalidate(state.result)
			case "partial-expired":
				state.State, state.ads = statePartial, nil
				state.RecognitionWindow = timeline.Window{End: 360000}
				state.blocks = []recognitionResult{{ads: ads, expires: time.Now().Add(-time.Second)}}
			case "duration-missing":
				state.Duration = 0
			case "duration-invalid":
				state.Duration = 135
			case "short":
				state.Duration = 60
			case "other-video":
				key = p.taskKey("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 201})
			case "other-client":
				key = p.taskKey("192.0.2.2", "", video)
			case "other-cookie":
				key = p.taskKey("192.0.2.1", "SESSDATA=fixture", video)
			case "budget":
				p.budget = membuffer.NewBudget(1)
			}
			p.entries[key] = state
			r := progressRequest(t, viewUniteProgressPath, video, "bili-universal/91800000")
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			r = r.WithContext(ctx)
			original := progressResponse(nestedMessage(2, chronosFixture("45b564f5ba1fdd3746406937059addd8")))
			if name == "malformed" {
				original.Body.Close()
				original.Body = io.NopCloser(bytes.NewReader([]byte{0xff}))
			}
			if name == "grpc-error" {
				original.Trailer.Set("Grpc-Status", "7")
			}
			raw, err := io.ReadAll(original.Body)
			original.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			original.Body = io.NopCloser(bytes.NewReader(raw))
			header, trailer := original.Header.Clone(), original.Trailer.Clone()
			response := callMobile(t, p, r, func(r *http.Request) (*http.Response, error) {
				r.Body.Close()
				if name == "canceled" {
					cancel()
				}
				return original, nil
			})
			got, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || !bytes.Equal(got, raw) || !reflect.DeepEqual(response.Header, header) || !reflect.DeepEqual(response.Trailer, trailer) {
				t.Fatal("failed chapter rewrite changed the original response")
			}
			if len(p.queue) != 0 || p.totals.Started != 0 || p.totals.Injected != 0 || state.danmaku[1] != nil && !state.danmaku[1].chaptersReturnedAt.IsZero() {
				t.Fatal("failure queued recognition or claimed delivery")
			}
			if p.budget.Status().Used != 0 {
				t.Fatal("response budget leaked")
			}
		})
	}
}

func TestProgressChapterWriteFailureDoesNotReportDelivery(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	p.budget = membuffer.NewBudget(768)
	video := biliwire.Video{Aid: 100, CID: 200}
	state := &entry{State: stateSuccess, Duration: 720, ads: []timeline.Segment{{Start: 10, End: 20, Summary: strings.Repeat("广", 160)}}, expires: time.Now().Add(time.Hour)}
	p.entries[p.taskKey("client", "", video)] = state
	r := progressRequest(t, viewUniteProgressPath, video, "bili-universal/91800000")
	defer r.Body.Close()
	raw := frame(nil, false)
	header := http.Header{"Content-Type": {"application/grpc"}, "Etag": {"keep"}}
	response := plugin.NewResponse(&http.Response{StatusCode: 200, Header: header.Clone(), Body: io.NopCloser(bytes.NewReader(raw)), Request: r}, p.budget)
	p.rewriteProgress(r, response, interceptedRequest{path: viewUniteProgressPath, video: video, client: clientChapters}, "client", "")
	wire := takeResponse(t, response)
	got, err := io.ReadAll(wire.Body)
	wire.Body.Close()
	if err != nil || !bytes.Equal(got, raw) || !reflect.DeepEqual(wire.Header, header) {
		t.Fatal("failed write replaced the response")
	}
	if state.danmaku[1] == nil || !state.danmaku[1].chaptersReturnedAt.IsZero() || p.budget.Status().Denied == 0 || p.budget.Status().Used != 0 {
		t.Fatalf("fixture did not reach a transactional chapter write failure: observation=%+v budget=%+v", state.danmaku, p.budget.Status())
	}
}

func TestProgressChapterCloseRollback(t *testing.T) {
	for _, change := range []string{"duration", "duration-grown", "metadata", "ads", "revoked", "expired", "partial-expired", "canceled", "stopped", "replaced", "observation", "observation-expired", "capacity"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newTestPlugin(t, testConfig(t))
				p.results = newTestResultCache(t, p.conf.CacheEntries)
				video := biliwire.Video{Aid: 100, CID: 200}
				key := p.taskKey("client", "", video)
				ads := []timeline.Segment{{Start: 10, End: 20}}
				state := &entry{State: stateSuccess, Duration: 720, ads: ads, expires: time.Now().Add(time.Second)}
				p.entries[key] = state
				if change == "observation-expired" {
					state.expires = time.Now().Add(time.Hour)
				}
				if change == "revoked" {
					state.result = p.results.publish(key, testCachedResult(ads, 720, time.Hour))
				}
				if change == "partial-expired" {
					state.State, state.ads = stateRunning, nil
					state.blocks = []recognitionResult{{window: timeline.Window{End: 360000}, ads: ads, expires: state.expires, complete: true}}
				}
				if change == "capacity" {
					delete(p.entries, key)
					p.conf.CacheEntries = 1
					p.results.publish(key, testCachedResult(ads, 720, time.Hour))
				}
				r := progressRequest(t, viewProgressPath, video, "bili-universal/91800000")
				defer r.Body.Close()
				ctx, cancel := context.WithCancel(r.Context())
				defer cancel()
				r = r.WithContext(ctx)
				raw := zipped(frame(zipped(biliwire.AppendString(nil, 99, "original")), true))
				head := &http.Response{StatusCode: 200, Status: "200 OK", Proto: "HTTP/2.0", ProtoMajor: 2,
					Header:  http.Header{"Content-Type": {"application/grpc"}, "Content-Encoding": {"gzip"}, "Grpc-Encoding": {"gzip"}, "Etag": {"original"}, "Content-Length": {"123"}},
					Trailer: http.Header{"Grpc-Status": {"0"}, "Digest": {"original-digest"}}, ContentLength: -1, TransferEncoding: []string{"chunked"}, Request: r}
				probe := &chapterCloseProbe{ReadCloser: io.NopCloser(bytes.NewReader(raw)), plugin: p, onClose: func() {
					// Status callbacks and state changes must be safe at upstream Close.
					_ = p.Report()
					if change == "expired" || change == "partial-expired" {
						time.Sleep(2 * time.Second)
					}
					if change == "observation-expired" {
						time.Sleep(danmakuIdleTTL + time.Second)
					}
					if change == "metadata" {
						p.recordMetadata("client", "", video, observedMetadata{Duration: 900})
					}
					p.mu.Lock()
					defer p.mu.Unlock()
					switch change {
					case "duration":
						state.Duration = 60
					case "duration-grown":
						state.Duration = 900
					case "ads":
						state.ads[0].Summary = "changed after Close"
					case "observation":
						state.danmaku[1].seen = time.Now().Add(-danmakuIdleTTL - time.Second)
						state.beginDelivery(time.Now(), clientChapters)
					case "revoked":
						p.results.invalidate(state.result)
					case "canceled":
						cancel()
					case "stopped":
						p.stopped = true
					case "replaced":
						p.entries[key] = &entry{State: stateRunning}
					case "capacity":
						p.entries["busy"] = &entry{State: stateRunning}
					}
				}}
				head.Body = probe
				response := plugin.NewResponse(head, p.budget)
				head = response.Head
				if err := response.SetDelivery(plugin.DeliveryStreaming); err != nil {
					t.Fatal(err)
				}
				original := *head
				original.Header, original.Trailer = head.Header.Clone(), head.Trailer.Clone()
				original.TransferEncoding = slices.Clone(head.TransferEncoding)
				p.rewriteProgress(r, response, interceptedRequest{path: viewProgressPath, video: video, client: clientChapters}, "client", "")
				if probe.closedWithLock || probe.closes != 1 {
					t.Fatalf("unsafe upstream close: held=%t closes=%d", probe.closedWithLock, probe.closes)
				}
				if response.Head != head || !reflect.DeepEqual(*head, original) || response.Delivery() != plugin.DeliveryStreaming {
					t.Error("rollback did not restore the original Head contents and delivery mode")
				}
				wire := takeResponse(t, response)
				got, err := io.ReadAll(wire.Body)
				wire.Body.Close()
				if err != nil || !bytes.Equal(got, raw) {
					t.Error("rollback did not preserve exact compressed HTTP bytes")
				}
				if p.budget.Status().Used != 0 || probe.closes != 1 {
					t.Fatalf("rollback leaked body budget or closed upstream twice: %+v closes=%d", p.budget.Status(), probe.closes)
				}
				if len(p.queue) != 0 || p.totals.Started != 0 || p.totals.Injected != 0 {
					t.Fatal("rollback created recognition or injection work")
				}
				if observation := state.danmaku[1]; observation != nil && !observation.chaptersReturnedAt.IsZero() {
					t.Fatal("rollback claimed chapter delivery")
				}
			})
		})
	}
}

func TestChapterClientDanmakuBypassesSyntheticCache(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	p.results = newTestResultCache(t, p.conf.CacheEntries)
	video := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("192.0.2.1", "", video)
	p.results.publish(key, testCachedResult([]timeline.Segment{{Start: 60, End: 90, Summary: "fixture"}}, 720, time.Hour))
	request := biliwire.DMRequest{Index: 1, PS: 60000, PE: 75000, PullMode: 1}
	r := rangeRequest(t, video.CID, request)
	r.Header.Set("User-Agent", "bili-universal/91800000")
	requestBytes, _ := io.ReadAll(r.Body)
	r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(requestBytes))
	cacheKey := danmakuCacheKey(key, r, requestBytes[5:])
	original := rangeResponse(nil)
	raw, _ := io.ReadAll(original.Body)
	original.Body.Close()
	original.Body = io.NopCloser(bytes.NewReader(raw))
	header, trailer := original.Header.Clone(), original.Trailer.Clone()
	p.danmakuCache.put(cacheKey, raw[5:], timeline.Window{End: 360000}, time.Now(), p.conf.CacheEntries, p.budget)
	called := false
	response := callMobile(t, p, r, func(r *http.Request) (*http.Response, error) {
		called = true
		r.Body.Close()
		return original, nil
	})
	got, err := io.ReadAll(response.Body)
	response.Body.Close()
	if !called || err != nil || !bytes.Equal(got, raw) || !reflect.DeepEqual(response.Header, header) || !reflect.DeepEqual(response.Trailer, trailer) {
		t.Fatal("chapter client did not receive the original upstream response")
	}
	status := p.Report().(report)
	if status.Totals.Injected != 0 || len(p.queue) != 0 || len(status.Tasks) != 1 || status.Tasks[0].SkipMode != skipAutomatic {
		t.Fatalf("incorrect chapter-only demand/counters: %+v", status)
	}
	dm := status.Tasks[0].Chapters
	if dm == nil || !dm.ChapterOnly || len(dm.Ads) != 0 || !dm.ChaptersReturnedAt.IsZero() || !reflect.DeepEqual(dm.ReturnedRanges, []timeline.Window{{Start: 60000, End: 75000}}) {
		t.Fatalf("danmaku observation claimed chapter/cue delivery: %+v", dm)
	}
}
