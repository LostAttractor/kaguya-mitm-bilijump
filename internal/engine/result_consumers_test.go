// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"io"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	log "github.com/sirupsen/logrus"
)

type resultConsumerHook struct{ fire func(*log.Entry) }

func (resultConsumerHook) Levels() []log.Level { return log.AllLevels }
func (h resultConsumerHook) Fire(entry *log.Entry) error {
	h.fire(entry)
	return nil
}

func TestCloudWriteUsesSharedRecordValidity(t *testing.T) {
	for _, tc := range []struct{ action, event string }{
		{"local-evict", "recognition completed"},
		{"shared-evict", "recognition completed"},
		{"revise", "recognition completed"},
		{"shared-evict", "saving recognition result to shared cache"},
		{"invalidate", "saving recognition result to shared cache"},
	} {
		t.Run(tc.action+"/"+tc.event, func(t *testing.T) {
			conf := cloudTestConfig(t)
			conf.CacheFile = filepath.Join(t.TempDir(), "results.json")
			p := newTestPlugin(t, conf)
			v := biliwire.Video{Aid: 100, CID: 200}
			key := p.taskKey("client", "", v)
			state := p.enqueue("client", "", v)
			acted := false
			logger := log.New()
			logger.SetOutput(io.Discard)
			logger.AddHook(resultConsumerHook{fire: func(entry *log.Entry) {
				if acted || entry.Message != tc.event {
					return
				}
				acted = true
				switch tc.action {
				case "revise":
					p.recordMetadata("client", "", v, observedMetadata{Duration: fixtureDuration + 5})
					return
				case "invalidate":
					p.recordMetadata("client", "", v, observedMetadata{Duration: 290})
					return
				}
				p.mu.Lock()
				if tc.action == "shared-evict" {
					evictResultPayload(p.results, key)
				} else {
					delete(p.entries, key)
				}
				p.mu.Unlock()
			}})
			p.log = log.NewEntry(logger)
			writes := 0
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
				return modelResponse(`{"ads":[{"start_time":280,"end_time":295}]}`), nil
			}, nil)
			client.Transport = cacheTransport(t, func(_ *http.Request, query cacheQuery) (*http.Response, error) {
				if query.SQL != cloudSelectSQL {
					writes++
				}
				return d1Response(), nil
			}, client.Transport)
			p.runTask(t.Context(), client, <-p.queue)
			if !acted || state.result == nil {
				t.Fatal("fixture did not change a published result before writeback")
			}
			if tc.action == "shared-evict" || tc.action == "invalidate" {
				if writes != 0 || state.CloudWrite != skipInvalidResult || p.cloud.Pending != 0 || p.cloud.WriteFailed != 0 {
					t.Fatalf("revoked in-flight result was uploaded: writes=%d state=%+v cloud=%+v", writes, state.snapshot(), p.cloud)
				}
			} else if writes != 1 || state.CloudWrite != "saved" || p.cloud.Pending != 0 || p.cloud.Written != 1 {
				t.Fatalf("valid shared record was not uploaded: writes=%d state=%+v cloud=%+v", writes, state.snapshot(), p.cloud)
			}
		})
	}
}
