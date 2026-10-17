// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"encoding/json"
	"fmt"

	"github.com/daeuniverse/dae/component/plugin"
	"github.com/spf13/cobra"
)

// Commands returns the status command backed by the host's instance reports.
func Commands(services plugin.CommandServices) []*cobra.Command {
	var asJSON bool
	command := &cobra.Command{
		Use: "status", Short: "Show Bilijump recognition tasks, BV identifiers and outcomes.", Args: cobra.NoArgs, SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			snapshot, err := services.Status(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				encoder := json.NewEncoder(cmd.OutOrStdout())
				encoder.SetIndent("", "  ")
				return encoder.Encode(snapshot)
			}
			if len(snapshot.Plugins) == 0 {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "Bilijump: no active instances")
				return err
			}
			for i, instance := range snapshot.Plugins {
				var state report
				if len(instance.Details) == 0 || string(instance.Details) == "null" {
					return fmt.Errorf("plugins.%s: missing Bilijump status", instance.ID)
				}
				if err := json.Unmarshal(instance.Details, &state); err != nil {
					return fmt.Errorf("plugins.%s: invalid Bilijump status: %w", instance.ID, err)
				}
				separator := ""
				if i > 0 {
					separator = "\n"
				}
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%sBilijump %s (%s)\n%s", separator, instance.ID, instance.State, renderReport(state)); err != nil {
					return err
				}
			}
			return nil
		},
	}
	command.Flags().BoolVar(&asJSON, "json", false, "Print full task details and ad intervals in seconds as JSON")
	return []*cobra.Command{command}
}
