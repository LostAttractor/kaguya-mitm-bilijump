// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/api"
	"github.com/LostAttractor/kaguya/client/plugincli"
)

func TestTaskDetailsKeepDiagnosticsWithSharedAdvice(t *testing.T) {
	failed := taskStatus{
		BVID: "BV1example", CID: 200, State: stateRetryWait, Stage: "transcription", Reason: "timeout",
		Error: "transcription: context deadline exceeded", RetryAt: time.Now().Add(time.Minute),
		TranscriptSource: "cloudflare", TranscriptionModel: "@cf/openai/whisper-large-v3-turbo",
	}
	tasks := []taskReport{{
		taskStatus: failed,
		Contexts: []taskContext{
			{taskStatus: failed},
			{taskStatus: failed},
			{
				BVID: "BV1example", CID: 200, State: stateSuccess, Source: "cloud", Model: "cloud-model",
				SkipMode: skipUnknownDuration, MetadataError: "HTTP status 412",
				Danmaku: &danmakuStatus{
					ReturnedSegments: []uint64{1}, ContiguousThrough: 360, FurthestThrough: 720, ClosedSegments: []uint64{2}, CoverageIncomplete: true,
					Ads: []skipAdvice{{Ad: timeline.Segment{Start: 300, End: 420}, State: "continuation_returned", CueAt: 360}},
				},
			},
		},
	}}
	output := renderTaskDetails(tasks)
	for _, once := range []string{
		"[context 1/3]", "[context 2/3]", "[context 3/3]",
		taskRecoveryHint(failed), "No automatic retry is scheduled.",
		"client playback/cache and jump execution unconfirmed",
		"Model: cloud-model (from shared cache; no model call)",
		"Playback: duration unknown; manual skipping",
		"Danmaku: returned=1; contiguous=06:00; furthest=12:00; closed=2",
		"Coverage: observation limit exceeded",
		"Ad 05:00–07:00: best-effort cue returned at 06:00; earlier ad portion has no observed cue",
		"Duration unavailable: HTTP status 412; ads retained; manual skipping until App duration arrives",
	} {
		if count := strings.Count(output, once); count != 1 {
			t.Errorf("expected %q once, got %d:\n%s", once, count, output)
		}
	}
	for _, perFailure := range []string{
		"Action: [1]", "Subtitles: cloudflare / @cf/openai/whisper-large-v3-turbo",
		"Failed while transcribing audio: context deadline exceeded", "Next: new request after",
	} {
		if count := strings.Count(output, perFailure); count != 2 {
			t.Errorf("lost per-context %q: count=%d\n%s", perFailure, count, output)
		}
	}
	if !strings.Contains(output, "Actions:\n[1] "+taskRecoveryHint(failed)) {
		t.Fatal("shared advice reference does not resolve")
	}
	t.Log("\n" + output)
}

func TestStatusAdsOutsideRepresentativeRow(t *testing.T) {
	first := taskContext{State: statePartial, Segments: []timeline.Segment{{Start: 1, End: 2}}}
	second := taskContext{State: stateSuccess, Segments: []timeline.Segment{
		{Start: 10.125, End: 20.25}, {Start: 30, End: 40, Summary: "sponsor"},
	}}
	third := taskContext{State: stateSuccess, Segments: []timeline.Segment{{Start: 50, End: 60}}}
	third.Danmaku = &danmakuStatus{Ads: []skipAdvice{{Ad: third.Segments[0], State: "cue_returned", CueAt: 52}}}
	got := renderReport(report{Tasks: []taskReport{{
		State: first.State, Segments: first.Segments, Contexts: []taskContext{first, second, third},
	}}})
	if !strings.Contains(got, "[context 2/3]: success (-)\nAd 00:10.125–00:20.25\nAd 00:30–00:40: sponsor") {
		t.Fatalf("missing ad details in their context:\n%s", got)
	}
	for _, interval := range []string{"00:01–00:02", "00:10.125–00:20.25", "00:30–00:40", "00:50–01:00"} {
		if strings.Count(got, interval) != 1 {
			t.Errorf("expected %s exactly once:\n%s", interval, got)
		}
	}
}

