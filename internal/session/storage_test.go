// SPDX-License-Identifier: AGPL-3.0-only

package session

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"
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
	c := New(true, "", storage, nil)
	if got := selectTestCookie(c, "192.0.2.1"); got != "SESSDATA=valid" || len(c.sessions) != 1 {
		t.Fatalf("invalid stored state restored: %q, %d sessions", got, len(c.sessions))
	}
	if !c.sessions["192.0.2.1"].Seen.Equal(now.Add(-time.Minute)) {
		t.Fatal("restoration or device traffic renewed the login lifetime")
	}
	c.sessions["192.0.2.1"] = credential{Cookie: "SESSDATA=valid", Seen: now.Add(-cookieTTL - time.Second)}
	c.Close()
	if _, err := storage.Get(cookieStorageKey); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expired state was not removed: %v", err)
	}
}

// The host's actual storage and reload lifecycle are exercised in engine tests.
type memoryStorage struct{ values map[string][]byte }

func (s *memoryStorage) Get(key string) ([]byte, error) {
	value, ok := s.values[key]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return bytes.Clone(value), nil
}
func (s *memoryStorage) Put(key string, value []byte) error {
	s.values[key] = bytes.Clone(value)
	return nil
}
func (s *memoryStorage) Delete(key string) error {
	delete(s.values, key)
	return nil
}
