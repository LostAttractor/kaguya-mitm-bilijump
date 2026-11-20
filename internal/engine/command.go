// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"encoding/json"
	"fmt"

	"github.com/daeuniverse/dae/api"
	"github.com/daeuniverse/dae/client/cli"
	"github.com/daeuniverse/dae/component/plugin"
	"github.com/daeuniverse/dae/pkg/clitable"
	"github.com/daeuniverse/dae/pkg/terminaltext"
	"github.com/spf13/cobra"
)

// Commands returns the status command backed by the host's instance reports.
func Commands(services plugin.CommandServices) []*cobra.Command {
	command := cli.NewReportCommand(services.Status, func(cmd *cobra.Command, snapshot api.PluginStatus, theme clitable.Theme) error {
		if len(snapshot.Plugins) == 0 {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "Bilijump: no active instances")
			return err
		}
		for i, instance := range snapshot.Plugins {
			separator := ""
			if i > 0 {
				separator = "\n"
			}
			id := terminaltext.Line(instance.ID)
			if !cli.HasDetails(instance.Details) {
				if !instance.Enabled {
					header := theme.Section(fmt.Sprintf("Bilijump %s (disabled)", id))
					if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s%s\n%s\n", separator, header, theme.Dim("disabled")); err != nil {
						return err
					}
					continue
				}
				return fmt.Errorf("plugins.%s: Bilijump status unavailable; plugin details require administrator access", id)
			}
			var state report
			if err := json.Unmarshal(instance.Details, &state); err != nil {
				return fmt.Errorf("plugins.%s: invalid Bilijump status: %w", id, err)
			}
			header := theme.Section(fmt.Sprintf("Bilijump %s (%s)", id, terminaltext.Line(instance.State)))
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s%s\n%s", separator, header, renderReportWith(state, theme)); err != nil {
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
