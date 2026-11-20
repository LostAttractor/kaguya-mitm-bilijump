// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"fmt"

	"github.com/daeuniverse/dae/api"
	"github.com/daeuniverse/dae/client/plugincli"
	"github.com/daeuniverse/dae/pkg/clitable"
	"github.com/daeuniverse/dae/pkg/terminaltext"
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
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s%s\n%s", separator, header, renderReportWith(entry.Report, theme)); err != nil {
				return err
			}
		}
		return nil
	})
	command.Short = "Show Bilijump recognition tasks, BV identifiers and outcomes."
	command.Example = "  dae plugins bilijump status\n" +
		"  dae plugins bilijump status --instance personal\n" +
		"  dae plugins bilijump status --json\n" +
		"  dae plugins bilijump status --color never"
	if flag := command.Flags().Lookup("json"); flag != nil {
		flag.Usage = "Print full task details and ad intervals in seconds as JSON"
	}
	return []*cobra.Command{command}
}