func TestStatusReturnedDanmakuRanges(t *testing.T) {
	for _, tc := range []struct {
		name string
		dm   danmakuStatus
		want string
	}{
		{"partial", danmakuStatus{ChapterOnly: true, ReturnedRanges: []timeline.Window{{Start: 60000, End: 75000}}, FurthestThrough: 75},
			"Danmaku (chapter client): returned=01:00–01:15; contiguous=00:00; furthest=01:15"},
		{"whole", danmakuStatus{ReturnedRanges: []timeline.Window{{End: 720000}}, ReturnedSegments: []uint64{1, 2}, ContiguousThrough: 720},
			"Danmaku: returned=1–2; contiguous=12:00"},
		{"mixed", danmakuStatus{ReturnedRanges: []timeline.Window{{End: 360000}, {Start: 400000, End: 410000}}, ReturnedSegments: []uint64{1}, ContiguousThrough: 360, FurthestThrough: 410},
			"Danmaku: returned=00:00–06:00, 06:40–06:50; contiguous=06:00; furthest=06:50"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := danmakuDetail(&tc.dm); len(got) == 0 || got[0] != tc.want {
				t.Errorf("got %q, want first line %q", got, tc.want)
			}
		})
	}
}

func TestReportGroupsConflictingVideoContexts(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	now := time.Now().Add(-time.Minute)
	v := biliwire.Video{BVID: "BV13h8H64EGG", CID: 41073378100}
	title := "用MC音效演奏《卫戍协议：盟约》小曲【MC音乐】"
	p.entries[p.taskKey("192.0.2.1", "SESSDATA=private-session", v)] = &entry{
		BVID: v.BVID, CID: v.CID, State: stateNoSubtitle, Title: title,
		QueuedAt: now, StartedAt: now, FinishedAt: now.Add(1400 * time.Millisecond),
		Stage: "subtitle_metadata", Error: "subtitle discovery", expires: time.Now().Add(time.Hour),
	}
	p.entries[p.taskKey("2001:db8::1", "", v)] = &entry{
		BVID: v.BVID, CID: v.CID, State: stateRetryWait,
		QueuedAt: now.Add(time.Second), StartedAt: now.Add(time.Second), FinishedAt: now.Add(3500 * time.Millisecond),
		RetryAt: now.Add(10 * time.Second), Stage: "video_metadata", Error: "video_metadata: HTTP status 412", expires: now,
	}
	snapshot := p.Report().(report)
	if snapshot.NoSubtitle != 1 || snapshot.RetryWait != 1 || len(snapshot.Tasks) != 1 {
		t.Fatalf("task counters or video grouping lost: %+v", snapshot)
	}
	row := snapshot.Tasks[0]
	if row.State != stateRetryWait || row.ElapsedMS != 2500 || row.Title != title || len(row.Contexts) != 2 {
		t.Fatalf("wrong representative: %+v", row)
	}
	if row.Contexts[0].Title != "" || row.Contexts[1].State != stateNoSubtitle || row.Contexts[1].ElapsedMS != 1400 {
		t.Fatalf("contexts mixed between attempts: %+v", row.Contexts)
	}
	if table := renderTasks(snapshot.Tasks); strings.Count(table, v.BVID) != 1 || !strings.Contains(table, "CONTEXTS") || !strings.Contains(table, "awaiting request") {
		t.Fatalf("duplicate or unexplained table row:\n%s", table)
	}
	detail, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"192.0.2.1", "2001:db8::1", "private-session", "SESSDATA"} {
		if bytes.Contains(detail, []byte(secret)) {
			t.Fatalf("context diagnostics leaked %s", secret)
		}
	}
	services := plugincli.Services{Status: func(context.Context) (api.PluginStatus, error) {
		return api.PluginStatus{Plugins: []api.PluginInstanceStatus{{ID: "bilijump", Type: "bilijump", State: "active", Details: detail}}}, nil
	}}
	command := Commands(services)[0]
	var output bytes.Buffer
	command.SetOut(&output)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"BV13h8H64EGG cid=41073378100 [context 1/2]: awaiting request (2.5s)\nModel: not called\nFailed while fetching video info: HTTP status 412",
		"BV13h8H64EGG cid=41073378100 [context 2/2]: no_subtitle (1.4s)",
	} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("missing %q:\n%s", want, output.String())
		}
	}
	if strings.Contains(output.String(), "subtitle discovery") {
		t.Fatal("normal no-subtitle outcome became an error")
	}
	t.Log("\n" + output.String())

	command = Commands(services)[0]
	command.SetArgs([]string{"--json"})
	output.Reset()
	command.SetOut(&output)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var pluginStatus api.PluginStatus
	if err := json.Unmarshal(output.Bytes(), &pluginStatus); err != nil {
		t.Fatal(err)
	}
	var decoded report
	if err := json.Unmarshal(pluginStatus.Plugins[0].Details, &decoded); err != nil || len(decoded.Tasks) != 1 || len(decoded.Tasks[0].Contexts) != 2 || decoded.Tasks[0].Contexts[1].Title != title {
		t.Fatalf("JSON lost grouped context details: %v\n%s", err, output.String())
	}
}

