// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/api"
	"github.com/LostAttractor/kaguya/client/plugincli"
	"github.com/LostAttractor/kaguya/component/plugin"
	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/protobuf/encoding/protowire"
)

func readCues(t *testing.T, response *http.Response) []timeline.Cue {
	t.Helper()
	return parseCues(t, readProgress(t, response))
}

func parseCues(t *testing.T, payload []byte) []timeline.Cue {
	t.Helper()
	var cues []timeline.Cue
	if !biliwire.Fields(payload, func(num protowire.Number, kind protowire.Type, value []byte) {
		if num != 1 || kind != protowire.BytesType {
			return
		}
		elem, _ := protowire.ConsumeBytes(value)
		action, _ := biliwire.Bytes(elem, 10)
		if !bytes.HasPrefix(action, []byte("airborne:")) {
			return
		}
		at, _, _ := biliwire.OptionalNumber(elem, 2)
		var end uint64
		for _, c := range action[len("airborne:"):] {
			end = end*10 + uint64(c-'0')
		}
		cues = append(cues, timeline.Cue{At: at, End: end})
	}) {
		t.Fatal("invalid protobuf")
	}
	return cues
}

func TestContinuationCuesAndBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ad    timeline.Segment
		index uint64
		want  []timeline.Cue
	}{
		{"original", timeline.Segment{Start: 300, End: 420}, 1, []timeline.Cue{{At: 302000, End: 420000}}},
		{"continuation", timeline.Segment{Start: 300, End: 420}, 2, []timeline.Cue{{At: 360000, End: 420000}}},
		{"third segment", timeline.Segment{Start: 300, End: 800}, 3, []timeline.Cue{{At: 720000, End: 800000}}},
		{"before ad", timeline.Segment{Start: 400, End: 420}, 1, nil},
		{"after ad", timeline.Segment{Start: 300, End: 420}, 3, nil},
		{"end at boundary", timeline.Segment{Start: 300, End: 360}, 2, nil},
		{"start at boundary", timeline.Segment{Start: 360, End: 420}, 1, nil},
		{"start in next segment", timeline.Segment{Start: 360, End: 420}, 2, []timeline.Cue{{At: 362000, End: 420000}}},
		{"original deferred to next segment", timeline.Segment{Start: 359, End: 370}, 1, nil},
		{"deferred original", timeline.Segment{Start: 359, End: 370}, 2, []timeline.Cue{{At: 361000, End: 370000}}},
		{"very short continuation", timeline.Segment{Start: 359, End: 360.002}, 2, []timeline.Cue{{At: 360000, End: 360002}}},
		{"submillisecond interval", timeline.Segment{Start: 10.0001, End: 10.0002}, 1, nil},
		{"rounding into next segment", timeline.Segment{Start: math.Nextafter(360, 0), End: 370}, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := dmResponse()
			controlled := plugin.NewHTTPResponse(response, testBodyMemory)
			result := prepareDanmaku(controlled, 200, tc.index, []timeline.Segment{tc.ad})
			if result.Added != len(tc.want) {
				t.Fatalf("added %d", result.Added)
			}
			response = takeResponse(t, controlled)
			if got := readCues(t, response); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("cues=%v want=%v", got, tc.want)
			}
			if response.Trailer.Get("Fixture-Trailer") != "keep" {
				t.Fatal("lost trailer")
			}
		})
	}
	response := dmResponse()
	controlled := plugin.NewHTTPResponse(response, testBodyMemory)
	if injectResponse(controlled, 200, 2, []timeline.Segment{{Start: 300, End: 420}}) != 1 || injectResponse(controlled, 200, 2, []timeline.Segment{{Start: 300, End: 420}}) != 0 {
		t.Fatal("duplicate continuation cue")
	}
	response = takeResponse(t, controlled)
	if got := readCues(t, response); len(got) != 1 {
		t.Fatalf("duplicates: %v", got)
	}
}

func TestDanmakuAdviceSkipsUndeliverableBoundaryCue(t *testing.T) {
	ad := timeline.Segment{Start: math.Nextafter(360, 0), End: 370}
	for _, ranges := range [][]timeline.Window{nil, {timeline.SegmentWindow(1)}} {
		progress := &danmakuProgress{ranges: ranges}
		advice := progress.advice(ad)
		if advice.State != "awaiting_segment" || advice.Segment != 2 || advice.CueAt != 361.999 {
			t.Fatalf("deferred original cue was changed or hidden: %+v", advice)
		}
	}
}

