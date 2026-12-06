// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	log "github.com/sirupsen/logrus"
)

const maxCacheBytes = 4 << 20

type cachedResult struct {
	Ads         []timeline.Segment `json:"ads"`
	Expires     time.Time          `json:"expires"`
	CompletedAt time.Time          `json:"completed_at"`
	Duration    float64            `json:"duration,omitzero"`
	ASREndMS    uint64             `json:"asr_end_ms,omitzero"`
}

// Published content is immutable. Removing a record revokes every holder at once.
type resultRecord struct {
	cachedResult
	key      string
	sequence uint64 // Cold-loaded results precede all playback observations.
	valid    atomic.Bool
	used     time.Time // Protected by resultCache.mu.
	raw      json.RawMessage
}

func (r *resultRecord) Result() cachedResult {
	result := r.cachedResult
	result.Ads = slices.Clone(result.Ads)
	return result
}

func (r *resultRecord) Valid() bool {
	return r != nil && r.valid.Load() && time.Now().Before(r.Expires)
}

type resultCacheLease struct {
	state          *resultCache
	limit          int
	ttl            time.Duration
	active, closed bool // Protected by state.mu.
	close          func() error
}

// Only activated leases contribute to the shared cache's budget.
type resultCache struct {
	mu, writeMu     sync.Mutex // Lock order is writeMu then mu; callbacks run outside both.
	path            string
	log             *log.Entry
	loaded, closed  bool
	pending         map[string]bool // Removed keys while the disk snapshot was unreadable. Live entries shadow disk directly.
	pendingOverflow bool
	entries         map[string]*resultRecord
	active          map[*resultCacheLease]int
	limit, bytes    int
	revision, saved uint64
	sequence        uint64
	saveErr         error
	write           func(string, []byte) error
}

func openResultCache(ctx context.Context, path string, shared plugin.SharedStates, logger *log.Entry, limit int, ttl time.Duration) (*resultCacheLease, error) {
	if path == "" {
		return nil, nil
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, errors.New("invalid cache file path")
	}
	cache, release, err := plugin.AcquireSharedState(ctx, shared, "results:"+path, func() (*resultCache, error) {
		return &resultCache{path: path, log: logger, entries: make(map[string]*resultRecord),
			active: make(map[*resultCacheLease]int), write: writeCache}, nil
	})
	if err != nil {
		return nil, err
	}
	lease := &resultCacheLease{state: cache, limit: limit, ttl: ttl}
	lease.close = sync.OnceValue(func() error {
		cache.mu.Lock()
		lease.closed = true
		delete(cache.active, lease)
		cache.budgetLocked()
		cache.mu.Unlock()
		return release()
	})
	return lease, nil
}

// Preparing or closing an unused candidate does not read disk or change the budget.
func (l *resultCacheLease) load() {
	if l == nil {
		return
	}
	c := l.state
	c.mu.Lock()
	if l.closed || c.closed || l.active && (c.loaded || c.pending != nil) {
		c.mu.Unlock()
		return
	}
	if c.loaded || c.pending != nil {
		l.active = true
		c.active[l] = l.limit
		c.budgetLocked()
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()

	c.writeMu.Lock()
	c.mu.Lock()
	if l.closed || c.closed {
		c.mu.Unlock()
		c.writeMu.Unlock()
		return
	}
	needLoad := !c.loaded && c.pending == nil
	path := c.path
	c.mu.Unlock()

	var data map[string]cachedResult
	var err error
	if needLoad {
		data, err = readResultCache(path)
	}

	c.mu.Lock()
	warn := false
	if !l.closed && !c.closed {
		if !l.active {
			l.active = true
			c.active[l] = l.limit
			c.budgetLocked()
		}
		if needLoad && !c.loaded && c.pending == nil {
			if err == nil {
				c.restoreLocked(data)
			} else {
				c.pending = make(map[string]bool)
				warn = true
			}
		}
	}
	c.mu.Unlock()
	c.writeMu.Unlock()
	if warn {
		c.warn()
	}
}

// Observing playback does not activate a lease or read disk.
func (l *resultCacheLease) observation() uint64 {
	if l == nil {
		return 0
	}
	c := l.state
	c.mu.Lock()
	defer c.mu.Unlock()
	if l.closed || c.closed {
		return 0
	}
	c.sequence++
	return c.sequence
}

// Caller holds mu; no active leases preserves the last budget for the final save.
func (c *resultCache) budgetLocked() {
	if len(c.active) == 0 {
		return
	}
	limit := 0
	for _, n := range c.active {
		limit = max(limit, n)
	}
	c.limit = limit
	c.trimLocked()
}

func readResultCache(path string) (map[string]cachedResult, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("cannot load result cache")
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxCacheBytes+1))
	var data map[string]cachedResult
	if err != nil || len(raw) > maxCacheBytes || json.Unmarshal(raw, &data) != nil || data == nil {
		return nil, errors.New("cannot load result cache")
	}
	return data, nil
}

