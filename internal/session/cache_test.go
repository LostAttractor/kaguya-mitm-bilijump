// SPDX-License-Identifier: AGPL-3.0-only

package session

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/daeuniverse/dae/component/plugin"
)

func TestCookieSelectionPreservesLogin(t *testing.T) {
	const login = "SESSDATA=session; DedeUserID=1; bili_jct=csrf; buvid3=original"
	for _, tc := range []struct {
		name, captured, configured string
		headers                    []string
		want                       string
	}{
		{"no Cookie", login, "", nil, login},
		{"device only", login, "", []string{"buvid3=new-device; buvid4=another"}, login},
		{"same account", login, "", []string{"DedeUserID=1; buvid3=new-device"}, login},
		{"cache before configuration", login, "SESSDATA=fallback", []string{"buvid3=device"}, login},
		{"configuration before device", "", "SESSDATA=fallback", []string{"buvid3=device"}, "SESSDATA=fallback"},
		{"configuration without header", "", "SESSDATA=fallback", nil, "SESSDATA=fallback"},
		{"device only without login", "", "", []string{"buvid3=device"}, "buvid3=device"},
		{"split headers", "", "SESSDATA=fallback", []string{"buvid3=device", "SESSDATA=split"}, "SESSDATA=split; buvid3=device"},
		{"replace entire login", login, "SESSDATA=fallback", []string{"SESSDATA=new-session; DedeUserID=2"}, "SESSDATA=new-session; DedeUserID=2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCache(t, true, tc.configured, nil, nil)
			if tc.captured != "" {
				selectTestCookie(c, "client", tc.captured)
			}
			got := selectTestCookie(c, "client", tc.headers...)
			if got != Sanitize(tc.want) {
				t.Fatalf("selected %q, want %q", got, Sanitize(tc.want))
			}
			if HasSession(got) {
				if next := selectTestCookie(c, "client"); next != got {
					t.Fatalf("later request lost login: %q", next)
				}
			}
			if other := selectTestCookie(c, "other"); other != Sanitize(tc.configured) {
				t.Fatal("captured credentials crossed source boundaries")
			}
		})
	}
}

func TestCookieExplicitInvalidation(t *testing.T) {
	for _, tc := range []struct{ name, previous, current string }{
		{"cleared session", "SESSDATA=old; DedeUserID=1", "SESSDATA=; buvid3=device"},
		{"cleared account", "SESSDATA=old; DedeUserID=1", "DedeUserID="},
		{"different account", "SESSDATA=old; DedeUserID=1", "DedeUserID=2"},
		{"previous account unknown", "SESSDATA=old", "DedeUserID=2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCache(t, true, "", nil, nil)
			selectTestCookie(c, "client", tc.previous)
			if HasSession(selectTestCookie(c, "client", tc.current)) || HasSession(selectTestCookie(c, "client")) {
				t.Fatal("reused login after explicit invalidation")
			}
			if s := c.Report(time.Now()); s.CachedSessions != 0 || s.Invalidated != 1 {
				t.Fatalf("lost invalidation diagnostic: %+v", s)
			}
		})
	}
}

func TestCookieCaptureBoundaries(t *testing.T) {
	c := newTestCache(t, false, "SESSDATA=fixed", nil, nil)
	if got := selectTestCookie(c, "client", "SESSDATA=captured"); got != "SESSDATA=fixed" || len(c.state.sessions) != 0 {
		t.Fatal("captured cookies while capture is disabled")
	}
	c = newTestCache(t, true, "", nil, nil)
	if !HasSession(selectTestCookie(c, "", "SESSDATA=request-only")) || HasSession(selectTestCookie(c, "")) || len(c.state.sessions) != 0 {
		t.Fatal("unknown source retained a reusable login")
	}
	selectTestCookie(c, "192.0.2.1", "SESSDATA=ipv4")
	if HasSession(selectTestCookie(c, "2001:db8::1", "buvid3=ipv6")) {
		t.Fatal("credentials crossed address families")
	}
}

func TestCookieCacheExpiryAndCapacity(t *testing.T) {
	c := newTestCache(t, true, "", nil, nil)
	seen := time.Now().Add(-cookieTTL / 2)
	c.state.sessions["client"] = credential{Cookie: "SESSDATA=session", Seen: seen}
	if !HasSession(selectTestCookie(c, "client", "buvid3=device")) || !c.state.sessions["client"].Seen.Equal(seen) {
		t.Fatal("device traffic renewed the login lifetime")
	}
	c.state.sessions["client"] = credential{Cookie: "SESSDATA=session", Seen: time.Now().Add(-cookieTTL - time.Second)}
	if c.Report(time.Now()).CachedSessions != 0 {
		t.Fatal("report counted expired credentials as available")
	}
	if HasSession(selectTestCookie(c, "client", "buvid3=device")) || c.Report(time.Now()).Expired != 1 {
		t.Fatal("expired login remained available")
	}
	for i := range cookieLimit {
		c.state.sessions[fmt.Sprint(i)] = credential{Cookie: "SESSDATA=session", Seen: seen.Add(time.Duration(i) * time.Second)}
	}
	selectTestCookie(c, "1", "SESSDATA=updated")
	if len(c.state.sessions) != cookieLimit || c.state.sessions["0"].Cookie == "" {
		t.Fatal("refreshing a full cache evicted another client")
	}
	selectTestCookie(c, "new", "SESSDATA=new")
	if len(c.state.sessions) != cookieLimit || c.state.sessions["0"].Cookie != "" || c.state.sessions["1"].Cookie != "SESSDATA=updated" {
		t.Fatal("bounded cache did not evict the oldest login")
	}
	c.Close()
	if len(c.state.sessions) != 0 || c.Report(time.Now()).CachedSessions != 0 {
		t.Fatal("shutdown retained captured credentials")
	}
}

func newTestCache(t *testing.T, capture bool, configured string, storage plugin.Storage, shared plugin.SharedStates) *Cache {
	t.Helper()
	c, err := New(t.Context(), capture, configured, storage, shared, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func selectTestCookie(c *Cache, source string, headers ...string) string {
	r := httptest.NewRequest("GET", "https://www.bilibili.com/", nil)
	for _, header := range headers {
		r.Header.Add("Cookie", header)
	}
	return c.SelectFor(source, r)
}
