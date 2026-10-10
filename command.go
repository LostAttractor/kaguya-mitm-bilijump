// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/daeuniverse/dae/component/plugin"
	"github.com/daeuniverse/dae/pkg/clitable"
	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/jedib0t/go-pretty/v6/text"
	"github.com/spf13/cobra"
)

var Plugin = plugin.Definition{Configure: Configure, Commands: Commands}

func Commands(services plugin.CommandServices) []*cobra.Command {
	var asJSON bool
	command := &cobra.Command{
		Use: "status", Short: "Show Bilijump recognition tasks, BV identifiers and outcomes.", Args: cobra.NoArgs, SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			instances, err := services.Status(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				encoder := json.NewEncoder(cmd.OutOrStdout())
				encoder.SetIndent("", "  ")
				return encoder.Encode(instances)
			}
			if len(instances) == 0 {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "Bilijump: no active instances")
				return err
			}
			for i, instance := range instances {
				var state report
				if len(instance.Details) == 0 || string(instance.Details) == "null" {
					return fmt.Errorf("plugins.%s: missing Bilijump status", instance.ID)
				}
				if err := json.Unmarshal(instance.Details, &state); err != nil {
					return fmt.Errorf("plugins.%s: invalid Bilijump status: %w", instance.ID, err)
				}
				if i > 0 {
					fmt.Fprintln(cmd.OutOrStdout())
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Bilijump %s (%s)\n", instance.ID, instance.State)
				if state.TaskTimeoutMS > 0 || state.ConfiguredModel != "" {
					model := safeTitle(state.ConfiguredModel)
					if model == "" {
						model = "not configured (cloud cache only)"
					}
					fmt.Fprintf(cmd.OutOrStdout(), "Recognition: configured model=%s", model)
					if state.TaskTimeoutMS > 0 {
						fmt.Fprintf(cmd.OutOrStdout(), "; task timeout=%s", time.Duration(state.TaskTimeoutMS)*time.Millisecond)
					}
					fmt.Fprintln(cmd.OutOrStdout())
				}
				if state.Transcription.Enabled {
					fmt.Fprintf(cmd.OutOrStdout(), "ASR: provider=%s; model=%s (fallback when subtitles are unavailable)\n", safeTitle(state.Transcription.Provider), safeTitle(state.Transcription.Model))
				} else {
					fmt.Fprintln(cmd.OutOrStdout(), "ASR: disabled")
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Current: queued=%d running=%d cached=%d retry_wait=%d failed=%d no_subtitle=%d missing_cookie=%d invalid_cookie=%d\n",
					state.Queued, state.Running, state.Cached, state.RetryWait, state.Failed, state.NoSubtitle, state.MissingCookie, state.InvalidCookie)
				fmt.Fprintf(cmd.OutOrStdout(), "Since activation: started=%d succeeded=%d failed_attempts=%d retries=%d no_subtitle=%d missing_cookie=%d invalid_cookie=%d cues_added=%d\n",
					state.Totals.Started, state.Totals.Succeeded, state.Totals.Failed, state.Totals.Retries, state.Totals.NoSubtitle, state.Totals.MissingCookie, state.Totals.InvalidCookie, state.Totals.Injected)
				if state.CloudCache.Enabled {
					c := state.CloudCache
					fmt.Fprintf(cmd.OutOrStdout(), "Cloud: hit=%d miss=%d read_fail=%d pending=%d saved=%d write_fail=%d writeback=%t\n", c.Hits, c.Misses, c.ReadFailed, c.Pending, c.Written, c.WriteFailed, c.Writeback)
				} else {
					fmt.Fprintln(cmd.OutOrStdout(), "Cloud: disabled (local recognition only)")
				}
				fmt.Fprintln(cmd.OutOrStdout(), renderBiliAPI(state.BilibiliAPI))
				fmt.Fprintln(cmd.OutOrStdout(), renderCookies(state.Cookies))
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "\n%s\n", renderTasks(state.Tasks)); err != nil {
					return err
				}
				if details := renderRequestContexts(state.Tasks); details != "" {
					if _, err := fmt.Fprintf(cmd.OutOrStdout(), "\nRequest contexts:\n%s\n", details); err != nil {
						return err
					}
				}
				if details := renderActiveTasks(state.Tasks); details != "" {
					if _, err := fmt.Fprintf(cmd.OutOrStdout(), "\nActive:\n\n%s\n", details); err != nil {
						return err
					}
				}
				if details := renderDanmaku(state.Tasks); details != "" {
					if _, err := fmt.Fprintf(cmd.OutOrStdout(), "\nDanmaku:\n%s\n", details); err != nil {
						return err
					}
				}
				if details := renderTaskErrors(state.Tasks); details != "" {
					if _, err := fmt.Fprintf(cmd.OutOrStdout(), "\nErrors:\n\n%s\n", details); err != nil {
						return err
					}
				}
			}
			return nil
		},
	}
	command.Flags().BoolVar(&asJSON, "json", false, "Print full task details and ad intervals in seconds as JSON")
	return []*cobra.Command{command}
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
		if !hasError && task.CloudError == "" {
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
	}
	return details.String()
}
