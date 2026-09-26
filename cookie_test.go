// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/daeuniverse/dae/component/plugin"
)

func selectTestCookie(p *bilijump, source string, headers ...string) string {
	r := httptest.NewRequest("GET", "https://www.bilibili.com/", nil)
	for _, header := range headers {
		r.Header.Add("Cookie", header)
	}
	return p.cookies.selectFor(source, r)
}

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
			conf := testConfig(t)
			conf.Cookie = tc.configured
			p := newTestPlugin(t, conf)
			if tc.captured != "" {
				selectTestCookie(p, "client", tc.captured)
			}
			got := selectTestCookie(p, "client", tc.headers...)
			if got != usableCookie(tc.want) {
				t.Fatalf("selected %q, want %q", got, usableCookie(tc.want))
			}
			if hasSession(got) {
				if next := selectTestCookie(p, "client"); next != got {
					t.Fatalf("later request lost login: %q", next)
				}
			}
			if other := selectTestCookie(p, "other"); other != usableCookie(tc.configured) {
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
			p := newTestPlugin(t, testConfig(t))
			selectTestCookie(p, "client", tc.previous)
			if hasSession(selectTestCookie(p, "client", tc.current)) || hasSession(selectTestCookie(p, "client")) {
				t.Fatal("reused login after explicit invalidation")
			}
			if s := p.Report().(report).Cookies; s.CachedSessions != 0 || s.Invalidated != 1 {
				t.Fatalf("lost invalidation diagnostic: %+v", s)
			}
		})
	}
}

func TestCookieCaptureBoundaries(t *testing.T) {
	conf := testConfig(t)
	conf.CaptureCookie, conf.Cookie = false, "SESSDATA=fixed"
	p := newTestPlugin(t, conf)
	if got := selectTestCookie(p, "client", "SESSDATA=captured"); got != conf.Cookie || len(p.cookies.sessions) != 0 {
		t.Fatal("captured cookies while capture is disabled")
	}
	p = newTestPlugin(t, testConfig(t))
	if !hasSession(selectTestCookie(p, "", "SESSDATA=request-only")) || hasSession(selectTestCookie(p, "")) || len(p.cookies.sessions) != 0 {
		t.Fatal("unknown source retained a reusable login")
	}
	selectTestCookie(p, "192.0.2.1", "SESSDATA=ipv4")
	if hasSession(selectTestCookie(p, "2001:db8::1", "buvid3=ipv6")) {
		t.Fatal("credentials crossed address families")
	}
}

func TestCookieCacheExpiryAndCapacity(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	seen := time.Now().Add(-cookieTTL / 2)
	p.cookies.sessions["client"] = credential{Cookie: "SESSDATA=session", Seen: seen}
	if !hasSession(selectTestCookie(p, "client", "buvid3=device")) || !p.cookies.sessions["client"].Seen.Equal(seen) {
		t.Fatal("device traffic renewed the login lifetime")
	}
	p.cookies.sessions["client"] = credential{Cookie: "SESSDATA=session", Seen: time.Now().Add(-cookieTTL - time.Second)}
	if p.Report().(report).Cookies.CachedSessions != 0 {
		t.Fatal("report counted expired credentials as available")
	}
	if hasSession(selectTestCookie(p, "client", "buvid3=device")) || p.Report().(report).Cookies.Expired != 1 {
		t.Fatal("expired login remained available")
	}
	for i := range cookieLimit {
		p.cookies.sessions[fmt.Sprint(i)] = credential{Cookie: "SESSDATA=session", Seen: seen.Add(time.Duration(i) * time.Second)}
	}
	selectTestCookie(p, "1", "SESSDATA=updated")
	if len(p.cookies.sessions) != cookieLimit || p.cookies.sessions["0"].Cookie == "" {
		t.Fatal("refreshing a full cache evicted another client")
	}
	selectTestCookie(p, "new", "SESSDATA=new")
	if len(p.cookies.sessions) != cookieLimit || p.cookies.sessions["0"].Cookie != "" || p.cookies.sessions["1"].Cookie != "SESSDATA=updated" {
		t.Fatal("bounded cache did not evict the oldest login")
	}
	stop := startWorker(t, p, fixtureClient(t, nil, nil))
	stop()
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if len(p.cookies.sessions) != 0 || p.Report().(report).Cookies.CachedSessions != 0 {
		t.Fatal("shutdown retained captured credentials")
	}
}

func TestCookieStatusSourcesAndPrivacy(t *testing.T) {
	conf := testConfig(t)
	conf.Cookie = "SESSDATA=private-fallback"
	p := newTestPlugin(t, conf)
	selectTestCookie(p, "192.0.2.1", "SESSDATA=private-session")
	selectTestCookie(p, "192.0.2.1", "buvid3=device")
	selectTestCookie(p, "2001:db8::1", "buvid3=device")
	s := p.Report().(report)
	if !s.Cookies.CaptureEnabled || !s.Cookies.ConfiguredSession || s.Cookies.CachedSessions != 1 || s.Cookies.FromRequest != 1 || s.Cookies.FromCache != 1 || s.Cookies.FromConfig != 1 || s.Cookies.Missing != 0 {
		t.Fatalf("wrong selection diagnostics: %+v", s.Cookies)
	}
	detail, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	command := Commands(plugin.CommandServices{Status: func(context.Context) ([]plugin.InstanceStatus, error) {
		return []plugin.InstanceStatus{{ID: "bilijump", Type: "bilijump", State: "active", Details: detail}}, nil
	}})[0]
	var output bytes.Buffer
	command.SetOut(&output)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Cookies: capture=true configured_session=true cached_sessions=1; selected request=1 cache=1 configured=1 missing=0") {
		t.Fatalf("missing cookie summary:\n%s", output.String())
	}
	for _, secret := range []string{"SESSDATA", "private-session", "private-fallback", "192.0.2.1", "2001:db8::1"} {
		if bytes.Contains(detail, []byte(secret)) || strings.Contains(output.String(), secret) {
			t.Fatalf("credential diagnostic exposed %s", secret)
		}
	}
}

func TestConcurrentCookieCaptureAndReport(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	var done sync.WaitGroup
	for i := range 8 {
		done.Go(func() {
			source := fmt.Sprint(i)
			login := "SESSDATA=session-" + source
			for range 8 {
				selectTestCookie(p, source, login)
				if got := selectTestCookie(p, source, "buvid3=device"); got != login {
					t.Errorf("concurrent capture selected %q, want %q", got, login)
				}
				p.Report()
			}
		})
	}
	done.Wait()
}
