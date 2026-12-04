// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unsafe"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
)

const maxTranscriptCacheBytes = 16 << 20

// Protected by bilijump.mu. Strings are immutable; each reader owns its slices.
type cachedTranscript struct {
	input         transcriptInput
	bytes         int
	expires, used time.Time
}

type transcriptCache struct {
	entries map[string]cachedTranscript
	bytes   int
}

type transcriptPart struct {
	Window    timeline.Segment `json:"coverage"`
	Subtitles []subtitle       `json:"subtitles"`
}

type transcriptInput struct {
	AID                uint64
	BVID               string
	Title              string
	Duration           float64
	Parts              []transcriptPart
	TranscriptSource   string
	TranscriptionModel string

	checkedEmptySubtitleURL string
}

// 只依据实际转写范围判断覆盖；字幕之间的静音不是未转写空洞。
func (input transcriptInput) missing(window timeline.Segment) []timeline.Segment {
	missing := []timeline.Segment{window}
	for _, part := range input.Parts {
		var next []timeline.Segment
		for _, gap := range missing {
			if part.Window.Start >= gap.End || part.Window.End <= gap.Start {
				next = append(next, gap)
				continue
			}
			if gap.Start < part.Window.Start {
				next = append(next, timeline.Segment{Start: gap.Start, End: part.Window.Start})
			}
			if part.Window.End < gap.End {
				next = append(next, timeline.Segment{Start: part.Window.End, End: gap.End})
			}
		}
		missing = next
	}
	return missing
}

func (input transcriptInput) size() int {
	size := int(unsafe.Sizeof(input)) + len(input.BVID) + len(input.Title) + len(input.TranscriptSource) + len(input.TranscriptionModel) + len(input.checkedEmptySubtitleURL)
	for _, part := range input.Parts {
		size += int(unsafe.Sizeof(part))
		for _, line := range part.Subtitles {
			size += int(unsafe.Sizeof(line)) + len(line.Content)
		}
	}
	return size
}

func (input transcriptInput) clone() transcriptInput {
	input.BVID, input.Title = strings.Clone(input.BVID), strings.Clone(input.Title)
	input.TranscriptSource, input.TranscriptionModel = strings.Clone(input.TranscriptSource), strings.Clone(input.TranscriptionModel)
	input.checkedEmptySubtitleURL = strings.Clone(input.checkedEmptySubtitleURL)
	input.Parts = slices.Clone(input.Parts)
	for i := range input.Parts {
		input.Parts[i].Subtitles = slices.Clone(input.Parts[i].Subtitles)
		for j := range input.Parts[i].Subtitles {
			line := &input.Parts[i].Subtitles[j]
			line.Content = strings.Clone(line.Content)
		}
	}
	return input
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
	entry.used = now
	c.entries[key] = entry
	return entry.input.clone(), true
}

func (c *transcriptCache) put(key string, input transcriptInput, now time.Time, ttl time.Duration, entries int) {
	c.expire(now)
	size := input.size()
	if size > maxTranscriptCacheBytes {
		return
	}
	expires := now.Add(ttl)
	if previous, ok := c.entries[key]; ok && previous.expires.Before(expires) {
		expires = previous.expires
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
	if c.entries == nil {
		c.entries = make(map[string]cachedTranscript)
	}
	c.entries[key] = cachedTranscript{input: input.clone(), bytes: size, used: now, expires: expires}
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
	input.Title = state.Title
	state.MetadataSource = "transcript_cache"
	state.TranscriptSource, state.TranscriptionModel = input.TranscriptSource, input.TranscriptionModel
	state.TranscriptCached = true
	return input, true
}

func (p *bilijump) googleChunkProgress(task *job, duration float64, window timeline.Segment) *googleChunkProgress {
	// Progress cannot satisfy a model coverage lookup until the whole window completes.
	key := fmt.Sprintf("%s/google-progress/%g/%g/%g", task.key, duration, window.Start, window.End)
	progress := &googleChunkProgress{key: key, window: window}
	p.mu.Lock()
	defer p.mu.Unlock()
	if previous, ok := p.transcripts.get(key, time.Now()); ok {
		part := previous.Parts[0]
		progress.expires = p.transcripts.entries[key].expires
		progress.chunks = int(math.Round((part.Window.End - window.Start) / googleCloudChunkSeconds))
		progress.lines = part.Subtitles
	}
	return progress
}

func (p *bilijump) cacheGoogleChunkFailure(progress *googleChunkProgress, completed int, err error) {
	detail, ok := errors.AsType[*failure](err)
	if !ok || detail.retryable && progress.chunks == completed || !detail.retryable && progress.expires.IsZero() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if p.stopped || !p.progressIsCurrent(progress, now) {
		return
	}
	if !detail.retryable {
		p.transcripts.remove(progress.key)
		return
	}
	p.transcripts.put(progress.key, transcriptInput{Parts: []transcriptPart{{
		Window: timeline.Segment{Start: progress.window.Start, End: progress.window.Start + float64(progress.chunks*googleCloudChunkSeconds)}, Subtitles: progress.lines,
	}}}, now, p.conf.CacheTTL, p.conf.CacheEntries)
}

// Caller holds p.mu.
func (p *bilijump) progressIsCurrent(progress *googleChunkProgress, now time.Time) bool {
	return progress.expires.IsZero() || now.Before(progress.expires) && p.transcripts.entries[progress.key].expires == progress.expires
}

// 只追加刚取得的片段；旧缓存已过期或被淘汰时，不能从在途快照恢复它。
func (p *bilijump) cacheTranscript(task *job, input transcriptInput, part transcriptPart, progress *googleChunkProgress) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	now := time.Now()
	ttl := p.conf.CacheTTL
	if progress != nil && !progress.expires.IsZero() {
		if !p.progressIsCurrent(progress, now) {
			return
		}
		ttl = min(ttl, progress.expires.Sub(now))
		p.transcripts.remove(progress.key)
	}
	input.Parts = nil
	if input.TranscriptSource != "bilibili" {
		if previous, ok := p.transcripts.get(task.key, now); ok && previous.TranscriptSource == input.TranscriptSource && math.Abs(previous.Duration-input.Duration) <= 1 {
			input.Parts = previous.Parts
		}
	} else {
		p.transcripts.remove(task.key)
	}
	input.Parts = append(input.Parts, part)
	p.transcripts.put(task.key, input, now, ttl, p.conf.CacheEntries)
}
