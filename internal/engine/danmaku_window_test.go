// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"google.golang.org/protobuf/encoding/protowire"
)

func rangeRequest(t *testing.T, cid uint64, request biliwire.DMRequest) *http.Request {
	t.Helper()
	var payload []byte
	for _, field := range [][2]uint64{{1, 100}, {2, cid}, {3, 1}, {4, request.Index}, {6, request.PS}, {7, request.PE}, {8, request.PullMode}} {
		payload = biliwire.AppendNumber(payload, protowire.Number(field[0]), field[1])
	}
	r, err := http.NewRequestWithContext(t.Context(), "POST", "https://grpc.biliapi.net"+dmSegmentPath, bytes.NewReader(frame(payload, false)))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/grpc")
	return r
}

func rangeResponse(rules []uint64) *http.Response {
	var payload []byte
	// Deliberately include comments beyond a short response's end.
	for _, at := range []uint64{10000, 40000, 70000, 350000} {
		elem := biliwire.AppendString(biliwire.AppendNumber(nil, 2, at), 7, "ordinary comment")
		payload = protowire.AppendBytes(protowire.AppendTag(payload, 1, protowire.BytesType), elem)
	}
	if len(rules) > 0 {
		var packed []byte
		for _, value := range rules {
			packed = protowire.AppendVarint(packed, value)
		}
		payload = protowire.AppendBytes(protowire.AppendTag(payload, 4, protowire.BytesType), packed)
	}
	payload = biliwire.AppendString(payload, 99, "unknown preserved")
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}}, Trailer: http.Header{"Grpc-Status": {"0"}}, Body: io.NopCloser(bytes.NewReader(frame(payload, false)))}
}

func callRange(t *testing.T, p *bilijump, cid uint64, request biliwire.DMRequest, rules []uint64) *http.Response {
	t.Helper()
	return callMobile(t, p, rangeRequest(t, cid, request), func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		payload, err := decodeFixture(t, raw, r.Header)
		_, forwarded, ok := biliwire.ParseDMRequest(payload, true)
		if err != nil || !ok || forwarded != request {
			t.Fatalf("request changed: %+v %v", forwarded, err)
		}
		return rangeResponse(rules), nil
	})
}

func readRange(t *testing.T, response *http.Response) ([]uint64, []timeline.Cue) {
	t.Helper()
	payload := readProgress(t, response)
	if !bytes.Contains(payload, []byte("unknown preserved")) {
		t.Fatal("lost message")
	}
	rules, ok := biliwire.SegmentRules(payload)
	if !ok {
		t.Fatal("invalid rules")
	}
	return rules, parseCues(t, payload)
}

