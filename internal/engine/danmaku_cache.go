// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"crypto/sha256"
	"io"
	"net/http"
	"time"

	"example.com/dae-mitm-bilijump/internal/biliwire"
	"example.com/dae-mitm-bilijump/internal/timeline"
	"github.com/daeuniverse/dae/pkg/membuffer"
	"google.golang.org/protobuf/encoding/protowire"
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

// Preserve request options and credentials in the identity. Only the requested
// interval, transport encodings, deadlines and tracing IDs may vary on a hit.
func danmakuCacheKey(contextKey string, r *http.Request, payload []byte) [32]byte {
	hash := sha256.New()
	io.WriteString(hash, contextKey+"\n"+r.URL.String()+"\n"+r.Host+"\n")
	header := r.Header.Clone()
	for _, name := range []string{"Content-Length", "Content-Encoding", "Accept-Encoding", "Grpc-Encoding", "Grpc-Accept-Encoding", "Grpc-Timeout", "Te", "X-Bili-Trace-Id", "Traceparent", "Tracestate"} {
		header.Del(name)
	}
	header.Write(hash)
	io.WriteString(hash, "\n")
	r.Trailer.Write(hash)
	io.WriteString(hash, "\n")
	biliwire.Fields(payload, func(num protowire.Number, kind protowire.Type, value []byte) {
		if num != 4 && num != 6 && num != 7 {
			hash.Write(protowire.AppendTag(nil, num, kind))
			hash.Write(value)
		}
	})
	return [32]byte(hash.Sum(nil))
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

func (p *bilijump) cachedDanmakuResponse(r *http.Request, request biliwire.DMRequest, key [32]byte) *http.Response {
	window := request.Window()
	var view *membuffer.View
	p.mu.Lock()
	if request.PE == 0 {
		// A fresh table request starts a new snapshot of the upstream comments.
		p.danmakuCache.remove(key)
	} else if r.Context().Err() == nil {
		view = p.danmakuCache.get(key, window, time.Now())
	}
	p.mu.Unlock()
	if view == nil {
		return nil
	}
	defer view.Close()
	// Successful subdivision validated these immutable bytes before caching.
	payload, _ := biliwire.SliceDanmaku(view.Bytes(), window, nil)
	response := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/grpc"}},
		Trailer:    http.Header{"Grpc-Status": {"0"}},
	}
	if !biliwire.WriteResponse(response, p.budget, payload) {
		return nil
	}
	return response
}
