// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"encoding/json/v2"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/component/pluginhost"
)

func openTestResultLease(t *testing.T, path string, shared plugin.SharedStates, limit int, ttl time.Duration) *resultCacheLease {
	t.Helper()
	lease, err := openResultCache(t.Context(), path, shared, nil, limit, ttl)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	return lease
}

func newTestResultCache(t *testing.T, limit int) *resultCacheLease {
	t.Helper()
	cache := openTestResultLease(t, filepath.Join(t.TempDir(), "results.json"), nil, limit, 24*time.Hour)
	cache.load()
	return cache
}

func testCachedResult(ads []timeline.Segment, duration float64, lifetime time.Duration) cachedResult {
	now := time.Now()
	return cachedResult{Ads: ads, Duration: duration, CompletedAt: now, Expires: now.Add(lifetime)}
}

func evictResultPayload(cache *resultCacheLease, key string) {
	cache.state.mu.Lock()
	cache.state.removeLocked(key)
	cache.state.mu.Unlock()
}

func TestResultRecordsAreSharedUntilLastLeaseCloses(t *testing.T) {
	var pool pluginhost.StatePool
	t.Cleanup(func() { _ = pool.Close() })
	path := filepath.Join(t.TempDir(), "results.json")
	first := openTestResultLease(t, path, &pool, 2, 24*time.Hour)
	second := openTestResultLease(t, path, &pool, 2, 24*time.Hour)
	first.load()
	second.load()
	key := strings.Repeat("a", 64)
	record := first.publish(key, testCachedResult([]timeline.Segment{}, 720, time.Hour))
	if record == nil || second.lookup(key, time.Now()) != record {
		t.Fatal("generations did not share the same record")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if !record.Valid() || second.lookup(key, time.Now()) != record {
		t.Fatal("closing one generation revoked the shared record")
	}
	used := record.used
	first.touch(record, time.Now().Add(time.Minute))
	first.invalidate(record)
	if first.revise(record, 721) != nil || !record.Valid() || record.used != used {
		t.Fatal("closed generation modified shared state")
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if record.Valid() || len(second.state.entries) != 0 || !second.state.closed {
		t.Fatal("last successful close retained a usable record")
	}
}

func TestRemovedResultRecordsCannotBeRevived(t *testing.T) {
	for _, removal := range []string{"evict", "replace", "invalidate"} {
		t.Run(removal, func(t *testing.T) {
			cache := newTestResultCache(t, 1)
			key := strings.Repeat("a", 64)
			old := cache.publish(key, testCachedResult([]timeline.Segment{{Start: 10, End: 20}}, 720, time.Hour))
			switch removal {
			case "evict":
				cache.publish(strings.Repeat("b", 64), testCachedResult([]timeline.Segment{}, 720, time.Hour))
			case "replace":
				cache.publish(key, testCachedResult([]timeline.Segment{}, 720, time.Hour))
			case "invalidate":
				cache.invalidate(old)
			}
			if old.Valid() {
				t.Fatal("removed record remained deliverable")
			}
			current := cache.state.entries[key]
			used := old.used
			cache.touch(old, time.Now().Add(time.Minute))
			if cache.revise(old, 721) != nil || cache.revise(old, 5) != nil || old.used != used {
				t.Fatal("stale touch or metadata revived a removed record")
			}
			cache.invalidate(old)
			if cache.state.entries[key] != current || current != nil && !current.Valid() {
				t.Fatal("stale operations changed the replacement record")
			}
			if current != nil {
				cache.invalidate(current)
			}
			cache.touch(old, time.Now())
			if cache.revise(old, 720) != nil || cache.lookup(key, time.Now()) != nil {
				t.Fatal("removing the replacement allowed the older record to return")
			}
		})
	}
}

func TestResultSnapshotsOwnTheirPayloads(t *testing.T) {
	cache := newTestResultCache(t, 2)
	key := strings.Repeat("a", 64)
	result := testCachedResult([]timeline.Segment{{Start: 10, End: 20}}, 0, time.Hour)
	record := cache.publish(key, result)
	result.Ads[0].End = 999
	copy := record.Result()
	copy.Ads[0].End = 888
	if record.Result().Ads[0].End != 20 {
		t.Fatal("a publication or read snapshot aliases caller memory")
	}
	next := cache.revise(record, 720)
	if next == nil || next == record || record.Valid() || record.Result().Duration != 0 || next.Result().Duration != 720 {
		t.Fatal("metadata revision mutated an existing snapshot")
	}
	if cache.revise(next, 720) != next || !next.Valid() {
		t.Fatal("unchanged metadata replaced the current record")
	}
	var stored cachedResult
	if err := json.Unmarshal(cache.state.entries[key].raw, &stored); err != nil || !reflect.DeepEqual(stored.Ads, record.Result().Ads) {
		t.Fatal("serialized payload aliases mutable result data")
	}
	if cache.revise(next, 15) != nil || next.Valid() || cache.lookup(key, time.Now()) != nil {
		t.Fatal("out-of-bounds duration retained a reusable record")
	}
}

func TestResultDurationRevisionDoesNotRenewAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newTestResultCache(t, 2)
		key := strings.Repeat("a", 64)
		original := testCachedResult([]timeline.Segment{{Start: 10, End: 20}}, 720, time.Hour)
		record := cache.publish(key, original)
		time.Sleep(30 * time.Minute)
		next := cache.revise(record, 721)
		if next == nil || record.Valid() || !next.Result().CompletedAt.Equal(original.CompletedAt) || !next.Result().Expires.Equal(original.Expires) {
			t.Fatal("metadata changed the original lifetime")
		}
		cache.touch(next, time.Now())
		if cache.lookup(key, time.Now()) != next {
			t.Fatal("valid revised result was not reusable")
		}
		used := next.used
		time.Sleep(30 * time.Minute)
		cache.touch(next, time.Now())
		if next.Valid() || cache.lookup(key, time.Now()) != nil || cache.revise(next, 722) != nil || next.used != used {
			t.Fatal("expired result was reused or renewed")
		}
	})
}

func TestResultConcurrentRevisionsCannotReplaceNewRecognition(t *testing.T) {
	cache := newTestResultCache(t, 2)
	key := strings.Repeat("a", 64)
	old := cache.publish(key, testCachedResult([]timeline.Segment{{Start: 10, End: 20}}, 720, time.Hour))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			<-start
			for range 100 {
				_ = old.Valid()
				_ = old.Result()
				cache.touch(old, time.Now())
				cache.revise(old, 721)
				cache.invalidate(old)
			}
		})
	}
	close(start)
	latest := cache.publish(key, testCachedResult([]timeline.Segment{}, 720, 2*time.Hour))
	wg.Wait()
	got := cache.lookup(key, time.Now())
	if got != latest || !latest.Valid() || old.Valid() || len(got.Result().Ads) != 0 {
		t.Fatal("concurrent stale records replaced or revoked a newer recognition")
	}
}
