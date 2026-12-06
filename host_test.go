// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>
package bilijump_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	bilijump "github.com/LostAttractor/kaguya-mitm-bilijump"
	"github.com/LostAttractor/kaguya/api"
	"github.com/LostAttractor/kaguya/client/plugincli"
	mitmca "github.com/LostAttractor/kaguya/component/ca"
	"github.com/LostAttractor/kaguya/component/mitm"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/component/pluginhost"
	"github.com/LostAttractor/kaguya/pkg/config_parser"
)

type preparationTransport struct{ t *testing.T }

func (p preparationTransport) RoundTrip(*http.Request) (*http.Response, error) {
	p.t.Error("network request during preparation")
	return nil, fmt.Errorf("unexpected request")
}

// Exercise the external factory through Kaguya's public host, without cmd, control,
// a registry, or package-private constructors.
func TestPublicHostComposition(t *testing.T) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca.key")
	if err := mitmca.Generate(cert, key, "plugin test", time.Hour); err != nil {
		t.Fatal(err)
	}
	authority, err := mitmca.Load(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	sections, err := config_parser.Parse(`example { api_url: 'https://model.test/v1/chat/completions' model: fixture cache_file: 'cache.json' }`)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: preparationTransport{t}}
	configured, err := pluginhost.Configure(map[string]plugin.Definition{"bilijump": bilijump.Plugin}, []plugin.Spec{{ID: "example", Type: "bilijump", Config: sections[0]}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := configured.LoadResources(t.Context(), plugin.ResourceServices{}); err != nil {
		t.Fatalf("static plan preparation required live services: %v", err)
	}
	host, err := mitm.Load(t.Context(), configured, mitm.Options{Authority: authority}, plugin.ResourceServices{BaseDir: dir, HTTPClient: client}, plugin.RuntimeServices{BaseDir: dir}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	// Cached danmaku can return before selecting an upstream route.
	snapshot := host.Status()
	if len(snapshot.Plugins) != 1 || snapshot.Plugins[0].Type != "bilijump" || host.Match("grpc.biliapi.net", 443) != mitm.HTTPRequest || host.Match("model.test", 443) != mitm.HTTPBypass {
		t.Fatal("external plugin was not composed correctly")
	}
	entry := snapshot.Plugins[0]
	if entry.Health != "healthy" {
		t.Fatalf("health = %q, want healthy", entry.Health)
	}
	if want := []string{"health", "http", "report", "worker"}; !slices.Equal(entry.Capabilities, want) {
		t.Fatalf("capabilities = %v, want %v", entry.Capabilities, want)
	}
	if want := []string{"grpc.biliapi.net", "app.bilibili.com", "api.bilibili.com", "www.bilibili.com"}; !slices.Equal(entry.HTTPScopePatterns, want) {
		t.Fatalf("http scope patterns = %v, want %v", entry.HTTPScopePatterns, want)
	}
	commands := bilijump.Plugin.Commands(plugincli.Services{Status: func(context.Context) (api.PluginStatus, error) {
		return host.Status(), nil
	}})
	if len(commands) != 1 || commands[0].Name() != "status" {
		t.Fatal("public plugin did not expose its status command")
	}
	var output bytes.Buffer
	commands[0].SetOut(&output)
	if err := commands[0].Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "example") || !strings.Contains(output.String(), "fixture") {
		t.Fatalf("public status command lost the host snapshot: %s", &output)
	}
}