// 300-420 秒的广告跨过第一个六分钟块的边缘。模型总能看到完整字幕,
// 所以任何与它相交的目标都直接返回完整广告, 开始早于目标也合法。
const crossingAdDuration = 420

func crossingAdAnswer(target timeline.Segment) string {
	if target.End > 300 && target.Start < crossingAdDuration {
		return `{"ads":[{"start_time":300,"end_time":420}]}`
	}
	return `{"ads":[]}`
}

func TestLateRecognitionBestEffort(t *testing.T) {
	// 第一次模型调用保持挂起, 其间弹幕分段先后返回, 广告只能晚到。
	for _, preloaded := range [][]uint64{{1}, {1, 2}} {
		p := newTestPlugin(t, testConfig(t))
		logger, hook := test.NewNullLogger()
		p.log = log.NewEntry(logger)
		p.recordMetadata("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200}, observedMetadata{Duration: crossingAdDuration})
		entered, release := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		client := fixtureClient(t, func(r *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				close(entered)
				select {
				case <-release:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}
			return modelResponse(crossingAdAnswer(requestModelInput(t, r).Target)), nil
		}, nil)
		withSubtitleTrack(client, crossingAdDuration)
		startWorker(t, p, client)
		for _, index := range preloaded {
			if cues := readCues(t, callMobile(t, p, dmRequest(context.Background(), 200, index), nil)); len(cues) != 0 {
				t.Fatal("early cue")
			}
		}
		await(t, entered)
		state := p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
		close(release)
		await(t, state.done)
		dm := p.Report().(report).Tasks[0].Danmaku
		wantState, wantWarning := "late_partial", true
		if len(preloaded) == 2 {
			wantState = "late_unrecoverable"
		}
		if dm == nil || len(dm.Ads) == 0 || dm.Ads[0].State != wantState {
			t.Fatalf("preloaded %v: %+v", preloaded, dm)
		}
		warnings := 0
		for _, event := range hook.AllEntries() {
			if event.Level == log.WarnLevel {
				warnings++
			}
		}
		if (warnings == 1) != wantWarning {
			t.Fatalf("unexpected warnings: %d for %v", warnings, preloaded)
		}
		// Earlier responses without a cue do not suppress recovery, including
		// a repeat of a previously released segment.
		if cues := readCues(t, callMobile(t, p, dmRequest(context.Background(), 200, 2), nil)); !reflect.DeepEqual(cues, []timeline.Cue{{At: 360000, End: 420000}}) {
			t.Fatalf("missing recovery: %v", cues)
		}
		dm = p.Report().(report).Tasks[0].Danmaku
		if dm.Ads[0].State != "continuation_returned" || dm.Ads[0].CueAt != 360 {
			t.Fatalf("recovery status: %+v", dm)
		}
		if got := p.Report().(report); got.Totals.Injected != 1 || got.Totals.Failed != 0 {
			t.Fatalf("not a recognition failure: %+v", got.Totals)
		}
		// Retrying the original segment now supplies an earlier cue, so another
		// request for segment 2 must no longer get the 06:00 continuation.
		if cues := readCues(t, callMobile(t, p, dmRequest(context.Background(), 200, 1), nil)); !reflect.DeepEqual(cues, []timeline.Cue{{At: 302000, End: 420000}}) {
			t.Fatalf("missing original cue on retry: %v", cues)
		}
		if cues := readCues(t, callMobile(t, p, dmRequest(context.Background(), 200, 2), nil)); len(cues) != 0 {
			t.Fatalf("unnecessary continuation after retry: %v", cues)
		}
		status := p.Report().(report)
		if status.Totals.Injected != 2 || status.Tasks[0].Danmaku.Ads[0].State != "cue_returned" {
			t.Fatalf("incorrect delivery status after retry: %+v", status)
		}
	}
}

func TestDanmakuSparseObservationsAndWarningDedup(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	logger, hook := test.NewNullLogger()
	p.log = log.NewEntry(logger)
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "", v)
	e := p.enqueue("client", "", v)
	progress := beginDanmakuForTest(t, p, e)
	for _, index := range []uint64{3, 1, 3} {
		p.recordDanmaku(key, progress, index, biliwire.DanmakuResult{Window: timeline.SegmentWindow(index)})
	}
	p.mu.Lock()
	e.State = stateSuccess
	e.FinishedAt, e.expires = time.Now(), time.Now().Add(time.Hour)
	e.ads = []timeline.Segment{{Start: 300, End: 800}, {Start: 10, End: 20}}
	warningsToLog := takeDanmakuWarnings(e)
	snapshot := e.taskStatus
	p.mu.Unlock()
	p.logDanmakuWarnings(snapshot, warningsToLog)
	dm := p.Report().(report).Tasks[0].Danmaku
	if !reflect.DeepEqual(dm.ReturnedSegments, []uint64{1, 3}) || dm.ContiguousThrough != 360 || dm.FurthestThrough != 1080 || dm.Ads[0].State != "late_partial" || dm.Ads[0].Segment != 2 {
		t.Fatalf("sparse ranges: %+v", dm)
	}
	warnings := len(hook.AllEntries())
	for range 5 {
		p.recordDanmaku(key, progress, 1, biliwire.DanmakuResult{Window: timeline.SegmentWindow(1)})
	}
	if len(hook.AllEntries()) != warnings {
		t.Fatal("repeated warnings")
	}
	// Filling the missing segment changes the outcome and merits one update.
	p.recordDanmaku(key, progress, 2, biliwire.DanmakuResult{Window: timeline.SegmentWindow(2)})
	if len(hook.AllEntries()) != warnings+1 {
		t.Fatal("missing changed-outcome warning")
	}
	dm = p.Report().(report).Tasks[0].Danmaku
	if dm.ContiguousThrough != 1080 || dm.Ads[0].State != "late_unrecoverable" {
		t.Fatalf("gap not filled: %+v", dm)
	}
}

