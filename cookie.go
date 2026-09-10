// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	cookieTTL   = time.Hour
	cookieLimit = 256
)

type credential struct {
	cookie string
	seen   time.Time // Last observation of a nonempty SESSDATA, not last use.
}

type cookieStatus struct {
	CaptureEnabled    bool   `json:"capture_enabled"`
	ConfiguredSession bool   `json:"configured_session"`
	CachedSessions    int    `json:"cached_sessions"`
	FromRequest       uint64 `json:"selected_request"`
	FromCache         uint64 `json:"selected_cache"`
	FromConfig        uint64 `json:"selected_configured"`
	Missing           uint64 `json:"missing_session"`
	Expired           uint64 `json:"expired_sessions"`
	Invalidated       uint64 `json:"invalidated_sessions"`
}

func usableCookie(raw string) string {
	r := &http.Request{Header: http.Header{"Cookie": {raw}}}
	values := make(map[string]string)
	for _, c := range r.Cookies() {
		switch c.Name {
		case "SESSDATA", "bili_jct", "DedeUserID", "DedeUserID__ckMd5", "buvid3", "buvid4":
			values[c.Name] = c.Value
		}
	}
	var keys, out []string
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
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

func (p *bilijump) cookieFor(source string, r *http.Request) string {
	current := ""
	if p.conf.CaptureCookie {
		// HTTP/2 may split Cookie across multiple header fields.
		if raw := strings.Join(r.Header.Values("Cookie"), "; "); len(raw) <= 16384 {
			current = usableCookie(raw)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conf.CaptureCookie {
		now := time.Now()
		for key, c := range p.cookies {
			if now.Sub(c.seen) > cookieTTL {
				delete(p.cookies, key)
				p.cookieStats.Expired++
			}
		}
		if hasSession(current) {
			if source != "" && !p.stopped {
				if _, exists := p.cookies[source]; !exists && len(p.cookies) >= cookieLimit {
					oldest := ""
					for key, c := range p.cookies {
						if oldest == "" || c.seen.Before(p.cookies[oldest].seen) {
							oldest = key
						}
					}
					delete(p.cookies, oldest)
				}
				p.cookies[source] = credential{current, now}
			}
			p.cookieStats.FromRequest++
			return current
		}
		if cached, ok := p.cookies[source]; source != "" && ok {
			// A device-only request is not logout. Explicit clearing or an
			// account change must, however, stop reusing the previous login.
			_, cleared := cookieValue(current, "SESSDATA")
			account, identified := cookieValue(current, "DedeUserID")
			previous, _ := cookieValue(cached.cookie, "DedeUserID")
			if cleared || identified && (account == "" || account != previous) {
				delete(p.cookies, source)
				p.cookieStats.Invalidated++
			} else {
				p.cookieStats.FromCache++
				return cached.cookie
			}
		}
	}
	if hasSession(p.conf.Cookie) {
		p.cookieStats.FromConfig++
		return p.conf.Cookie
	}
	p.cookieStats.Missing++
	if current != "" {
		return current
	}
	return p.conf.Cookie
}

// Caller holds p.mu. Do not expose credentials or IPs, or mutate the cache
// while reporting; count only entries that can still be selected.
func (p *bilijump) cookieReportLocked(now time.Time) cookieStatus {
	s := p.cookieStats
	s.CaptureEnabled = p.conf.CaptureCookie
	s.ConfiguredSession = hasSession(p.conf.Cookie)
	for _, c := range p.cookies {
		if now.Sub(c.seen) <= cookieTTL {
			s.CachedSessions++
		}
	}
	return s
}

func renderCookies(s cookieStatus) string {
	return fmt.Sprintf("Cookies: capture=%t configured_session=%t cached_sessions=%d; selected request=%d cache=%d configured=%d missing=%d; expired=%d invalidated=%d",
		s.CaptureEnabled, s.ConfiguredSession, s.CachedSessions, s.FromRequest, s.FromCache, s.FromConfig, s.Missing, s.Expired, s.Invalidated)
}
