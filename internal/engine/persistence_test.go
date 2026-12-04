// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya/component/plugin"
)

func newPersistencePlugin(t *testing.T, storage plugin.Storage, shared plugin.SharedStates, path string) *bilijump {
	t.Helper()
	conf := testConfig(t)
	conf.CacheFile, conf.Workers = path, 1
	p, err := newPlugin(t.Context(), conf, plugin.RuntimeServices{Storage: storage, SharedStates: shared, BodyMemory: testBodyMemory})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

// Call inside a synctest bubble so both maintenance timers start before advancing time.
func startPersistenceRun(t *testing.T, p *bilijump) (context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	p.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected persistence-test request: %s", r.URL)
		return nil, fmt.Errorf("persistence test has no network")
	})}
	go func() {
		defer close(done)
		if err := p.Run(ctx); err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		await(t, done)
	})
	synctest.Wait()
	return cancel, done
}

func addPersistenceResult(t *testing.T, p *bilijump, cid uint64) string {
	t.Helper()
	v := biliwire.Video{Aid: 100, CID: cid}
	p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 90})
	state := p.enqueue("192.0.2.1", "", v)
	if state == nil || state.State != stateSkipped || state.FinishedAt.IsZero() {
		t.Fatalf("short-video result was not completed: %+v", state)
	}
	return p.taskKey("192.0.2.1", "", v)
}

func requirePersistenceResults(t *testing.T, path string, want map[string]float64) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]cachedResult
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved) != len(want) {
		t.Fatalf("saved %d results, want %d", len(saved), len(want))
	}
	for key, duration := range want {
		got, ok := saved[key]
		if !ok || got.Duration != duration || !validResultAge(got, time.Now()) {
			t.Fatalf("saved result %s = %+v, want duration %v with a valid completion time", key, got, duration)
		}
	}
}

