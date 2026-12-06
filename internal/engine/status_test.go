// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/api"
	"github.com/LostAttractor/kaguya/client/plugincli"
	"github.com/LostAttractor/kaguya/pkg/clitable"
	kaguyalog "github.com/LostAttractor/kaguya/pkg/logger"
	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
)

func renderReport(state report) string {
	return renderReportWith(state, clitable.PlainTheme(0))
}

func renderTasks(tasks []taskReport) string {
	return renderTasksWith(tasks, clitable.PlainTheme(0))
}

func renderBiliAPI(s biliAPIStatus) string {
	return "Bilibili API: " + strings.Join(biliAPIParts(s), "; ")
}

func renderTaskDetails(tasks []taskReport) string {
	return renderTaskDetailsWith(tasks, clitable.PlainTheme(0))
}

func danmakuDetail(dm *danmakuStatus) []string {
	return danmakuDetailFor(taskStatus{}, dm)
}

func TestRecognitionStatusLogsAndInjection(t *testing.T) {
	logger, hook := test.NewNullLogger()
	p := newTestPlugin(t, testConfig(t))
	p.log = log.NewEntry(logger).WithField("plugin_instance", "personal")
	entered, release := make(chan struct{}), make(chan struct{})
	startWorker(t, p, fixtureClient(t, func(r *http.Request) (*http.Response, error) {
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		return jsonResponse(map[string]any{
			"usage":   map[string]any{"total_tokens": 123, "prompt_tokens_details": map[string]int{"cached_tokens": 0}},
			"choices": []any{map[string]any{"message": map[string]string{"content": `{"ads":[{"start_time":10.125,"end_time":20,"product_name":"合成耳机","ad_content":"推广降噪耳机"},{"start_time":290,"end_time":295.5,"product_name":"合成课程"}]}`}}},
		}), nil
	}, nil))
	state := p.enqueue("192.0.2.1", "SESSDATA=secret-session", biliwire.Video{Aid: 100, CID: 200})
	await(t, entered)
	snapshot := p.Report().(report)
	if snapshot.Running != 1 || snapshot.Queued != 0 || len(snapshot.Tasks) != 1 || snapshot.Tasks[0].Stage != "model" || snapshot.Tasks[0].BVID != bvidForAid(100) {
		t.Fatalf("missing live task context: %+v", snapshot)
	}
	if snapshot.ConfiguredModel != p.conf.Model || snapshot.TaskTimeoutMS != p.conf.TaskTimeout.Milliseconds() || snapshot.Tasks[0].StageStartedAt.Before(snapshot.Tasks[0].StartedAt) || snapshot.Tasks[0].StageStartedAt.IsZero() || snapshot.Tasks[0].RequestedModel != p.conf.Model {
		t.Fatalf("missing active model/timing context: %+v", snapshot)
	}
	if snapshot.Transcription.Enabled || snapshot.Tasks[0].TranscriptSource != "bilibili" || snapshot.Tasks[0].TranscriptionModel != "" {
		t.Fatalf("native subtitle status was lost or marked as ASR: %+v", snapshot)
	}
	detail, _ := json.Marshal(snapshot)
	command := Commands(plugincli.Services{Status: func(context.Context) (api.PluginStatus, error) {
		return api.PluginStatus{Plugins: []api.PluginInstanceStatus{{ID: "personal", Type: "bilijump", State: "active", Details: detail}}}, nil
	}})[0]
	var output bytes.Buffer
	command.SetOut(&output)
	if err := command.Execute(); err != nil || !strings.Contains(output.String(), bvidForAid(100)) || !strings.Contains(output.String(), "model") {
		t.Fatalf("status command: %v\n%s", err, output.String())
	}
	if strings.Contains(output.String(), "Model tokens:") || bytes.Contains(detail, []byte(`"usage"`)) {
		t.Fatalf("unfinished call fabricated token usage: %s", output.String())
	}
	if !strings.Contains(output.String(), "ASR: disabled") || !strings.Contains(output.String(), "Subtitles: bilibili") {
		t.Fatalf("native subtitle status is missing from the CLI: %s", output.String())
	}
	close(release)
	await(t, state.done)
	request := dmRequest(context.Background(), 200, 1)
	request.Header.Set("Cookie", "SESSDATA=secret-session")
	response := callMobile(t, p, request, nil)
	if !hasCue(t, response) {
		t.Fatal("successful result did not inject a cue")
	}
	snapshot = p.Report().(report)
	if snapshot.Running != 0 || snapshot.Cached != 1 || snapshot.Totals.Succeeded != 1 || snapshot.Totals.Injected != 2 || snapshot.Totals.Failed != 0 {
		t.Fatalf("wrong completed counts: %+v", snapshot)
	}
	wantSegments := []timeline.Segment{{Start: 10.125, End: 20, ProductName: "合成耳机", Summary: "推广降噪耳机"}, {Start: 290, End: 295.5, ProductName: "合成课程"}}
	if len(snapshot.Tasks) != 1 || snapshot.Tasks[0].Ads != 2 || !reflect.DeepEqual(snapshot.Tasks[0].Segments, wantSegments) {
		t.Fatalf("completed report lost ad intervals: %+v", snapshot)
	}
	if snapshot.Tasks[0].StageElapsedMS < 0 || snapshot.Tasks[0].StageElapsedMS > snapshot.Tasks[0].ElapsedMS {
		t.Fatalf("step duration exceeds total attempt duration: %+v", snapshot.Tasks[0])
	}
	detail, _ = json.Marshal(snapshot)
	var decoded report
	if err := json.Unmarshal(detail, &decoded); err != nil || !reflect.DeepEqual(decoded.Tasks[0].Segments, wantSegments) {
		t.Fatalf("JSON lost original fractional seconds or summaries: %s (%v)", detail, err)
	}
	wantUsage := &modelUsage{TotalTokens: new(int64(123)), CachedTokens: new(int64(0))}
	if !reflect.DeepEqual(decoded.Tasks[0].Usage, wantUsage) || !bytes.Contains(detail, []byte(`"cached_tokens":0`)) || bytes.Contains(detail, []byte(`"input_tokens"`)) {
		t.Fatalf("JSON confused missing usage with zero: %s", detail)
	}
	text := renderReport(decoded)
	for _, want := range []string{"Model tokens: cached=0; total=123", "Ad 00:10.125–00:20: 合成耳机 — 推广降噪耳机", "Ad 04:50–04:55.5: 合成课程"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in status:\n%s", want, text)
		}
	}
	decoded.Tasks[0].Segments[0].ProductName = ""
	if !strings.Contains(renderReport(decoded), "Ad 00:10.125–00:20: 推广降噪耳机") {
		t.Fatal("description-only status changed")
	}
	snapshot.Tasks[0].Segments[0].Start = 99
	if got := p.Report().(report).Tasks[0].Segments; !reflect.DeepEqual(got, wantSegments) {
		t.Fatalf("report shared mutable intervals with the cache: %v", got)
	}
	messages := make(map[string]bool)
	for _, entry := range hook.AllEntries() {
		messages[entry.Message] = true
		if entry.Data["plugin_instance"] != "personal" || strings.HasPrefix(entry.Message, "Bilijump:") {
			t.Fatalf("instance context must identify the plugin without a message prefix: %+v", entry)
		}
		if entry.Message == "recognition completed" && (entry.Data["ads"] != 2 || entry.Data["ranges"] != "00:10.125–00:20,04:50–04:55.5") {
			t.Fatalf("success log lost original ad times: %+v", entry.Data)
		}
		if entry.Message == "recognition completed" {
			rendered, err := kaguyalog.NewTextFormatter(true).Format(entry)
			if err != nil || !strings.HasPrefix(string(rendered), `plugin_instance=personal level=info msg=recognition completed source=`) {
				t.Fatalf("completion log lacks leading instance context: %s (%v)", rendered, err)
			}
			t.Log(strings.TrimSpace(string(rendered)))
		}
		if entry.Data["bvid"] != bvidForAid(100) || entry.Data["cid"] != uint64(200) {
			t.Fatalf("missing video context: %+v", entry.Data)
		}
		raw, _ := json.Marshal(entry.Data)
		for _, secret := range []string{"secret-session", "model-secret", "192.0.2.1", "aisubtitle.hdslb.com"} {
			if bytes.Contains(raw, []byte(secret)) || bytes.Contains(detail, []byte(secret)) {
				t.Fatalf("diagnostics leaked %s", secret)
			}
		}
	}
	for _, message := range []string{"recognition queued", "recognition started", "calling the model to identify ads", "recognition completed", "airborne cues added to danmaku"} {
		if !messages[message] {
			t.Fatalf("missing %s: %v", message, messages)
		}
	}
}

