// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	mitmca "github.com/LostAttractor/kaguya/component/ca"
	"github.com/LostAttractor/kaguya/component/mitm"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/component/pluginhost"
	"github.com/LostAttractor/kaguya/pkg/config_parser"
	log "github.com/sirupsen/logrus"
)

func sharedHost(t *testing.T, pool *pluginhost.StatePool, base, id string, workers int, previous *mitm.Host, client *http.Client, settings string) (*mitm.Host, *bilijump) {
	t.Helper()
	sections, err := config_parser.Parse(fmt.Sprintf(`%s {
		cloud_cache: false
		api_url: 'https://model.test/v1/chat/completions'
		model: fixture
		api_key: model-secret
		cache_file: cache.json
		workers: %d
		%s
	}`, id, workers, settings))
	if err != nil {
		t.Fatal(err)
	}
	configured, err := pluginhost.Configure(map[string]plugin.Definition{"bilijump": {Configure: Configure}}, []plugin.Spec{{Type: "bilijump", ID: id, Config: sections[0]}})
	if err != nil {
		t.Fatal(err)
	}
	var authority *mitmca.Authority
	if previous != nil {
		authority = previous.Authority()
	} else {
		dir := t.TempDir()
		cert, key := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca.key")
		if err := mitmca.Generate(cert, key, "shared state fixture", time.Hour); err != nil {
			t.Fatal(err)
		}
		authority, err = mitmca.Load(cert, key)
		if err != nil {
			t.Fatal(err)
		}
	}
	if client == nil {
		client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			t.Errorf("unexpected background request: %s", r.URL)
			return nil, fmt.Errorf("no network in shared state fixture")
		})}
	}
	logger := log.New()
	logger.SetOutput(io.Discard)
	entry := log.NewEntry(logger)
	h, err := mitm.Load(t.Context(), configured, mitm.Options{Authority: authority, BodyMemory: testBodyMemory, Logger: entry}, plugin.ResourceServices{BaseDir: base, Logger: entry}, plugin.RuntimeServices{BaseDir: base, SharedStates: pool, Logger: entry, HTTPClient: client}, previous)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeSharedHost(t, h) })
	p, ok := plugin.InstanceState[*bilijump](h.Instances()[0].Plugin)
	if !ok {
		t.Fatalf("unexpected plugin state %T", h.Instances()[0].Plugin)
	}
	return h, p
}

func startSharedHost(t *testing.T, h *mitm.Host) {
	t.Helper()
	if err := h.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func closeSharedHost(t *testing.T, h *mitm.Host) {
	t.Helper()
	h.StopWorkers()
	if err := h.Close(); err != nil {
		t.Error(err)
	}
}

func sharedPool(t *testing.T) *pluginhost.StatePool {
	t.Helper()
	pool := new(pluginhost.StatePool)
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	})
	return pool
}

type cookieSourceConn struct{ net.Conn }

func (cookieSourceConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 12345}
}

// Keep an actual host connection alive across publication, without TCP sockets.
func sharedCookieConnection(t *testing.T, h *mitm.Host) func(string) {
	t.Helper()
	server, client := net.Pipe()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		err := h.ServeConn(cookieSourceConn{server}, plugin.Flow{Host: "www.bilibili.com", Port: 80}, func(*http.Request) (mitm.UpstreamPlan, error) {
			return mitm.UpstreamPlan{Key: "offline", Dial: func(context.Context, string, string) (net.Conn, error) {
				upstream, peer := net.Pipe()
				go func() {
					defer peer.Close()
					_ = peer.SetDeadline(time.Now().Add(3 * time.Second))
					request, err := http.ReadRequest(bufio.NewReader(peer))
					if err != nil {
						t.Error(err)
						return
					}
					request.Body.Close()
					_, err = io.WriteString(peer, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
					if err != nil {
						t.Error(err)
					}
				}()
				return upstream, nil
			}}, nil
		})
		if err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(func() {
		_ = client.Close()
		await(t, finished)
	})
	reader := bufio.NewReader(client)
	return func(cookie string) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://www.bilibili.com/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if cookie != "" {
			request.Header.Set("Cookie", cookie)
		}
		if err := client.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := request.Write(client); err != nil {
			t.Fatal(err)
		}
		response, err := http.ReadResponse(reader, request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusNoContent {
			t.Fatalf("host response = %d, want 204", response.StatusCode)
		}
	}
}