func TestReportContextSelectionPreservesActiveWorkAndErrors(t *testing.T) {
	for _, tc := range []struct {
		first, second, want string
	}{
		{stateRunning, stateSuccess, stateRunning},
		{stateRunning, stateQueued, stateRunning},
		{stateQueued, stateSuccess, stateQueued},
		{stateNoSubtitle, stateRetryWait, stateRetryWait},
		{stateRetryWait, stateSuccess, stateSuccess},
		{stateSuccess, stateFailed, stateFailed},
		{stateRunning, stateRunning, stateRunning},
	} {
		t.Run(tc.first+"-"+tc.second, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			now := time.Now().Add(-time.Minute)
			for i, state := range []string{tc.first, tc.second} {
				e := &entry{AID: 100, CID: 200, State: state,
					QueuedAt: now.Add(time.Duration(i) * time.Second), StartedAt: now.Add(time.Duration(i) * time.Second),
					Stage: "model", Model: fmt.Sprintf("model-%d", i), Source: "model", expires: time.Now().Add(time.Hour)}
				if e.finished() {
					// The older attempt finishes later; its result must not
					// replace the more recently started completed attempt.
					e.FinishedAt = now.Add(time.Duration(10-i) * time.Second)
				}
				if state == stateRetryWait || state == stateFailed {
					e.Error = "model: HTTP status 503"
				}
				p.entries[fmt.Sprint(i)] = e
			}
			snapshot := p.Report().(report)
			if len(snapshot.Tasks) != 1 || snapshot.Tasks[0].State != tc.want || len(snapshot.Tasks[0].Contexts) != 2 {
				t.Fatalf("wrong selected attempt: %+v", snapshot)
			}
			row := snapshot.Tasks[0]
			if tc.first == tc.second && row.Model != "model-1" {
				t.Fatal("latest active attempt was not selected")
			}
			if tc.first == stateRetryWait && (!strings.Contains(renderTaskDetails(snapshot.Tasks), "[context 2/2]") || row.Error != "" || row.Model != "model-1") {
				t.Fatalf("other context's error hidden or assigned to successful task: %+v", row)
			}
			if got := strings.Count(renderTaskDetails(snapshot.Tasks), "Now:"); got != snapshot.Running {
				t.Fatalf("active context hidden: details=%d running=%d", got, snapshot.Running)
			}
		})
	}
}

func TestReportGroupsBeforeRecentLimitAndKeepsDistinctPages(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	now := time.Now()
	for cid := 1; cid <= 30; cid++ {
		for context := range 3 {
			p.entries[fmt.Sprintf("%d/%d", cid, context)] = &entry{
				AID: 100, CID: uint64(cid), State: stateSuccess, FinishedAt: now.Add(time.Duration(cid) * time.Second),
				expires: now.Add(time.Hour), ads: []timeline.Segment{{Start: 10.125, End: 20.25}},
			}
		}
	}
	p.entries["active"] = &entry{BVID: bvidForAid(100), CID: 1, State: stateRunning, QueuedAt: now}
	snapshot := p.Report().(report)
	if snapshot.Cached != 90 || snapshot.Running != 1 || len(snapshot.Tasks) != 21 || snapshot.Tasks[0].CID != 1 || len(snapshot.Tasks[0].Contexts) != 4 || snapshot.Tasks[1].CID != 30 {
		t.Fatalf("limit applied before grouping or active video dropped: %+v", snapshot)
	}
	seen := make(map[uint64]bool)
	for _, task := range snapshot.Tasks {
		if seen[task.CID] || task.BVID != bvidForAid(100) {
			t.Fatalf("duplicate or missing identity: %+v", task)
		}
		seen[task.CID] = true
	}
	// Neither the representative nor a nested context may mutate the cache
	// or another portion of the same report through shared interval slices.
	snapshot.Tasks[1].Contexts[0].Segments[0].Start = 99
	if snapshot.Tasks[1].Segments[0].Start != 10.125 {
		t.Fatal("representative shares mutable segments with its context")
	}
	snapshot.Tasks[1].Segments[0].End = 99
	snapshot.Tasks[1].Contexts[1].Segments[0].End = 99
	if got := p.Report().(report).Tasks[1]; got.Segments[0] != (timeline.Segment{Start: 10.125, End: 20.25}) || got.Contexts[1].Segments[0] != (timeline.Segment{Start: 10.125, End: 20.25}) {
		t.Fatal("report mutated cached results")
	}
}