func TestDanmakuWindowClientSimulation(t *testing.T) {
	for _, eager := range []bool{false, true} {
		name := "follows boundary after recognition"
		if eager {
			name = "eager prefetch still misses"
		}
		t.Run(name, func(t *testing.T) {
			conf := testConfig(t)
			p := newTestPlugin(t, conf)
			entered, release := make(chan struct{}), make(chan struct{})
			startWorker(t, p, fixtureClient(t, func(r *http.Request) (*http.Response, error) {
				close(entered)
				select {
				case <-release:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return modelResponse(`{"ads":[{"start_time":45,"end_time":65}]}`), nil
			}, nil))
			state := p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
			await(t, entered)
			rules, cues := readRange(t, callRange(t, p, 200, biliwire.DMRequest{Index: 1, PS: 1000, PullMode: 1}, []uint64{0, 120000, 360000}))
			if !reflect.DeepEqual(rules, shortPartitionTable()) || len(cues) != 0 {
				t.Fatalf("first reply rules=%v cues=%v", rules, cues)
			}
			dm := p.Report().(report).Tasks[0].Danmaku
			if dm.ContiguousThrough != 15 || len(dm.ReturnedSegments) != 0 {
				t.Fatalf("partial segment marked complete: %+v", dm)
			}
			if eager {
				// This model client follows the range, but preloads everything before
				// recognition completes. Shorter chunks alone cannot fix that.
				plan := shortPartitionTable()
				for i := 1; i < len(plan)-1; i++ {
					request := biliwire.DMRequest{Index: 1, PS: plan[i], PE: plan[i+1], PullMode: 1}
					rules, cues = readRange(t, callRange(t, p, 200, request, nil))
					window, known := biliwire.ResponseWindow(request, rules)
					if !known || window != request.Window() || len(cues) != 0 {
						t.Fatalf("prefetch %v %v", rules, cues)
					}
				}
			}
			close(release)
			await(t, state.done)
			dm = p.Report().(report).Tasks[0].Danmaku
			if eager {
				if dm.Ads[0].State != "late_unrecoverable" || dm.ContiguousThrough != 360 {
					t.Fatalf("claimed prefetch was solved: %+v", dm)
				}
				t.Logf("all intervals returned before recognition: coverage=%.0fs, advice=%s", dm.ContiguousThrough, dm.Ads[0].State)
				return
			}
			if dm.Ads[0].State != "awaiting_segment" {
				t.Fatalf("same-index remainder lost: %+v", dm)
			}
			for _, start := range []uint64{15000, 30000} {
				_, cues := readRange(t, callRange(t, p, 200, biliwire.DMRequest{Index: 1, PS: start, PE: start + 15000, PullMode: 1}, nil))
				if len(cues) != 0 {
					t.Fatal("cue appeared before the advertisement")
				}
			}
			request := biliwire.DMRequest{Index: 1, PS: 45000, PE: 60000, PullMode: 1}
			// Live DmSegMobile range replies omit segment_rules: the request
			// already supplies their millisecond interval through ps/pe.
			rules, cues = readRange(t, callRange(t, p, 200, request, nil))
			if len(rules) != 0 || !reflect.DeepEqual(cues, []timeline.Cue{{At: 47000, End: 65000}}) {
				t.Fatalf("late result not delivered: rules=%v cues=%v", rules, cues)
			}
			for _, start := range []uint64{60000, 75000, 90000, 105000} {
				_, cues = readRange(t, callRange(t, p, 200, biliwire.DMRequest{Index: 1, PS: start, PE: start + 15000, PullMode: 1}, nil))
				if len(cues) != 0 {
					t.Fatalf("duplicate later continuation: %v", cues)
				}
			}
			_, cues = readRange(t, callRange(t, p, 200, request, nil))
			if len(cues) != 1 {
				t.Fatal("seeking back lost the original cue")
			}
			status := p.Report().(report)
			dm = status.Tasks[0].Danmaku
			if dm.ContiguousThrough != 120 || dm.Ads[0].State != "cue_returned" {
				t.Fatalf("status: %+v", dm)
			}
			t.Logf("recognition after first 15s reply: later reply injects 47s -> 65s; coverage=%.0fs, advice=%s", dm.ContiguousThrough, dm.Ads[0].State)
			text := renderReport(status)
			if !strings.Contains(text, "window=15s; prefix=2m0s") {
				t.Fatal(text)
			}
			raw, err := json.Marshal(status)
			if err != nil || bytes.Contains(raw, []byte("model-secret")) || bytes.Contains(raw, []byte("192.0.2.1")) || bytes.Contains(raw, []byte("ordinary comment")) {
				t.Fatal("status leaked private data")
			}
			dm.ReturnedRanges[0].Start = 99
			fresh := p.Report().(report).Tasks[0].Danmaku
			if fresh.ReturnedRanges[0].Start != 0 {
				t.Fatal("report aliases mutable state")
			}
		})
	}
}

func shortPartitionTable() []uint64 {
	return []uint64{0, 15000, 30000, 45000, 60000, 75000, 90000, 105000, 120000, 360000}
}

func TestDanmakuClientUsesInitialPartitionTable(t *testing.T) {
	conf := testConfig(t)
	p := newTestPlugin(t, conf)
	plan, _ := readRange(t, callRange(t, p, 200, biliwire.DMRequest{Index: 1, PS: 1000, PullMode: 1}, []uint64{0, 120000, 360000}))
	if !reflect.DeepEqual(plan, shortPartitionTable()) {
		t.Fatalf("incomplete initial partition: %v", plan)
	}
	// The client chooses every later interval from the first response. It
	// does not consult replacement rules in those later responses.
	for i := 1; i < len(plan)-1; i++ {
		request := biliwire.DMRequest{Index: 1, PS: plan[i], PE: plan[i+1], PullMode: 1}
		rules, _ := readRange(t, callRange(t, p, 200, request, nil))
		window, known := biliwire.ResponseWindow(request, rules)
		if !known || window != request.Window() || len(rules) != 0 {
			t.Fatalf("explicit request not served completely: %+v rules=%v", request, rules)
		}
	}
	dm := p.Report().(report).Tasks[0].Danmaku
	if dm.ContiguousThrough != 360 || !reflect.DeepEqual(dm.ReturnedSegments, []uint64{1}) {
		t.Fatalf("incomplete coverage: %+v", dm)
	}
}

func TestDanmakuExplicitRangeRemainsComplete(t *testing.T) {
	conf := testConfig(t)
	p := newTestPlugin(t, conf)
	// A client that still asks for a large range must receive all of it.
	// Truncating this response makes iOS lose comments after one minute.
	request := biliwire.DMRequest{Index: 1, PS: 30000, PE: 360000, PullMode: 1}
	original := rangeResponse(nil)
	want, _ := io.ReadAll(original.Body)
	original.Body.Close()
	response := callRange(t, p, 200, request, nil)
	got, _ := io.ReadAll(response.Body)
	response.Body.Close()
	dm := p.Report().(report).Tasks[0].Danmaku
	if !bytes.Equal(got, want) || !reflect.DeepEqual(dm.ReturnedRanges, []timeline.Window{request.Window()}) {
		t.Fatal("truncated a client-requested range")
	}
}

func TestDanmakuPartialCoverageAndObservationBounds(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "", v)
	state := p.enqueue("client", "", v)
	progress := beginDanmakuForTest(t, p, state)
	state.State, state.ads, state.expires = stateSuccess, []timeline.Segment{{Start: 20, End: 70}}, time.Now().Add(time.Hour)
	for _, window := range []timeline.Window{{Start: 0, End: 30000}, {Start: 60000, End: 90000}} {
		p.recordDanmaku(key, progress, 1, biliwire.DanmakuResult{Window: window})
	}
	dm := danmakuSnapshot(state, time.Now(), clientAirborne)
	if dm.ContiguousThrough != 30 || dm.FurthestThrough != 90 || dm.Ads[0].State != "late_partial" || dm.Ads[0].CueAt != 30 {
		t.Fatalf("gap hidden by segment index: %+v", dm)
	}
	p.recordDanmaku(key, progress, 1, biliwire.DanmakuResult{Window: timeline.Window{Start: 30000, End: 60000}, Cues: []timeline.Cue{{At: 30000, End: 70000}}})
	dm = danmakuSnapshot(state, time.Now(), clientAirborne)
	if dm.ContiguousThrough != 90 || len(dm.ReturnedRanges) != 1 || dm.Ads[0].State != "continuation_returned" {
		t.Fatalf("adjacent partial replies did not merge: %+v", dm)
	}
	// Sparse, adversarial responses must not grow the per-context map forever.
	progress.ranges = nil
	for i := range 1025 {
		start := uint64(i) * 2
		p.recordDanmaku(key, progress, 1, biliwire.DanmakuResult{Window: timeline.Window{Start: start, End: start + 1}})
	}
	if len(progress.ranges) != 1024 || !progress.coverageIncomplete {
		t.Fatal("unbounded sparse response coverage")
	}
	progress.cues = nil
	if got := progress.advice(timeline.Segment{Start: 30, End: 40}); got.State != "coverage_unknown" {
		t.Fatalf("invented delivery after observation limit: %+v", got)
	}
}

