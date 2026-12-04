// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/pluginhost"
)

func TestResultCachePersistsBoundedRecentSubset(t *testing.T) {
	cache := newTestResultCache(t, 8192)
	ads := make([]timeline.Segment, timeline.MaxSegments)
	for i := range ads {
		ads[i] = timeline.Segment{Start: float64(i * 2), End: float64(i*2 + 1)}
	}
	const count = 1200
	refs := make([]*resultRecord, 0, count)
	for i := range count {
		ref := cache.publish(fmt.Sprintf("%064x", i), testCachedResult(ads, 720, time.Hour))
		if ref == nil {
			t.Fatal("valid publication rejected")
		}
		refs = append(refs, ref)
	}
	for _, ref := range refs {
		if ref.Valid() != (cache.state.entries[ref.key] == ref) {
			t.Fatal("record validity disagrees with bounded cache membership")
		}
	}
	if err := cache.Flush(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(cache.state.path)
	if err != nil || len(raw) > maxCacheBytes {
		t.Fatalf("invalid snapshot size=%d err=%v", len(raw), err)
	}
	var data map[string]cachedResult
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 || len(data) >= count || len(data[fmt.Sprintf("%064x", count-1)].Ads) != timeline.MaxSegments {
		t.Fatalf("expected a complete recent subset, got %d results", len(data))
	}
	if _, found := data[fmt.Sprintf("%064x", 0)]; found {
		t.Fatal("oldest result displaced a more recent result")
	}
	restored, err := openResultCache(t.Context(), cache.state.path, nil, nil, 8192, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	restored.load()
	got := restored.lookup(fmt.Sprintf("%064x", count-1), time.Now())
	if got == nil || !reflect.DeepEqual(got.Result().Ads, ads) {
		t.Fatal("bounded snapshot did not round-trip")
	}
}

func TestResultCacheEvictionIsDeterministic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newTestResultCache(t, 2)
		result := testCachedResult([]timeline.Segment{}, 720, time.Hour)
		for _, key := range []string{"c", "b", "a"} {
			cache.publish(strings.Repeat(key, 64), result)
		}
		if len(cache.state.entries) != 2 {
			t.Fatal("entry budget not enforced")
		}
		if _, ok := cache.state.entries[strings.Repeat("c", 64)]; ok {
			t.Fatal("equal recency did not use the stable key tie-break")
		}
	})
}

func TestResultCacheSnapshotDoesNotAcknowledgeConcurrentChanges(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%v", fail), func(t *testing.T) {
			cache := newTestResultCache(t, 16)
			started, unblock := make(chan struct{}), make(chan struct{})
			unblockWrite := sync.OnceFunc(func() { close(unblock) })
			defer unblockWrite()
			var calls atomic.Int32
			cache.state.write = func(path string, raw []byte) error {
				if calls.Add(1) == 1 {
					close(started)
					<-unblock
					if fail {
						return errors.New("sensitive filesystem detail")
					}
				}
				return writeCache(path, raw)
			}
			result := testCachedResult([]timeline.Segment{}, 720, time.Hour)
			cache.publish(strings.Repeat("a", 64), result)
			done := make(chan error, 1)
			go func() { done <- cache.Flush() }()
			await(t, started)
			cache.publish(strings.Repeat("b", 64), result)
			unblockWrite()
			err := <-done
			if (err != nil) != fail || err != nil && strings.Contains(err.Error(), "sensitive") {
				t.Fatalf("unexpected flush error: %v", err)
			}
			if cache.state.saved == cache.state.revision {
				t.Fatal("old snapshot acknowledged a newer result")
			}
			if err := cache.Flush(); err != nil || cache.state.saved != cache.state.revision {
				t.Fatalf("newer result was not retried: %v", err)
			}
			raw, err := os.ReadFile(cache.state.path)
			var data map[string]cachedResult
			if err != nil || json.Unmarshal(raw, &data) != nil || len(data) != 2 {
				t.Fatalf("concurrent result missing: %s %v", raw, err)
			}
		})
	}
}