func TestReportKeepsDeliveryCategoriesAcrossContexts(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	now := time.Now()
	for i := range 2 {
		state := &entry{AID: 100, CID: 200, Title: fmt.Sprint(i), State: stateSuccess, Source: "cache", Duration: 720,
			ads: []timeline.Segment{{Start: 300, End: 420}}, expires: now.Add(time.Hour)}
		p.entries[fmt.Sprint(i)] = state
		legacy := state.beginDelivery(now.Add(-2*time.Minute), clientAirborne)
		legacy.ranges, legacy.closed[1] = []timeline.Window{timeline.SegmentWindow(1)}, true
		modern := state.beginDelivery(now.Add(-time.Minute), clientChapters)
		modern.ranges, modern.closed[2] = []timeline.Window{timeline.SegmentWindow(2)}, true
		modern.chaptersReturnedAt = now.Add(time.Duration(i-1) * time.Second)
	}
	status := p.Report().(report)
	if status.Cached != 2 || len(status.Tasks) != 1 || len(status.Tasks[0].Contexts) != 2 || status.Tasks[0].Title != "1" || status.Totals.Injected != 0 {
		t.Fatalf("delivery activity changed grouping/accounting or was not sorted: %+v", status)
	}
	task := status.Tasks[0]
	if task.SkipMode != skipAutomatic || task.Danmaku == nil || task.Chapters == nil || task.Danmaku.ChapterOnly || !task.Chapters.ChapterOnly || len(task.Danmaku.Ads) != 1 || len(task.Chapters.Ads) != 0 {
		t.Fatalf("delivery state contaminated result policy: %+v", task)
	}
	encoded, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	var decoded report
	if err := json.Unmarshal(encoded, &decoded); err != nil || decoded.Tasks[0].Danmaku == nil || decoded.Tasks[0].Chapters == nil || decoded.Tasks[0].Contexts[1].Chapters == nil {
		t.Fatalf("JSON lost a delivery category: %v %s", err, encoded)
	}
	text := renderTaskDetails(decoded.Tasks)
	if strings.Count(text, "Delivery: manual chapters only") != 2 || strings.Count(text, "Danmaku (chapter client): returned=2") != 2 || strings.Count(text, "Danmaku: returned=1") != 2 {
		t.Fatalf("grouped text lost independent delivery categories: %s", text)
	}
	task.Contexts[0].Chapters.ReturnedRanges[0].End = 1
	task.Contexts[0].Chapters.ClosedSegments[0] = 99
	task.Contexts[0].Danmaku.Ads[0].State = "mutated"
	if task.Chapters.ReturnedRanges[0].End != 720000 || task.Chapters.ClosedSegments[0] != 2 || task.Danmaku.Ads[0].State == "mutated" {
		t.Fatal("representative shares delivery slices with its context")
	}
	task.Chapters.ReturnedRanges[0].End = 2
	if fresh := p.Report().(report).Tasks[0]; fresh.Chapters.ReturnedRanges[0].End != 720000 || fresh.Contexts[0].Chapters.ClosedSegments[0] != 2 || fresh.Contexts[0].Danmaku.Ads[0].State == "mutated" {
		t.Fatal("report mutations reached live delivery state")
	}
}

func TestReportContextTiesAndUnknownIdentity(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	now := time.Now()
	for key, model := range map[string]string{"a": "first", "b": "second"} {
		p.entries[key] = &entry{AID: 100, CID: 200, Model: model, State: stateSuccess, FinishedAt: now, expires: now.Add(time.Hour)}
	}
	first, _ := json.Marshal(p.Report())
	for range 50 {
		next, _ := json.Marshal(p.Report())
		if !bytes.Equal(first, next) {
			t.Fatal("map iteration changed the representative or context ordering")
		}
	}
	for _, key := range []string{"unknown-a", "unknown-b"} {
		p.entries[key] = &entry{CID: 200, State: stateSuccess, FinishedAt: now, expires: now.Add(time.Hour)}
	}
	if got := p.Report().(report); len(got.Tasks) != 3 {
		t.Fatalf("unknown videos merged solely by CID: %+v", got)
	}
}