func TestDanmakuWindowAppliesToAllVideos(t *testing.T) {
	conf := testConfig(t)
	p := newTestPlugin(t, conf)
	for _, cid := range []uint64{200, 42469100454} {
		rules, _ := readRange(t, callRange(t, p, cid, biliwire.DMRequest{Index: 1, PS: 1000, PullMode: 1}, []uint64{0, 120000, 360000}))
		if !reflect.DeepEqual(rules, shortPartitionTable()) {
			t.Fatalf("cid=%d was not shortened: %v", cid, rules)
		}
	}
	status := p.Report().(report)
	if len(status.Tasks) != 2 || status.DanmakuWindowMS != 15000 || status.TaskTimeoutMS != 120000 {
		t.Fatalf("missing video contexts or window setting: %+v", status)
	}
	for _, task := range status.Tasks {
		if task.Danmaku == nil || task.Danmaku.ContiguousThrough != 15 {
			t.Fatalf("missing coverage for cid=%d: %+v", task.CID, task.Danmaku)
		}
	}
}

func TestDanmakuWindowFallback(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  uint64
		rules []uint64
	}{
		{"legacy indexed request", 0, nil},
		{"default range without rules", 1, nil},
		{"boundary list", 0, []uint64{0, 30000, 360000}},
		{"outside request", 0, []uint64{0, 720000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := testConfig(t)
			p := newTestPlugin(t, conf)
			original := rangeResponse(tc.rules)
			want, _ := io.ReadAll(original.Body)
			original.Body.Close()
			response := callRange(t, p, 200, biliwire.DMRequest{Index: 1, PullMode: tc.mode}, tc.rules)
			got, _ := io.ReadAll(response.Body)
			response.Body.Close()
			if !bytes.Equal(got, want) {
				t.Fatal("fallback changed the response")
			}
		})
	}
}