func TestDanmakuObservationRejectsFailedOrCanceledResponses(t *testing.T) {
	for _, kind := range []string{"http-error", "grpc-error", "malformed", "canceled", "closed"} {
		t.Run(kind, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			cacheDanmakuAds(t, p, "192.0.2.1", "", 200, []timeline.Segment{{Start: 300, End: 420}})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if kind == "canceled" {
				cancel()
			}
			response := callMobile(t, p, dmRequest(ctx, 200, 1), func(r *http.Request) (*http.Response, error) {
				r.Body.Close()
				response := dmResponse()
				switch kind {
				case "http-error":
					response.StatusCode = 502
				case "grpc-error":
					response.Trailer.Set("Grpc-Status", "13")
				case "malformed", "closed":
					response.Body.Close()
					payload := []byte{0xff}
					if kind == "closed" {
						payload = biliwire.AppendNumber(nil, 2, 1)
					}
					response.Header.Del("Content-Encoding")
					response.Body = io.NopCloser(bytes.NewReader(frame(payload, false)))
				}
				return response, nil
			})
			response.Body.Close()
			dm := p.Report().(report).Tasks[0].Danmaku
			if kind == "closed" {
				if dm == nil || !reflect.DeepEqual(dm.ClosedSegments, []uint64{1}) {
					t.Fatalf("closed state lost: %+v", dm)
				}
			} else if dm != nil {
				t.Fatalf("unsuccessful response advances observed boundary: %+v", dm)
			}
			if cues := readCues(t, callMobile(t, p, dmRequest(context.Background(), 200, 2), nil)); !reflect.DeepEqual(cues, []timeline.Cue{{At: 360000, End: 420000}}) {
				t.Fatalf("unsuccessful original response suppressed recovery: %v", cues)
			}
		})
	}
}

