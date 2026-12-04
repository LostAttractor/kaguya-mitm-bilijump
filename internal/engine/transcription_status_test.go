// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya/api"
	"github.com/LostAttractor/kaguya/client/plugincli"
)

func runStatusCommand(t *testing.T, snapshot report, asJSON bool) string {
	t.Helper()
	details, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	command := Commands(plugincli.Services{Status: func(context.Context) (api.PluginStatus, error) {
		return api.PluginStatus{Plugins: []api.PluginInstanceStatus{{ID: "bilijump", Type: "bilijump", State: "active", Details: details}}}, nil
	}})[0]
	if asJSON {
		command.SetArgs([]string{"--json"})
	}
	var output bytes.Buffer
	command.SetOut(&output)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	return output.String()
}

func TestASRStatusDuringFallbackAndFailure(t *testing.T) {
	for _, provider := range []string{"openai", "cloudflare"} {
		for _, step := range []struct{ stage, path, label string }{
			{"audio_metadata", "/x/player/wbi/playurl", "fetching audio info"},
			{"audio_download", "/audio.m4s", "fetching and slicing audio"},
			{"transcription", "", "transcribing audio"},
		} {
			t.Run(provider+"/"+step.stage, func(t *testing.T) {
				c := asrTestConfig(t, provider)
				p := newTestPlugin(t, c)
				entered, release := make(chan struct{}), make(chan struct{})
				signal := sync.OnceFunc(func() { close(entered) })
				var fixture transcriptFixture
				client := fixture.client(t, c, func(*http.Request) (*http.Response, error) {
					return modelResponse(`{"ads":[]}`), nil
				})
				original := client.Transport
				client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == step.path || step.stage == "transcription" && r.URL.Hostname() == "asr.test" {
						signal()
						select {
						case <-release:
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
						if step.stage == "transcription" {
							return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
						}
					}
					return original.RoundTrip(r)
				})
				startWorker(t, p, client)
				state := p.enqueue("192.0.2.1", "SESSDATA=private-session", biliwire.Video{Aid: 100, CID: 200})
				await(t, entered)
				snapshot := p.Report().(report)
				if !snapshot.Transcription.Enabled || snapshot.Transcription.Provider != provider || snapshot.Transcription.Model != p.conf.ASRModel {
					t.Fatalf("configured ASR missing from status: %+v", snapshot.Transcription)
				}
				if len(snapshot.Tasks) != 1 || snapshot.Tasks[0].Stage != step.stage || snapshot.Tasks[0].TranscriptSource != provider || snapshot.Tasks[0].TranscriptionModel != p.conf.ASRModel {
					t.Fatalf("fallback provenance missing before/during transcription: %+v", snapshot.Tasks)
				}
				output := runStatusCommand(t, snapshot, false)
				for _, want := range []string{"SUBTITLES", step.label, "ASR: provider=" + provider + "; model=" + p.conf.ASRModel, "Subtitles: " + provider + " / " + p.conf.ASRModel} {
					if !strings.Contains(output, want) {
						t.Errorf("status missing %q:\n%s", want, output)
					}
				}
				raw := runStatusCommand(t, snapshot, true)
				var pluginStatus api.PluginStatus
				if err := json.Unmarshal([]byte(raw), &pluginStatus); err != nil || len(pluginStatus.Plugins) != 1 {
					t.Fatalf("invalid JSON status: %v, %s", err, raw)
				}
				var decoded report
				if err := json.Unmarshal(pluginStatus.Plugins[0].Details, &decoded); err != nil || decoded.Transcription != snapshot.Transcription || len(decoded.Tasks) != 1 || decoded.Tasks[0].TranscriptSource != provider || decoded.Tasks[0].TranscriptionModel != p.conf.ASRModel {
					t.Fatalf("JSON status lost transcription details: %v, %s", err, raw)
				}
				for _, secret := range []string{"asr-secret", "private-session", "192.0.2.1", "secret=signed", "asr.test", "sponsor promotion"} {
					if strings.Contains(output+raw, secret) {
						t.Errorf("status exposed %q", secret)
					}
				}
				close(release)
				await(t, state.done)
				if step.stage == "transcription" {
					output = runStatusCommand(t, p.Report().(report), false)
					for _, want := range []string{"Model: not called", "Subtitles: " + provider + " / " + p.conf.ASRModel, "Failed while transcribing audio: HTTP status 401", "Check asr_api_key/asr_api_key_env"} {
						if !strings.Contains(output, want) {
							t.Errorf("ASR failure missing %q:\n%s", want, output)
						}
					}
				} else if state.State != stateSuccess {
					t.Fatalf("status reporting changed recognition: %+v", state.taskStatus)
				}
			})
		}
	}
}

func TestStatusKeepsTranscriptSourcesWithinContexts(t *testing.T) {
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	now := time.Now()
	p.entries["native"] = &entry{
		AID: 100, CID: 200, State: stateSuccess, Source: "model", TranscriptSource: "bilibili",
		QueuedAt: now, FinishedAt: now, expires: now.Add(time.Hour),
	}
	p.entries["asr"] = &entry{
		AID: 100, CID: 200, State: stateSuccess, Source: "model", TranscriptSource: "openai",
		TranscriptionModel: "whisper-1", TranscriptCached: true,
		QueuedAt: now.Add(-time.Minute), FinishedAt: now, expires: now.Add(time.Hour),
	}
	p.entries["cloud"] = &entry{
		AID: 100, CID: 201, State: stateSuccess, Source: "cloud", QueuedAt: now.Add(-2 * time.Minute), FinishedAt: now, expires: now.Add(time.Hour),
	}
	snapshot := p.Report().(report)
	if len(snapshot.Tasks) != 2 || snapshot.Tasks[0].TranscriptSource != "bilibili" || snapshot.Tasks[0].TranscriptionModel != "" || snapshot.Tasks[0].TranscriptCached || len(snapshot.Tasks[0].Contexts) != 2 || !snapshot.Tasks[0].Contexts[1].TranscriptCached {
		t.Fatalf("subtitle source or cache hit crossed request contexts: %+v", snapshot.Tasks)
	}
	output := runStatusCommand(t, snapshot, false)
	for _, want := range []string{"SUBTITLES", "not needed", "Subtitles: bilibili", "Subtitles: openai / whisper-1 (memory cache)"} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q:\n%s", want, output)
		}
	}
	// The selected table row uses native subtitles; cached ASR remains confined
	// to its own context. A single cached task must show its cache hit in the row.
	cached := snapshot.Tasks[0].Contexts[1]
	if output := renderTasks([]taskReport{{taskStatus: cached.taskStatus}}); !strings.Contains(output, "openai (cached)") || strings.Contains(output, "whisper-1") || strings.Count(strings.TrimSpace(output), "\n") != 1 {
		t.Fatalf("table did not keep cached ASR input on one row:\n%s", output)
	}
}
