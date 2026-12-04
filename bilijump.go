// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

// Package bilijump detects sponsored segments in Bilibili videos through Kaguya's
// native plugin API and adds mobile airborne cues in matching danmaku responses.
package bilijump

import (
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/engine"
	"github.com/LostAttractor/kaguya/client/plugincli"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/spf13/cobra"
)

// Plugin exposes Bilijump to the Kaguya plugin registry.
var Plugin = plugin.Definition{Configure: Configure, Commands: Commands}

// Configure validates settings and returns a static plugin configuration.
func Configure(spec plugin.Spec) (plugin.Configured, error) {
	return engine.Configure(spec)
}

// Commands provides the plugin's status command to the Kaguya CLI.
func Commands(services plugincli.Services) []*cobra.Command {
	return engine.Commands(services)
}