// Caller holds mu. A later restore cannot replace or revive an in-memory publication.
func (c *resultCache) restoreLocked(data map[string]cachedResult) {
	now := time.Now()
	for key, result := range data {
		if c.pending[key] || c.entries[key] != nil {
			continue
		}
		if !validResultKey(key) || !validResultAge(result, now) || !result.validDuration(result.Duration) {
			c.revision++
			continue
		}
		ads, err := timeline.Normalize(result.Ads, result.Duration)
		if err != nil {
			c.revision++
			continue
		}
		result.Ads = ads
		encoded, err := json.Marshal(result)
		if err != nil {
			c.revision++
			continue
		}
		record := &resultRecord{cachedResult: result, key: key, used: result.CompletedAt, raw: encoded}
		record.valid.Store(true)
		c.entries[key] = record
		c.bytes += len(key) + 4 + len(encoded)
	}
	c.pending, c.pendingOverflow, c.loaded = nil, false, true
	c.trimLocked()
}

func validResultKey(key string) bool {
	decoded, err := hex.DecodeString(key)
	return err == nil && len(decoded) == 32
}

func validResultAge(result cachedResult, now time.Time) bool {
	return !result.CompletedAt.IsZero() && !result.CompletedAt.After(now) && result.Expires.After(result.CompletedAt) && result.Expires.After(now)
}

func (r cachedResult) validDuration(duration float64) bool {
	return (duration == 0 || timeline.ValidDuration(duration)) && asrCoversDuration(r.ASREndMS, duration)
}

func (l *resultCacheLease) compatible(result cachedResult, now time.Time) bool {
	return validResultAge(result, now) && result.Expires.Sub(result.CompletedAt) <= l.ttl
}

func (l *resultCacheLease) lookup(key string, now time.Time) *resultRecord {
	if l == nil {
		return nil
	}
	c := l.state
	c.mu.Lock()
	defer c.mu.Unlock()
	if l.closed || c.closed || !l.active {
		return nil
	}
	record := c.entries[key]
	if record == nil || !l.compatible(record.cachedResult, now) {
		return nil
	}
	record.used = now
	return record
}

func (l *resultCacheLease) publish(key string, result cachedResult) *resultRecord {
	if l == nil || !l.compatible(result, time.Now()) ||
		!result.validDuration(result.Duration) || timeline.Validate(result.Ads, result.Duration) != nil {
		return nil
	}
	result.Ads = slices.Clone(result.Ads)
	raw, err := json.Marshal(result)
	if err != nil {
		return nil
	}
	c := l.state
	c.mu.Lock()
	defer c.mu.Unlock()
	if l.closed || c.closed || !l.active {
		return nil
	}
	return c.publishLocked(key, result, raw)
}

// Caller holds mu; replacement and eviction revoke the old record, never revive it.
func (c *resultCache) publishLocked(key string, result cachedResult, raw json.RawMessage) *resultRecord {
	if old := c.entries[key]; old != nil {
		old.valid.Store(false)
		c.bytes -= len(key) + 4 + len(old.raw)
	}
	delete(c.pending, key)
	c.sequence++
	record := &resultRecord{cachedResult: result, key: key, sequence: c.sequence, used: time.Now(), raw: raw}
	record.valid.Store(true)
	c.entries[key] = record
	c.bytes += len(key) + 4 + len(raw)
	c.revision++
	c.trimLocked()
	return record
}

// Only the current record can be revised, retaining its original completion and expiry.
func (l *resultCacheLease) revise(record *resultRecord, duration float64) *resultRecord {
	c := l.state
	c.mu.Lock()
	defer c.mu.Unlock()
	if l.closed || c.closed || c.entries[record.key] != record || !l.compatible(record.cachedResult, time.Now()) {
		return nil
	}
	if !record.validDuration(duration) || timeline.Validate(record.Ads, duration) != nil {
		c.removeLocked(record.key)
		return nil
	}
	if duration == record.Duration {
		return record
	}
	result := record.cachedResult
	result.Duration = duration
	raw, err := json.Marshal(result)
	if err != nil {
		return nil
	}
	return c.publishLocked(record.key, result, raw)
}

func (l *resultCacheLease) touch(record *resultRecord, now time.Time) {
	c := l.state
	c.mu.Lock()
	defer c.mu.Unlock()
	if !l.closed && !c.closed && c.entries[record.key] == record && l.compatible(record.cachedResult, now) {
		record.used = now
	}
}

