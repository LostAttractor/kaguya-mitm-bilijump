// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"math"
	"slices"
	"strings"
	"time"
	"unsafe"

	"example.com/dae-mitm-bilijump/internal/timeline"
)

const maxTranscriptCacheBytes = 16 << 20

// Protected by bilijump.mu. Strings are immutable; each reader owns its slice.
type cachedTranscript struct {
	input         transcriptInput
	bytes         int
	expires, used time.Time
}

type transcriptCache struct {
	entries map[string]cachedTranscript
	bytes   int
}

type transcriptInput struct {
	AID                uint64
	BVID               string
	Title              string
	Duration           float64
	Subtitles          []subtitle
	TranscriptSource   string
	TranscriptionModel string
}

// Count retained values and backing storage, not JSON encoding or spare slice
// capacity. Sizeof only measures value layouts; no unsafe pointers are used.
func (input transcriptInput) size() int {
	size := int(unsafe.Sizeof(input)) + len(input.BVID) + len(input.Title) + len(input.TranscriptSource) + len(input.TranscriptionModel)
	for _, line := range input.Subtitles {
		size += int(unsafe.Sizeof(line)) + len(line.Content)
	}
	return size
}

func (c *transcriptCache) remove(key string) {
	c.bytes -= c.entries[key].bytes
	delete(c.entries, key)
}

func (c *transcriptCache) expire(now time.Time) {
	for key, entry := range c.entries {
		if !now.Before(entry.expires) {
			c.remove(key)
		}
	}
}

func (c *transcriptCache) get(key string, now time.Time) (transcriptInput, bool) {
	c.expire(now)
	entry, ok := c.entries[key]
	if !ok {
		return transcriptInput{}, false
	}
	entry.used = now // Reads affect eviction order, not the original expiry.
	c.entries[key] = entry
	input := entry.input
	input.Subtitles = slices.Clone(input.Subtitles)
	return input, true
}

// The caller supplies validated input and configuration. This cache owns a copy
// and limits retained inputs independently of successful advertisement results.
func (c *transcriptCache) put(key string, input transcriptInput, now time.Time, ttl time.Duration, entries int) {
	c.expire(now)
	size := input.size()
	if size > maxTranscript {
		return
	}
	c.remove(key)
	for len(c.entries) >= entries || c.bytes+size > maxTranscriptCacheBytes {
		oldest := ""
		for candidate, entry := range c.entries {
			if oldest == "" || entry.used.Before(c.entries[oldest].used) {
				oldest = candidate
			}
		}
		c.remove(oldest)
	}
	// Clone strings as well as the slice so substrings cannot retain an entire
	// response buffer. Readers can share immutable strings without copying them.
	input.BVID, input.Title = strings.Clone(input.BVID), strings.Clone(input.Title)
	input.TranscriptSource, input.TranscriptionModel = strings.Clone(input.TranscriptSource), strings.Clone(input.TranscriptionModel)
	lines := make([]subtitle, len(input.Subtitles))
	for i, line := range input.Subtitles {
		line.Content = strings.Clone(line.Content)
		lines[i] = line
	}
	input.Subtitles = lines
	if c.entries == nil {
		c.entries = make(map[string]cachedTranscript)
	}
	c.entries[key] = cachedTranscript{input: input, bytes: size, used: now, expires: now.Add(ttl)}
	c.bytes += size
}

func (p *bilijump) cachedTranscript(task *job) (transcriptInput, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	input, ok := p.transcripts.get(task.key, time.Now())
	if !ok {
		return transcriptInput{}, false
	}
	state := task.entry
	if timeline.ValidDuration(state.Duration) && math.Abs(state.Duration-input.Duration) > 1 {
		// Reject changed timelines, allowing web whole seconds vs App milliseconds.
		p.transcripts.remove(task.key)
		return transcriptInput{}, false
	}
	state.AID, state.BVID = input.AID, input.BVID
	if !timeline.ValidDuration(state.Duration) {
		state.Duration = input.Duration
	}
	input.Duration = state.Duration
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
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	state := task.entry.taskStatus
	p.transcripts.put(task.key, transcriptInput{
		AID: state.AID, BVID: state.BVID, Title: state.Title, Duration: duration, Subtitles: subtitles,
		TranscriptSource: state.TranscriptSource, TranscriptionModel: state.TranscriptionModel,
	}, time.Now(), p.conf.CacheTTL, p.conf.CacheEntries)
}
