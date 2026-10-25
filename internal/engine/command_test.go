// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"example.com/dae-mitm-bilijump/internal/timeline"
	"github.com/daeuniverse/dae/api"
	"github.com/daeuniverse/dae/component/plugin"
	"github.com/jedib0t/go-pretty/v6/text"
)

type failFirstWrite struct{ writes int }

func (w *failFirstWrite) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == 1 {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func TestStatusPropagatesOutputFailure(t *testing.T) {
	services := plugin.CommandServices{Status: func(context.Context) (api.PluginStatus, error) {
		return api.PluginStatus{Plugins: []plugin.InstanceStatus{{ID: "bilijump", State: "active", Details: json.RawMessage(`{}`)}}}, nil
	}}
	for _, args := range [][]string{{}, {"--json"}} {
		command := Commands(services)[0]
		output := &failFirstWrite{}
		command.SetArgs(args)
		command.SetOut(output)
		command.SetErr(io.Discard)
		if err := command.Execute(); !errors.Is(err, io.ErrClosedPipe) || output.writes != 1 {
			t.Fatalf("args=%v: err=%v writes=%d", args, err, output.writes)
		}
	}
}

func TestStatusAdIntervalsAndTableLayout(t *testing.T) {
	details := json.RawMessage(`{
		"configured_model":"configured-alias", "task_timeout_ms":120000,
		"running":1, "cached":3, "retry_wait":2, "no_subtitle":1,
		"totals":{"started":7,"succeeded":3,"failed":2,"no_subtitle":1,"injected":1},
		"tasks": [
			{"bvid":"BV1bHtd6CESR","cid":41544516634,"state":"success","source":"model","model":"resolved-model","requested_model":"configured-alias","cloud_error":"HTTP status 503","started_at":"2026-09-07T03:00:00Z","elapsed_ms":23100,"ads":2,"segments":[{"start_time":83,"end_time":105},{"start_time":310.125,"end_time":330.5}],"title":"天 雷 滚 滚 纽 约 城【神奇组织53】"},
			{"bvid":"BV1hpAEzcEfZ","cid":36833724187,"state":"success","source":"cloud","model":"cached-model","started_at":"2026-09-07T03:00:00Z","elapsed_ms":12800,"ads":0,"title":"为什么每场战争的网传牺牲名单上，都有这三个游戏策划的名字？"},
			{"bvid":"BV1ni8s6SEkv","cid":41178828342,"state":"no_subtitle","reason":"no_subtitle","error":"Bilibili returned no subtitle tracks with subtitle access confirmed","title":"游戏梗知识：新闻三要素！出事必死的三人组"},
			{"bvid":"BV1Akbw6WECj","cid":41651735379,"state":"retry_wait","stage":"video_metadata","reason":"request_rejected","error":"video_metadata: HTTP status 412","retry_at":"FUTURE","attempt":2},
			{"bvid":"BV1SEt269EZC","cid":41609922715,"state":"running","stage":"model","source":"model","model":"configured-alias","requested_model":"configured-alias","started_at":"2026-09-07T03:00:00Z","stage_started_at":"2026-09-07T03:00:05.5Z","elapsed_ms":35500,"stage_elapsed_ms":30000},
			{"bvid":"BV1WKbP6dEuA","cid":41660319245,"state":"retry_wait","stage":"video_metadata","reason":"request_error","error":"video_metadata: HTTP request failed","retry_at":"2000-01-01T00:00:00Z"}
		]
	}`)
	details = json.RawMessage(strings.ReplaceAll(string(details), "FUTURE", time.Now().Add(time.Minute).Format(time.RFC3339)))
	services := plugin.CommandServices{Status: func(context.Context) (api.PluginStatus, error) {
		return api.PluginStatus{Plugins: []plugin.InstanceStatus{{ID: "bilijump", State: "active", Type: "bilijump", Details: details}}}, nil
	}}
	command := Commands(services)[0]
	var output bytes.Buffer
	command.SetOut(&output)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	got := output.String()
	for _, want := range []string{
		"01:23–01:45", "05:10.125–05:30.5", "23.1s", "none", "HTTP status 412", "retry cooldown (#2)", "awaiting request", "calling model", "…",
		"Task: timeout=2m0s per subtitle preparation/audio segment/model request (excludes queue time)\nRecognition: configured model=configured-alias\n",
		"partial=0 awaiting_danmaku=0", "failed_attempts=2", "MODEL", "success/cloud", "cached-model",
		"\nCloud: disabled (local recognition only)\n",
		"\n\nBV1SEt269EZC cid=41609922715\nNow: calling the model to identify ads; step=30.0s; total=35.5s\nModel: configured-alias",
		"\n\nDetails:\n\nBV1bHtd6CESR cid=41544516634\nModel: resolved-model (requested: configured-alias)\nCloud write failed: HTTP status 503; local result retained",
		"\n\nBV1Akbw6WECj cid=41651735379\nModel: not called\nFailed while fetching video info: HTTP status 412",
		"Action: Check Bilibili API access", "Next: new request after", "remaining:",
		"\n\nBV1WKbP6dEuA cid=41660319245\nModel: not called\nFailed while fetching video info: HTTP request failed",
		"Next: cooldown ended; awaiting a new matching request",
		"Retries require a new matching request. No automatic retry is scheduled.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"\t", "subtitle discovery", "video_metadata", "TITLE / REASON", "ATTEMPT", "AID", `"天`, "\n  BV"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("unexpected %q:\n%s", unwanted, got)
		}
	}
	var titleColumn, adsColumn int
	for line := range strings.SplitSeq(got, "\n") {
		if strings.TrimSpace(line) == "model" || strings.HasPrefix(line, "BV1SEt269EZC") && !strings.Contains(line, "cid=") && !strings.Contains(line, "calling model") {
			t.Errorf("model stage detached from its video: %s", line)
		}
		if strings.HasPrefix(line, "BV ") {
			beforeTitle, _, _ := strings.CutLast(line, "TITLE")
			titleColumn = text.RuneWidthWithoutEscSequences(beforeTitle)
			adsColumn = text.RuneWidthWithoutEscSequences(line[:strings.Index(line, "ADS")])
			continue
		}
		for _, title := range []string{"天 雷", "为什么", "游戏梗"} {
			if at := strings.Index(line, title); at >= 0 {
				if width := text.RuneWidthWithoutEscSequences(line[:at]); width != titleColumn || titleColumn == 0 {
					t.Errorf("title at column %d, want %d: %s", width, titleColumn, line)
				}
				if width := text.RuneWidthWithoutEscSequences(line[at:]); width > 48 {
					t.Errorf("long title exceeded display width: %s", line)
				}
			}
		}
		if before, _, found := strings.Cut(line, "05:10.125"); found && text.RuneWidthWithoutEscSequences(before) != adsColumn {
			t.Errorf("second interval misaligned: %s", line)
		}
	}
	t.Log("\n" + got)

	command = Commands(services)[0]
	command.SetArgs([]string{"--json"})
	output.Reset()
	command.SetOut(&output)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var pluginStatus api.PluginStatus
	if err := json.Unmarshal(output.Bytes(), &pluginStatus); err != nil || len(pluginStatus.Plugins) != 1 {
		t.Fatalf("JSON status: %v, %s", err, output.String())
	}
	var state report
	if err := json.Unmarshal(pluginStatus.Plugins[0].Details, &state); err != nil {
		t.Fatal(err)
	}
	if state.Tasks[0].Segments[1] != (timeline.Segment{Start: 310.125, End: 330.5}) || !strings.Contains(state.Tasks[2].Error, "no subtitle tracks") || !strings.HasSuffix(state.Tasks[1].Title, "名字？") {
		t.Fatalf("JSON must retain intervals, full titles and skipped diagnostics: %+v", state.Tasks)
	}
}
