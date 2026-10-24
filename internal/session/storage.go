// SPDX-License-Identifier: AGPL-3.0-only

package session

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"maps"
	"net/netip"
	"strings"
	"time"
)

const cookieStorageKey = "cookies.json"

type cookieSnapshot struct {
	Version  int                   `json:"version"`
	Sessions map[string]credential `json:"sessions"`
}

// Caller holds mu. Preparation deliberately does not read mutable runtime state.
// The return value requests a restore diagnostic after the caller unlocks.
func (s *state) loadLocked() bool {
	if s.loaded || s.sessions == nil {
		return false
	}
	s.loaded = true
	if s.storage == nil {
		return false
	}
	raw, err := s.storage.Get(cookieStorageKey)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	var snapshot cookieSnapshot
	if err != nil || json.Unmarshal(raw, &snapshot) != nil || snapshot.Version != 1 || len(snapshot.Sessions) > cookieLimit {
		s.persistenceErrors++
		// Replace unknown disk state on the next successful save. Otherwise a
		// logout while memory is empty could leave an old login to restore later.
		s.revision++
		return true
	}
	now := time.Now()
	for source, session := range snapshot.Sessions {
		addr, err := netip.ParseAddr(source)
		if err != nil || addr.String() != source || len(session.Cookie) > maxCookieSize || strings.ContainsAny(session.Cookie, "\r\n") || session.Seen.IsZero() || session.Seen.After(now) || now.Sub(session.Seen) > cookieTTL {
			s.revision++
			continue
		}
		session.Cookie = Sanitize(session.Cookie)
		if !HasSession(session.Cookie) {
			s.revision++
			continue
		}
		s.sessions[source] = session
		s.restoredSessions++
	}
	return false
}

// Load restores the shared resource once, only after an instance is activated.
func (c *Cache) Load() {
	c.state.mu.Lock()
	restoreFailed := c.capture && !c.closed && c.state.loadLocked()
	c.state.mu.Unlock()
	if restoreFailed {
		c.warn("cannot restore Cookie state; using memory state")
	}
}

// Run restores persisted sessions and coalesces writes until cancellation.
func (c *Cache) Run(ctx context.Context) {
	c.Load()
	// Close flushes after the host has drained all requests and released all leases.
	var ticks <-chan time.Time
	if c.state.storage != nil {
		ticks = time.Tick(time.Second)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			_ = c.Flush()
		}
	}
}

// Flush saves pending shared changes while allowing request capture to continue.
func (c *Cache) Flush() error {
	s := c.state
	s.writeMu.Lock()
	s.mu.Lock()
	closed, err := c.closed, s.saveErr
	s.mu.Unlock()
	firstFailure := false
	if !closed {
		err, firstFailure = s.flushLocked()
	}
	s.writeMu.Unlock()
	if firstFailure {
		c.warn("cannot save Cookie state")
	}
	return err
}

// Caller holds writeMu. Snapshot under mu, but never hold mu during a
// write. A newer capture remains dirty and is included in the next snapshot.
func (s *state) flushLocked() (err error, firstFailure bool) {
	s.mu.Lock()
	if s.storage == nil || !s.loaded || s.sessions == nil {
		err := s.saveErr
		s.mu.Unlock()
		return err, false
	}
	s.expireLocked(time.Now())
	revision := s.revision
	if revision == s.saved {
		s.mu.Unlock()
		return nil, false
	}
	snapshot := cookieSnapshot{Version: 1, Sessions: maps.Clone(s.sessions)}
	s.mu.Unlock()

	if len(snapshot.Sessions) == 0 {
		err = s.storage.Delete(cookieStorageKey)
	} else {
		var raw []byte
		raw, err = json.Marshal(snapshot)
		if err == nil {
			err = s.storage.Put(cookieStorageKey, raw)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.persistenceErrors++
		firstFailure = s.saveErr == nil
		// Alternate storage implementations may include credentials in errors.
		s.saveErr = errors.New("cannot save Cookie state")
		return s.saveErr, firstFailure
	}
	s.saved, s.saveErr = revision, nil
	return nil, false
}

// Close releases this instance's lease without clearing another instance's login.
// Persistence failures stay nonfatal to host retirement and are reported separately.
func (c *Cache) Close() { c.close() }

// Close is called by the pool only after the last lease is released. A failed
// save leaves the complete dirty resource reusable, including logout tombstones.
func (s *state) Close() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err, _ := s.flushLocked(); err != nil {
		return err
	}
	s.mu.Lock()
	s.sessions = nil
	s.mu.Unlock()
	return nil
}

func (c *Cache) warn(message string) {
	if c.log != nil {
		c.log.Warn(message)
	}
}
