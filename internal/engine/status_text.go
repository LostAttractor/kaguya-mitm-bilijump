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
	if state.TaskTimeoutMS > 0 || state.ConfiguredModel != "" {
		model := safeTitle(state.ConfiguredModel)
		if model == "" {
			model = "not configured (cloud cache only)"
		}
		fmt.Fprintf(&out, "Recognition: configured model=%s", model)
		if state.TaskTimeoutMS > 0 {
			fmt.Fprintf(&out, "; task timeout=%s", time.Duration(state.TaskTimeoutMS)*time.Millisecond)
		}
		fmt.Fprintln(&out)
	}
	if state.Transcription.Enabled {
		fmt.Fprintf(&out, "ASR: provider=%s; model=%s (fallback when subtitles are unavailable)\n", safeTitle(state.Transcription.Provider), safeTitle(state.Transcription.Model))
	} else {
		fmt.Fprintln(&out, "ASR: disabled")
	}
	if state.DanmakuWindowMS > 0 {
		fmt.Fprintf(&out, "Danmaku window: pending recognition only; window=%s; prefix=%s; original boundaries retained\n", time.Duration(state.DanmakuWindowMS)*time.Millisecond, time.Duration(state.TaskTimeoutMS)*time.Millisecond)
	}
	fmt.Fprintf(&out, "Current: queued=%d running=%d cached=%d skipped=%d retry_wait=%d failed=%d no_subtitle=%d missing_cookie=%d invalid_cookie=%d\n",
		state.Queued, state.Running, state.Cached, state.Skipped, state.RetryWait, state.Failed, state.NoSubtitle, state.MissingCookie, state.InvalidCookie)
	fmt.Fprintf(&out, "Since activation: started=%d succeeded=%d skipped=%d failed_attempts=%d retries=%d no_subtitle=%d missing_cookie=%d invalid_cookie=%d cues_added=%d\n",
		state.Totals.Started, state.Totals.Succeeded, state.Totals.Skipped, state.Totals.Failed, state.Totals.Retries, state.Totals.NoSubtitle, state.Totals.MissingCookie, state.Totals.InvalidCookie, state.Totals.Injected)
	if state.CloudCache.Enabled {
		c := state.CloudCache
		fmt.Fprintf(&out, "Cloud: hit=%d miss=%d read_fail=%d pending=%d saved=%d write_fail=%d writeback=%t\n", c.Hits, c.Misses, c.ReadFailed, c.Pending, c.Written, c.WriteFailed, c.Writeback)
	} else {
		fmt.Fprintln(&out, "Cloud: disabled (local recognition only)")
	}
	fmt.Fprintln(&out, renderBiliAPI(state.BilibiliAPI))
	fmt.Fprintln(&out, renderCookies(state.Cookies))
	fmt.Fprintf(&out, "\n%s\n", renderTasks(state.Tasks))
	for _, section := range []struct{ heading, body string }{
		{"Request contexts:\n", renderRequestContexts(state.Tasks)},
		{"Active:\n\n", renderActiveTasks(state.Tasks)},
		{"Playback decisions:\n", renderPlaybackPolicies(state.Tasks)},
		{"Danmaku:\n", renderDanmaku(state.Tasks)},
		{"Errors:\n\n", renderTaskErrors(state.Tasks)},
	} {
		if section.body != "" {
			fmt.Fprintf(&out, "\n%s%s\n", section.heading, section.body)
		}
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
		if task.State == stateSuccess {
			ads = "none"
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
		return "Rows: one per BV/CID; running/queued first, otherwise latest attempt.\n" +
			"CONTEXTS: separate client/Cookie contexts; Current counts tasks.\n\n" + writer.Render()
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
			state = "downloading audio"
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

func renderRequestContexts(tasks []taskReport) string {
	var lines []string
	now := time.Now()
	for _, task := range tasks {
		if len(task.Contexts) < 2 {
			continue
		}
		var contexts []string
		for i, context := range task.Contexts {
			detail := fmt.Sprintf("#%d %s (%s)", i+1, taskStateLabel(context.taskStatus, now), taskElapsed(context.taskStatus))
			if transcript := transcriptDescription(context.taskStatus); transcript != "" {
				detail += " [subtitles: " + transcript + "]"
			}
			contexts = append(contexts, detail)
		}
		lines = append(lines, taskIdentity(task)+": "+strings.Join(contexts, "; "))
	}
	return strings.Join(lines, "\n")
}

// Expand grouped videos for diagnostics so another client's active work or
// failure remains visible even when it is not the representative table row.
type taskView struct {
	taskReport
	identity string
}

func taskViews(tasks []taskReport) []taskView {
	var views []taskView
	for _, task := range tasks {
		identity := taskIdentity(task)
		if len(task.Contexts) < 2 {
			views = append(views, taskView{task, identity})
			continue
		}
		for i, context := range task.Contexts {
			views = append(views, taskView{
				taskReport{taskStatus: context.taskStatus, Segments: context.Segments, Danmaku: context.Danmaku},
				fmt.Sprintf("%s [context %d/%d]", identity, i+1, len(task.Contexts)),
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
	if task.TranscriptionModel != "" {
		cell += "\n" + text.Snip(safeTitle(task.TranscriptionModel), 32, "…")
	}
	if task.TranscriptCached {
		cell += "\nmemory cache"
	}
	return cell
}

func renderActiveTasks(tasks []taskReport) string {
	var details strings.Builder
	for _, task := range taskViews(tasks) {
		if task.State != stateRunning {
			continue
		}
		if details.Len() > 0 {
			details.WriteString("\n\n")
		}
		fmt.Fprintf(&details, "%s\nNow: %s", task.identity, stageAction(task.Stage))
		if !task.StageStartedAt.IsZero() {
			fmt.Fprintf(&details, "; %.1fs in this step", float64(task.StageElapsedMS)/1000)
		}
		if !task.StartedAt.IsZero() {
			fmt.Fprintf(&details, "; %.1fs total", float64(task.ElapsedMS)/1000)
		}
		if model := modelDescription(task.taskReport); model != "" {
			fmt.Fprintf(&details, "\nModel: %s", model)
		}
		if transcript := transcriptDescription(task.taskStatus); transcript != "" {
			fmt.Fprintf(&details, "\nSubtitles: %s", transcript)
		}
	}
	return details.String()
}

func renderTaskErrors(tasks []taskReport) string {
	var details strings.Builder
	now := time.Now()
	for _, task := range taskViews(tasks) {
		hasError := task.Error != "" && task.State != stateNoSubtitle
		if !hasError && task.CloudError == "" && task.MetadataError == "" {
			continue
		}
		if details.Len() > 0 {
			details.WriteString("\n\n")
		}
		details.WriteString(task.identity)
		if model := modelDescription(task.taskReport); model != "" {
			fmt.Fprintf(&details, "\nModel: %s", model)
		} else if hasError && task.Source == "" && task.Stage != "" && task.Stage != "model" {
			details.WriteString("\nModel: not called")
		}
		if transcript := transcriptDescription(task.taskStatus); transcript != "" {
			fmt.Fprintf(&details, "\nSubtitles: %s", transcript)
		}
		if hasError {
			if task.Reason == "bilibili_cooldown" {
				fmt.Fprintf(&details, "\nWaiting before %s: %s", stageAction(task.Stage), taskErrorDetail(task.taskStatus))
			} else {
				fmt.Fprintf(&details, "\nFailed while %s: %s", stageAction(task.Stage), taskErrorDetail(task.taskStatus))
			}
			if hint := taskRecoveryHint(task.taskStatus); hint != "" {
				fmt.Fprintf(&details, "\nAction: %s", hint)
			}
			if task.State == stateRetryWait {
				switch {
				case task.RetryAt.After(now):
					fmt.Fprintf(&details, "\nNext: retry on a new matching request after %s (cooldown remaining: %s).", task.RetryAt.Format(time.RFC3339), max(time.Second, task.RetryAt.Sub(now).Round(time.Second)))
				default:
					details.WriteString("\nNext: cooldown ended; waiting for a new matching request.")
				}
				details.WriteString(" No automatic retry is scheduled.")
			}
		}
		if task.CloudError != "" {
			fmt.Fprintf(&details, "\nCloud cache write failed: %s", safeTitle(task.CloudError))
			if task.State == stateSuccess {
				details.WriteString("\nThe local recognition result is retained.")
			}
		}
		if task.MetadataError != "" {
			fmt.Fprintf(&details, "\nVideo duration unavailable: %s\nAdvertisement result retained; manual skipping until App metadata supplies the duration.", safeTitle(task.MetadataError))
		}
	}
	return details.String()
}

func renderPlaybackPolicies(tasks []taskReport) string {
	var lines []string
	for _, task := range taskViews(tasks) {
		if decision := playbackDescription(task.taskStatus); decision != "" {
			lines = append(lines, task.identity+": "+decision)
		}
	}
	return strings.Join(lines, "\n")
}

func playbackDescription(task taskStatus) string {
	switch task.SkipMode {
	case skipShortVideo:
		return fmt.Sprintf("short video (%gs < %ds); no recognition or skip cues", task.Duration, shortVideoSeconds)
	case skipAdvertisement:
		return fmt.Sprintf("possible ad video (%.1f%% coverage); manual skipping", task.AdFraction*100)
	case skipUnknownDuration:
		return "duration unknown; manual skipping"
	default:
		return ""
	}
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

func renderDanmaku(tasks []taskReport) string {
	var lines []string
	for _, task := range taskViews(tasks) {
		dm := task.Danmaku
		if dm == nil {
			continue
		}
		line := fmt.Sprintf("%s: returned segments=%s; contiguous through %s", task.identity, segmentNumbers(dm.ReturnedSegments), videoTimestamp(dm.ContiguousThrough))
		if dm.FurthestThrough > dm.ContiguousThrough {
			line += "; furthest boundary " + videoTimestamp(dm.FurthestThrough)
		}
		if len(dm.ClosedSegments) > 0 {
			line += "; closed=" + segmentNumbers(dm.ClosedSegments)
		}
		lines = append(lines, line)
		if dm.CoverageIncomplete {
			lines = append(lines, task.identity+": response coverage exceeded the observation limit")
		}
		for _, advice := range dm.Ads {
			var message string
			switch advice.State {
			case "cue_returned":
				message = "cue returned at " + videoTimestamp(advice.CueAt) + "; client execution unconfirmed"
			case "continuation_returned":
				message = "best-effort cue returned at " + videoTimestamp(advice.CueAt) + "; earlier ad portion has no observed cue; client execution unconfirmed"
			case "awaiting_segment":
				message = fmt.Sprintf("waiting for segment %d; cue planned at %s", advice.Segment, videoTimestamp(advice.CueAt))
			case "late_partial":
				message = fmt.Sprintf("start interval already returned without a cue; best effort at %s if the remaining interval in segment %d is requested", videoTimestamp(advice.CueAt), advice.Segment)
			case "late_unrecoverable":
				message = "all overlapping segments already returned without a cue; seek manually or request fresh danmaku"
			case "coverage_unknown":
				message = "response coverage is incomplete; future delivery is unknown"
			}
			lines = append(lines, fmt.Sprintf("%s: ad %s–%s: %s", task.identity, videoTimestamp(advice.Ad.Start), videoTimestamp(advice.Ad.End), message))
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "Observed responses only; client playback/cache and jump execution are unknown.\n" + strings.Join(lines, "\n")
}

// adTimeRanges uses the original video timeline, before airborne cue offsets.
func adTimeRanges(ads []timeline.Segment) []string {
	ranges := make([]string, 0, len(ads))
	for _, ad := range ads {
		ranges = append(ranges, videoTimestamp(ad.Start)+"–"+videoTimestamp(ad.End))
	}
	return ranges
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