func TestSharedHostLateCookieChange(t *testing.T) {
	for _, change := range []struct{ name, cookie, want string }{
		{"logout", "SESSDATA=", ""},
		{"account_switch", "DedeUserID=2", ""},
		{"new_login", "SESSDATA=new; DedeUserID=2", "DedeUserID=2; SESSDATA=new"},
	} {
		t.Run(change.name, func(t *testing.T) {
			pool, base := sharedPool(t), t.TempDir()
			oldHost, old := sharedHost(t, pool, base, "personal", 1, nil, nil, "")
			startSharedHost(t, oldHost)
			oldRequest := sharedCookieConnection(t, oldHost)
			oldRequest("SESSDATA=old; DedeUserID=1")
			if err := old.cookies.Flush(); err != nil {
				t.Fatal(err)
			}

			newHost, next := sharedHost(t, pool, base, "personal", 2, oldHost, nil, "")
			if next == old {
				t.Fatal("changed workers reused the old plugin")
			}
			startSharedHost(t, newHost) // Publication precedes retiring the old workers.
			newRequest := sharedCookieConnection(t, newHost)
			newRequest("")
			if next.Report().(report).Cookies.FromRequest != 0 {
				t.Fatal("new generation inherited the old generation's selection counters")
			}
			if got := selectTestCookie(next, "192.0.2.1"); got != "DedeUserID=1; SESSDATA=old" {
				t.Fatalf("new generation did not first read the old login: %q", got)
			}
			oldHost.StopWorkers()
			oldRequest(change.cookie)
			before := next.Report().(report).Cookies
			newRequest("")
			after := next.Report().(report).Cookies
			if change.want == "" && (after.FromCache != before.FromCache || after.Missing != before.Missing+1) {
				t.Fatalf("new request reused a login invalidated by the old connection: before=%+v after=%+v", before, after)
			}
			if got := selectTestCookie(next, "192.0.2.1"); got != change.want {
				t.Fatalf("late update = %q, want %q", got, change.want)
			}
			closeSharedHost(t, oldHost)
			if got := selectTestCookie(next, "192.0.2.1"); got != change.want {
				t.Fatalf("old Close changed the surviving generation: %q", got)
			}
			closeSharedHost(t, newHost)

			restartedHost, restarted := sharedHost(t, sharedPool(t), base, "personal", 1, nil, nil, "")
			startSharedHost(t, restartedHost)
			if got := selectTestCookie(restarted, "192.0.2.1"); got != change.want {
				t.Fatalf("independent pool restored stale disk credentials: %q", got)
			}
		})
	}
}

