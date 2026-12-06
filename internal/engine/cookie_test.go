// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/LostAttractor/kaguya/api"
	"github.com/LostAttractor/kaguya/client/plugincli"
	"github.com/LostAttractor/kaguya/component/plugin"
)

func selectTestCookie(p *bilijump, source string, headers ...string) string {
	r := httptest.NewRequest("GET", "https://www.bilibili.com/", nil)
	for _, header := range headers {
		r.Header.Add("Cookie", header)
	}
	return p.cookies.SelectFor(source, r)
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
	command := Commands(plugincli.Services{Status: func(context.Context) (api.PluginStatus, error) {
		return api.PluginStatus{Plugins: []api.PluginInstanceStatus{{ID: "bilijump", Type: "bilijump", State: "active", Details: detail}}}, nil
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

func TestRemoteAddrFallbackNormalizesClientIP(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	handler := p.Wrap(plugin.Flow{}, func(*plugin.Exchange) (*plugin.Response, error) {
		return plugin.NewResponse(&http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, testBodyMemory), nil
	})
	send := func(remoteAddr, cookie string) {
		r := httptest.NewRequest("GET", "https://www.bilibili.com/", nil)
		r.RemoteAddr = remoteAddr
		if cookie != "" {
			r.Header.Set("Cookie", cookie)
		}
		resp, err := handler(&plugin.Exchange{Request: plugin.NewRequest(r, testBodyMemory)})
		if err != nil {
			t.Fatal(err)
		}
		resp.Close()
	}
	send("[::ffff:192.0.2.10]:1234", "SESSDATA=v4mapped")
	if got := selectTestCookie(p, "192.0.2.10", "buvid3=dev"); got != "SESSDATA=v4mapped" {
		t.Fatalf("IPv4-mapped RemoteAddr was not unmapped: got %q", got)
	}
	send("[2001:0db8::0001]:1234", "SESSDATA=v6canon")
	if got := selectTestCookie(p, "2001:db8::1", "buvid3=dev"); got != "SESSDATA=v6canon" {
		t.Fatalf("IPv6 RemoteAddr was not canonicalized: got %q", got)
	}
}
