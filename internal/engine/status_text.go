// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/session"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/pkg/clitable"
	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/jedib0t/go-pretty/v6/text"
)

func capThemeWidth(theme clitable.Theme) clitable.Theme {
	if theme.Width > 120 {
		theme.Width = 120
	}
	return theme
}

func renderReport(state report) string {
	return renderReportWith(state, clitable.PlainTheme(0))
}

func renderReportWith(state report, theme clitable.Theme) string {
	capped := capThemeWidth(theme)
	var out strings.Builder
	writeKV := func(label, body string) {
		fmt.Fprintf(&out, "%s %s\n", theme.Dim(label), body)
	}
	writeWrappedParts := func(label string, parts []string, sep string) {
		prefix := theme.Dim(label) + " "
		cont := strings.Repeat(" ", text.StringWidthWithoutEscSequences(label)+1)
		for _, line := range capped.WrapParts(prefix, cont, parts, sep, nil) {
			fmt.Fprintln(&out, line)
		}
	}

	if state.TaskTimeoutMS > 0 {
		writeKV("Task:", fmt.Sprintf("timeout=%s per subtitle preparation/audio segment/model request (excludes queue time)", time.Duration(state.TaskTimeoutMS)*time.Millisecond))
	}
	if state.TaskTimeoutMS > 0 || state.ConfiguredModel != "" {
		model := safeTitle(state.ConfiguredModel)
		if model == "" {
			model = "not configured (cloud cache only)"
		}
		writeKV("Recognition:", "configured model="+model)
	}
	if state.Transcription.Enabled {
		writeKV("ASR:", fmt.Sprintf("provider=%s; model=%s (on-demand audio segments; requires ffmpeg)", safeTitle(state.Transcription.Provider), safeTitle(state.Transcription.Model)))
	} else {
		writeKV("ASR:", "disabled")
	}
	if state.DanmakuWindowMS > 0 {
		writeKV("Danmaku window:", fmt.Sprintf("window=%s; prefix=%s; pending only; original boundaries kept", time.Duration(state.DanmakuWindowMS)*time.Millisecond, time.Duration(state.DanmakuPrefixMS)*time.Millisecond))
	}
	writeWrappedParts("Current:", []string{
		fmt.Sprintf("queued=%d", state.Queued),
		fmt.Sprintf("running=%d", state.Running),
		fmt.Sprintf("cached=%d", state.Cached),
		fmt.Sprintf("skipped=%d", state.Skipped),
		fmt.Sprintf("retry_wait=%d", state.RetryWait),
		fmt.Sprintf("failed=%d", state.Failed),
		fmt.Sprintf("no_subtitle=%d", state.NoSubtitle),
		fmt.Sprintf("missing_cookie=%d", state.MissingCookie),
		fmt.Sprintf("invalid_cookie=%d", state.InvalidCookie),
		fmt.Sprintf("partial=%d", state.Partial),
		fmt.Sprintf("awaiting_danmaku=%d", state.Observed),
	}, " ")
	writeWrappedParts("Since activation:", []string{
		fmt.Sprintf("started=%d", state.Totals.Started),
		fmt.Sprintf("succeeded=%d", state.Totals.Succeeded),
		fmt.Sprintf("skipped=%d", state.Totals.Skipped),
		fmt.Sprintf("failed_attempts=%d", state.Totals.Failed),
		fmt.Sprintf("retries=%d", state.Totals.Retries),
		fmt.Sprintf("no_subtitle=%d", state.Totals.NoSubtitle),
		fmt.Sprintf("missing_cookie=%d", state.Totals.MissingCookie),
		fmt.Sprintf("invalid_cookie=%d", state.Totals.InvalidCookie),
		fmt.Sprintf("cues_added=%d", state.Totals.Injected),
		fmt.Sprintf("partial=%d", state.Totals.Partial),
	}, " ")
	if state.CloudCache.Enabled {
		c := state.CloudCache
		writeWrappedParts("Cloud:", []string{
			fmt.Sprintf("hit=%d", c.Hits),
			fmt.Sprintf("miss=%d", c.Misses),
			fmt.Sprintf("read_fail=%d", c.ReadFailed),
			fmt.Sprintf("pending=%d", c.Pending),
			fmt.Sprintf("saved=%d", c.Written),
			fmt.Sprintf("write_fail=%d", c.WriteFailed),
			fmt.Sprintf("writeback=%t", c.Writeback),
		}, " ")
	} else {
		writeKV("Cloud:", "disabled (local recognition only)")
	}
	writeWrappedParts("Bilibili API:", biliAPIParts(state.BilibiliAPI), "; ")
	writeWrappedParts("Cookies:", cookieParts(state.Cookies), "; ")
	fmt.Fprintf(&out, "\n%s\n", renderTasksWith(state.Tasks, capped))
	if details := renderTaskDetailsWith(state.Tasks, capped); details != "" {
		fmt.Fprintf(&out, "\n%s\n\n%s\n", theme.Section("Details"), details)
	}
	return out.String()
}

