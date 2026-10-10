// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"encoding/json/v2"
	"math"
	"time"
)

const maxTranscriptCacheBytes = 16 << 20

// Encoded data owns its backing array, keeping retained memory measurable and
// preventing callers from modifying cached subtitles. Protected by bilijump.mu.
type cachedTranscript struct {
	data          []byte
	expires, used time.Time
}

type transcriptCache struct {
	entries map[string]cachedTranscript
	bytes   int
}

type transcriptInput struct {
	AID                uint64     `json:"aid"`
	BVID               string     `json:"bvid"`
	Title              string     `json:"title"`
	Duration           float64    `json:"duration"`
	Subtitles          []subtitle `json:"subtitles"`
	TranscriptSource   string     `json:"transcript_source"`
	TranscriptionModel string     `json:"transcription_model"`
}

func (c *transcriptCache) remove(key string) {
	c.bytes -= cap(c.entries[key].data)
	delete(c.entries, key)
}

func (c *transcriptCache) expire(now time.Time) {
	for key, entry := range c.entries {
		if !now.Before(entry.expires) {
			c.remove(key)
		}
	}
}

func (c *transcriptCache) get(key string, now time.Time) []byte {
	c.expire(now)
	entry, ok := c.entries[key]
	if !ok {
		return nil
	}
	entry.used = now // Reads affect eviction order, not the original expiry.
	c.entries[key] = entry
	return entry.data
}

// Takes ownership of data. Entry count and byte limits are independent of the
// final advertisement cache; a failed LLM task can expire without losing input.
func (c *transcriptCache) put(key string, data []byte, now time.Time, ttl time.Duration, entries int) {
	c.expire(now)
	if key == "" || len(data) == 0 || len(data) > maxTranscript || cap(data) > maxTranscriptCacheBytes || entries < 1 || ttl <= 0 {
		return
	}
	c.remove(key)
	for len(c.entries) >= entries || c.bytes+cap(data) > maxTranscriptCacheBytes {
		oldest := ""
		for candidate, entry := range c.entries {
			if oldest == "" || entry.used.Before(c.entries[oldest].used) {
				oldest = candidate
			}
		}
		c.remove(oldest)
	}
	if c.entries == nil {
		c.entries = make(map[string]cachedTranscript)
	}
	c.entries[key] = cachedTranscript{data: data, used: now, expires: now.Add(ttl)}
	c.bytes += cap(data)
}

func (p *bilijump) cachedTranscript(task *job) (transcriptInput, bool) {
	p.mu.Lock()
	raw := p.transcripts.get(task.key, time.Now())
	p.mu.Unlock()
	var input transcriptInput
	if raw == nil || json.Unmarshal(raw, &input) != nil {
		return transcriptInput{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	state := task.entry
	if validDuration(state.duration) && math.Abs(state.duration-input.Duration) > 1 {
		// Reject changed timelines, allowing web whole seconds vs App milliseconds.
		p.transcripts.remove(task.key)
		return transcriptInput{}, false
	}
	state.AID, state.BVID = input.AID, input.BVID
	if state.Title == "" {
		state.Title = input.Title
	}
	state.MetadataSource = "transcript_cache"
	state.TranscriptSource, state.TranscriptionModel = input.TranscriptSource, input.TranscriptionModel
	state.TranscriptCached = true
	return input, true
}

// Called only after a complete, validated subtitle download or ASR response,
// and before the LLM request. Errors and partial transcripts never enter here.
func (p *bilijump) cacheTranscript(task *job, duration float64, subtitles []subtitle) {
	if task.key == "" {
		return
	}
	p.mu.Lock()
	state := task.entry.taskStatus
	p.mu.Unlock()
	raw, err := json.Marshal(transcriptInput{
		AID: state.AID, BVID: state.BVID, Title: state.Title, Duration: duration, Subtitles: subtitles,
		TranscriptSource: state.TranscriptSource, TranscriptionModel: state.TranscriptionModel,
	})
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.stopped {
		p.transcripts.put(task.key, raw, time.Now(), p.conf.CacheTTL, p.conf.CacheEntries)
	}
}
