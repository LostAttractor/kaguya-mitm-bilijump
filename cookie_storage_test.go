// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daeuniverse/dae/component/mitm"
	"github.com/daeuniverse/dae/component/plugin"
	"github.com/daeuniverse/dae/component/pluginhost"
	"github.com/daeuniverse/dae/pkg/config_parser"
	log "github.com/sirupsen/logrus"
)

func cookieTestStorage(t *testing.T) plugin.Storage {
	t.Helper()
	_, p := loadCookieHost(t, t.TempDir())
	return p.cookies.storage
}

func loadCookieHost(t *testing.T, base string) (*mitm.Host, *bilijump) {
	t.Helper()
	sections, err := config_parser.Parse("personal {}")
	if err != nil {
		t.Fatal(err)
	}
	var prepared *bilijump
	definitions := map[string]plugin.Definition{"bilijump": {Configure: func(spec plugin.Spec) (plugin.Factory, error) {
		factory, err := Configure(spec)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, services plugin.Services) (plugin.Plugin, error) {
			p, err := factory(ctx, services)
			if err == nil {
				prepared = p.(*bilijump)
			}
			return p, err
		}, nil
	}}}
	configured, err := pluginhost.Configure(definitions, []plugin.Spec{{Type: "bilijump", ID: "personal", Config: sections[0]}})
	if err != nil {
		t.Fatal(err)
	}
	h, err := mitm.Load(t.Context(), configured, mitm.Options{DisableHTTP: true, HTTPClient: http.DefaultClient}, plugin.Services{BaseDir: base}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h, prepared
}

func setupCookiePlugin(t *testing.T, storage plugin.Storage, settings string, logger *log.Entry) *bilijump {
	t.Helper()
	sections, err := config_parser.Parse("personal { " + settings + " }")
	if err != nil {
		t.Fatal(err)
	}
	factory, err := Configure(plugin.Spec{ID: "personal", Type: "bilijump", Config: sections[0]})
	if err != nil {
		t.Fatal(err)
	}
	implementation, err := factory(t.Context(), plugin.Services{Storage: storage, Logger: logger, BodyMemory: testBodyMemory})
	if err != nil {
		t.Fatal(err)
	}
	p := implementation.(*bilijump)
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestCookiePersistenceRestartAndInvalidation(t *testing.T) {
	storage := cookieTestStorage(t)
	p := setupCookiePlugin(t, storage, "cookie: 'SESSDATA=configured-secret'", nil)
	selectTestCookie(p, "192.0.2.1", "SESSDATA=ipv4-secret; DedeUserID=1; unrelated=discard")
	selectTestCookie(p, "2001:db8::1", "SESSDATA=ipv6-secret; DedeUserID=2")
	selectTestCookie(p, "", "SESSDATA=unknown-source")
	seen := p.cookies.sessions["192.0.2.1"].Seen
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := storage.Get(cookieStorageKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, unwanted := range []string{"configured-secret", "unknown-source", "unrelated"} {
		if bytes.Contains(raw, []byte(unwanted)) {
			t.Fatalf("persisted %s", unwanted)
		}
	}
	p = setupCookiePlugin(t, storage, "", nil)
	if got := selectTestCookie(p, "192.0.2.1", "buvid3=device"); got != "DedeUserID=1; SESSDATA=ipv4-secret" {
		t.Fatalf("restored login = %q", got)
	}
	if !p.cookies.sessions["192.0.2.1"].Seen.Equal(seen) {
		t.Fatal("restart or device traffic renewed the login lifetime")
	}
	if got := selectTestCookie(p, "2001:db8::1"); got != "DedeUserID=2; SESSDATA=ipv6-secret" {
		t.Fatalf("IPv6 login = %q", got)
	}
	if hasSession(selectTestCookie(p, "192.0.2.2")) {
		t.Fatal("restored credentials crossed client boundaries")
	}
	if s := p.Report().(report).Cookies; !s.PersistenceEnabled || s.RestoredSessions != 2 || s.PersistencePending {
		t.Fatalf("restore status = %+v", s)
	}
	selectTestCookie(p, "192.0.2.1", "DedeUserID=3")
	selectTestCookie(p, "2001:db8::1", "SESSDATA=")
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.Get(cookieStorageKey); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("invalidated credentials remained on disk: %v", err)
	}
	p = setupCookiePlugin(t, storage, "", nil)
	if hasSession(selectTestCookie(p, "192.0.2.1")) || hasSession(selectTestCookie(p, "2001:db8::1")) {
		t.Fatal("restart resurrected invalidated credentials")
	}
}

func TestCookiePersistenceReloadReadsFinalState(t *testing.T) {
	for _, change := range []string{"SESSDATA=new", "SESSDATA="} {
		t.Run(change, func(t *testing.T) {
			base := t.TempDir()
			first, original := loadCookieHost(t, base)
			if err := first.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			selectTestCookie(original, "192.0.2.1", "SESSDATA=old")
			if err := original.cookies.flush(); err != nil {
				t.Fatal(err)
			}
			abandoned, _ := loadCookieHost(t, base)
			if err := abandoned.Close(); err != nil {
				t.Fatal(err)
			}
			next, replacement := loadCookieHost(t, base) // Preparation overlaps the active instance.
			selectTestCookie(original, "192.0.2.1", change)
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			if err := next.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := change
			if change == "SESSDATA=" {
				want = ""
			}
			if got := selectTestCookie(replacement, "192.0.2.1"); got != want {
				t.Fatalf("reload used preparation-time state: %q, want %q", got, want)
			}
		})
	}
}

func TestCookiePersistenceOptOut(t *testing.T) {
	for _, settings := range []string{"persist_cookie: false", "capture_cookie: false"} {
		t.Run(settings, func(t *testing.T) {
			storage := cookieTestStorage(t)
			original := setupCookiePlugin(t, storage, "", nil)
			selectTestCookie(original, "192.0.2.1", "SESSDATA=stored")
			if err := original.Close(); err != nil {
				t.Fatal(err)
			}
			raw, err := storage.Get(cookieStorageKey)
			if err != nil {
				t.Fatal(err)
			}
			p := setupCookiePlugin(t, storage, settings, nil)
			if hasSession(selectTestCookie(p, "192.0.2.1")) || p.Report().(report).Cookies.PersistenceEnabled {
				t.Fatal("restored credentials with persistence/capture disabled")
			}
			selectTestCookie(p, "192.0.2.1", "SESSDATA=memory-only")
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}
			if got, err := storage.Get(cookieStorageKey); err != nil || !bytes.Equal(got, raw) {
				t.Fatal("disabled persistence modified stored state")
			}
		})
	}
}

