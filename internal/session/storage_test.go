// SPDX-License-Identifier: AGPL-3.0-only

package session

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/daeuniverse/dae/component/plugin"
	log "github.com/sirupsen/logrus"
)

func TestCookiePersistenceValidationAndExpiry(t *testing.T) {
	storage := &memoryStorage{values: make(map[string][]byte)}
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
	c := newTestCache(t, true, "", storage, nil)
	if got := selectTestCookie(c, "192.0.2.1"); got != "SESSDATA=valid" || len(c.state.sessions) != 1 {
		t.Fatalf("invalid stored state restored: %q, %d sessions", got, len(c.state.sessions))
	}
	if !c.state.sessions["192.0.2.1"].Seen.Equal(now.Add(-time.Minute)) {
		t.Fatal("restoration or device traffic renewed the login lifetime")
	}
	c.state.sessions["192.0.2.1"] = credential{Cookie: "SESSDATA=valid", Seen: now.Add(-cookieTTL - time.Second)}
	c.Close()
	if _, err := storage.Get(cookieStorageKey); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expired state was not removed: %v", err)
	}
}

// The host's actual storage and reload lifecycle are exercised in engine tests.
type memoryStorage struct {
	mu     sync.Mutex
	values map[string][]byte
}

func (s *memoryStorage) Get(key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.values[key]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return bytes.Clone(value), nil
}
func (s *memoryStorage) Put(key string, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values == nil {
		s.values = make(map[string][]byte)
	}
	s.values[key] = bytes.Clone(value)
	return nil
}
func (s *memoryStorage) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, key)
	return nil
}

// Model the host contract: last-release failures retain a reusable resource.
type testSharedStates struct {
	mu       sync.Mutex
	resource io.Closer
	refs     int
	acquires int
	builds   int
	lastErr  error
}