func TestReportBoundsRecentTasksAndKeepsActiveWork(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	now := time.Now()
	for i := range 30 {
		p.entries[string(rune(i))] = &entry{State: stateNoSubtitle, CID: uint64(i), FinishedAt: now.Add(time.Duration(i) * time.Second), expires: now.Add(time.Hour)}
	}
	p.entries["active"] = &entry{State: stateRunning, CID: 99, QueuedAt: now}
	p.entries["retry"] = &entry{State: stateRetryWait, CID: 100, RetryAt: now.Add(-time.Second), expires: now.Add(-time.Second)}
	got := p.Report().(report)
	if got.NoSubtitle != 30 || got.Running != 1 || got.RetryWait != 1 || len(got.Tasks) != 21 || got.Tasks[0].CID != 99 || got.Tasks[1].CID != 29 {
		t.Fatalf("bad task selection: %+v", got)
	}
}

func TestAdTimeRanges(t *testing.T) {
	for _, tc := range []struct {
		ads  []timeline.Segment
		want string
	}{
		{nil, ""},
		{[]timeline.Segment{{Start: 0, End: 83}, {Start: 105, End: 200}}, "00:00–01:23,01:45–03:20"},
		{[]timeline.Segment{{Start: 59.9996, End: 60.125}}, "01:00–01:00.125"},
		{[]timeline.Segment{{Start: 3599.5, End: 3600}, {Start: 86399, End: 86400}}, "59:59.5–1:00:00,23:59:59–24:00:00"},
	} {
		if got := strings.Join(adTimeRanges(tc.ads), ","); got != tc.want {
			t.Errorf("ranges %v = %q, want %q", tc.ads, got, tc.want)
		}
	}
}
