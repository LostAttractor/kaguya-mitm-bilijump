// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/pkg/clitable"
	"github.com/LostAttractor/kaguya/pkg/terminaltext"
)

func hasTaskError(task taskStatus) bool {
	return task.Error != "" && task.State != stateNoSubtitle
}

// Group diagnostics by task/context so identities and provenance appear once.
// Shared recovery advice and observation limits are printed once per report.
func renderTaskDetailsWith(tasks []taskReport, theme clitable.Theme) string {
	capped := capThemeWidth(theme)
	views := taskViews(tasks)
	hintCounts := make(map[string]int)
	for _, task := range views {
		if hasTaskError(task.taskStatus) {
			hintCounts[taskRecoveryHint(task.taskStatus)]++
		}
	}
	hintIDs := make(map[string]int)
	var blocks, hints []string
	var hasRetry, hasDanmaku bool
	now := time.Now()
	for _, task := range views {
		hint := ""
		if hasTaskError(task.taskStatus) {
			hint = taskRecoveryHint(task.taskStatus)
			if hint != "" && hintCounts[hint] > 1 {
				id := hintIDs[hint]
				if id == 0 {
					id = len(hints) + 1
					hintIDs[hint] = id
					label := fmt.Sprintf("[%d] ", id)
					hints = append(hints, capped.WrapText("", label, hint, theme.Warn, nil)...)
				}
				hint = fmt.Sprintf("[%d]", id)
			}
			hasRetry = hasRetry || task.State == stateRetryWait
		}
		hasDanmaku = hasDanmaku || task.Danmaku != nil || task.Chapters != nil
		if body := renderTaskDetail(task, hint, now, capped); body != "" {
			blocks = append(blocks, body)
		}
	}
	if len(hints) > 0 {
		blocks = append(blocks, theme.Warn("Actions:")+"\n"+strings.Join(hints, "\n"))
	}
	if hasRetry {
		blocks = append(blocks, strings.Join(capped.WrapText("", "", "Retries require a new matching request. No automatic retry is scheduled.", nil, theme.Dim), "\n"))
	}
	if hasDanmaku {
		blocks = append(blocks, strings.Join(capped.WrapText("", "Danmaku: ", "observed responses only; client playback/cache and jump execution unconfirmed.", theme.Dim, theme.Dim), "\n"))
	}
	return strings.Join(blocks, "\n\n")
}

