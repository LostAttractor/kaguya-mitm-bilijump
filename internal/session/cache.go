// SPDX-License-Identifier: AGPL-3.0-only

// Package session selects and persists isolated Bilibili credentials.
package session

import (
	"context"
	"errors"
	"io"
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

// Cache owns immutable configuration and per-instance selection diagnostics.
// state.mu also guards stats and closed, so closing an instance cannot race capture.
type Cache struct {
	capture    bool
	configured string
	log        *log.Entry
	state      *state
	stats      Status
	closed     bool
	close      func()
}

// state outlives individual plugin generations. Writes take writeMu before mu
// and release mu during I/O. Only a successful final Close clears sessions.
type state struct {
	storage plugin.Storage

	mu                sync.Mutex
	sessions          map[string]credential
	loaded            bool
	revision          uint64
	saved             uint64
	saveErr           error
	expired           uint64
	restoredSessions  int
	persistenceErrors uint64
	writeMu           sync.Mutex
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

// New borrows persistent credentials without doing I/O or starting workers.
// Disabled capture/persistence never borrows another generation's credentials.
// Without shared, the cache owns a private resource.
func New(ctx context.Context, capture bool, configured string, storage plugin.Storage, shared plugin.SharedStates, logger *log.Entry) (*Cache, error) {
	if !capture {
		storage = nil
	}
	build := func() (io.Closer, error) {
		return &state{storage: storage, sessions: make(map[string]credential)}, nil
	}
	var resource io.Closer
	var release func() error
	if storage != nil && shared != nil {
		var err error
		resource, release, err = shared.Acquire(ctx, "cookies", build)
		if err != nil {
			return nil, err
		}
	} else {
		resource, _ = build()
		release = resource.Close
	}
	s, ok := resource.(*state)
	if !ok {
		_ = release()
		return nil, errors.New("incompatible shared Cookie state")
	}
	c := &Cache{capture: capture, configured: configured, log: logger, state: s}
	c.close = sync.OnceFunc(func() {
		s.mu.Lock()
		c.closed = true
		s.mu.Unlock()
		// Cookie storage is optional; a failed final save must not fail host retirement.
		if err := release(); err != nil {
			c.warn("cannot save Cookie state")
		}
	})
	return c, nil
}

// Sanitize retains supported Bilibili credentials in a stable order.
func Sanitize(raw string) string {
	r := &http.Request{Header: http.Header{"Cookie": {raw}}}
	cookie, _ := parseCookies(r, 0)
	return cookie
}

// net/http silently drops malformed cookies (or all cookies at its count limit).
// Missing device fields are harmless; a missing identity field is not.
func parseCookies(r *http.Request, limit int) (string, bool) {
	var size, identities int
	for i, line := range r.Header.Values("Cookie") {
		if i > 0 {
			size += len("; ")
		}
		size += len(line)
		for part := range strings.SplitSeq(line, ";") {
			name, _, hasValue := strings.Cut(part, "=")
			switch strings.TrimSpace(name) {
			case "SESSDATA", "DedeUserID":
				if !hasValue {
					return "", false
				}
				identities++
			}
		}
	}
	if limit > 0 && size > limit {
		return "", identities == 0
	}
	values := make(map[string]string)
	for _, c := range r.Cookies() {
		switch c.Name {
		case "SESSDATA", "DedeUserID":
			if previous, ok := values[c.Name]; ok && previous != c.Value {
				return "", false
			}
			identities--
		case "bili_jct", "DedeUserID__ckMd5", "buvid3", "buvid4":
		default:
			continue
		}
		values[c.Name] = c.Value
	}
	if identities != 0 {
		return "", false
	}
	var out []string
	for _, k := range slices.Sorted(maps.Keys(values)) {
		out = append(out, (&http.Cookie{Name: k, Value: values[k]}).String())
	}
	return strings.Join(out, "; "), true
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
	current, identityOK := "", true
	if c.capture {
		current, identityOK = parseCookies(r, maxCookieSize)
	}
	s := c.state
	s.mu.Lock()
	restoreFailed := false
	defer func() {
		s.mu.Unlock()
		if restoreFailed {
			c.warn("cannot restore Cookie state; using memory state")
		}
	}()
	if c.capture {
		if !c.closed {
			restoreFailed = s.loadLocked()
		}
		now := time.Now()
		if !c.closed {
			s.expireLocked(now)
		}
		if HasSession(current) {
			// Workers stop before admitted HTTP requests finish draining. Keep
			// observing their final login state until Close releases this lease.
			if source != "" && !c.closed {
				if _, exists := s.sessions[source]; !exists && len(s.sessions) >= cookieLimit {
					oldest := ""
					for key, session := range s.sessions {
						if oldest == "" || session.Seen.Before(s.sessions[oldest].Seen) {
							oldest = key
						}
					}
					delete(s.sessions, oldest)
				}
				s.sessions[source] = credential{Cookie: current, Seen: now}
				s.revision++
			}
			c.stats.FromRequest++
			return current
		}
		if cached, ok := s.sessions[source]; !c.closed && source != "" && ok {
			// A device-only request is not logout. Explicit clearing or an
			// account change must, however, stop reusing the previous login.
			_, cleared := cookieValue(current, "SESSDATA")
			account, identified := cookieValue(current, "DedeUserID")
			previous, _ := cookieValue(cached.Cookie, "DedeUserID")
			if !identityOK || cleared || identified && (account == "" || account != previous) {
				delete(s.sessions, source)
				c.stats.Invalidated++
				s.revision++
			} else {
				c.stats.FromCache++
				return cached.Cookie
			}
		}
		if !identityOK {
			c.stats.Missing++
			return ""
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
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	s := c.stats
	s.CaptureEnabled = c.capture
	s.ConfiguredSession = HasSession(c.configured)
	s.PersistenceEnabled = c.state.storage != nil
	s.PersistencePending = s.PersistenceEnabled && c.state.revision != c.state.saved
	s.Expired = c.state.expired
	s.RestoredSessions = c.state.restoredSessions
	s.PersistenceErrors = c.state.persistenceErrors
	if !c.closed {
		for _, session := range c.state.sessions {
			if now.Sub(session.Seen) <= cookieTTL {
				s.CachedSessions++
			}
		}
	}
	return s
}

func (s *state) expireLocked(now time.Time) {
	for source, session := range s.sessions {
		if now.Sub(session.Seen) > cookieTTL {
			delete(s.sessions, source)
			s.expired++
			s.revision++
		}
	}
}

// HasSession reports whether the Cookie header contains a nonempty SESSDATA value.
func HasSession(cookie string) bool {
	request := http.Request{Header: http.Header{"Cookie": {cookie}}}
	session, err := request.Cookie("SESSDATA")
	return err == nil && session.Value != ""
}