func TestDanmakuObservationsSurviveRetryAndExpire(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "SESSDATA=one", v)
	e := p.enqueue("client", "SESSDATA=one", v)
	progress := beginDanmakuForTest(t, p, e)
	chapters := p.beginDanmaku(key, clientChapters)
	p.recordDanmaku(key, chapters, 3, biliwire.DanmakuResult{Window: timeline.SegmentWindow(3)})
	p.recordDanmaku(key, progress, 1, biliwire.DanmakuResult{Window: timeline.SegmentWindow(1)})
	p.mu.Lock()
	e.State, e.expires = stateRetryWait, time.Now().Add(-time.Second)
	p.mu.Unlock()
	retried := p.enqueue("client", "SESSDATA=one", v)
	if retried == e || retried.danmaku != [2]*danmakuProgress{progress, chapters} || progress.owner != retried || chapters.owner != retried {
		t.Fatal("retry lost response history")
	}
	// Completion of a response holding the previous entry updates this attempt.
	p.recordDanmaku(key, progress, 2, biliwire.DanmakuResult{Window: timeline.SegmentWindow(2)})
	if dm := danmakuSnapshot(retried, time.Now(), clientAirborne); dm == nil || dm.ContiguousThrough != 720 {
		t.Fatal("in-flight response lost across retry")
	}
	for _, other := range []*entry{p.enqueue("other", "SESSDATA=one", v), p.enqueue("client", "SESSDATA=two", v), p.enqueue("client", "SESSDATA=one", biliwire.Video{Aid: 100, CID: 201})} {
		if other.danmaku != [2]*danmakuProgress{} {
			t.Fatal("response history leaked across contexts")
		}
	}
	p.mu.Lock()
	progress.seen = time.Now().Add(-danmakuIdleTTL - time.Second)
	p.mu.Unlock()
	if dm := danmakuSnapshot(retried, time.Now(), clientAirborne); dm != nil {
		t.Fatal("stale cache assumption retained")
	}
	fresh := beginDanmakuForTest(t, p, retried)
	p.recordDanmaku(key, progress, 3, biliwire.DanmakuResult{Window: timeline.SegmentWindow(3)})
	if fresh == progress || len(fresh.ranges) != 0 {
		t.Fatal("retired request contaminated fresh observation")
	}
	p.mu.Lock()
	if retried.beginDelivery(time.Now(), clientChapters) != chapters || len(chapters.ranges) != 1 {
		t.Error("legacy expiry discarded modern observation")
	}
	chapters.seen = time.Now().Add(-danmakuIdleTTL - time.Second)
	if retried.beginDelivery(time.Now(), clientChapters) == chapters || retried.danmaku[0] != fresh {
		t.Error("modern expiry discarded legacy observation")
	}
	for client := range 256 {
		if clientPlayback(client) != clientChapters && retried.beginDelivery(time.Now(), clientPlayback(client)) != fresh {
			t.Error("unknown delivery category did not normalize to legacy")
		}
	}
	p.mu.Unlock()
}

func TestDanmakuCompletionResponseRace(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "", v)
	e := p.enqueue("client", "", v)
	progress := beginDanmakuForTest(t, p, e)
	var work sync.WaitGroup
	work.Go(func() {
		p.recordDanmaku(key, progress, 1, biliwire.DanmakuResult{Window: timeline.SegmentWindow(1)})
	})
	work.Go(func() {
		p.mu.Lock()
		e.State, e.expires = stateSuccess, time.Now().Add(time.Hour)
		e.ads = []timeline.Segment{{Start: 300, End: 420}}
		warnings := takeDanmakuWarnings(e)
		snapshot := e.taskStatus
		p.mu.Unlock()
		p.logDanmakuWarnings(snapshot, warnings)
	})
	work.Wait()
	if len(progress.warned) != 1 {
		t.Fatal("completion/release race lost late notice")
	}
}

func TestDanmakuObservesExistingCueBeforeRecognition(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	logger, hook := test.NewNullLogger()
	p.log = log.NewEntry(logger)
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "", v)
	e := p.enqueue("client", "", v)
	progress := beginDanmakuForTest(t, p, e)
	response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}}, Body: io.NopCloser(bytes.NewReader(frame(biliwire.Airborne(200, 302000, 420000, biliwire.AutomaticCueText), false)))}
	controlled := plugin.NewHTTPResponse(response, testBodyMemory)
	result := prepareDanmaku(controlled, 200, 1, nil)
	response = takeResponse(t, controlled)
	response.Body.Close()
	if result.Added != 0 || len(result.Cues) != 1 {
		t.Fatalf("existing cue not observed: %+v", result)
	}
	p.recordDanmaku(key, progress, 1, result)
	p.mu.Lock()
	e.State, e.expires = stateSuccess, time.Now().Add(time.Hour)
	e.ads = []timeline.Segment{{Start: 300, End: 420}}
	warnings := takeDanmakuWarnings(e)
	snapshot := e.taskStatus
	dm := danmakuSnapshot(e, time.Now(), clientAirborne)
	p.mu.Unlock()
	p.logDanmakuWarnings(snapshot, warnings)
	if dm.Ads[0].State != "cue_returned" || dm.Ads[0].CueAt != 302 {
		t.Fatalf("existing cue ignored: %+v", dm)
	}
	for _, event := range hook.AllEntries() {
		if event.Level == log.WarnLevel {
			t.Fatal("false missing-cue warning")
		}
	}
}