func TestCookiePersistenceValidationAndExpiry(t *testing.T) {
	storage := cookieTestStorage(t)
	now := time.Now()
	snapshot := cookieSnapshot{Version: 1, Sessions: map[string]credential{
		"192.0.2.1": {Cookie: "SESSDATA=valid; unrelated=discard", Seen: now.Add(-time.Minute)},
		"192.0.2.2": {Cookie: "SESSDATA=expired", Seen: now.Add(-cookieTTL - time.Second)},
		"192.0.2.3": {Cookie: "SESSDATA=future", Seen: now.Add(time.Hour)},
		"192.0.2.4": {Cookie: "buvid3=device", Seen: now},
		"192.0.2.5": {Cookie: "SESSDATA=oversize" + strings.Repeat("x", 16384), Seen: now},
		"not-an-ip": {Cookie: "SESSDATA=invalid-source", Seen: now},
	}}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.Put(cookieStorageKey, raw); err != nil {
		t.Fatal(err)
	}
	p := setupCookiePlugin(t, storage, "", nil)
	if got := selectTestCookie(p, "192.0.2.1"); got != "SESSDATA=valid" || len(p.cookies.sessions) != 1 {
		t.Fatalf("invalid stored state restored: %q, %d sessions", got, len(p.cookies.sessions))
	}
	p.cookies.sessions["192.0.2.1"] = credential{Cookie: "SESSDATA=valid", Seen: now.Add(-cookieTTL - time.Second)}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.Get(cookieStorageKey); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expired state was not removed: %v", err)
	}
}