func (l *resultCacheLease) invalidate(record *resultRecord) bool {
	c := l.state
	c.mu.Lock()
	defer c.mu.Unlock()
	if !l.closed && c.entries[record.key] == record {
		valid := record.Valid()
		c.removeLocked(record.key)
		return valid
	}
	return false
}

// Caller holds mu; every removal invalidates local and in-flight references too.
func (c *resultCache) removeLocked(key string) {
	if record := c.entries[key]; record != nil {
		if c.pending != nil {
			if len(c.pending) < c.limit {
				c.pending[key] = true
			} else {
				c.pendingOverflow = true
			}
		}
		record.valid.Store(false)
		delete(c.entries, key)
		c.bytes -= len(key) + 4 + len(record.raw)
		c.revision++
	}
}

// Caller holds mu; ordinary hits do not scan or sort the cache.
func (c *resultCache) trimLocked() {
	if len(c.entries) <= c.limit && c.bytes+1 <= maxCacheBytes {
		return
	}
	keys := slices.Collect(maps.Keys(c.entries))
	slices.SortFunc(keys, func(a, b string) int {
		return cmp.Or(c.entries[a].used.Compare(c.entries[b].used), cmp.Compare(b, a))
	})
	for _, key := range keys {
		if len(c.entries) <= c.limit && c.bytes+1 <= maxCacheBytes {
			break
		}
		c.removeLocked(key)
	}
}

func (l *resultCacheLease) Flush() error {
	if l == nil {
		return nil
	}
	c := l.state
	c.mu.Lock()
	active := l.active && !l.closed && !c.closed
	c.mu.Unlock()
	if !active {
		return nil
	}
	return c.Flush()
}

func (l *resultCacheLease) hasSaveError() bool {
	if l == nil {
		return false
	}
	c := l.state
	c.mu.Lock()
	defer c.mu.Unlock()
	return !l.closed && !c.closed && c.saveErr != nil
}

func (l *resultCacheLease) Close() error {
	if l == nil {
		return nil
	}
	return l.close()
}

func (c *resultCache) Flush() error {
	c.writeMu.Lock()
	err, warn := c.flushLocked()
	c.writeMu.Unlock()
	if warn {
		c.warn()
	}
	return err
}

// Caller holds writeMu; expiration maintenance is outside request-path lookups.
func (c *resultCache) flushLocked() (error, bool) {
	c.mu.Lock()
	if c.closed || !c.loaded && c.pending == nil {
		c.mu.Unlock()
		return nil, false
	}
	if !c.loaded {
		c.mu.Unlock()
		data, err := readResultCache(c.path)
		if err != nil {
			return err, false // The initial failure was already reported. Never write over an unknown snapshot.
		}
		c.mu.Lock()
		if c.pendingOverflow {
			// Unknown live disk keys might be revoked. Preserve the file and retry after expiry or repair.
			now := time.Now()
			for key, result := range data {
				if c.entries[key] == nil && !c.pending[key] && validResultAge(result, now) {
					warn := c.saveErr == nil
					c.saveErr = errors.New("cannot reconcile result cache after recovery journal overflow")
					err := c.saveErr
					c.mu.Unlock()
					return err, warn
				}
			}
			data = nil // Every usable disk key already has a known in-memory decision.
		}
		c.restoreLocked(data)
	}
	now := time.Now()
	for key, record := range c.entries {
		if !now.Before(record.Expires) {
			c.removeLocked(key)
		}
	}
	if c.revision == c.saved {
		c.mu.Unlock()
		return nil, false
	}
	revision := c.revision
	data := make(map[string]json.RawMessage, len(c.entries))
	for key, record := range c.entries {
		data[key] = record.raw
	}
	c.mu.Unlock()
	raw, err := json.Marshal(data)
	if err == nil {
		err = c.write(c.path, raw)
	}
	c.mu.Lock()
	firstFailure := err != nil && c.saveErr == nil
	if err != nil {
		c.saveErr = errors.New("cannot save result cache")
	} else {
		c.saved, c.saveErr = revision, nil
	}
	err = c.saveErr
	c.mu.Unlock()
	return err, firstFailure
}

// Failed final saves retain dirty memory for a future lease.
func (c *resultCache) Close() error {
	c.writeMu.Lock()
	err, warn := c.flushLocked()
	if err == nil {
		c.mu.Lock()
		c.closed = true
		for _, record := range c.entries {
			record.valid.Store(false)
		}
		c.entries, c.active = nil, nil
		c.bytes = 0
		c.mu.Unlock()
	}
	c.writeMu.Unlock()
	if warn {
		c.warn()
	}
	return err
}

func (c *resultCache) warn() {
	if c.log != nil {
		c.log.Warn("cannot load or save cache; using memory cache")
	}
}

func writeCache(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".bilijump-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