func renderTaskDetail(task taskView, hint string, now time.Time, theme clitable.Theme) string {
	var lines []string
	active := task.State == stateRunning
	hasError := hasTaskError(task.taskStatus)
	hasDiagnostic := active || hasError || task.CloudError != "" || task.MetadataError != ""
	if active {
		line := "Now: " + stageAction(task.Stage)
		if !task.StageStartedAt.IsZero() {
			line += fmt.Sprintf("; step=%.1fs", float64(task.StageElapsedMS)/1000)
		}
		if !task.StartedAt.IsZero() {
			line += fmt.Sprintf("; total=%.1fs", float64(task.ElapsedMS)/1000)
		}
		lines = append(lines, theme.Accent(line))
	}
	if hasDiagnostic {
		if model := modelDescription(task.taskReport); model != "" {
			lines = append(lines, "Model: "+model)
		} else if hasError && task.Source == "" && task.Stage != "" && task.Stage != "model" {
			lines = append(lines, "Model: not called")
		}
	}
	if hasDiagnostic || task.contextNumber > 0 {
		if transcript := transcriptDescription(task.taskStatus); transcript != "" {
			lines = append(lines, "Subtitles: "+transcript)
		}
	}
	if task.State == stateObserved {
		lines = append(lines, theme.Dim("Waiting for a danmaku request; no recognition queued"))
	}
	if window := task.RecognitionWindow; window.Valid() {
		lines = append(lines, "Recognition window: "+windowTimeRange(window))
	}
	if len(task.TranscriptWindows) > 0 {
		lines = append(lines, "Cached transcript coverage: "+strings.Join(adTimeRanges(task.TranscriptWindows), ", "))
	}
	for _, window := range task.ReadyWindows {
		lines = append(lines, "Ready window: "+windowTimeRange(window)+"; target only")
	}
	if usage := task.Usage; usage != nil {
		var counts []string
		for _, count := range []struct {
			name  string
			value *int64
		}{{"input", usage.InputTokens}, {"output", usage.OutputTokens}, {"cached", usage.CachedTokens}, {"total", usage.TotalTokens}} {
			if count.value != nil {
				counts = append(counts, fmt.Sprintf("%s=%d", count.name, *count.value))
			}
		}
		lines = append(lines, "Model tokens: "+strings.Join(counts, "; "))
	}
	for _, ad := range task.Segments {
		if description := terminaltext.Line(ad.Description()); description != "" {
			lines = append(lines, fmt.Sprintf("Ad %s–%s: %s", videoTimestamp(ad.Start), videoTimestamp(ad.End), description))
		} else if task.contextNumber > 1 {
			if task.Danmaku != nil && slices.ContainsFunc(task.Danmaku.Ads, func(a skipAdvice) bool { return a.Ad.Start == ad.Start && a.Ad.End == ad.End }) {
				continue
			}
			lines = append(lines, fmt.Sprintf("Ad %s–%s", videoTimestamp(ad.Start), videoTimestamp(ad.End)))
		}
	}
	if policy := playbackDescription(task.taskStatus); policy != "" {
		lines = append(lines, "Playback: "+policy)
	}
	for _, observation := range []*danmakuStatus{task.Danmaku, task.Chapters} {
		if observation != nil {
			lines = append(lines, danmakuDetailFor(task.taskStatus, observation)...)
		}
	}
	if hasError {
		prefix := "Failed while "
		style := theme.Error
		if task.Reason == "bilibili_cooldown" {
			prefix = "Waiting before "
			style = theme.Warn
		}
		lines = append(lines, style(prefix+stageAction(task.Stage)+": "+taskErrorDetail(task.taskStatus)))
		if hint != "" {
			lines = append(lines, theme.WrapText("", "Action: ", hint, theme.Warn, nil)...)
		}
		if task.State == stateRetryWait {
			if task.RetryAt.After(now) {
				lines = append(lines, theme.Dim(fmt.Sprintf("Next: new request after %s (remaining: %s)", task.RetryAt.Format(time.RFC3339), max(time.Second, task.RetryAt.Sub(now).Round(time.Second)))))
			} else {
				lines = append(lines, theme.Dim("Next: cooldown ended; awaiting a new matching request"))
			}
		}
	}
	if task.CloudError != "" {
		line := "Cloud write failed: " + terminaltext.Line(task.CloudError)
		if task.State == stateSuccess {
			line += "; local result retained"
		}
		lines = append(lines, theme.Warn(line))
	}
	if task.MetadataError != "" {
		lines = append(lines, theme.Warn("Duration unavailable: "+terminaltext.Line(task.MetadataError)+"; ads retained; manual skipping until App duration arrives"))
	}
	if len(lines) == 0 && task.contextNumber == 0 {
		return ""
	}
	heading := task.identity
	if task.contextNumber > 0 {
		heading += fmt.Sprintf(": %s (%s)", taskStateLabel(task.taskStatus, now), taskElapsed(task.taskStatus))
	}
	return strings.Join(append([]string{theme.Bold(heading)}, lines...), "\n")
}