func TestCookiePersistenceRejectsCorruptSnapshots(t *testing.T) {
	for _, raw := range []string{`{"version":1,"sessions":`, `{"version":99}`, `{"version":1,"version":1}`} {
		t.Run(raw, func(t *testing.T) {
			storage := cookieTestStorage(t)
			if err := storage.Put(cookieStorageKey, []byte(raw)); err != nil {
				t.Fatal(err)
			}
			p := setupCookiePlugin(t, storage, "", nil)
			selectTestCookie(p, "192.0.2.1")
			if s := p.Report().(report).Cookies; s.CachedSessions != 0 || s.PersistenceErrors != 1 {
				t.Fatalf("invalid snapshot status: %+v", s)
			}
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type failingCookieStorage struct {
	plugin.Storage
	fail     atomic.Bool
	failRead atomic.Bool
	puts     chan struct{}
}

func (s *failingCookieStorage) Get(key string) ([]byte, error) {
	if s.failRead.Load() {
		return nil, errors.New("private-session 192.0.2.1")
	}
	return s.Storage.Get(key)
}

func (s *failingCookieStorage) Delete(key string) error {
	if s.fail.Load() {
		return errors.New("private-session 192.0.2.1")
	}
	return s.Storage.Delete(key)
}

func (s *failingCookieStorage) Put(key string, value []byte) error {
	if s.fail.Load() {
		return errors.New("private-session 192.0.2.1")
	}
	if err := s.Storage.Put(key, value); err != nil {
		return err
	}
	if s.puts != nil {
		select {
		case s.puts <- struct{}{}:
		default:
		}
	}
	return nil
}

func TestCookiePersistenceFailureRetryAndBackgroundFlush(t *testing.T) {
	storage := &failingCookieStorage{Storage: cookieTestStorage(t), puts: make(chan struct{}, 1)}
	storage.fail.Store(true)
	var logs bytes.Buffer
	logger := log.New()
	logger.SetOutput(&logs)
	p := setupCookiePlugin(t, storage, "", log.NewEntry(logger))
	selectTestCookie(p, "192.0.2.1", "SESSDATA=private-session")
	if err := p.cookies.flush(); err == nil || strings.Contains(err.Error(), "private-session") {
		t.Fatalf("write failure: %v", err)
	}
	if got := selectTestCookie(p, "192.0.2.1"); got != "SESSDATA=private-session" {
		t.Fatal("storage failure lost in-memory credentials")
	}
	if s := p.Report().(report).Cookies; !s.PersistencePending || s.PersistenceErrors != 1 {
		t.Fatalf("failed write status: %+v", s)
	}
	storage.fail.Store(false)
	stop := startWorker(t, p, http.DefaultClient)
	await(t, storage.puts)
	stop()
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	detail, err := json.Marshal(p.Report())
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private-session", "192.0.2.1"} {
		if bytes.Contains(detail, []byte(secret)) || strings.Contains(logs.String(), secret) {
			t.Fatalf("persistence diagnostics exposed %s", secret)
		}
	}
	restarted := setupCookiePlugin(t, storage, "", nil)
	if got := selectTestCookie(restarted, "192.0.2.1"); got != "SESSDATA=private-session" {
		t.Fatal("background retry did not persist credentials")
	}
}

func TestCookieConcurrentSnapshotsKeepLatestInvalidation(t *testing.T) {
	storage := cookieTestStorage(t)
	p := setupCookiePlugin(t, storage, "", nil)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 10 {
				selectTestCookie(p, "192.0.2.1", "SESSDATA=login")
				if err := p.cookies.flush(); err != nil {
					t.Error(err)
				}
				p.Report()
			}
		})
	}
	wg.Wait()
	selectTestCookie(p, "192.0.2.1", "SESSDATA=")
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := setupCookiePlugin(t, storage, "", nil)
	if hasSession(selectTestCookie(restarted, "192.0.2.1")) {
		t.Fatal("concurrent snapshots resurrected an invalidated login")
	}
}

func TestCookieCloseFlushesDrainingRequests(t *testing.T) {
	storage := cookieTestStorage(t)
	p := setupCookiePlugin(t, storage, "", nil)
	selectTestCookie(p, "192.0.2.1", "SESSDATA=initial")
	stop := startWorker(t, p, http.DefaultClient)
	stop()
	// Host cancellation stops workers first; an already-admitted request can
	// still reach cookie capture before the host joins requests and calls Close.
	selectTestCookie(p, "192.0.2.1", "SESSDATA=final")
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	selectTestCookie(p, "192.0.2.1", "SESSDATA=after-close")
	if len(p.cookies.sessions) != 0 {
		t.Fatal("closed plugin retained new credentials")
	}
	restarted := setupCookiePlugin(t, storage, "", nil)
	if got := selectTestCookie(restarted, "192.0.2.1"); got != "SESSDATA=final" {
		t.Fatalf("shutdown lost draining request's login: %q", got)
	}
}

type blockingCookieStorage struct {
	plugin.Storage
	beforePut func()
}

