// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"example.com/dae-mitm-bilijump/internal/timeline"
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