func TestDanmakuReadyResultKeepsServerTable(t *testing.T) {
	for _, source := range []string{"memory", "disk", "cloud", "model", "no ads", "failed"} {
		t.Run(source, func(t *testing.T) {
			conf := testConfig(t)
			if source == "disk" {
				conf.CacheFile = filepath.Join(t.TempDir(), "results.json")
			}
			p := newTestPlugin(t, conf)
			state := cacheDanmakuAds(t, p, "192.0.2.1", "", 200, []timeline.Segment{{Start: 70, End: 100}})
			if source == "cloud" || source == "model" {
				state.Source = source
			}
			if source == "disk" {
				if err := p.results.Flush(); err != nil {
					t.Fatal(err)
				}
				p = newTestPlugin(t, conf)
			}
			if source == "failed" {
				state.State = stateFailed
			}
			if source == "no ads" {
				state.ads = nil
			}
			upstream := []uint64{0, 120000, 360000}
			rules, cues := readRange(t, callRange(t, p, 200, biliwire.DMRequest{Index: 1, PullMode: 1}, upstream))
			if !reflect.DeepEqual(rules, upstream) {
				t.Fatalf("changed a completed task's table: %v", rules)
			}
			if source != "failed" && source != "no ads" && !reflect.DeepEqual(cues, []timeline.Cue{{At: 72000, End: 100000}}) {
				t.Fatalf("lost a cue outside the short prefix: %v", cues)
			}
			if dm := p.Report().(report).Tasks[0].Danmaku; dm.ContiguousThrough != 120 {
				t.Fatalf("original interval not delivered: %+v", dm)
			}
		})
	}
}

func TestDanmakuPrefixIsIndependentOfTaskTimeout(t *testing.T) {
	for _, timeout := range []time.Duration{30 * time.Second, 37 * time.Second, time.Minute, 10 * time.Minute} {
		conf := testConfig(t)
		conf.TaskTimeout = timeout
		p := newTestPlugin(t, conf)
		rules, _ := readRange(t, callRange(t, p, 200, biliwire.DMRequest{Index: 1, PullMode: 1}, []uint64{0, 120000, 360000}))
		if !reflect.DeepEqual(rules, shortPartitionTable()) {
			t.Fatalf("task_timeout=%s changed prefix: %v", timeout, rules)
		}
	}
}

func TestDanmakuSnapshotOnlyCountsFullyCoveredLegacySegments(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		window timeline.Window
		want   []uint64
	}{
		{timeline.Window{Start: 360000, End: 720000}, []uint64{2}},
		{timeline.Window{Start: 360001, End: 720000}, nil},
		{timeline.Window{Start: 360000, End: 719999}, nil},
		{timeline.Window{Start: 359999, End: 1080001}, []uint64{2, 3}},
	} {
		state := new(entry)
		progress := state.beginDelivery(now, clientAirborne)
		progress.ranges = []timeline.Window{tc.window}
		got := danmakuSnapshot(state, now, clientAirborne).ReturnedSegments
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("coverage of %+v = %v, want %v", tc.window, got, tc.want)
		}
	}
}

func TestDanmakuFullSegmentCanReopen(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "", v)
	state := p.enqueue("client", "", v)
	progress := beginDanmakuForTest(t, p, state)
	for _, closed := range []bool{true, false} {
		p.recordDanmaku(key, progress, 1, biliwire.DanmakuResult{Closed: closed, Window: timeline.SegmentWindow(1)})
		status := danmakuSnapshot(state, time.Now(), clientAirborne)
		if !reflect.DeepEqual(status.ReturnedSegments, []uint64{1}) || (len(status.ClosedSegments) != 0) != closed {
			t.Fatalf("closed=%t status=%+v", closed, status)
		}
	}
}