func TestSharedHostLateResultsMergeAndRestart(t *testing.T) {
	pool, base := sharedPool(t), t.TempDir()
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	oldClient := fixtureClient(t, func(r *http.Request) (*http.Response, error) {
		close(entered)
		select {
		case <-resume:
			return modelResponse(`{"ads":[{"start_time":10,"end_time":20}]}`), nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}, nil)
	oldHost, old := sharedHost(t, pool, base, "personal", 1, nil, oldClient, "")
	startSharedHost(t, oldHost)
	videoA, videoB := biliwire.Video{Aid: 100, CID: 200}, biliwire.Video{Aid: 100, CID: 201}
	resultA := old.enqueue("192.0.2.1", "", videoA)
	if resultA == nil {
		t.Fatal("old task was not admitted")
	}
	await(t, entered)

	newClient := fixtureClient(t, func(*http.Request) (*http.Response, error) {
		return modelResponse(`{"ads":[{"start_time":30,"end_time":40}]}`), nil
	}, nil)
	newHost, next := sharedHost(t, pool, base, "personal", 2, oldHost, newClient, "")
	if next == old {
		t.Fatal("changed workers reused the old plugin")
	}
	startSharedHost(t, newHost)
	next.mu.Lock()
	privateTasks := len(next.entries) == 0 && len(next.metadata) == 0
	next.mu.Unlock()
	if !privateTasks {
		t.Fatal("new generation inherited an active task or its metadata")
	}
	resultB := next.enqueue("192.0.2.1", "", videoB)
	if resultB == nil {
		t.Fatal("new task was not admitted")
	}
	await(t, resultB.done)
	if err := next.results.Flush(); err != nil {
		t.Fatal(err)
	}
	release() // A completes after B was already published and persisted.
	await(t, resultA.done)
	if resultA.State != stateSuccess || resultB.State != stateSuccess {
		t.Fatalf("recognition failed: A=%+v B=%+v", resultA.taskStatus, resultB.taskStatus)
	}
	closeSharedHost(t, oldHost)
	sharedA := next.enqueue("192.0.2.1", "", videoA)
	if sharedA == nil || sharedA == resultA || sharedA.Source != "cache" || !slices.Equal(sharedA.ads, resultA.ads) {
		t.Fatal("surviving generation did not read the old generation's late completed result")
	}
	closeSharedHost(t, newHost)

	restartedHost, restarted := sharedHost(t, sharedPool(t), base, "personal", 1, nil, nil, "")
	startSharedHost(t, restartedHost)
	for _, test := range []struct {
		video biliwire.Video
		ads   []timeline.Segment
	}{{videoA, []timeline.Segment{{Start: 10, End: 20}}}, {videoB, []timeline.Segment{{Start: 30, End: 40}}}} {
		result := restarted.enqueue("192.0.2.1", "", test.video)
		if result == nil || result.State != stateSuccess || result.Source != "cache" || !slices.Equal(result.ads, test.ads) {
			t.Fatalf("independent pool lost completed result for CID %d: %+v", test.video.CID, result)
		}
	}
}

func TestSharedHostLeaseChainAndUnchangedReuse(t *testing.T) {
	pool, base := sharedPool(t), t.TempDir()
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected background request: %s", r.URL)
		return nil, fmt.Errorf("no network in shared state fixture")
	})}
	aHost, a := sharedHost(t, pool, base, "personal", 1, nil, client, "")
	startSharedHost(t, aHost)
	selectTestCookie(a, "192.0.2.1", "SESSDATA=a")
	bHost, b := sharedHost(t, pool, base, "personal", 2, aHost, client, "")
	startSharedHost(t, bHost)
	cHost, c := sharedHost(t, pool, base, "personal", 3, bHost, client, "")
	startSharedHost(t, cHost)
	if a == b || b == c || a == c {
		t.Fatal("changed generations did not get separate plugin instances")
	}
	abandoned, _ := sharedHost(t, pool, base, "personal", 4, cHost, client, "")
	closeSharedHost(t, abandoned)
	reusedHost, reused := sharedHost(t, pool, base, "personal", 3, cHost, client, "")
	if reused != c {
		t.Fatal("unchanged configuration did not reuse its instance")
	}
	startSharedHost(t, reusedHost)
	selectTestCookie(a, "192.0.2.1", "SESSDATA=latest")
	for _, h := range []*mitm.Host{bHost, aHost, cHost} {
		closeSharedHost(t, h)
		if got := selectTestCookie(reused, "192.0.2.1"); got != "SESSDATA=latest" {
			t.Fatalf("retiring one lease cleared a surviving generation: %q", got)
		}
	}
	reused.mu.Lock()
	stopped := reused.stopped
	reused.mu.Unlock()
	if stopped {
		t.Fatal("retiring the prior host stopped an unchanged reused worker")
	}
	closeSharedHost(t, reusedHost)
	// Removal releases every host; re-adding must restore the final snapshot.
	addedHost, added := sharedHost(t, pool, base, "personal", 1, nil, client, "")
	startSharedHost(t, addedHost)
	if added == reused || selectTestCookie(added, "192.0.2.1") != "SESSDATA=latest" {
		t.Fatal("remove/re-add failed to restore the last lease's state")
	}
}

func TestSharedHostCookieScopeAndOptOut(t *testing.T) {
	pool, base := sharedPool(t), t.TempDir()
	originalHost, original := sharedHost(t, pool, base, "personal", 1, nil, nil, "")
	startSharedHost(t, originalHost)
	selectTestCookie(original, "192.0.2.1", "SESSDATA=original")
	if err := original.cookies.Flush(); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, base, id, settings string }{
		{"other_id", base, "other", ""},
		{"other_base", t.TempDir(), "personal", ""},
		{"persist_disabled", base, "personal", "persist_cookie: false"},
		{"capture_disabled", base, "personal", "capture_cookie: false"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, isolated := sharedHost(t, pool, test.base, test.id, 2, originalHost, nil, test.settings)
			startSharedHost(t, h)
			sameScope := test.base == base && test.id == "personal"
			if (isolated.results.state == original.results.state) != sameScope {
				t.Fatal("result cache sharing did not follow the host's instance scope")
			}
			if got := selectTestCookie(isolated, "192.0.2.1"); got != "" {
				t.Fatalf("isolated instance borrowed original login: %q", got)
			}
			selectTestCookie(isolated, "192.0.2.1", "SESSDATA=isolated")
			closeSharedHost(t, h)
			if got := selectTestCookie(original, "192.0.2.1"); got != "SESSDATA=original" {
				t.Fatalf("isolated capture/close changed original login: %q", got)
			}
		})
	}
}