func playbackDescription(task taskStatus) string {
	switch task.SkipMode {
	case skipShortVideo:
		return fmt.Sprintf("short video (%gs < %ds); no recognition or skip cues", task.Duration, shortVideoSeconds)
	case skipAdvertisement:
		return fmt.Sprintf("possible ad video (%.1f%% coverage); manual skipping", task.AdFraction*100)
	case skipPartialResult:
		return "target only; whole-video ad coverage unknown; manual skipping"
	case skipUnknownDuration:
		return "duration unknown; manual skipping"
	case skipInvalidResult:
		return "result is invalidated or does not fit the current video timeline; no skip cues"
	default:
		return ""
	}
}

func returnedCoverage(dm *danmakuStatus) string {
	if slices.ContainsFunc(dm.ReturnedRanges, func(w timeline.Window) bool {
		return w.Start%timeline.SegmentMillis != 0 || w.End%timeline.SegmentMillis != 0
	}) {
		ranges := make([]string, 0, len(dm.ReturnedRanges))
		for _, w := range dm.ReturnedRanges {
			ranges = append(ranges, windowTimeRange(w))
		}
		return strings.Join(ranges, ", ")
	}
	return cmp.Or(segmentNumbers(dm.ReturnedSegments), "unknown")
}

func danmakuDetailFor(task taskStatus, dm *danmakuStatus) []string {
	label := "Danmaku"
	if dm.ChapterOnly {
		label = "Danmaku (chapter client)"
	}
	line := fmt.Sprintf(label+": returned=%s; contiguous=%s", returnedCoverage(dm), videoTimestamp(dm.ContiguousThrough))
	if dm.FurthestThrough > dm.ContiguousThrough {
		line += "; furthest=" + videoTimestamp(dm.FurthestThrough)
	}
	if len(dm.ClosedSegments) > 0 {
		line += "; closed=" + segmentNumbers(dm.ClosedSegments)
	}
	var lines []string
	if len(dm.ReturnedRanges) > 0 || len(dm.ReturnedSegments) > 0 || !dm.LastResponseAt.IsZero() {
		lines = append(lines, line)
	}
	if dm.ChapterOnly {
		delivery := "Delivery: manual chapters only"
		if dm.ChaptersReturnedAt.IsZero() && task.State != stateSkipped && !(task.State == stateSuccess && task.Ads == 0) {
			if dm.RemindersReturned > 0 {
				delivery += fmt.Sprintf("; fallback reminder danmaku returned (%d)", dm.RemindersReturned)
			} else if task.Ads > 0 {
				delivery += "; not yet returned (upcoming danmaku will receive reminders, or reopen for chapters)"
			} else {
				delivery += "; late results fall back to reminder danmaku or another ViewProgress request"
			}
		}
		lines = append(lines, delivery)
	}
	if !dm.ChaptersReturnedAt.IsZero() {
		lines = append(lines, "Chapter response returned at "+dm.ChaptersReturnedAt.Format(time.RFC3339)+"; client display and selection unconfirmed")
	}
	if dm.CoverageIncomplete {
		lines = append(lines, "Coverage: observation limit exceeded")
	}
	for _, advice := range dm.Ads {
		var message string
		switch advice.State {
		case "cue_returned":
			message = "cue returned at " + videoTimestamp(advice.CueAt)
		case "continuation_returned":
			message = "best-effort cue returned at " + videoTimestamp(advice.CueAt) + "; earlier ad portion has no observed cue"
		case "awaiting_segment":
			message = fmt.Sprintf("waiting for segment %d; cue planned at %s", advice.Segment, videoTimestamp(advice.CueAt))
		case "late_partial":
			message = fmt.Sprintf("start interval returned without cue; best effort at %s if the remaining interval in segment %d is requested", videoTimestamp(advice.CueAt), advice.Segment)
		case "late_unrecoverable":
			message = "all overlapping segments returned without cue; seek manually or request fresh danmaku"
		case "coverage_unknown":
			message = "coverage incomplete; future delivery unknown"
		}
		lines = append(lines, fmt.Sprintf("Ad %s–%s: %s", videoTimestamp(advice.Ad.Start), videoTimestamp(advice.Ad.End), message))
	}
	return lines
}