func TestDanmakuCloudWaitIsBoundedAndCancelable(t *testing.T) {
	for _, cancelRequest := range []bool{false, true} {
		conf := cloudTestConfig(t)
		conf.CloudTimeout = 20 * time.Millisecond
		p := newTestPlugin(t, conf) // Deliberately leave the task queued.
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if cancelRequest {
			conf.CloudTimeout = time.Second
			p = newTestPlugin(t, conf)
			time.AfterFunc(10*time.Millisecond, cancel)
		}
		started := time.Now()
		request := rangeRequest(t, 200, biliwire.DMRequest{Index: 1, PullMode: 1}).WithContext(ctx)
		response := callMobile(t, p, request, func(*http.Request) (*http.Response, error) {
			return rangeResponse([]uint64{0, 120000, 360000}), nil
		})
		rules, _ := readRange(t, response)
		want := shortPartitionTable()
		if cancelRequest {
			want = []uint64{0, 120000, 360000}
		}
		if !reflect.DeepEqual(rules, want) || time.Since(started) >= time.Second {
			t.Fatalf("cancel=%t rules=%v elapsed=%s", cancelRequest, rules, time.Since(started))
		}
	}
}

func TestDanmakuFirstResponseWaitsForCloudHit(t *testing.T) {
	conf := cloudTestConfig(t)
	conf.CloudWriteback = false
	p := newTestPlugin(t, conf)
	p.recordMetadata("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200}, observedMetadata{Duration: 720})
	entered, release := make(chan struct{}), make(chan struct{})
	startWorker(t, p, &http.Client{Transport: cacheTransport(t, func(r *http.Request, _ cacheQuery) (*http.Response, error) {
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		return d1Response(map[string]any{"data": `{"ads":[{"start_time":70,"end_time":100}]}`}), nil
	}, nil)})
	state := p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
	await(t, entered)
	returned := make(chan *http.Response, 1)
	go func() {
		returned <- callRange(t, p, 200, biliwire.DMRequest{Index: 1, PullMode: 1}, []uint64{0, 120000, 360000})
	}()
	select {
	case response := <-returned:
		response.Body.Close()
		t.Fatal("response did not give the cloud lookup a chance to finish")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	await(t, state.done)
	select {
	case response := <-returned:
		rules, cues := readRange(t, response)
		if !reflect.DeepEqual(rules, []uint64{0, 120000, 360000}) || !reflect.DeepEqual(cues, []timeline.Cue{{At: 72000, End: 100000}}) {
			t.Fatalf("cloud hit was subdivided: rules=%v cues=%v", rules, cues)
		}
	case <-time.After(time.Second):
		t.Fatal("cloud hit did not release the first response")
	}
}

func TestDanmakuCloudMissDoesNotWaitForModel(t *testing.T) {
	conf := cloudTestConfig(t)
	conf.CloudWriteback = false
	p := newTestPlugin(t, conf)
	modelEntered, release := make(chan struct{}), make(chan struct{})
	modelClient := fixtureClient(t, func(r *http.Request) (*http.Response, error) {
		close(modelEntered)
		select {
		case <-release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		return modelResponse(`{"ads":[]}`), nil
	}, nil)
	startWorker(t, p, &http.Client{Transport: cacheTransport(t, func(*http.Request, cacheQuery) (*http.Response, error) {
		return d1Response(), nil
	}, modelClient.Transport)})
	rules, _ := readRange(t, callRange(t, p, 200, biliwire.DMRequest{Index: 1, PullMode: 1}, []uint64{0, 120000, 360000}))
	if !reflect.DeepEqual(rules, shortPartitionTable()) {
		t.Fatalf("cache miss did not subdivide the prefix: %v", rules)
	}
	await(t, modelEntered)
	close(release)
	state := p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
	await(t, state.done)
	rules, _ = readRange(t, callRange(t, p, 200, biliwire.DMRequest{Index: 2, PullMode: 1}, []uint64{360000, 480000, 720000}))
	if !reflect.DeepEqual(rules, []uint64{360000, 480000, 720000}) {
		t.Fatalf("completed recognition changed a later table: %v", rules)
	}
}