func renderTasks(tasks []taskReport) string {
	return renderTasksWith(tasks, clitable.PlainTheme(0))
}

func renderTasksWith(tasks []taskReport, theme clitable.Theme) string {
	if len(tasks) == 0 {
		return theme.Dim("Tasks: none")
	}
	multiple := false
	for _, task := range tasks {
		multiple = multiple || len(task.Contexts) > 1
	}

	cols := []clitable.Column{
		{Header: "BV", Align: text.AlignLeft},
		{Header: "CID", Align: text.AlignLeft, DropGroup: 2},
	}
	if multiple {
		cols = append(cols, clitable.Column{Header: "CONTEXTS", Align: text.AlignRight})
	}
	cols = append(cols,
		clitable.Column{Header: "STATE", Align: text.AlignLeft},
		clitable.Column{Header: "ELAPSED", Align: text.AlignRight, DropGroup: 3},
		clitable.Column{Header: "SUBTITLES", Align: text.AlignLeft, DropGroup: 1},
		clitable.Column{Header: "MODEL", Align: text.AlignLeft, MinWidth: 12, HardMinWidth: 8, MaxWidth: 32},
		clitable.Column{Header: "ADS", Align: text.AlignLeft},
		clitable.Column{Header: "TITLE", Align: text.AlignLeft, MinWidth: 16, HardMinWidth: 12, MaxWidth: 48},
	)

	now := time.Now()
	rows := make([]table.Row, 0, len(tasks))
	for _, task := range tasks {
		stateCell := taskStateCell(task.taskStatus, now, theme)
		var ads any = theme.Dim("-")
		if task.State == stateSuccess || task.State == statePartial || len(task.Segments) > 0 {
			ads = theme.Dim("none")
			if task.State == statePartial {
				ads = theme.Dim("none in target")
			}
			if len(task.Segments) > 0 {
				// One interval per line keeps additional ads from widening the table.
				ranges := adTimeRanges(task.Segments)
				if theme.Color {
					for i, r := range ranges {
						ranges[i] = theme.Warn(r)
					}
				}
				ads = strings.Join(ranges, "\n")
			}
		}
		elapsed := taskElapsed(task.taskStatus)
		if elapsed == "-" {
			elapsed = theme.Dim(elapsed)
		}
		model := theme.Dim("-")
		if task.Model != "" {
			model = safeTitle(task.Model)
		}
		title := safeTitle(task.Title)
		if title == "" {
			title = theme.Dim("-")
		}
		row := table.Row{safeTitle(task.BVID), task.CID}
		if multiple {
			row = append(row, max(1, len(task.Contexts)))
		}
		row = append(row, stateCell, elapsed, transcriptTableCell(task.taskStatus, theme), model, ads, title)
		rows = append(rows, row)
	}

	rendered := capThemeWidth(theme).AdaptiveTable(cols, rows)
	if multiple {
		return theme.Dim("Rows: BV/CID (running > queued > latest); CONTEXTS: client/Cookie tasks, counted by Current.") + "\n\n" + rendered
	}
	return rendered
}