func (s *blockingCookieStorage) Put(key string, value []byte) error {
	s.beforePut()
	return s.Storage.Put(key, value)
}

func TestCookieChangesDuringFlushRemainPending(t *testing.T) {
	for _, update := range []string{"SESSDATA=latest", "SESSDATA="} {
		t.Run(update, func(t *testing.T) {
			resume := make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			entered := make(chan struct{})
			storage := &blockingCookieStorage{Storage: cookieTestStorage(t), beforePut: sync.OnceFunc(func() {
				close(entered)
				<-resume
			})}
			p := setupCookiePlugin(t, storage, "", nil)
			selectTestCookie(p, "192.0.2.1", "SESSDATA=initial")
			flushed := make(chan error, 1)
			go func() { flushed <- p.cookies.flush() }()
			await(t, entered)

			captured := make(chan struct{})
			go func() {
				selectTestCookie(p, "192.0.2.1", update)
				close(captured)
			}()
			await(t, captured) // Capture must finish while the disk write is blocked.
			release()
			select {
			case err := <-flushed:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("snapshot write did not finish")
			}
			if !p.Report().(report).Cookies.PersistencePending {
				t.Fatal("older snapshot acknowledged a newer capture/invalidation")
			}
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}
			restarted := setupCookiePlugin(t, storage, "", nil)
			want := update
			if update == "SESSDATA=" {
				want = ""
			}
			if got := selectTestCookie(restarted, "192.0.2.1"); got != want {
				t.Fatalf("final state = %q, want %q", got, want)
			}
		})
	}
}

func TestCookieSaveFailureDoesNotFailHostRetirement(t *testing.T) {
	for _, logout := range []bool{false, true} {
		t.Run(map[bool]string{false: "write", true: "delete"}[logout], func(t *testing.T) {
			host, p := loadCookieHost(t, t.TempDir())
			storage := &failingCookieStorage{Storage: p.cookies.storage}
			p.cookies.storage = storage
			var logs bytes.Buffer
			logger := log.New()
			logger.SetOutput(&logs)
			p.cookies.log = log.NewEntry(logger)
			if err := host.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			selectTestCookie(p, "192.0.2.1", "SESSDATA=private-session")
			if logout {
				if err := p.cookies.flush(); err != nil {
					t.Fatal(err)
				}
				selectTestCookie(p, "192.0.2.1", "SESSDATA=")
			}
			storage.fail.Store(true)
			for range 2 {
				if err := host.Close(); err != nil {
					t.Fatalf("Cookie persistence prevented host retirement: %v", err)
				}
			}
			if status := p.Report().(report).Cookies; status.PersistenceErrors == 0 || !status.PersistencePending || status.CachedSessions != 0 {
				t.Fatalf("missing save failure diagnostics or retained credentials: %+v", status)
			}
			if logs.Len() == 0 || strings.Contains(logs.String(), "private-session") || strings.Contains(logs.String(), "192.0.2.1") {
				t.Fatalf("missing or sensitive persistence diagnostics: %s", &logs)
			}
		})
	}
}

func TestCookieInvalidationAfterReadFailureSurvivesRestart(t *testing.T) {
	for _, update := range []string{"SESSDATA=", "DedeUserID=2", "SESSDATA=new; DedeUserID=2"} {
		t.Run(update, func(t *testing.T) {
			storage := &failingCookieStorage{Storage: cookieTestStorage(t)}
			first := setupCookiePlugin(t, storage, "", nil)
			selectTestCookie(first, "192.0.2.1", "SESSDATA=old; DedeUserID=1")
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			storage.failRead.Store(true)
			next := setupCookiePlugin(t, storage, "", nil)
			if hasSession(selectTestCookie(next, "192.0.2.1")) {
				t.Fatal("read failure supplied cached credentials")
			}
			storage.failRead.Store(false)
			selectTestCookie(next, "192.0.2.1", update)
			if err := next.cookies.flush(); err != nil {
				t.Fatal(err)
			}
			if err := next.Close(); err != nil {
				t.Fatal(err)
			}
			restarted := setupCookiePlugin(t, storage, "", nil)
			want := ""
			if hasSession(update) {
				want = usableCookie(update)
			}
			if got := selectTestCookie(restarted, "192.0.2.1"); got != want {
				t.Fatalf("restart restored superseded credentials: %q, want %q", got, want)
			}
		})
	}
}
