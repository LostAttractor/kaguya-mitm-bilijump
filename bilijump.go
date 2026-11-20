// SPDX-License-Identifier: AGPL-3.0-only

// Package bilijump detects sponsored segments in Bilibili videos through dae's
// native plugin API and adds mobile airborne cues in matching danmaku responses.
package bilijump

import (
	"example.com/dae-mitm-bilijump/internal/engine"
	"github.com/daeuniverse/dae/client/plugincli"
	"github.com/daeuniverse/dae/component/plugin"
	"github.com/spf13/cobra"
)

// Plugin exposes Bilijump to the dae plugin registry.
var Plugin = plugin.Definition{Configure: Configure, Commands: Commands}

// Configure validates settings and returns a static plugin configuration.
func Configure(spec plugin.Spec) (plugin.Configured, error) {
	return engine.Configure(spec)
}

// Commands provides the plugin's status command to the dae CLI.
func Commands(services plugincli.Services) []*cobra.Command {
	return engine.Commands(services)
}