func stateStyleFunc(task taskStatus, theme clitable.Theme) func(string) string {
	switch task.State {
	case stateSuccess:
		return theme.OK
	case stateRunning, stateQueued:
		return theme.Accent
	case stateFailed:
		return theme.Error
	case statePartial, stateRetryWait, stateMissingCookie, stateInvalidCookie:
		return theme.Warn
	case stateNoSubtitle, stateSkipped, stateObserved:
		return theme.Dim
	default:
		return nil
	}
}

func taskStateCell(task taskStatus, now time.Time, theme clitable.Theme) any {
	primary := taskStatePrimary(task, now)
	style := stateStyleFunc(task, theme)
	if task.Attempt > 1 {
		cell := clitable.WithParen(primary, fmt.Sprintf("#%d", task.Attempt))
		if style != nil {
			cell = cell.Decorate(style)
		}
		return cell
	}
	if style != nil {
		return style(primary)
	}
	return primary
}

func taskStateLabel(task taskStatus, now time.Time) string {
	state := taskStatePrimary(task, now)
	if task.Attempt > 1 {
		state += fmt.Sprintf(" (#%d)", task.Attempt)
	}
	return state
}

func taskStatePrimary(task taskStatus, now time.Time) string {
	state := task.State
	if task.State == stateSkipped && task.Reason == "short_video" {
		state += "/short_video"
	}
	if task.State == stateSuccess && task.Source == "cloud" {
		state += "/cloud"
	}
	if task.State == stateRunning {
		switch task.Stage {
		case "cloud_cache":
			state = "checking cloud cache"
		case "playback_metadata":
			state = "using playback info"
		case "video_metadata":
			state = "fetching video info"
		case "subtitle_metadata":
			state = "checking subtitles"
		case "subtitle_download":
			state = "downloading subtitles"
		case "audio_metadata":
			state = "fetching audio info"
		case "audio_download":
			state = "fetching and slicing audio"
		case "transcription":
			state = "transcribing audio"
		case "transcript_cache":
			state = "using cached transcript"
		case "model":
			state = "calling model"
		}
	}
	if task.State == stateRetryWait {
		switch {
		case task.RetryAt.After(now):
			state = "retry cooldown"
		default:
			state = "awaiting request"
		}
	}
	return state
}

func taskElapsed(task taskStatus) string {
	if task.State == stateQueued || task.StartedAt.IsZero() {
		return "-"
	}
	return fmt.Sprintf("%.1fs", float64(task.ElapsedMS)/1000)
}

// Expand grouped videos for diagnostics so another client's active work or
// failure remains visible even when it is not the representative table row.
type taskView struct {
	taskReport
	identity      string
	contextNumber int // Zero for ungrouped tasks; context 1 owns the table row.
}

func taskViews(tasks []taskReport) []taskView {
	var views []taskView
	for _, task := range tasks {
		identity := taskIdentity(task)
		if len(task.Contexts) < 2 {
			views = append(views, taskView{taskReport: task, identity: identity})
			continue
		}
		for i, context := range task.Contexts {
			views = append(views, taskView{
				taskReport:    taskReport{taskStatus: context.taskStatus, Segments: context.Segments, Danmaku: context.Danmaku, Chapters: context.Chapters},
				identity:      fmt.Sprintf("%s [context %d/%d]", identity, i+1, len(task.Contexts)),
				contextNumber: i + 1,
			})
		}
	}
	return views
}

func taskIdentity(task taskReport) string {
	if task.BVID != "" {
		return fmt.Sprintf("%s cid=%d", task.BVID, task.CID)
	}
	return fmt.Sprintf("aid=%d cid=%d", task.AID, task.CID)
}

