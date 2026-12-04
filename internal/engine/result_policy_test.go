// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/pluginhost"
	log "github.com/sirupsen/logrus"
)

func TestResultLeaseBudgetsActivateOnLoadAndShrinkOnClose(t *testing.T) {
	var pool pluginhost.StatePool
	t.Cleanup(func() { _ = pool.Close() })
	path := filepath.Join(t.TempDir(), "results.json")
	large := openTestResultLease(t, path, &pool, 5, 24*time.Hour)
	candidate := openTestResultLease(t, path, &pool, 1, 24*time.Hour)
	unusedLarge := openTestResultLease(t, path, &pool, 100, 24*time.Hour)
	large.load()
	for i := range 5 {
		large.publish(fmt.Sprintf("%064x", i), testCachedResult([]timeline.Segment{}, 720, time.Hour))
	}
	if large.state.limit != 5 || len(large.state.entries) != 5 {
		t.Fatal("unused candidates changed the active budget")
	}
	candidate.load()
	if large.state.limit != 5 || len(large.state.entries) != 5 {
		t.Fatal("a smaller active lease overrode a larger generation")
	}
	if err := large.Close(); err != nil {
		t.Fatal(err)
	}
	if candidate.state.limit != 1 || len(candidate.state.entries) != 1 {
		t.Fatal("closing the largest lease did not immediately shrink payloads")
	}
	if err := candidate.Close(); err != nil {
		t.Fatal(err)
	}
	if unusedLarge.state.limit != 1 || len(unusedLarge.state.entries) != 1 {
		t.Fatal("last active lease did not preserve its final save budget")
	}
	unusedLarge.load()
	if unusedLarge.state.limit != 100 || len(unusedLarge.state.entries) != 1 {
		t.Fatal("first use did not activate the remaining candidate's policy")
	}
}

func TestResultUnusedLeaseDoesNotLoadOrSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.json")
	if err := os.WriteFile(path, []byte("invalid existing data"), 0600); err != nil {
		t.Fatal(err)
	}
	lease := openTestResultLease(t, path, nil, 1, time.Hour)
	lease.state.write = func(string, []byte) error {
		t.Fatal("unused candidate performed persistence")
		return nil
	}
	first := lease.observation()
	if first == 0 || lease.observation() <= first || lease.state.revision != 0 {
		t.Fatal("observation ordering was absent or dirtied the persisted snapshot")
	}
	if err := lease.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	if lease.observation() != 0 {
		t.Fatal("closed lease accepted another observation")
	}
	if lease.state.loaded || lease.state.limit != 0 {
		t.Fatal("preparation or release activated an unused candidate")
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "invalid existing data" {
		t.Fatal("unused candidate changed the cache file")
	}
}

func TestResultTTLUsesOriginalLifetimeWithoutHeatingRejectedRecords(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var pool pluginhost.StatePool
		t.Cleanup(func() { _ = pool.Close() })
		path := filepath.Join(t.TempDir(), "results.json")
		long := openTestResultLease(t, path, &pool, 2, 24*time.Hour)
		short := openTestResultLease(t, path, &pool, 2, time.Hour)
		long.load()
		short.load()
		key := strings.Repeat("a", 64)
		ref := long.publish(key, testCachedResult([]timeline.Segment{}, 720, 2*time.Hour))
		before := long.state.entries[key].used
		for _, delay := range []time.Duration{30 * time.Minute, 31 * time.Minute} {
			time.Sleep(delay)
			if got := short.lookup(key, time.Now()); got != nil {
				t.Fatal("waiting made an originally incompatible lifetime acceptable")
			}
			if !long.state.entries[key].used.Equal(before) {
				t.Fatal("TTL-rejected lookup refreshed shared recency")
			}
		}
		if !ref.Valid() {
			t.Fatal("a shorter lease's rejection revoked a compatible generation")
		}
		long.publish(strings.Repeat("b", 64), testCachedResult([]timeline.Segment{}, 720, time.Hour))
		long.publish(strings.Repeat("c", 64), testCachedResult([]timeline.Segment{}, 720, time.Hour))
		if _, ok := long.state.entries[key]; ok {
			t.Fatal("rejected TTL record displaced a recently accepted result")
		}
	})
}

