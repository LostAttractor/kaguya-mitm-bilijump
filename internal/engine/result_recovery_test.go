// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	log "github.com/sirupsen/logrus"
)

func TestResultRestoreFailureNeverWritesBeforeMerge(t *testing.T) {
	for _, dirty := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "cache.json")
		pool := sharedPool(t)
		old, changed, revoked := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
		original := testCachedResult([]timeline.Segment{}, 240, time.Hour)
		seed, err := json.Marshal(map[string]cachedResult{old: original, changed: original, revoked: original})
		if err != nil {
			t.Fatal(err)
		}
		seed = append(seed, '\n') // A clean restored snapshot must not even be reformatted.
		if err := os.WriteFile(path, []byte("incomplete"), 0600); err != nil {
			t.Fatal(err)
		}
		first := openTestResultLease(t, path, pool, 5, 24*time.Hour)
		first.load()
		var live *resultRecord
		if dirty {
			live = first.publish(changed, testCachedResult([]timeline.Segment{}, 300, time.Hour))
			first.invalidate(first.publish(revoked, original))
		}
		if first.Flush() == nil || first.Close() == nil {
			t.Fatal("unreadable baseline accepted")
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != "incomplete" {
			t.Fatalf("overwrote unreadable baseline: %q %v", raw, err)
		}
		next := openTestResultLease(t, path, pool, 5, 24*time.Hour)
		next.load()
		if err := os.WriteFile(path, seed, 0600); err != nil {
			t.Fatal(err)
		}
		if err := next.Flush(); err != nil {
			t.Fatal(err)
		}
		ref := next.lookup(old, time.Now())
		if ref == nil || !ref.Expires.Equal(original.Expires) || !ref.CompletedAt.Equal(original.CompletedAt) {
			t.Fatal("lost or renewed untouched disk result")
		}
		if dirty {
			if live == nil || next.lookup(changed, time.Now()) != live || next.lookup(revoked, time.Now()) != nil {
				t.Fatal("restoration replaced or revived an in-memory result")
			}
			requirePersistenceResults(t, path, map[string]float64{old: 240, changed: 300})
		} else if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, seed) {
			t.Fatal("clean restore changed original bytes")
		}
	}
}

func TestResultRestoreJournalOverflowPreservesBothSources(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "cache.json")
		// Reading a directory fails even when the tests run as root.
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		cache := openTestResultLease(t, path, sharedPool(t), 1, time.Hour)
		cache.load()
		a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
		live := testCachedResult([]timeline.Segment{}, 300, time.Hour)
		for _, key := range []string{a, b} {
			cache.invalidate(cache.publish(key, live))
		}
		ref := cache.publish(c, live)
		old := testCachedResult([]timeline.Segment{}, 200, time.Minute)
		seed, err := json.Marshal(map[string]cachedResult{b: old, c: old})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, seed, 0600); err != nil {
			t.Fatal(err)
		}
		if cache.Flush() == nil || cache.lookup(b, time.Now()) != nil || ref == nil || cache.lookup(c, time.Now()) != ref {
			t.Fatal("ambiguous disk keys hid a newer shared publication or revived a removal")
		}
		if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, seed) {
			t.Fatal("overflow destroyed the unrelated baseline")
		}
		time.Sleep(time.Minute)
		if err := cache.Flush(); err != nil {
			t.Fatal(err)
		}
		requirePersistenceResults(t, path, map[string]float64{c: 300})
	})
}