func (p *testSharedStates) Acquire(ctx context.Context, key string, build func() (io.Closer, error)) (io.Closer, func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if key != "cookies" {
		return nil, nil, errors.New("unexpected shared state key")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.acquires++
	if p.resource == nil {
		var err error
		p.resource, err = build()
		if err != nil {
			return nil, nil, err
		}
		p.builds++
	}
	p.refs++
	return p.resource, sync.OnceValue(func() error {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.refs--
		if p.refs != 0 {
			return nil
		}
		p.lastErr = p.resource.Close()
		if p.lastErr == nil {
			p.resource = nil
		}
		return p.lastErr
	}), nil
}

type observedStorage struct {
	plugin.Storage
	gets, puts, deletes atomic.Int32
	fail                atomic.Bool
	beforePut           func()
}

func (s *observedStorage) Get(key string) ([]byte, error) {
	s.gets.Add(1)
	return s.Storage.Get(key)
}

func (s *observedStorage) Put(key string, value []byte) error {
	s.puts.Add(1)
	if s.beforePut != nil {
		s.beforePut()
	}
	if s.fail.Load() {
		return errors.New("private-session 192.0.2.1")
	}
	return s.Storage.Put(key, value)
}

func (s *observedStorage) Delete(key string) error {
	s.deletes.Add(1)
	if s.fail.Load() {
		return errors.New("private-session 192.0.2.1")
	}
	return s.Storage.Delete(key)
}

func TestSharedCookieInvalidationAcrossGenerations(t *testing.T) {
	for _, change := range []string{"SESSDATA=", "DedeUserID=2", "SESSDATA=new; DedeUserID=2"} {
		t.Run(change, func(t *testing.T) {
			storage := &observedStorage{Storage: new(memoryStorage)}
			pool := new(testSharedStates)
			first := newTestCache(t, true, "", storage, pool)
			selectTestCookie(first, "192.0.2.1", "SESSDATA=old; DedeUserID=1")
			if err := first.Flush(); err != nil {
				t.Fatal(err)
			}
			next := newTestCache(t, true, "", storage, pool)
			if got := selectTestCookie(next, "192.0.2.1"); got != "DedeUserID=1; SESSDATA=old" {
				t.Fatalf("new generation did not share the login: %q", got)
			}
			selectTestCookie(first, "192.0.2.1", change)
			want := ""
			if HasSession(change) {
				want = Sanitize(change)
			}
			if got := selectTestCookie(next, "192.0.2.1"); got != want {
				t.Fatalf("new generation ignored an old-generation update: %q, want %q", got, want)
			}
			selectTestCookie(next, "192.0.2.1", "SESSDATA=latest; DedeUserID=3")
			if got := selectTestCookie(first, "192.0.2.1"); got != "DedeUserID=3; SESSDATA=latest" {
				t.Fatalf("old generation ignored a new-generation update: %q", got)
			}
			selectTestCookie(next, "192.0.2.1", "SESSDATA=")
			if HasSession(selectTestCookie(first, "192.0.2.1")) {
				t.Fatal("new-generation logout left the old generation logged in")
			}
			if storage.gets.Load() != 1 || pool.builds != 1 {
				t.Fatal("each generation restored its own stale snapshot")
			}
		})
	}
}

func TestSharedCookieConfigurationAndSelectionStatsStayLocal(t *testing.T) {
	storage := &observedStorage{Storage: new(memoryStorage)}
	pool := new(testSharedStates)
	first := newTestCache(t, true, "SESSDATA=first-config", storage, pool)
	next := newTestCache(t, true, "SESSDATA=next-config", storage, pool)
	selectTestCookie(first, "192.0.2.1", "SESSDATA=captured")
	selectTestCookie(first, "192.0.2.1")
	if s := next.Report(time.Now()); s.FromRequest != 0 || s.FromCache != 0 || s.CachedSessions != 1 {
		t.Fatalf("selection counters crossed generation boundaries: %+v", s)
	}
	for _, c := range []*Cache{first, next} {
		if got := selectTestCookie(c, "192.0.2.2"); got != c.configured {
			t.Fatal("configured fallback crossed generation boundaries")
		}
		if s := c.Report(time.Now()); s.FromConfig != 1 {
			t.Fatalf("configured selections were shared: %+v", s)
		}
	}
}

func TestSharedCookiePreparationDoesNoIO(t *testing.T) {
	for _, active := range []bool{false, true} {
		t.Run(map[bool]string{false: "unused", true: "active-dirty"}[active], func(t *testing.T) {
			storage := &observedStorage{Storage: new(memoryStorage)}
			pool := new(testSharedStates)
			if active {
				first := newTestCache(t, true, "", storage, pool)
				selectTestCookie(first, "192.0.2.1", "SESSDATA=active")
			}
			reads := storage.gets.Load()
			prepared := newTestCache(t, true, "", storage, pool)
			prepared.Report(time.Now())
			prepared.Close()
			prepared.Close()
			prepared.Load()
			if err := prepared.Flush(); err != nil {
				t.Fatal(err)
			}
			if storage.gets.Load() != reads || storage.puts.Load() != 0 || storage.deletes.Load() != 0 {
				t.Fatal("preparation, reporting or abandoning a lease performed storage I/O")
			}
		})
	}
}

func TestSharedCookieCloseOnlyReleasesItsLease(t *testing.T) {
	storage := &observedStorage{Storage: new(memoryStorage)}
	pool := new(testSharedStates)
	first := newTestCache(t, true, "", storage, pool)
	selectTestCookie(first, "192.0.2.1", "SESSDATA=initial")
	next := newTestCache(t, true, "", storage, pool)
	first.Close()
	first.Close()
	if storage.puts.Load() != 0 || pool.refs != 1 {
		t.Fatal("retiring one generation closed the shared resource")
	}
	if got := selectTestCookie(next, "192.0.2.1"); got != "SESSDATA=initial" {
		t.Fatal("retiring one generation cleared another generation's credentials")
	}
	selectTestCookie(next, "192.0.2.1", "SESSDATA=latest")
	if got := selectTestCookie(first, "192.0.2.1", "SESSDATA=request-only"); got != "SESSDATA=request-only" {
		t.Fatal("closed cache no longer selects a request's explicit login")
	}
	selectTestCookie(first, "192.0.2.1", "SESSDATA=")
	if HasSession(selectTestCookie(first, "192.0.2.1")) || first.Report(time.Now()).CachedSessions != 0 {
		t.Fatal("closed cache read another generation's captured credentials")
	}
	first.Load()
	if err := first.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := selectTestCookie(next, "192.0.2.1"); got != "SESSDATA=latest" {
		t.Fatal("closed cache captured or invalidated another generation's credentials")
	}
	next.Close()
	if pool.resource != nil || storage.gets.Load() != 1 || storage.puts.Load() != 1 {
		t.Fatal("last lease did not save and remove the shared resource exactly once")
	}
	restarted := newTestCache(t, true, "", storage, pool)
	if got := selectTestCookie(restarted, "192.0.2.1"); got != "SESSDATA=latest" {
		t.Fatalf("last lease saved stale credentials: %q", got)
	}
}

func TestSharedCookieDisabledCaptureAndPersistenceAreIsolated(t *testing.T) {
	storage := &observedStorage{Storage: new(memoryStorage)}
	pool := new(testSharedStates)
	active := newTestCache(t, true, "", storage, pool)
	selectTestCookie(active, "192.0.2.1", "SESSDATA=active")
	for _, capture := range []bool{false, true} {
		var optionalStorage plugin.Storage
		if !capture {
			optionalStorage = storage
		}
		c := newTestCache(t, capture, "", optionalStorage, pool)
		c.Load()
		if HasSession(selectTestCookie(c, "192.0.2.1")) || c.Report(time.Now()).PersistenceEnabled {
			t.Fatal("disabled capture/persistence borrowed shared credentials")
		}
		selectTestCookie(c, "192.0.2.1", "SESSDATA=private")
		if got := HasSession(selectTestCookie(c, "192.0.2.1")); got != capture {
			t.Fatalf("private capture enabled=%v, retained=%v", capture, got)
		}
		c.Close()
	}
	if got := selectTestCookie(active, "192.0.2.1"); got != "SESSDATA=active" {
		t.Fatal("disabled instance modified active credentials")
	}
	if pool.acquires != 1 || storage.gets.Load() != 1 || storage.puts.Load() != 0 || storage.deletes.Load() != 0 {
		t.Fatal("disabled instance borrowed a shared lease or touched storage")
	}
}

func TestSharedCookieFailedCloseRetainsLatestState(t *testing.T) {
	for _, change := range []string{"SESSDATA=", "DedeUserID=2", "SESSDATA=new-private-session; DedeUserID=2"} {
		t.Run(change, func(t *testing.T) {
			storage := &observedStorage{Storage: new(memoryStorage)}
			pool := new(testSharedStates)
			var logs bytes.Buffer
			logger := log.New()
			logger.SetOutput(&logs)
			first, err := New(t.Context(), true, "", storage, pool, log.NewEntry(logger))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(first.Close)
			selectTestCookie(first, "192.0.2.1", "SESSDATA=old-private-session; DedeUserID=1")
			if err := first.Flush(); err != nil {
				t.Fatal(err)
			}
			selectTestCookie(first, "192.0.2.1", change)
			storage.fail.Store(true)
			first.Close()
			if pool.refs != 0 || pool.resource == nil || pool.lastErr == nil {
				t.Fatal("failed final Close discarded the reusable resource")
			}
			if s := first.Report(time.Now()); !s.PersistencePending || s.PersistenceErrors != 1 || s.CachedSessions != 0 {
				t.Fatalf("closed instance lost failure diagnostics or exposed shared sessions: %+v", s)
			}
			if logs.Len() == 0 {
				t.Fatal("failed final save was not logged")
			}
			detail, err := json.Marshal(first.Report(time.Now()))
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{"private-session", "192.0.2.1"} {
				if strings.Contains(logs.String(), secret) || strings.Contains(pool.lastErr.Error(), secret) || bytes.Contains(detail, []byte(secret)) {
					t.Fatal("persistence diagnostics exposed credentials or client addresses")
				}
			}
			next := newTestCache(t, true, "", storage, pool)
			if next.state != first.state || next.state.sessions == nil || pool.builds != 1 {
				t.Fatal("retry rebuilt or cleared a failed resource")
			}
			want := ""
			if HasSession(change) {
				want = Sanitize(change)
			}
			if got := selectTestCookie(next, "192.0.2.1"); got != want || storage.gets.Load() != 1 {
				t.Fatalf("retry restored stale disk state: %q, want %q", got, want)
			}
			storage.fail.Store(false)
			if err := next.Flush(); err != nil {
				t.Fatal(err)
			}
			if s := next.Report(time.Now()); s.PersistencePending || s.PersistenceErrors != 1 {
				t.Fatalf("successful retry lost persistence diagnostics: %+v", s)
			}
			next.Close()
			if pool.resource != nil {
				t.Fatal("successful retry did not release the resource")
			}
			restarted := newTestCache(t, true, "", storage, nil)
			if got := selectTestCookie(restarted, "192.0.2.1"); got != want {
				t.Fatalf("restart resurrected superseded credentials: %q, want %q", got, want)
			}
		})
	}
}

func TestSharedCookieFlushSerializesRevisionsAcrossGenerations(t *testing.T) {
	for _, change := range []string{"SESSDATA=", "SESSDATA=latest"} {
		t.Run(change, func(t *testing.T) {
			entered, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			storage := &observedStorage{Storage: new(memoryStorage), beforePut: sync.OnceFunc(func() {
				close(entered)
				<-resume
			})}
			pool := new(testSharedStates)
			first := newTestCache(t, true, "", storage, pool)
			next := newTestCache(t, true, "", storage, pool)
			selectTestCookie(first, "192.0.2.1", "SESSDATA=initial")
			flushed := make(chan error, 2)
			go func() { flushed <- first.Flush() }()
			awaitCookieTest(t, entered)
			captured := make(chan struct{})
			go func() {
				selectTestCookie(next, "192.0.2.1", change)
				next.Report(time.Now())
				close(captured)
			}()
			awaitCookieTest(t, captured)
			go func() { flushed <- next.Flush() }()
			release()
			for range 2 {
				select {
				case err := <-flushed:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("shared flush did not finish")
				}
			}
			for _, c := range []*Cache{first, next} {
				if err := c.Flush(); err != nil || c.Report(time.Now()).PersistencePending {
					t.Fatalf("shared snapshot revision remained dirty: %v", err)
				}
				c.Close()
			}
			if storage.puts.Load()+storage.deletes.Load() != 2 {
				t.Fatal("generations wrote duplicate snapshots")
			}
			restarted := newTestCache(t, true, "", storage, nil)
			want := change
			if change == "SESSDATA=" {
				want = ""
			}
			if got := selectTestCookie(restarted, "192.0.2.1"); got != want {
				t.Fatalf("concurrent flush lost latest state: %q, want %q", got, want)
			}
		})
	}
}

func TestSharedCookieConcurrentCaptureAndClose(t *testing.T) {
	storage := &observedStorage{Storage: new(memoryStorage)}
	pool := new(testSharedStates)
	first := newTestCache(t, true, "", storage, pool)
	next := newTestCache(t, true, "", storage, pool)
	var wg sync.WaitGroup
	for _, c := range []*Cache{first, next} {
		wg.Go(func() {
			for range 50 {
				c.Load()
				selectTestCookie(c, "192.0.2.1", "SESSDATA=login")
				selectTestCookie(c, "192.0.2.1", "SESSDATA=")
				if err := c.Flush(); err != nil {
					t.Error(err)
				}
				c.Report(time.Now())
			}
		})
	}
	wg.Go(first.Close)
	wg.Wait()
	selectTestCookie(next, "192.0.2.1", "SESSDATA=")
	next.Close()
	restarted := newTestCache(t, true, "", storage, nil)
	if HasSession(selectTestCookie(restarted, "192.0.2.1")) {
		t.Fatal("concurrent retirement resurrected an invalidated login")
	}
}

func TestSharedCookieRunLoadsOnceAndCoalescesWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		storage := &observedStorage{Storage: new(memoryStorage)}
		pool := new(testSharedStates)
		first := newTestCache(t, true, "", storage, pool)
		next := newTestCache(t, true, "", storage, pool)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go first.Run(ctx)
		go next.Run(ctx)
		synctest.Wait()
		if storage.gets.Load() != 1 {
			t.Fatal("concurrent activation restored more than once")
		}
		selectTestCookie(first, "192.0.2.1", "SESSDATA=captured")
		time.Sleep(time.Second)
		synctest.Wait()
		if storage.puts.Load() != 1 || next.Report(time.Now()).PersistencePending {
			t.Fatal("concurrent maintenance wrote duplicate snapshots or left pending changes")
		}
		cancel()
		synctest.Wait()
	})
}

func TestSharedCookieAcquireFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	storage := &observedStorage{Storage: new(memoryStorage)}
	pool := new(testSharedStates)
	c, err := New(ctx, true, "", storage, pool, nil)
	if !errors.Is(err, context.Canceled) || c != nil || pool.refs != 0 || pool.builds != 0 || storage.gets.Load() != 0 {
		t.Fatalf("failed acquisition retained a lease or touched storage: %v", err)
	}
}

func awaitCookieTest(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cookie operation did not finish")
	}
}