func TestResultCacheFailedFinalSaveSurvivesReacquire(t *testing.T) {
	var pool pluginhost.StatePool
	t.Cleanup(func() { _ = pool.Close() })
	path := filepath.Join(t.TempDir(), "results.json")
	cache, err := openResultCache(t.Context(), path, &pool, nil, 16, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cache.load()
	key := strings.Repeat("a", 64)
	ref := cache.publish(key, testCachedResult([]timeline.Segment{}, 720, time.Hour))
	cache.state.write = func(string, []byte) error { return errors.New("cannot write") }
	if err := cache.Close(); err == nil {
		t.Fatal("final save unexpectedly succeeded")
	}
	if !ref.Valid() {
		t.Fatal("failed final save revoked the pending in-memory result")
	}
	next, err := openResultCache(t.Context(), path, &pool, nil, 16, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	next.load()
	if next.state != cache.state || next.state.closed {
		t.Fatal("failed final save lost the only current state")
	}
	got := next.lookup(key, time.Now())
	if got != ref {
		t.Fatal("reacquisition restored stale disk instead of pending memory")
	}
	next.state.write = writeCache
	if err := next.Flush(); err != nil {
		t.Fatal(err)
	}
}

func TestResultPersistenceDoesNotBlockRequestsOrRecognition(t *testing.T) {
	conf := testConfig(t)
	conf.Workers, conf.CacheFile = 1, filepath.Join(t.TempDir(), "cache.json")
	p := newTestPlugin(t, conf)
	started, unblock := make(chan struct{}), make(chan struct{})
	unblockWrite := sync.OnceFunc(func() { close(unblock) })
	defer unblockWrite()
	var writes atomic.Int32
	p.results.state.write = func(path string, raw []byte) error {
		if writes.Add(1) == 1 {
			close(started)
			<-unblock
		}
		return writeCache(path, raw)
	}
	stop := startWorker(t, p, fixtureClient(t, func(*http.Request) (*http.Response, error) {
		return modelResponse(`{"ads":[]}`), nil
	}, nil))
	v := biliwire.Video{Aid: 100, CID: 200}
	state := p.enqueue("client", "", v)
	await(t, state.done)
	flushed := make(chan struct{})
	go func() { _ = p.results.Flush(); close(flushed) }()
	await(t, started)
	progressed := make(chan struct{})
	go func() {
		p.recordMetadata("client", "", v, observedMetadata{Duration: 721})
		short := biliwire.Video{Aid: 100, CID: 300}
		p.recordMetadata("client", "", short, observedMetadata{Duration: 90})
		p.enqueue("client", "", short)
		close(progressed)
	}()
	defer func() { unblockWrite(); await(t, flushed); stop() }()
	await(t, progressed)
	next := p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 201})
	await(t, next.done)
	if next.State != stateSuccess {
		t.Fatalf("next recognition blocked or failed: %+v", next.snapshot())
	}
}

func TestResultCacheRejectsKnownDurationAndLateInvalidation(t *testing.T) {
	conf := testConfig(t)
	conf.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	p := newTestPlugin(t, conf)
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "", v)
	raw := fmt.Sprintf(`{%q:{"ads":[{"start_time":290,"end_time":600}],"duration":300,"completed_at":%q,"expires":%q}}`, key, time.Now().Format(time.RFC3339Nano), time.Now().Add(time.Hour).Format(time.RFC3339Nano))
	if err := os.WriteFile(conf.CacheFile, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	p.results.load()
	if ref := p.results.lookup(key, time.Now()); ref != nil {
		t.Fatal("out-of-bounds disk result was accepted")
	}
	state := cacheDanmakuAds(t, p, "client", "", 200, []timeline.Segment{{Start: 290, End: 600}})
	p.recordMetadata("client", "", v, observedMetadata{Duration: 720})
	ref := p.results.lookup(key, time.Now())
	if ref == nil {
		t.Fatal("valid completed result was not published")
	}
	p.recordMetadata("client", "", v, observedMetadata{Duration: 300})
	if ref.Valid() {
		t.Fatal("late invalidation retained a deliverable result")
	}
	if got := p.results.lookup(key, time.Now()); got != nil {
		t.Fatal("late invalidation retained a persistable result")
	}
	if state.State != stateSuccess || len(state.ads) != 1 || state.ads[0].End != 600 {
		t.Fatal("late validation changed the completed recognition result")
	}
}

