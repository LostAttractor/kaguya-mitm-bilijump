// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"fmt"

	"github.com/LostAttractor/kaguya/api"
	"github.com/LostAttractor/kaguya/client/plugincli"
	"github.com/LostAttractor/kaguya/pkg/clitable"
	"github.com/LostAttractor/kaguya/pkg/terminaltext"
	"github.com/spf13/cobra"
)

// Commands returns the status command backed by the host's instance reports.
func Commands(services plugincli.Services) []*cobra.Command {
	command := plugincli.NewStatusCommand[report](services.Status, func(cmd *cobra.Command, _ api.PluginStatus, instances []plugincli.DecodedInstance[report], theme clitable.Theme) error {
		if len(instances) == 0 {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "Bilijump: no active instances")
			return err
		}
		for i, entry := range instances {
			separator := ""
			if i > 0 {
				separator = "\n"
			}
			id := terminaltext.Line(entry.Status.ID)
			if !entry.HasDetails {
				if !entry.Status.Enabled {
					header := theme.Section(fmt.Sprintf("Bilijump %s (disabled)", id))
					if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s%s\n%s\n", separator, header, theme.Dim("disabled")); err != nil {
						return err
					}
					continue
				}
				return fmt.Errorf("plugins.%s: Bilijump status unavailable; plugin details require administrator access", id)
			}
			header := theme.Section(fmt.Sprintf("Bilijump %s (%s)", id, terminaltext.Line(entry.Status.State)))
			healthLine := ""
			if h := terminaltext.Line(entry.Status.Health); h != "" && h != "healthy" {
				detail := h
				if reason := terminaltext.Line(entry.Status.HealthReason); reason != "" {
					detail += ": " + reason
				}
				healthLine = fmt.Sprintf("%s %s\n", theme.Dim("Health:"), theme.Warn(detail))
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s%s\n%s%s", separator, header, healthLine, renderReportWith(entry.Report, theme)); err != nil {
				return err
			}
		}
		return nil
	})
	command.Short = "Show Bilijump recognition tasks, BV identifiers and outcomes."
	command.Example = "  kaguya plugins bilijump status\n" +
		"  kaguya plugins bilijump status --instance personal\n" +
		"  kaguya plugins bilijump status --json\n" +
		"  kaguya plugins bilijump status --color never"
	if flag := command.Flags().Lookup("json"); flag != nil {
		flag.Usage = "Print full task details and ad intervals in seconds as JSON"
	}
	return []*cobra.Command{command}
}
