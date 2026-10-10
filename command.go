// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/daeuniverse/dae/component/plugin"
	"github.com/spf13/cobra"
)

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