func TestDanmakuStatusContextsAndCLI(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	for _, source := range []string{"client-one", "client-two"} {
		v := biliwire.Video{Aid: 100, CID: 200}
		e := p.enqueue(source, "private-cookie", v)
		progress := beginDanmakuForTest(t, p, e)
		p.recordDanmaku(p.taskKey(source, "private-cookie", v), progress, 1, biliwire.DanmakuResult{Window: timeline.SegmentWindow(1)})
		p.mu.Lock()
		e.State = stateSuccess
		e.ads = []timeline.Segment{{Start: 300, End: 420}}
		e.FinishedAt = time.Now()
		e.expires = time.Now().Add(time.Hour)
		p.mu.Unlock()
	}
	status := p.Report().(report)
	if len(status.Tasks) != 1 || len(status.Tasks[0].Contexts) != 2 {
		t.Fatal("video contexts not retained")
	}
	status.Tasks[0].Danmaku.ReturnedSegments[0] = 99
	if status.Tasks[0].Contexts[0].Danmaku.ReturnedSegments[0] != 1 || p.Report().(report).Tasks[0].Danmaku.ReturnedSegments[0] != 1 {
		t.Fatal("mutable report data shared")
	}
	details, _ := json.Marshal(p.Report())
	services := plugincli.Services{Status: func(context.Context) (api.PluginStatus, error) {
		return api.PluginStatus{Plugins: []api.PluginInstanceStatus{{ID: "bilijump", State: "active", Details: details}}}, nil
	}}
	command := Commands(services)[0]
	var output bytes.Buffer
	command.SetOut(&output)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"\n── Details ─", "playback/cache", "[context 1/2]", "[context 2/2]", "Danmaku: returned=1; contiguous=06:00", "best effort at 06:00 if the remaining interval in segment 2 is requested"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("missing %q: %s", want, output.String())
		}
	}
	for _, private := range []string{"client-one", "client-two", "private-cookie"} {
		if bytes.Contains(details, []byte(private)) || strings.Contains(output.String(), private) {
			t.Fatal("private context leaked")
		}
	}
	t.Log("\n" + output.String())
}

func TestDanmakuDiskCacheResultIsVisibleAfterRequest(t *testing.T) {
	conf := testConfig(t)
	conf.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	v := biliwire.Video{Aid: 100, CID: 200}
	p := newTestPlugin(t, conf)
	key := p.taskKey("192.0.2.1", "", v)
	now := time.Now()
	raw, _ := json.Marshal(map[string]cachedResult{key: {Ads: []timeline.Segment{{Start: 300, End: 420}}, CompletedAt: now, Expires: now.Add(time.Hour)}})
	if err := os.WriteFile(conf.CacheFile, raw, 0600); err != nil {
		t.Fatal(err)
	}
	p = newTestPlugin(t, conf)
	if len(p.Report().(report).Tasks) != 0 {
		t.Fatal("unused disk entries should remain hidden")
	}
	response := callMobile(t, p, dmRequest(context.Background(), 200, 2), nil)
	if cues := readCues(t, response); !reflect.DeepEqual(cues, []timeline.Cue{{At: 360000, End: 420000}}) {
		t.Fatal("disk cache continuation missing")
	}
	status := p.Report().(report)
	if len(status.Tasks) != 1 || status.Tasks[0].Danmaku == nil || status.Tasks[0].Danmaku.Ads[0].State != "continuation_returned" {
		t.Fatalf("disk cache delivery not visible: %+v", status)
	}
	if status.Totals.Started != 0 || !status.Tasks[0].StartedAt.IsZero() || status.Tasks[0].Model != "" {
		t.Fatal("invented recognition history for disk result")
	}
}

type beforeReadBody struct {
	io.ReadCloser
	once   sync.Once
	before func()
}

func (body *beforeReadBody) Read(buffer []byte) (int, error) {
	body.once.Do(body.before)
	return body.ReadCloser.Read(buffer)
}