func TestInvalidatedSharedResultCannotBeReadmittedByLocalHit(t *testing.T) {
	var pool pluginhost.StatePool
	t.Cleanup(func() { _ = pool.Close() })
	path := filepath.Join(t.TempDir(), "results.json")
	a, b := newPersistencePlugin(t, nil, &pool, path), newPersistencePlugin(t, nil, &pool, path)
	v := biliwire.Video{Aid: 100, CID: 200}
	key := a.taskKey("client", "", v)
	a.results.load()
	a.results.publish(key, testCachedResult([]timeline.Segment{{Start: 290, End: 600}}, 720, time.Hour))
	left, right := a.enqueue("client", "", v), b.enqueue("client", "", v)
	if left == nil || right == nil || left.result == nil || right.result == nil || left.result != right.result {
		t.Fatal("fixture did not create two views of the same result")
	}
	a.recordMetadata("client", "", v, observedMetadata{Duration: 300})
	if left.result.Valid() || right.result.Valid() {
		t.Fatal("metadata invalidation did not revoke both generations")
	}
	if next := b.enqueue("client", "", v); next == nil || next == right || next.State != stateQueued || len(b.queue) != 1 {
		t.Fatal("a revoked local result prevented normal requeue")
	}
	if ref := a.results.lookup(key, time.Now()); ref != nil {
		t.Fatal("a stale local hit readmitted a revoked payload")
	}
	if right.playbackPolicy().mode != skipInvalidResult {
		t.Fatal("revoked local view remained available for delivery")
	}
}

func TestOlderPrivateMetadataCannotOverwriteSharedRevision(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var pool pluginhost.StatePool
		t.Cleanup(func() { _ = pool.Close() })
		path := filepath.Join(t.TempDir(), "results.json")
		old, current := newPersistencePlugin(t, nil, &pool, path), newPersistencePlugin(t, nil, &pool, path)
		v := biliwire.Video{Aid: 100, CID: 200}
		key := old.taskKey("client", "", v)
		old.results.load()
		initial := testCachedResult([]timeline.Segment{{Start: 0, End: 250}}, 720, time.Hour)
		old.results.publish(key, initial)
		old.recordMetadata("client", "", v, observedMetadata{Duration: 720})
		latest := current.enqueue("client", "", v)
		current.recordMetadata("client", "", v, observedMetadata{Duration: 300})
		if latest == nil || latest.Duration != 300 || latest.playbackPolicy().mode != skipAdvertisement {
			t.Fatal("fixture did not create the newer manual result")
		}
		restored := old.enqueue("client", "", v)
		if restored == nil || restored.Duration != 300 || restored.playbackPolicy().mode != skipAdvertisement {
			t.Fatal("older private metadata overwrote the newer shared duration")
		}
		got := old.results.lookup(key, time.Now())
		if got == nil || got.Result().Duration != 300 || !got.Result().CompletedAt.Equal(initial.CompletedAt) {
			t.Fatal("restoration rewrote the shared revision or renewed completion age")
		}
		current.recordMetadata("client", "", v, observedMetadata{Duration: 200})
		if restored.result.Valid() || latest.result.Valid() {
			t.Fatal("new out-of-bounds metadata did not revoke the current shared revision")
		}
		old.recordMetadata("client", "", v, observedMetadata{Duration: 720})
		if restored.result.Valid() || latest.result.Valid() || old.results.lookup(key, time.Now()) != nil || restored.playbackPolicy().mode != skipInvalidResult {
			t.Fatal("fresh metadata revived a revoked shared record")
		}
		if next := old.enqueue("client", "", v); next == nil || next == restored || next.State != stateQueued {
			t.Fatal("fresh metadata prevented a new recognition after revocation")
		}
	})
}

func TestLongerMetadataDoesNotPersistShortSkipAsNoAds(t *testing.T) {
	for _, restored := range []bool{false, true} {
		t.Run(fmt.Sprintf("restored=%v", restored), func(t *testing.T) {
			conf := testConfig(t)
			conf.CacheFile = filepath.Join(t.TempDir(), "cache.json")
			p := newTestPlugin(t, conf)
			v := biliwire.Video{Aid: 100, CID: 200}
			p.recordMetadata("client", "", v, observedMetadata{Duration: 90})
			if state := p.enqueue("client", "", v); state.State != stateSkipped {
				t.Fatal("fixture did not skip a short video")
			}
			if restored {
				if err := p.Close(); err != nil {
					t.Fatal(err)
				}
				p = newTestPlugin(t, conf)
			}
			p.recordMetadata("client", "", v, observedMetadata{Duration: 720})
			if state := p.enqueue("client", "", v); state.State != stateQueued {
				t.Fatalf("longer video was not queued: %+v", state.snapshot())
			}
			if err := p.results.Flush(); err != nil {
				t.Fatal(err)
			}
			next := newTestPlugin(t, conf)
			if state := next.enqueue("client", "", v); state.State != stateQueued {
				t.Fatalf("short skip became a durable no-ad success: %+v", state.snapshot())
			}
		})
	}
}

