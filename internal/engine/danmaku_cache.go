// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

const maxDanmakuCacheBytes = 16 << 20

// The cache owns decoded upstream bytes before subdivision or cue injection.
// All entries are protected by p.mu; readers acquire independent view references.
type cachedDanmaku struct {
	payload       *membuffer.View
	window        timeline.Window
	expires, used time.Time
}

type danmakuCache struct {
	entries map[[32]byte]cachedDanmaku
	bytes   int
}

func (c *danmakuCache) remove(key [32]byte) {
	if entry, ok := c.entries[key]; ok {
		c.bytes -= len(entry.payload.Bytes())
		entry.payload.Close()
		delete(c.entries, key)
	}
}

func (c *danmakuCache) expire(now time.Time) {
	for key, entry := range c.entries {
		if !now.Before(entry.expires) {
			c.remove(key)
		}
	}
}

func (c *danmakuCache) clear() {
	for key := range c.entries {
		c.remove(key)
	}
}

func (c *danmakuCache) get(key [32]byte, window timeline.Window, now time.Time) *membuffer.View {
	c.expire(now)
	entry, ok := c.entries[key]
	if !ok || window.Start < entry.window.Start || window.End > entry.window.End {
		return nil
	}
	entry.used = now
	c.entries[key] = entry
	return entry.payload.Clone()
}

// Input has already passed the response-size and subdivision checks. The cache
// has its own retention bound and also charges the host's shared body budget.
func (c *danmakuCache) put(key [32]byte, payload []byte, window timeline.Window, now time.Time, entries int, budget *membuffer.Budget) {
	c.expire(now)
	c.remove(key)
	for len(c.entries) >= entries || c.bytes+len(payload) > maxDanmakuCacheBytes {
		var oldest [32]byte
		var used time.Time
		for candidate, entry := range c.entries {
			if used.IsZero() || entry.used.Before(used) {
				oldest, used = candidate, entry.used
			}
		}
		c.remove(oldest)
	}
	view, err := membuffer.Copy(payload, budget)
	if err != nil {
		return
	}
	if c.entries == nil {
		c.entries = make(map[[32]byte]cachedDanmaku)
	}
	c.entries[key] = cachedDanmaku{payload: view, window: window, expires: now.Add(danmakuIdleTTL), used: now}
	c.bytes += len(payload)
}
