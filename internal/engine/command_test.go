// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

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

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/api"
	"github.com/LostAttractor/kaguya/client/plugincli"
	"github.com/LostAttractor/kaguya/pkg/clitable"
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
	services := plugincli.Services{Status: func(context.Context) (api.PluginStatus, error) {
		return api.PluginStatus{Plugins: []api.PluginInstanceStatus{{ID: "bilijump", State: "active", Details: json.RawMessage(`{}`)}}}, nil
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
	services := plugincli.Services{Status: func(context.Context) (api.PluginStatus, error) {
		return api.PluginStatus{Plugins: []api.PluginInstanceStatus{{ID: "bilijump", State: "active", Type: "bilijump", Details: details}}}, nil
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
		"\n── Details ─",
		"\n\nBV1bHtd6CESR cid=41544516634\nModel: resolved-model (requested: configured-alias)\nCloud write failed: HTTP status 503; local result retained",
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

func TestStatusColorSectionWidthAndSanitization(t *testing.T) {
	details := json.RawMessage(`{
		"configured_model":"model-a", "task_timeout_ms":60000,
		"cached":2,
		"tasks":[
			{"bvid":"BV1aa","cid":1,"state":"success","source":"model","transcript_source":"openai","transcript_cached":true,"model":"model-a","started_at":"2026-09-07T03:00:00Z","elapsed_ms":1200,"ads":1,"segments":[{"start_time":10,"end_time":20,"product_name":"\u001b[31mEvil\u001b[0m"}],"title":"\u001b[31m标题\u001b[0m测试"},
			{"bvid":"BV1bb","cid":2,"state":"retry_wait","stage":"model","transcript_source":"cloudflare","transcript_cached":true,"attempt":2,"retry_at":"2099-01-01T00:00:00Z","error":"model: \u001b[31mboom\u001b[0m","title":"普通标题"}
		]
	}`)
	services := plugincli.Services{Status: func(context.Context) (api.PluginStatus, error) {
		return api.PluginStatus{Plugins: []api.PluginInstanceStatus{{ID: "personal", State: "active", Type: "bilijump", Details: details}}}, nil
	}}

	// Plain non-TTY auto mode emits section headers, aligned (cached), and zero ANSI escapes.
	command := Commands(services)[0]
	var output bytes.Buffer
	command.SetOut(&output)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	got := output.String()
	if strings.ContainsRune(got, '\x1b') {
		t.Fatalf("non-TTY auto mode emitted ANSI escape:\n%q", got)
	}
	for _, want := range []string{"── Bilijump personal (active) ─", "── Details ─", "标题测试", "Evil", "boom"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
	// Verify (cached) aligns vertically across openai and cloudflare rows.
	var cachedCols []int
	for line := range strings.SplitSeq(got, "\n") {
		if idx := strings.Index(line, "(cached)"); idx >= 0 {
			cachedCols = append(cachedCols, text.StringWidthWithoutEscSequences(line[:idx]))
		}
	}
	if len(cachedCols) != 2 || cachedCols[0] != cachedCols[1] {
		t.Fatalf("(cached) misaligned across rows: %v\n%s", cachedCols, got)
	}

	// --color always emits ANSI escapes; invalid --color fails cleanly.
	command = Commands(services)[0]
	command.SetArgs([]string{"--color", "always"})
	output.Reset()
	command.SetOut(&output)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "\x1b[") {
		t.Fatalf("--color always emitted no ANSI styling:\n%s", output.String())
	}

	command = Commands(services)[0]
	command.SetArgs([]string{"--color", "bogus"})
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "invalid --color") {
		t.Fatalf("expected invalid --color error, got %v", err)
	}

	// --json always ends with a trailing newline.
	command = Commands(services)[0]
	command.SetArgs([]string{"--json"})
	output.Reset()
	command.SetOut(&output)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(output.String(), "\n") {
		t.Fatalf("--json missing trailing newline: %q", output.String())
	}

	// Adaptive layout fits narrow terminal width (100 cols) without overflowing,
	// even with long model names and CJK titles whose natural width exceeds 120 cols.
	var state report
	if err := json.Unmarshal(details, &state); err != nil {
		t.Fatal(err)
	}
	state.Tasks[0].Model = "provider/very-long-resolved-model-identifier"
	state.Tasks[0].Title = "这是一个非常非常长的中文视频标题用来验证终端自适应宽度裁剪与列折叠逻辑"
	narrow := renderReportWith(state, clitable.PlainTheme(100))
	for line := range strings.SplitSeq(narrow, "\n") {
		if w := text.StringWidthWithoutEscSequences(line); w > 100 {
			t.Errorf("line exceeded 100 cols (%d): %s", w, line)
		}
	}

	// Empty task list renders clean placeholder instead of orphan header.
	if empty := renderTasks(nil); empty != "Tasks: none" {
		t.Fatalf("empty tasks = %q, want %q", empty, "Tasks: none")
	}
}

func TestStatusDisabledAndMissingAdminDetails(t *testing.T) {
	for _, rawDetails := range []json.RawMessage{nil, json.RawMessage("  "), json.RawMessage("null")} {
		// Disabled instance with empty/null details renders cleanly without failing.
		disabledCmd := Commands(plugincli.Services{Status: func(context.Context) (api.PluginStatus, error) {
			return api.PluginStatus{Plugins: []api.PluginInstanceStatus{{ID: "off", Type: "bilijump", Enabled: false, State: "disabled", Details: rawDetails}}}, nil
		}})[0]
		var out bytes.Buffer
		disabledCmd.SetOut(&out)
		if err := disabledCmd.Execute(); err != nil {
			t.Fatalf("disabled details=%q failed: %v", rawDetails, err)
		}
		if !strings.Contains(out.String(), "── Bilijump off (disabled) ─") || !strings.HasSuffix(out.String(), "\ndisabled\n") {
			t.Fatalf("unexpected disabled output (details=%q):\n%s", rawDetails, out.String())
		}

		// Enabled instance with empty/null details returns administrator-access hint.
		enabledCmd := Commands(plugincli.Services{Status: func(context.Context) (api.PluginStatus, error) {
			return api.PluginStatus{Plugins: []api.PluginInstanceStatus{{ID: "on", Type: "bilijump", Enabled: true, State: "active", Details: rawDetails}}}, nil
		}})[0]
		enabledCmd.SetOut(io.Discard)
		enabledCmd.SetErr(io.Discard)
		if err := enabledCmd.Execute(); err == nil || !strings.Contains(err.Error(), "administrator access") {
			t.Fatalf("enabled details=%q error = %v, want administrator access hint", rawDetails, err)
		}
	}

	// bilijump status does not register -v/--verbose and handles nil Status cleanly.
	offlineCmd := Commands(plugincli.Services{})[0]
	if offlineCmd.Flags().Lookup("verbose") != nil || offlineCmd.Flags().ShorthandLookup("v") != nil {
		t.Fatal("bilijump status should not register -v/--verbose")
	}
	offlineCmd.SetOut(io.Discard)
	offlineCmd.SetErr(io.Discard)
	if err := offlineCmd.Execute(); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("offline bilijump status err = %v, want unavailable error", err)
	}
}