func TestASRResultCoverageAcrossDurationChanges(t *testing.T) {
	for _, mode := range []string{"memory", "shared", "disk", "during model", "during write", "evicted during write"} {
		t.Run(mode, func(t *testing.T) {
			conf := cloudTestConfig(t)
			pool := sharedPool(t)
			if mode == "shared" || mode == "disk" {
				conf.CacheFile = filepath.Join(t.TempDir(), "results.json")
			}
			generation := func() *bilijump {
				p, err := newPlugin(t.Context(), conf, plugin.RuntimeServices{SharedStates: pool, BodyMemory: testBodyMemory})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = p.Close() })
				return p
			}
			p := generation()
			v := biliwire.Video{Aid: 100, CID: 200}
			key := p.taskKey("client", "", v)
			p.recordMetadata("client", "", v, observedMetadata{Duration: 300})
			seedASRTranscript(p, key, 300)
			grow := func() { p.recordMetadata("client", "", v, observedMetadata{Duration: 720}) }
			duringWrite := strings.HasSuffix(mode, "during write")
			if duringWrite {
				logger := log.New()
				logger.SetOutput(io.Discard)
				logger.AddHook(resultConsumerHook{fire: func(e *log.Entry) {
					if e.Message == "saving recognition result to shared cache" {
						if mode == "evicted during write" {
							p.mu.Lock()
							delete(p.entries, key)
							p.mu.Unlock()
						}
						grow()
					}
				}})
				p.log = log.NewEntry(logger)
			}
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
				if mode == "during model" {
					grow()
				}
				return modelResponse(`{"ads":[{"start_time":10,"end_time":20}]}`), nil
			}, nil)
			writes := 0
			client.Transport = cacheTransport(t, func(_ *http.Request, q cacheQuery) (*http.Response, error) {
				if q.SQL == cloudUpsertSQL {
					writes++
					var data string
					var result cachedResult
					if json.Unmarshal(q.Params[3], &data) != nil || json.Unmarshal([]byte(data), &result) != nil || result.ASREndMS != 300000 {
						t.Fatal("cloud write lost the actual ASR coverage")
					}
				}
				return d1Response(), nil
			}, client.Transport)
			state := p.enqueueKey(key, "", v, 0)
			p.runTask(t.Context(), client, <-p.queue)
			expires := state.expires
			if mode != "during model" && !duringWrite {
				if state.State != stateSuccess || writes != 1 {
					t.Fatal("whole ASR result not published")
				}
				old := state.result
				if mode == "disk" {
					if err := p.Close(); err != nil {
						t.Fatal(err)
					}
				}
				if mode != "memory" {
					p = generation()
					state = p.enqueueKey(key, "", v, 0)
					if state.State != stateSuccess || state.RecognitionWindow.End != 300000 || !state.expires.Equal(expires) {
						t.Fatal("cache hit lost coverage or renewed result")
					}
				}
				grow()
				if old.Valid() {
					t.Fatal("older generation still holds a whole result")
				}
			} else if writes != 0 || p.cloud.Pending != 0 {
				t.Fatalf("partial result uploaded: %+v", p.cloud)
			}
			if state.State != statePartial || state.result != nil || len(state.blocks) != 1 || state.blocks[0].window.End != 300000 || !state.blocks[0].expires.Equal(expires) {
				t.Fatalf("lost bounded coverage: %+v", state.snapshot())
			}
			if next := p.enqueueKey(key, "", v, 360000); next == state || next.State != stateQueued || next.position != 360000 {
				t.Fatal("unrecognized tail not queued")
			}
			if p.results.lookup(key, time.Now()) != nil {
				t.Fatal("growth left a whole-video cache hit")
			}
			if conf.CacheFile != "" {
				if err := p.results.Flush(); err != nil {
					t.Fatal(err)
				}
				requirePersistenceResults(t, conf.CacheFile, nil)
			}
		})
	}
}

func TestASRMarkedResultsRequireKnownCoveredDuration(t *testing.T) {
	for _, duration := range []float64{0, 300, 720} {
		conf := cloudTestConfig(t)
		conf.APIURL, conf.APIKey, conf.Model = "", "", ""
		p := newTestPlugin(t, conf)
		v := biliwire.Video{Aid: 100, CID: 200}
		p.recordMetadata("client", "", v, observedMetadata{Duration: duration})
		client := &http.Client{Transport: cacheTransport(t, func(*http.Request, cacheQuery) (*http.Response, error) {
			return d1Response(map[string]any{"data": `{"ads":[],"asr_end_ms":300000}`}), nil
		}, roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("metadata unavailable") }))}
		state := p.enqueue("client", "", v)
		p.runTask(t.Context(), client, <-p.queue)
		if (state.State == stateSuccess) != (duration == 300) || (p.cloud.Hits == 1) != (duration == 300) {
			t.Fatalf("duration %v: %+v", duration, state.snapshot())
		}
		if state.State == stateSuccess {
			p.recordMetadata("client", "", v, observedMetadata{Duration: 720})
			if next := p.enqueueKey(p.taskKey("client", "", v), "", v, 360000); next == state || next.State != stateQueued {
				t.Fatal("cloud hit hid new tail")
			}
		}
		cache := newTestResultCache(t, 4)
		key := strings.Repeat("a", 64)
		result := testCachedResult([]timeline.Segment{}, duration, time.Hour)
		result.ASREndMS = 300000
		raw, err := json.Marshal(map[string]cachedResult{key: result})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cache.state.path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		fresh := openTestResultLease(t, cache.state.path, nil, 4, time.Hour)
		fresh.load()
		if (fresh.lookup(key, time.Now()) != nil) != (duration == 300) {
			t.Fatalf("marked disk result accepted with duration %v", duration)
		}
	}
}
