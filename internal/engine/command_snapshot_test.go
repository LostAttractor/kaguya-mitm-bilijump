// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"testing"

	"github.com/LostAttractor/kaguya/api"
	"github.com/LostAttractor/kaguya/client/plugincli"
)

func TestStatusSnapshotWithoutInstances(t *testing.T) {
	snapshot := api.PluginStatus{BufferMemory: api.BufferMemoryStatus{
		Limit: 4096, Used: 128, Peak: 256, Denied: 2,
	}}
	services := plugincli.Services{Status: func(context.Context) (api.PluginStatus, error) {
		return snapshot, nil
	}}
	for _, asJSON := range []bool{false, true} {
		command := Commands(services)[0]
		command.SetArgs([]string{})
		if asJSON {
			command.SetArgs([]string{"--json"})
		}
		var output bytes.Buffer
		command.SetOut(&output)
		if err := command.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		if asJSON {
			var got api.PluginStatus
			if err := json.Unmarshal(output.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.BufferMemory != snapshot.BufferMemory || len(got.Plugins) != 0 {
				t.Fatalf("empty instance selection lost process statistics: %+v", got)
			}
		} else if got := output.String(); got != "Bilijump: no active instances\n" {
			t.Fatalf("unexpected empty status: %q", got)
		}
	}
}

func TestStatusJSONRetainsProcessMemory(t *testing.T) {
	memory := api.BufferMemoryStatus{Limit: 4096, Used: 128, Peak: 256, Denied: 2}
	services := plugincli.Services{Status: func(context.Context) (api.PluginStatus, error) {
		return api.PluginStatus{BufferMemory: memory, Plugins: []api.PluginInstanceStatus{{ID: "test"}}}, nil
	}}
	command := Commands(services)[0]
	command.SetArgs([]string{"--json"})
	var output bytes.Buffer
	command.SetOut(&output)
	if err := command.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	var got api.PluginStatus
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Plugins) != 1 || got.BufferMemory != memory {
		t.Fatalf("process memory statistics were lost: %+v", got)
	}
}