func TestResultColdLoadRejectsUnknownOrInvalidAges(t *testing.T) {
	for _, scenario := range []string{"missing", "future", "zero lifetime", "negative lifetime", "expired", "valid unknown duration"} {
		t.Run(scenario, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "results.json")
			key := strings.Repeat("a", 64)
			result := testCachedResult([]timeline.Segment{{Start: 10, End: 20}}, 0, time.Hour)
			switch scenario {
			case "missing":
				result.CompletedAt = time.Time{}
			case "future":
				result.CompletedAt = time.Now().Add(time.Minute)
			case "zero lifetime":
				result.Expires = result.CompletedAt
			case "negative lifetime":
				result.Expires = result.CompletedAt.Add(-time.Minute)
			case "expired":
				result.CompletedAt = time.Now().Add(-2 * time.Hour)
				result.Expires = time.Now().Add(-time.Hour)
			}
			raw, err := json.Marshal(map[string]cachedResult{key: result})
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "missing" {
				raw = bytes.ReplaceAll(raw, []byte(`,"completed_at":"0001-01-01T00:00:00Z"`), nil)
			}
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			cache := openTestResultLease(t, path, nil, 4, time.Hour)
			cache.load()
			ref := cache.lookup(key, time.Now())
			if (ref != nil) != (scenario == "valid unknown duration") {
				t.Fatalf("unexpected restored result for %s: %+v", scenario, ref)
			}
		})
	}
}

func TestResultColdLoadAppliesEntryBudgetBeforeAnyLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "results.json")
		data := make(map[string]cachedResult)
		for i := range 10 {
			result := testCachedResult([]timeline.Segment{}, 720, time.Hour)
			result.CompletedAt = result.CompletedAt.Add(time.Duration(i-10) * time.Minute)
			data[fmt.Sprintf("%064x", i)] = result
		}
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		cache := openTestResultLease(t, path, nil, 2, 24*time.Hour)
		cache.load()
		if len(cache.state.entries) != 2 {
			t.Fatal("cold load returned before enforcing the configured capacity")
		}
		for _, i := range []int{8, 9} {
			if _, ok := cache.state.entries[fmt.Sprintf("%064x", i)]; !ok {
				t.Fatal("cold load discarded a newer complete result")
			}
		}
	})
}

func TestResultColdLoadAppliesEncodedByteBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.json")
	var ads []byte
	ads = append(ads, '[')
	for i := range timeline.MaxSegments {
		if i != 0 {
			ads = append(ads, ',')
		}
		ads = fmt.Appendf(ads, `{"start_time":%de-6,"end_time":%de-6}`, 2*i, 2*i+1)
	}
	ads = append(ads, ']')
	now := time.Now()
	value := fmt.Sprintf(`{"ads":%s,"completed_at":%q,"expires":%q}`, ads, now.Format(time.RFC3339Nano), now.Add(time.Hour).Format(time.RFC3339Nano))
	raw := []byte{'{'}
	count := 0
	for {
		part := fmt.Sprintf(`%q:%s`, fmt.Sprintf("%064x", count), value)
		if len(raw)+len(part)+2 > maxCacheBytes {
			break
		}
		if count != 0 {
			raw = append(raw, ',')
		}
		raw = append(raw, part...)
		count++
	}
	raw = append(raw, '}')
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cache := openTestResultLease(t, path, nil, count, time.Hour)
	cache.load()
	if len(cache.state.entries) == 0 || len(cache.state.entries) >= count || cache.state.bytes+1 > maxCacheBytes {
		t.Fatalf("cold load failed encoded budget: retained=%d original=%d bytes=%d", len(cache.state.entries), count, cache.state.bytes)
	}
	for _, record := range cache.state.entries {
		if len(record.Ads) != timeline.MaxSegments {
			t.Fatal("byte trimming truncated an individual result")
		}
	}
	if err := cache.Flush(); err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(path)
	if err != nil || len(stored) > maxCacheBytes {
		t.Fatalf("oversized cold-loaded snapshot: bytes=%d error=%v", len(stored), err)
	}
}

