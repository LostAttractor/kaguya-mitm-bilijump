// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"example.com/dae-mitm-bilijump/internal/session"
	"example.com/dae-mitm-bilijump/internal/timeline"
	"github.com/daeuniverse/dae/pkg/clitable"
	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/jedib0t/go-pretty/v6/text"
)

func renderReport(state report) string {
	var out strings.Builder
	if state.TaskTimeoutMS > 0 {
		fmt.Fprintf(&out, "Task: timeout=%s per subtitle preparation/audio segment/model request (excludes queue time)\n", time.Duration(state.TaskTimeoutMS)*time.Millisecond)
	}
	if state.TaskTimeoutMS > 0 || state.ConfiguredModel != "" {
		model := safeTitle(state.ConfiguredModel)
		if model == "" {
			model = "not configured (cloud cache only)"
		}
		fmt.Fprintf(&out, "Recognition: configured model=%s\n", model)
	}
	if state.Transcription.Enabled {
		fmt.Fprintf(&out, "ASR: provider=%s; model=%s (on-demand audio segments; requires ffmpeg)\n", safeTitle(state.Transcription.Provider), safeTitle(state.Transcription.Model))
	} else {
		fmt.Fprintln(&out, "ASR: disabled")
	}
	if state.DanmakuWindowMS > 0 {
		fmt.Fprintf(&out, "Danmaku window: window=%s; prefix=%s; pending only; original boundaries kept\n", time.Duration(state.DanmakuWindowMS)*time.Millisecond, time.Duration(state.DanmakuPrefixMS)*time.Millisecond)
	}
	fmt.Fprintf(&out, "Current: queued=%d running=%d cached=%d skipped=%d retry_wait=%d failed=%d no_subtitle=%d missing_cookie=%d invalid_cookie=%d partial=%d awaiting_danmaku=%d\n",
		state.Queued, state.Running, state.Cached, state.Skipped, state.RetryWait, state.Failed, state.NoSubtitle, state.MissingCookie, state.InvalidCookie, state.Partial, state.Observed)
	fmt.Fprintf(&out, "Since activation: started=%d succeeded=%d skipped=%d failed_attempts=%d retries=%d no_subtitle=%d missing_cookie=%d invalid_cookie=%d cues_added=%d partial=%d\n",
		state.Totals.Started, state.Totals.Succeeded, state.Totals.Skipped, state.Totals.Failed, state.Totals.Retries, state.Totals.NoSubtitle, state.Totals.MissingCookie, state.Totals.InvalidCookie, state.Totals.Injected, state.Totals.Partial)
	if state.CloudCache.Enabled {
		c := state.CloudCache
		fmt.Fprintf(&out, "Cloud: hit=%d miss=%d read_fail=%d pending=%d saved=%d write_fail=%d writeback=%t\n", c.Hits, c.Misses, c.ReadFailed, c.Pending, c.Written, c.WriteFailed, c.Writeback)
	} else {
		fmt.Fprintln(&out, "Cloud: disabled (local recognition only)")
	}
	fmt.Fprintln(&out, renderBiliAPI(state.BilibiliAPI))
	fmt.Fprintln(&out, renderCookies(state.Cookies))
	fmt.Fprintf(&out, "\n%s\n", renderTasks(state.Tasks))
	if details := renderTaskDetails(state.Tasks); details != "" {
		fmt.Fprintf(&out, "\nDetails:\n\n%s\n", details)
	}
	return out.String()
}

func renderTasks(tasks []taskReport) string {
	writer := clitable.New()
	writer.SetColumnConfigs([]table.ColumnConfig{
		{Name: "CID", Align: text.AlignLeft, AlignHeader: text.AlignLeft},
		{Name: "ELAPSED", Align: text.AlignRight, AlignHeader: text.AlignRight},
	})
	multiple := false
	for _, task := range tasks {
		multiple = multiple || len(task.Contexts) > 1
	}
	header := table.Row{"BV", "CID"}
	if multiple {
		header = append(header, "CONTEXTS")
	}
	writer.AppendHeader(append(header, "STATE", "ELAPSED", "SUBTITLES", "MODEL", "ADS", "TITLE"))
	now := time.Now()
	for _, task := range tasks {
		state := taskStateLabel(task.taskStatus, now)
		ads := "-"
		if task.State == stateSuccess || task.State == statePartial || len(task.Segments) > 0 {
			ads = "none"
			if task.State == statePartial {
				ads = "none in target"
			}
			if len(task.Segments) > 0 {
				// One interval per line keeps additional ads from widening the table.
				ads = strings.Join(adTimeRanges(task.Segments), "\n")
			}
		}
		elapsed := taskElapsed(task.taskStatus)
		model := "-"
		if task.Model != "" {
			model = text.Snip(safeTitle(task.Model), 32, "…")
		}
		row := table.Row{task.BVID, task.CID}
		if multiple {
			row = append(row, max(1, len(task.Contexts)))
		}
		writer.AppendRow(append(row, state, elapsed, transcriptCell(task.taskStatus), model, ads, text.Snip(safeTitle(task.Title), 48, "…")))
	}
	if multiple {
		return "Rows: BV/CID (running > queued > latest); CONTEXTS: client/Cookie tasks, counted by Current.\n\n" + writer.Render()
	}
	return writer.Render()
}

func taskStateLabel(task taskStatus, now time.Time) string {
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
	if task.Attempt > 1 {
		state += fmt.Sprintf(" (#%d)", task.Attempt)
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

func transcriptCell(task taskStatus) string {
	if task.TranscriptSource == "" {
		if task.Source == "cloud" {
			return "not needed"
		}
		return "-"
	}
	cell := safeTitle(task.TranscriptSource)
	if task.TranscriptCached {
		cell += " (cached)"
	}
	return cell
}

func renderCookies(s session.Status) string {
	return fmt.Sprintf("Cookies: capture=%t configured_session=%t cached_sessions=%d; selected request=%d cache=%d configured=%d missing=%d; expired=%d invalidated=%d; persistence=%t restored=%d pending=%t errors=%d",
		s.CaptureEnabled, s.ConfiguredSession, s.CachedSessions, s.FromRequest, s.FromCache, s.FromConfig, s.Missing, s.Expired, s.Invalidated,
		s.PersistenceEnabled, s.RestoredSessions, s.PersistencePending, s.PersistenceErrors)
}

func renderBiliAPI(s biliAPIStatus) string {
	line := fmt.Sprintf("Bilibili API: requests=%d playback_metadata_reused=%d rejected=%d suppressed=%d", s.Requests, s.MetadataReused, s.Rejected, s.Suppressed)
	if time.Now().Before(s.CooldownUntil) {
		line += fmt.Sprintf("; cooldown until %s (%s)", s.CooldownUntil.Format(time.RFC3339), safeTitle(s.LastRejection))
	}
	return line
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