func TestSharedSuccessSupersedesLocalFailure(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired=%v", expired), func(t *testing.T) {
			var pool pluginhost.StatePool
			t.Cleanup(func() { _ = pool.Close() })
			path := filepath.Join(t.TempDir(), "results.json")
			failed, successful := newPersistencePlugin(t, nil, &pool, path), newPersistencePlugin(t, nil, &pool, path)
			v := biliwire.Video{Aid: 100, CID: 200}
			key := failed.taskKey("client", "", v)
			state := failed.enqueue("client", "", v)
			failed.runTask(t.Context(), fixtureClient(t, func(*http.Request) (*http.Response, error) {
				return modelResponse("invalid model result"), nil
			}, nil), <-failed.queue)
			if state.State != stateFailed {
				t.Fatal("fixture did not fail recognition")
			}
			progress := failed.beginDanmaku(key, clientAirborne)
			chapters := failed.beginDanmaku(key, clientChapters)
			before := failed.totals
			if expired {
				state.expires = time.Now().Add(-time.Second)
			}
			successful.enqueue("client", "", v)
			successful.runTask(t.Context(), fixtureClient(t, func(*http.Request) (*http.Response, error) {
				return modelResponse(`{"ads":[]}`), nil
			}, nil), <-successful.queue)
			restored := failed.enqueue("client", "", v)
			if restored == state || restored.State != stateSuccess || restored.Source != "cache" || len(failed.queue) != 0 {
				t.Fatalf("failure hid shared success: %+v", restored.snapshot())
			}
			if restored.danmaku != [2]*danmakuProgress{progress, chapters} || progress.owner != restored || chapters.owner != restored || failed.totals != before {
				t.Fatal("restoring success lost delivery ownership or recounted an attempt")
			}
		})
	}
}

func TestLocalResultHitsRefreshSharedRecency(t *testing.T) {
	conf := testConfig(t)
	conf.Workers, conf.QueueSize, conf.CacheEntries = 1, 1, 2
	conf.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	p := newTestPlugin(t, conf)
	client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
		return modelResponse(`{"ads":[]}`), nil
	}, nil)
	for _, cid := range []uint64{200, 201} {
		v := biliwire.Video{Aid: 100, CID: cid}
		p.recordMetadata("client", "", v, observedMetadata{Duration: fixtureDuration})
		p.enqueue("client", "", v)
		p.runTask(t.Context(), client, <-p.queue)
	}
	a := p.taskKey("client", "", biliwire.Video{Aid: 100, CID: 200})
	b := p.taskKey("client", "", biliwire.Video{Aid: 100, CID: 201})
	core := p.results.state
	for i, key := range []string{a, b} {
		record := core.entries[key]
		record.used = time.Now().Add(time.Duration(i-2) * time.Hour)
		core.entries[key] = record
	}
	p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 200})
	v := biliwire.Video{Aid: 100, CID: 202}
	p.recordMetadata("client", "", v, observedMetadata{Duration: fixtureDuration})
	p.enqueue("client", "", v)
	p.runTask(t.Context(), client, <-p.queue)
	if _, ok := core.entries[a]; !ok {
		t.Fatal("shared cache evicted the hot local result")
	}
	if _, ok := core.entries[b]; ok {
		t.Fatal("shared cache kept the cold result instead")
	}
	core.mu.Lock()
	core.removeLocked(a)
	core.mu.Unlock()
	if state := p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 200}); state == nil || state.State != stateQueued {
		t.Fatal("removed result was not queued for recognition")
	}
	if _, ok := core.entries[a]; ok {
		t.Fatal("local reuse readmitted a removed result before recognition")
	}
}

func TestExpiredDurationTaskCannotOverwriteReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conf := cloudTestConfig(t)
		conf.CacheFile = filepath.Join(t.TempDir(), "results.json")
		p := newTestPlugin(t, conf)
		v := biliwire.Video{Aid: 100, CID: 200}
		key := p.taskKey("client", "", v)
		p.results.load()
		p.results.publish(key, testCachedResult([]timeline.Segment{{Start: 10, End: 20}}, 0, time.Second))
		old := p.enqueue("client", "", v)
		lookup := <-p.queue
		started, unblock, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
		unblockLookup := sync.OnceFunc(func() { close(unblock) })
		defer unblockLookup()
		go func() {
			p.runTask(t.Context(), &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				close(started)
				<-unblock
				return policyMetadata(720), nil
			})}, lookup)
			close(finished)
		}()
		<-started
		time.Sleep(2 * time.Second)
		current := p.enqueue("client", "", v)
		if current == old || current.State != stateQueued {
			t.Fatal("expired entry was not replaced")
		}
		p.runTask(t.Context(), &http.Client{Transport: cacheTransport(t, func(*http.Request, cacheQuery) (*http.Response, error) {
			return d1Response(map[string]any{"data": `{"ads":[]}`}), nil
		}, nil)}, <-p.queue)
		unblockLookup()
		<-finished
		got := p.results.lookup(key, time.Now())
		if got == nil || got.Result().Ads == nil || len(got.Result().Ads) != 0 || p.entries[key] != current {
			t.Fatal("late duration lookup discarded the replacement result")
		}
	})
}

func TestRejectedRestoredShortVideoDoesNotEvict(t *testing.T) {
	conf := testConfig(t)
	conf.Workers, conf.QueueSize, conf.CacheEntries = 1, 1, 2
	conf.CacheFile = filepath.Join(t.TempDir(), "results.json")
	p := newTestPlugin(t, conf)
	v := biliwire.Video{Aid: 100, CID: 300}
	key := p.taskKey("client", "", v)
	p.results.load()
	p.results.publish(key, testCachedResult([]timeline.Segment{}, 90, time.Hour))
	old := &entry{State: stateSuccess, done: make(chan struct{}), used: time.Now().Add(-time.Hour)}
	close(old.done)
	queued := &entry{State: stateQueued, done: make(chan struct{})}
	p.entries["old"], p.entries["queued"] = old, queued
	p.queue <- job{key: "queued", entry: queued}
	p.recordMetadata("client", "", v, observedMetadata{Duration: 720})
	if p.enqueue("client", "", v) != nil || p.entries["old"] != old || p.entries["queued"] != queued || len(p.entries) != 2 {
		t.Fatal("unusable restored skip evicted a result before retry was accepted")
	}
	if p.results.lookup(key, time.Now()) != nil {
		t.Fatal("rejected restoration retained an unusable shared result")
	}
}

func TestQueueRejectionDoesNotEvictCompletedResult(t *testing.T) {
	for _, short := range []bool{false, true} {
		t.Run(fmt.Sprintf("short=%v", short), func(t *testing.T) {
			conf := testConfig(t)
			conf.Workers, conf.QueueSize, conf.CacheEntries = 1, 1, 2
			p := newTestPlugin(t, conf)
			old := &entry{State: stateSuccess, done: make(chan struct{}), used: time.Now().Add(-time.Hour)}
			close(old.done)
			queued := &entry{State: stateQueued, done: make(chan struct{})}
			p.entries["old"], p.entries["queued"] = old, queued
			p.queue <- job{key: "queued", entry: queued}
			v := biliwire.Video{Aid: 100, CID: 300}
			if short {
				p.recordMetadata("client", "", v, observedMetadata{Duration: 90})
				state := p.enqueue("client", "", v)
				if state == nil || state.State != stateSkipped || len(p.queue) != 1 || p.entries["old"] != nil {
					t.Fatal("short video did not commit its bounded replacement")
				}
				return
			}
			if p.enqueue("client", "", v) != nil || p.entries["old"] != old || p.entries["queued"] != queued || len(p.entries) != 2 {
				t.Fatal("rejected work changed the existing cache")
			}
			<-p.queue
			if p.enqueue("client", "", v) == nil || p.entries["old"] != nil || p.entries["queued"] != queued || len(p.entries) != 2 {
				t.Fatal("accepted work did not evict exactly one completed result")
			}
		})
	}
}
