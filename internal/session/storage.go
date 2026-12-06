// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package session

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"maps"
	"net"
	"net/netip"
	"strings"
	"time"
)

const cookieStorageKey = "cookies.json"

type cookieSnapshot struct {
	Version  int                   `json:"version"`
	Sessions map[string]credential `json:"sessions"`
}

// Load restores the shared resource once, only after an instance is activated.
// Disk I/O is serialized under writeMu and runs without holding mu.
func (c *Cache) Load() {
	s := c.state
	s.mu.Lock()
	need := c.capture && !c.closed && !s.loaded && s.sessions != nil
	s.mu.Unlock()
	if !need {
		return
	}
	s.writeMu.Lock()
	s.mu.Lock()
	if !c.capture || c.closed || s.loaded || s.sessions == nil {
		s.mu.Unlock()
		s.writeMu.Unlock()
		return
	}
	storage := s.storage
	if storage == nil {
		s.loaded = true
		s.mu.Unlock()
		s.writeMu.Unlock()
		return
	}
	s.mu.Unlock()

	raw, err := storage.Get(context.Background(), cookieStorageKey)
	var snapshot cookieSnapshot
	parseFailed := false
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		parseFailed = true
	} else if err == nil {
		if json.Unmarshal(raw, &snapshot) != nil || snapshot.Version != 1 || len(snapshot.Sessions) > cookieLimit {
			parseFailed = true
		}
	}

	s.mu.Lock()
	restoreFailed := false
	if !c.closed && !s.loaded && s.sessions != nil {
		s.loaded = true
		if parseFailed {
			s.persistenceErrors++
			// Replace unknown disk state on the next successful save. Otherwise a
			// logout while memory is empty could leave an old login to restore later.
			s.revision++
			restoreFailed = true
		} else if err == nil {
			now := time.Now()
			for source, session := range snapshot.Sessions {
				if !validPersistedSource(source) || len(session.Cookie) > maxCookieSize || strings.ContainsAny(session.Cookie, "\r\n") || session.Seen.IsZero() || session.Seen.After(now) || now.Sub(session.Seen) > cookieTTL {
					s.revision++
					continue
				}
				session.Cookie = Sanitize(session.Cookie)
				if !HasSession(session.Cookie) {
					s.revision++
					continue
				}
				if _, exists := s.sessions[source]; !exists {
					s.sessions[source] = session
					s.restoredSessions++
				}
			}
		}
	}
	s.mu.Unlock()
	s.writeMu.Unlock()
	if restoreFailed {
		c.warn("cannot restore Cookie state; using memory state")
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

// HasSaveError reports whether the latest shared cookie persistence attempt failed.
func (c *Cache) HasSaveError() bool {
	if c == nil {
		return false
	}
	s := c.state
	s.mu.Lock()
	defer s.mu.Unlock()
	return !c.closed && s.saveErr != nil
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
		err = s.storage.Delete(context.Background(), cookieStorageKey)
	} else {
		var raw []byte
		raw, err = json.Marshal(snapshot)
		if err == nil {
			err = s.storage.Put(context.Background(), cookieStorageKey, raw)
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

func validPersistedSource(source string) bool {
	if addr, err := netip.ParseAddr(source); err == nil {
		return addr.String() == source
	}
	if mac, err := net.ParseMAC(source); err == nil {
		return len(mac) == 6 && mac.String() == source
	}
	return false
}

func (c *Cache) warn(message string) {
	if c.log != nil {
		c.log.Warn(message)
	}
}