func TestRecognitionFinishingDuringDanmakuBodyRead(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	entered, release := make(chan struct{}), make(chan struct{})
	p.recordMetadata("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200}, observedMetadata{Duration: crossingAdDuration})
	var calls atomic.Int32
	client := fixtureClient(t, func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return modelResponse(crossingAdAnswer(requestModelInput(t, r).Target)), nil
	}, nil)
	withSubtitleTrack(client, crossingAdDuration)
	startWorker(t, p, client)
	state := p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
	await(t, entered)
	response := callMobile(t, p, dmRequest(context.Background(), 200, 1), func(r *http.Request) (*http.Response, error) {
		r.Body.Close()
		response := dmResponse()
		response.Body = &beforeReadBody{ReadCloser: response.Body, before: func() { close(release); await(t, state.done) }}
		return response, nil
	})
	if cues := readCues(t, response); !reflect.DeepEqual(cues, []timeline.Cue{{At: 302000, End: 420000}}) {
		t.Fatalf("completion during body read missed: %v", cues)
	}
	if dm := p.Report().(report).Tasks[0].Danmaku; dm.Ads[0].State != "cue_returned" {
		t.Fatalf("false late notice: %+v", dm)
	}
}

func beginDanmakuForTest(t *testing.T, p *bilijump, e *entry) *danmakuProgress {
	t.Helper()
	p.mu.Lock()
	var key string
	for candidate, state := range p.entries {
		if state == e {
			key = candidate
			break
		}
	}
	p.mu.Unlock()
	if key == "" {
		t.Fatal("entry not found")
	}
	progress := p.beginDanmaku(key, clientAirborne)
	return progress
}

func TestDanmakuBindsCurrentAttemptAfterEnqueue(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	v := biliwire.Video{Aid: 100, CID: 200}
	old := p.enqueue("client", "", v)
	p.mu.Lock()
	old.State, old.expires = stateRetryWait, time.Now().Add(-time.Second)
	p.mu.Unlock()
	current := p.enqueue("client", "", v)
	key := p.taskKey("client", "", v)
	progress := p.beginDanmaku(key, clientAirborne)
	if progress.owner != current || old == current {
		t.Fatal("bound a stale entry")
	}
	p.recordDanmaku(key, progress, 1, biliwire.DanmakuResult{Window: timeline.SegmentWindow(1)})
	if current.danmaku[0] == nil || old.danmaku[0] != nil {
		t.Fatal("response attached to the wrong attempt")
	}
}

func TestRecordDanmakuRejectsExpiredOrReplacedObservation(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "", v)
	p.enqueue("client", "", v)
	chapters := p.beginDanmaku(key, clientChapters)
	p.mu.Lock()
	chapters.seen = time.Now().Add(-danmakuIdleTTL - time.Second)
	p.mu.Unlock()
	if owner := p.recordDanmaku(key, chapters, 1, biliwire.DanmakuResult{Window: timeline.SegmentWindow(1)}); owner != nil || len(chapters.ranges) != 0 {
		t.Fatalf("expired observation was revived: owner=%v ranges=%v", owner, chapters.ranges)
	}
	fresh := p.beginDanmaku(key, clientChapters)
	p.mu.Lock()
	p.entries[key] = &entry{State: stateObserved}
	p.mu.Unlock()
	if owner := p.recordDanmaku(key, fresh, 1, biliwire.DanmakuResult{Window: timeline.SegmentWindow(1)}); owner != nil || len(fresh.ranges) != 0 {
		t.Fatalf("replaced entry observation was accepted: owner=%v ranges=%v", owner, fresh.ranges)
	}
}

func prepareDanmaku(response *plugin.HTTPResponse, cid, index uint64, ads []timeline.Segment) biliwire.DanmakuResult {
	decoded, ok := biliwire.ReadResponse(response)
	if !ok {
		return biliwire.DanmakuResult{}
	}
	defer decoded.Close()
	message := biliwire.ParseDanmaku(decoded.Payload(), timeline.SegmentWindow(index))
	if message == nil {
		return biliwire.DanmakuResult{}
	}
	return message.Inject(response, cid, ads, ads, biliwire.AutomaticCueText, testBodyMemory)
}

func injectResponse(response *plugin.HTTPResponse, cid, index uint64, ads []timeline.Segment) int {
	return prepareDanmaku(response, cid, index, ads).Added
}
