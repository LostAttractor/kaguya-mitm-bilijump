// SPDX-License-Identifier: AGPL-3.0-only

// Package session selects and persists isolated Bilibili credentials.
package session

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/daeuniverse/dae/component/plugin"
	log "github.com/sirupsen/logrus"
)

const (
	cookieTTL     = time.Hour
	cookieLimit   = 256
	maxCookieSize = 16 << 10
)

type credential struct {
	Cookie string    `json:"cookie"`
	Seen   time.Time `json:"seen"` // Last nonempty SESSDATA observation, not use.
}

// Cache owns selection and persistence independently of recognition tasks.
// Configuration is immutable. mu guards runtime state; disk writes take writeMu
// before mu and release mu during I/O. A nil sessions map marks a closed cache.
type Cache struct {
	capture    bool
	configured string
	storage    plugin.Storage
	log        *log.Entry

	mu       sync.Mutex
	sessions map[string]credential
	stats    Status
	loaded   bool
	revision uint64
	saved    uint64
	saveErr  error
	writeMu  sync.Mutex
}

// Status contains aggregate diagnostics without credentials or client addresses.
type Status struct {
	CaptureEnabled     bool   `json:"capture_enabled"`
	ConfiguredSession  bool   `json:"configured_session"`
	CachedSessions     int    `json:"cached_sessions"`
	FromRequest        uint64 `json:"selected_request"`
	FromCache          uint64 `json:"selected_cache"`
	FromConfig         uint64 `json:"selected_configured"`
	Missing            uint64 `json:"missing_session"`
	Expired            uint64 `json:"expired_sessions"`
	Invalidated        uint64 `json:"invalidated_sessions"`
	PersistenceEnabled bool   `json:"persistence_enabled"`
	PersistencePending bool   `json:"persistence_pending"`
	RestoredSessions   int    `json:"restored_sessions"`
	PersistenceErrors  uint64 `json:"persistence_errors"`
}

// New creates an isolated credential cache. Storage may be nil to disable persistence.
// Loading is deferred until use, so host preparation cannot observe stale state.
func New(capture bool, configured string, storage plugin.Storage, logger *log.Entry) *Cache {
	return &Cache{capture: capture, configured: configured, storage: storage, log: logger, sessions: make(map[string]credential)}
}

// Sanitize retains supported Bilibili credentials in a stable order.
func Sanitize(raw string) string {
	r := &http.Request{Header: http.Header{"Cookie": {raw}}}
	values := make(map[string]string)
	for _, c := range r.Cookies() {
		switch c.Name {
		case "SESSDATA", "bili_jct", "DedeUserID", "DedeUserID__ckMd5", "buvid3", "buvid4":
			values[c.Name] = c.Value
		}
	}
	var out []string
	for _, k := range slices.Sorted(maps.Keys(values)) {
		out = append(out, (&http.Cookie{Name: k, Value: values[k]}).String())
	}
	return strings.Join(out, "; ")
}

func cookieValue(raw, name string) (string, bool) {
	r := &http.Request{Header: http.Header{"Cookie": {raw}}}
	c, err := r.Cookie(name)
	if err != nil {
		return "", false
	}
	return c.Value, true
}

// SelectFor observes the request's login and selects credentials for its source.
func (c *Cache) SelectFor(source string, r *http.Request) string {
	current := ""
	if c.capture {
		// HTTP/2 may split Cookie across multiple header fields.
		if raw := strings.Join(r.Header.Values("Cookie"), "; "); len(raw) <= maxCookieSize {
			current = Sanitize(raw)
		}
	}
	c.mu.Lock()
	restoreFailed := c.loadLocked()
	defer func() {
		c.mu.Unlock()
		if restoreFailed {
			c.warn("cannot restore Cookie state; using memory state")
		}
	}()
	if c.capture {
		now := time.Now()
		c.expireLocked(now)
		if HasSession(current) {
			// Workers stop before admitted HTTP requests finish draining. Keep
			// observing their final login state until Close flushes the cache.
			if source != "" && c.sessions != nil {
				if _, exists := c.sessions[source]; !exists && len(c.sessions) >= cookieLimit {
					oldest := ""
					for key, session := range c.sessions {
						if oldest == "" || session.Seen.Before(c.sessions[oldest].Seen) {
							oldest = key
						}
					}
					delete(c.sessions, oldest)
				}
				c.sessions[source] = credential{Cookie: current, Seen: now}
				c.revision++
			}
			c.stats.FromRequest++
			return current
		}
		if cached, ok := c.sessions[source]; source != "" && ok {
			// A device-only request is not logout. Explicit clearing or an
			// account change must, however, stop reusing the previous login.
			_, cleared := cookieValue(current, "SESSDATA")
			account, identified := cookieValue(current, "DedeUserID")
			previous, _ := cookieValue(cached.Cookie, "DedeUserID")
			if cleared || identified && (account == "" || account != previous) {
				delete(c.sessions, source)
				c.stats.Invalidated++
				c.revision++
			} else {
				c.stats.FromCache++
				return cached.Cookie
			}
		}
	}
	if HasSession(c.configured) {
		c.stats.FromConfig++
		return c.configured
	}
	c.stats.Missing++
	if current != "" {
		return current
	}
	return c.configured
}

// Report only selectable entries, without mutating or restoring the cache.
func (c *Cache) Report(now time.Time) Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stats
	s.CaptureEnabled = c.capture
	s.ConfiguredSession = HasSession(c.configured)
	s.PersistenceEnabled = c.storage != nil
	s.PersistencePending = s.PersistenceEnabled && c.revision != c.saved
	for _, session := range c.sessions {
		if now.Sub(session.Seen) <= cookieTTL {
			s.CachedSessions++
		}
	}
	return s
}

func (c *Cache) expireLocked(now time.Time) {
	for source, session := range c.sessions {
		if now.Sub(session.Seen) > cookieTTL {
			delete(c.sessions, source)
			c.stats.Expired++
			c.revision++
		}
	}
}

// HasSession reports whether the Cookie header contains a nonempty SESSDATA value.
func HasSession(cookie string) bool {
	request := http.Request{Header: http.Header{"Cookie": {cookie}}}
	session, err := request.Cookie("SESSDATA")
	return err == nil && session.Value != ""
}
