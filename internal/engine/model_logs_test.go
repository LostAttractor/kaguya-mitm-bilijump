// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
)

func TestModelIdentityThroughRecognition(t *testing.T) {
	for _, tc := range []struct {
		name, reported, want, content string
		status                        int
	}{
		{"resolved alias", `"provider/model-2026-09"`, "provider/model-2026-09", `{"ads":[]}`, 200},
		{"missing name", `null`, "configured-alias", `{"ads":[]}`, 200},
		{"blank name", `" \n "`, "configured-alias", `{"ads":[]}`, 200},
		{"malformed name", `{}`, "configured-alias", `{"ads":[]}`, 200},
		{"oversized name", `"` + strings.Repeat("x", 257) + `"`, "configured-alias", `{"ads":[]}`, 200},
		{"authentication failed", `null`, "configured-alias", "", 401},
		{"invalid model output", `"resolved-model"`, "resolved-model", "invalid JSON", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := testConfig(t)
			conf.Model = "configured-alias"
			p := newTestPlugin(t, conf)
			logger, hook := test.NewNullLogger()
			p.log = log.NewEntry(logger)
			startWorker(t, p, fixtureClient(t, func(r *http.Request) (*http.Response, error) {
				copy, err := r.GetBody()
				if err != nil {
					t.Error(err)
					return nil, err
				}
				defer copy.Close()
				var body struct{ Model string }
				if err := json.NewDecoder(copy).Decode(&body); err != nil || body.Model != conf.Model {
					t.Errorf("request lost configured model: %+v, %v", body, err)
				}
				response := jsonResponse(map[string]any{
					"model":   json.RawMessage(tc.reported),
					"choices": []any{map[string]any{"message": map[string]string{"content": tc.content}, "finish_reason": "stop"}},
				})
				response.StatusCode = tc.status
				return response, nil
			}, nil))
			state := p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 200})
			await(t, state.done)
			if state.Source != "model" || state.Model != tc.want || state.RequestedModel != conf.Model {
				t.Fatalf("source contract/model identity: %+v", state.taskStatus)
			}
			wantState := stateSuccess
			if tc.status != 200 || tc.content == "invalid JSON" {
				wantState = stateFailed
			}
			if state.State != wantState {
				t.Fatalf("model metadata affected result: %+v", state.taskStatus)
			}
			called := false
			for _, entry := range hook.AllEntries() {
				if entry.Message == "calling the model to identify ads" {
					called = true
					if entry.Data["source"] != conf.Model {
						t.Fatalf("call log lacks requested model: %+v", entry.Data)
					}
				}
			}
			if !called || hook.LastEntry().Data["source"] != tc.want {
				t.Fatalf("outcome log lacks actual model: %+v", hook.LastEntry())
			}
			if tc.want != conf.Model && hook.LastEntry().Data["requested_model"] != conf.Model {
				t.Fatalf("resolved model hid configured alias: %+v", hook.LastEntry())
			}
		})
	}
}