func requirePersistenceCookies(t *testing.T, storage plugin.Storage, want map[string]string) {
	t.Helper()
	raw, err := storage.Get(t.Context(), cookieStorageKey)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Version  int `json:"version"`
		Sessions map[string]struct {
			Cookie string `json:"cookie"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Version != 1 || len(saved.Sessions) != len(want) {
		t.Fatalf("saved Cookie snapshot = %+v, want %d sessions", saved, len(want))
	}
	for source, cookie := range want {
		if got := saved.Sessions[source].Cookie; got != cookie {
			t.Fatalf("saved Cookie for %s = %q, want %q", source, got, cookie)
		}
	}
}

func TestPersistenceRunBlockedCookieDoesNotDelayResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, resume := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		defer release() // Release before cleanup joins Run, including on assertion failure.
		storage := &blockingCookieStorage{Storage: cookieTestStorage(t), beforePut: sync.OnceFunc(func() {
			close(entered)
			<-resume
		})}
		path := filepath.Join(t.TempDir(), "results.json")
		p := newPersistencePlugin(t, storage, nil, path)
		selectTestCookie(p, "192.0.2.1", "SESSDATA=initial")
		first := addPersistenceResult(t, p, 200)
		cancel, done := startPersistenceRun(t, p)

		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-entered:
		default:
			t.Fatal("periodic Cookie save did not start")
		}
		requirePersistenceResults(t, path, map[string]float64{first: 90})

		second := addPersistenceResult(t, p, 201)
		selectTestCookie(p, "192.0.2.1", "SESSDATA=latest")
		time.Sleep(time.Second)
		synctest.Wait()
		requirePersistenceResults(t, path, map[string]float64{first: 90, second: 90})

		// Keep Run behind its drain boundary while an in-flight result becomes dirty.
		p.mu.Lock()
		cancel()
		state := p.entries[second]
		state.Duration = 91
		p.updateResultLocked(state)
		p.mu.Unlock()
		synctest.Wait()
		requirePersistenceResults(t, path, map[string]float64{first: 90, second: 91})
		select {
		case <-done:
			t.Fatal("Run returned before joining the blocked Cookie maintenance")
		default:
		}

		release()
		await(t, done)
		requirePersistenceCookies(t, storage.Storage, map[string]string{"192.0.2.1": "SESSDATA=latest"})
	})
}

func TestPersistenceRunBlockedResultsDoesNotDelayCookies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, resume := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		defer release()
		storage := cookieTestStorage(t)
		path := filepath.Join(t.TempDir(), "results.json")
		p := newPersistencePlugin(t, storage, nil, path)
		block := sync.OnceFunc(func() {
			close(entered)
			<-resume
		})
		p.results.state.write = func(path string, raw []byte) error {
			block()
			return writeCache(path, raw)
		}
		selectTestCookie(p, "192.0.2.1", "SESSDATA=initial")
		first := addPersistenceResult(t, p, 200)
		cancel, done := startPersistenceRun(t, p)

		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-entered:
		default:
			t.Fatal("periodic result save did not start")
		}
		requirePersistenceCookies(t, storage, map[string]string{"192.0.2.1": "SESSDATA=initial"})

		second := addPersistenceResult(t, p, 201)
		selectTestCookie(p, "192.0.2.1", "SESSDATA=updated")
		time.Sleep(time.Second)
		synctest.Wait()
		requirePersistenceCookies(t, storage, map[string]string{"192.0.2.1": "SESSDATA=updated"})

		p.mu.Lock()
		cancel()
		selectTestCookie(p, "192.0.2.1", "SESSDATA=final")
		p.mu.Unlock()
		synctest.Wait()
		requirePersistenceCookies(t, storage, map[string]string{"192.0.2.1": "SESSDATA=final"})
		select {
		case <-done:
			t.Fatal("Run returned before joining the blocked result maintenance")
		default:
		}

		release()
		await(t, done)
		requirePersistenceResults(t, path, map[string]float64{first: 90, second: 90})
	})
}

func TestPersistenceCloseWithoutRunReleasesResultsWhileCookieBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, resume := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		defer release()
		storage := &blockingCookieStorage{Storage: cookieTestStorage(t), beforePut: sync.OnceFunc(func() {
			close(entered)
			<-resume
		})}
		path := filepath.Join(t.TempDir(), "results.json")
		p := newPersistencePlugin(t, storage, nil, path)
		selectTestCookie(p, "192.0.2.1", "SESSDATA=final")
		key := addPersistenceResult(t, p, 200)
		done := make(chan struct{})
		go func() {
			defer close(done)
			if err := p.Close(); err != nil {
				t.Error(err)
			}
		}()
		synctest.Wait()
		select {
		case <-entered:
		default:
			t.Fatal("Close did not begin the Cookie lease's final save")
		}
		requirePersistenceResults(t, path, map[string]float64{key: 90})
		select {
		case <-done:
			t.Fatal("Close returned without joining both lease releases")
		default:
		}

		release()
		await(t, done)
		requirePersistenceCookies(t, storage.Storage, map[string]string{"192.0.2.1": "SESSDATA=final"})
	})
}

type persistenceCountingStorage struct {
	plugin.Storage
	gets, puts atomic.Int64
}

func (s *persistenceCountingStorage) Get(ctx context.Context, key string) ([]byte, error) {
	s.gets.Add(1)
	return s.Storage.Get(ctx, key)
}

func (s *persistenceCountingStorage) Put(ctx context.Context, key string, raw []byte) error {
	s.puts.Add(1)
	return s.Storage.Put(ctx, key, raw)
}

func TestPersistenceRunSharedGenerationsCoalesceRevisions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		storage := &persistenceCountingStorage{Storage: cookieTestStorage(t)}
		pool := sharedPool(t)
		path := filepath.Join(t.TempDir(), "results.json")
		first := newPersistencePlugin(t, storage, pool, path)
		next := newPersistencePlugin(t, storage, pool, path)
		if first.results.state != next.results.state {
			t.Fatal("generations did not acquire the same result core")
		}
		var resultWrites atomic.Int64
		first.results.state.write = func(path string, raw []byte) error {
			resultWrites.Add(1)
			return writeCache(path, raw)
		}
		cancelFirst, firstDone := startPersistenceRun(t, first)
		cancelNext, nextDone := startPersistenceRun(t, next)
		if got := storage.gets.Load(); got != 1 {
			t.Fatalf("shared Cookie storage read %d times, want 1", got)
		}
		selectTestCookie(first, "192.0.2.1", "SESSDATA=first")
		selectTestCookie(next, "192.0.2.2", "SESSDATA=next")
		if got := selectTestCookie(next, "192.0.2.1"); got != "SESSDATA=first" {
			t.Fatalf("generations did not share captured Cookies: %q", got)
		}
		a, b := addPersistenceResult(t, first, 200), addPersistenceResult(t, next, 201)
		if storage.puts.Load() != 0 || resultWrites.Load() != 0 {
			t.Fatal("state saved before the first maintenance interval")
		}

		for range 2 {
			time.Sleep(time.Second)
			synctest.Wait()
			if storage.puts.Load() != 1 || resultWrites.Load() != 1 {
				t.Fatalf("periodic saves did not coalesce revisions: Cookies=%d results=%d", storage.puts.Load(), resultWrites.Load())
			}
			requirePersistenceCookies(t, storage.Storage, map[string]string{"192.0.2.1": "SESSDATA=first", "192.0.2.2": "SESSDATA=next"})
			requirePersistenceResults(t, path, map[string]float64{a: 90, b: 90})
		}

		selectTestCookie(first, "192.0.2.1", "SESSDATA=latest-first")
		selectTestCookie(next, "192.0.2.2", "SESSDATA=latest-next")
		c, d := addPersistenceResult(t, first, 202), addPersistenceResult(t, next, 203)
		time.Sleep(time.Second)
		synctest.Wait()
		requirePersistenceCookies(t, storage.Storage, map[string]string{"192.0.2.1": "SESSDATA=latest-first", "192.0.2.2": "SESSDATA=latest-next"})
		requirePersistenceResults(t, path, map[string]float64{a: 90, b: 90, c: 90, d: 90})
		cancelFirst()
		cancelNext()
		await(t, firstDone)
		await(t, nextDone)
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		if err := next.Close(); err != nil {
			t.Fatal(err)
		}
		if storage.gets.Load() != 1 || storage.puts.Load() != 2 || resultWrites.Load() != 2 {
			t.Fatalf("shutdown reread or rewrote shared revisions: reads=%d Cookies=%d results=%d", storage.gets.Load(), storage.puts.Load(), resultWrites.Load())
		}
	})
}