func modelDescription(task taskReport) string {
	if task.Model == "" {
		return ""
	}
	model := safeTitle(task.Model)
	if task.Source == "cloud" {
		return model + " (from shared cache; no model call)"
	}
	if task.RequestedModel != "" && task.RequestedModel != task.Model {
		return model + " (requested: " + safeTitle(task.RequestedModel) + ")"
	}
	return model
}

func transcriptDescription(task taskStatus) string {
	if task.TranscriptSource == "" {
		return ""
	}
	description := safeTitle(task.TranscriptSource)
	if task.TranscriptionModel != "" {
		description += " / " + safeTitle(task.TranscriptionModel)
	}
	if task.TranscriptCached {
		description += " (memory cache)"
	}
	return description
}

func transcriptTableCell(task taskStatus, theme clitable.Theme) any {
	if task.TranscriptSource == "" {
		if task.Source == "cloud" {
			return theme.Dim("not needed")
		}
		return theme.Dim("-")
	}
	src := safeTitle(task.TranscriptSource)
	if task.TranscriptCached {
		return clitable.WithParen(src, "cached")
	}
	return src
}

func cookieParts(s session.Status) []string {
	return []string{
		fmt.Sprintf("capture=%t configured_session=%t cached_sessions=%d", s.CaptureEnabled, s.ConfiguredSession, s.CachedSessions),
		fmt.Sprintf("selected request=%d cache=%d configured=%d missing=%d", s.FromRequest, s.FromCache, s.FromConfig, s.Missing),
		fmt.Sprintf("expired=%d invalidated=%d", s.Expired, s.Invalidated),
		fmt.Sprintf("persistence=%t restored=%d pending=%t errors=%d", s.PersistenceEnabled, s.RestoredSessions, s.PersistencePending, s.PersistenceErrors),
	}
}

func biliAPIParts(s biliAPIStatus) []string {
	parts := []string{
		fmt.Sprintf("requests=%d playback_metadata_reused=%d rejected=%d suppressed=%d", s.Requests, s.MetadataReused, s.Rejected, s.Suppressed),
	}
	if time.Now().Before(s.CooldownUntil) {
		parts = append(parts, fmt.Sprintf("cooldown until %s (%s)", s.CooldownUntil.Format(time.RFC3339), safeTitle(s.LastRejection)))
	}
	return parts
}

func renderBiliAPI(s biliAPIStatus) string {
	return "Bilibili API: " + strings.Join(biliAPIParts(s), "; ")
}

func segmentNumbers(indices []uint64) string {
	var parts []string
	for i := 0; i < len(indices); i++ {
		first, last := indices[i], indices[i]
		for i+1 < len(indices) && indices[i+1] == last+1 {
			i++
			last = indices[i]
		}
		part := strconv.FormatUint(first, 10)
		if last != first {
			part += "–" + strconv.FormatUint(last, 10)
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ",")
}

// adTimeRanges uses the original video timeline, before airborne cue offsets.
func adTimeRanges(ads []timeline.Segment) []string {
	ranges := make([]string, 0, len(ads))
	for _, ad := range ads {
		ranges = append(ranges, videoTimestamp(ad.Start)+"–"+videoTimestamp(ad.End))
	}
	return ranges
}

func windowTimeRange(w timeline.Window) string {
	return videoTimestamp(float64(w.Start)/1000) + "–" + videoTimestamp(float64(w.End)/1000)
}

func videoTimestamp(seconds float64) string {
	ms := time.Duration(seconds * float64(time.Second)).Round(time.Millisecond).Milliseconds()
	s := ms / 1000
	stamp := fmt.Sprintf("%02d:%02d", s/60, s%60)
	if s >= 3600 {
		stamp = fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	if ms%1000 != 0 {
		stamp += strings.TrimRight(fmt.Sprintf(".%03d", ms%1000), "0")
	}
	return stamp
}
