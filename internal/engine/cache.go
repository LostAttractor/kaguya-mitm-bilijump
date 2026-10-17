// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"example.com/dae-mitm-bilijump/internal/biliwire"
	"example.com/dae-mitm-bilijump/internal/timeline"
)

type cachedResult struct {
	Ads      []timeline.Segment `json:"ads"`
	Expires  time.Time          `json:"expires"`
	Duration float64            `json:"duration,omitzero"`
}

func (p *bilijump) loadCache() {
	if p.conf.CacheFile == "" {
		return
	}
	f, err := os.Open(p.conf.CacheFile)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		p.cacheWarning()
		return
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, biliwire.MaxBody+1))
	var data map[string]cachedResult
	if err != nil || len(raw) > biliwire.MaxBody || json.Unmarshal(raw, &data) != nil {
		p.cacheWarning()
		return
	}
	now := time.Now()
	for key, result := range data {
		decoded, err := hex.DecodeString(key)
		if err != nil || len(decoded) != 32 || !result.Expires.After(now) || result.Expires.After(now.Add(p.conf.CacheTTL)) {
			continue
		}
		if result.Duration != 0 && !timeline.ValidDuration(result.Duration) {
			continue
		}
		ads, err := timeline.Normalize(result.Ads, timeline.MaxVideoSeconds)
		if err != nil {
			continue
		}
		state := &entry{done: make(chan struct{}), State: stateSuccess, Source: "cache", Duration: result.Duration, Ads: len(ads), ads: ads, expires: result.Expires, used: now}
		if result.Duration != 0 {
			state.MetadataSource = "local_cache"
		}
		if shortVideo(result.Duration) {
			state.State, state.Reason = stateSkipped, "short_video"
			state.ads, state.Ads = []timeline.Segment{}, 0
		}
		close(state.done)
		p.entries[key] = state
		if len(p.entries) >= p.conf.CacheEntries {
			break
		}
	}
}

func (p *bilijump) saveCache() {
	if p.conf.CacheFile == "" {
		return
	}
	p.persistMu.Lock()
	defer p.persistMu.Unlock()
	p.mu.Lock()
	data := make(map[string]cachedResult)
	now := time.Now()
	for key, state := range p.entries {
		if (state.State == stateSuccess || state.State == stateSkipped) && now.Before(state.expires) {
			data[key] = cachedResult{Ads: state.ads, Expires: state.expires, Duration: state.Duration}
		}
	}
	p.mu.Unlock()
	raw, err := json.Marshal(data)
	if err == nil && len(raw) <= biliwire.MaxBody {
		err = writeCache(p.conf.CacheFile, raw)
	} else {
		err = errors.New("cache exceeds size limit")
	}
	if err != nil {
		p.cacheWarning()
	}
}

func writeCache(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".bilijump-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func (p *bilijump) cacheWarning() {
	if p.log != nil {
		p.log.Warn("cannot load or save cache; using memory cache")
	}
}