func TestResultLookupAndTouchLeaveExpirationScansToFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newTestResultCache(t, 3)
		key := strings.Repeat("a", 64)
		live := cache.publish(key, testCachedResult([]timeline.Segment{}, 720, time.Hour))
		deadKey := strings.Repeat("b", 64)
		dead := cache.publish(deadKey, testCachedResult([]timeline.Segment{}, 720, time.Second))
		time.Sleep(2 * time.Second)
		ref := cache.lookup(key, time.Now())
		cache.touch(live, time.Now())
		if ref != live || !live.Valid() || live.used != time.Now() {
			t.Fatal("live result did not remain usable")
		}
		if _, ok := cache.state.entries[deadKey]; !ok {
			t.Fatal("request-path operations scanned unrelated expired records")
		}
		if got := cache.lookup(deadKey, time.Now()); got != nil {
			t.Fatal("expired result remained reusable")
		}
		if err := cache.Flush(); err != nil {
			t.Fatal(err)
		}
		if _, ok := cache.state.entries[deadKey]; ok || dead.Valid() {
			t.Fatal("maintenance did not expire the unrelated record")
		}
	})
}

func TestResultCacheLoggingRunsOutsideBothLocks(t *testing.T) {
	for _, operation := range []string{"load", "save"} {
		t.Run(operation, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "results.json")
			if operation == "load" {
				if err := os.WriteFile(path, []byte("invalid JSON"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			logger := log.New()
			logger.SetOutput(io.Discard)
			cache := openTestResultLease(t, path, nil, 2, time.Hour)
			cache.state.log = log.NewEntry(logger)
			calls := 0
			logger.AddHook(resultConsumerHook{fire: func(*log.Entry) {
				calls++
				if !cache.state.mu.TryLock() {
					t.Error("logger called while holding the cache mutex")
				} else {
					cache.state.mu.Unlock()
				}
				if !cache.state.writeMu.TryLock() {
					t.Error("logger called while holding the persistence mutex")
				} else {
					cache.state.writeMu.Unlock()
				}
			}})
			cache.load()
			if operation == "load" {
				cache.load()
				if calls != 1 {
					t.Fatalf("load warning calls=%d, want one", calls)
				}
				return
			}
			cache.publish(strings.Repeat("a", 64), testCachedResult([]timeline.Segment{}, 720, time.Hour))
			cache.state.write = func(string, []byte) error { return errors.New("blocked storage") }
			if err := cache.Flush(); err == nil || calls != 1 {
				t.Fatalf("missing first persistence warning: calls=%d err=%v", calls, err)
			}
			if err := cache.Flush(); err == nil || calls != 1 {
				t.Fatal("repeated failures emitted duplicate warnings")
			}
			cache.state.write = writeCache
			if err := cache.Flush(); err != nil {
				t.Fatal(err)
			}
			cache.publish(strings.Repeat("b", 64), testCachedResult([]timeline.Segment{}, 720, time.Hour))
			cache.state.write = func(string, []byte) error { return errors.New("blocked storage again") }
			if err := cache.Close(); err == nil || calls != 2 {
				t.Fatalf("final failure warning held a lock or was suppressed: calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestDisabledResultCacheIsInert(t *testing.T) {
	var lease *resultCacheLease
	var record *resultRecord
	lease.load()
	if lease.lookup("key", time.Now()) != nil || lease.publish("key", cachedResult{}) != nil || lease.observation() != 0 {
		t.Fatal("disabled cache produced a result or observation")
	}
	if lease.Flush() != nil || lease.Close() != nil || record.Valid() {
		t.Fatal("disabled cache is not inert")
	}
}
