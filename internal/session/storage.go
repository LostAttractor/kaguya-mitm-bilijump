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

// Caller holds mu. Preparation deliberately does not read mutable runtime state:
// the old instance can still capture or invalidate cookies during preparation.
// The return value requests a restore diagnostic after the caller unlocks.
func (c *Cache) loadLocked() bool {
	if c.loaded || c.sessions == nil {
		return false
	}
	c.loaded = true
	if c.storage == nil {
		return false
	}
	raw, err := c.storage.Get(cookieStorageKey)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	var snapshot cookieSnapshot
	if err != nil || json.Unmarshal(raw, &snapshot) != nil || snapshot.Version != 1 || len(snapshot.Sessions) > cookieLimit {
		c.stats.PersistenceErrors++
		// Replace unknown disk state on the next successful save. Otherwise a
		// logout while memory is empty could leave an old login to restore later.
		c.revision++
		return true
	}
	now := time.Now()
	for source, session := range snapshot.Sessions {
		addr, err := netip.ParseAddr(source)
		if err != nil || addr.String() != source || len(session.Cookie) > maxCookieSize || strings.ContainsAny(session.Cookie, "\r\n") || session.Seen.IsZero() || session.Seen.After(now) || now.Sub(session.Seen) > cookieTTL {
			c.revision++
			continue
		}
		session.Cookie = Sanitize(session.Cookie)
		if !HasSession(session.Cookie) {
			c.revision++
			continue
		}
		c.sessions[source] = session
		c.stats.RestoredSessions++
	}
	return false
}

// Run restores persisted sessions and coalesces writes until cancellation.
func (c *Cache) Run(ctx context.Context) {
	c.mu.Lock()
	restoreFailed := c.loadLocked()
	c.mu.Unlock()
	if restoreFailed {
		c.warn("cannot restore Cookie state; using memory state")
	}
	// Coalesce updates and retry failed writes without adding disk I/O to every
	// captured request. Close flushes after the host has drained all requests.
	var ticks <-chan time.Time
	if c.storage != nil {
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

// Flush saves pending changes while allowing request capture to continue.
func (c *Cache) Flush() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.flushLocked()
}

// Caller holds writeMu. Snapshot under mu, but never hold mu during a
// write. A newer capture remains dirty and is included in the next snapshot.
func (c *Cache) flushLocked() error {
	c.mu.Lock()
	if c.storage == nil || !c.loaded || c.sessions == nil {
		err := c.saveErr
		c.mu.Unlock()
		return err
	}
	c.expireLocked(time.Now())
	revision := c.revision
	if revision == c.saved {
		c.mu.Unlock()
		return nil
	}
	snapshot := cookieSnapshot{Version: 1, Sessions: maps.Clone(c.sessions)}
	c.mu.Unlock()

	var err error
	if len(snapshot.Sessions) == 0 {
		err = c.storage.Delete(cookieStorageKey)
	} else {
		var raw []byte
		raw, err = json.Marshal(snapshot)
		if err == nil {
			err = c.storage.Put(cookieStorageKey, raw)
		}
	}
	c.mu.Lock()
	if err != nil {
		c.stats.PersistenceErrors++
		firstFailure := c.saveErr == nil
		// Storage errors may include data supplied by an alternate implementation.
		// Never expose those errors through host logs or status reports.
		c.saveErr = errors.New("cannot save Cookie state")
		err = c.saveErr
		c.mu.Unlock()
		if firstFailure {
			c.warn("cannot save Cookie state")
		}
		return err
	}
	c.saved, c.saveErr = revision, nil
	c.mu.Unlock()
	return nil
}

// Close flushes and releases sessions after the host has joined workers and requests.
// Unused preparations have not loaded state, so they cannot overwrite the active instance.
func (c *Cache) Close() {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	// Persistence failures are already logged and counted. They must not turn
	// optional Cookie storage into a fatal host-retirement error during reload.
	_ = c.flushLocked()
	c.mu.Lock()
	c.sessions = nil
	c.mu.Unlock()
}

func (c *Cache) warn(message string) {
	if c.log != nil {
		c.log.Warn(message)
	}
}
