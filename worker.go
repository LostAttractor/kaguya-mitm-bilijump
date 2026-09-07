// SPDX-License-Identifier: AGPL-3.0-only
package bilijump

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

func (p *bilijump) enqueue(source, cookie string, v video) *entry {
	// Include the prompt/provider/model and credential context. Negative
	// results from anonymous viewing must not suppress a newly logged-in job.
	identity := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%s\x00%d", recognitionPrompt, p.conf.APIURL, p.conf.Model, source, cookie, v.Aid, v.BVID, v.CID)
	if v.Aid != 0 {
		// A player response may carry both identifiers; mobile requests use aid.
		identity = fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%d", recognitionPrompt, p.conf.APIURL, p.conf.Model, source, cookie, v.Aid, v.CID)
	}
	hash := sha256.Sum256([]byte(identity))
	key := hex.EncodeToString(hash[:])
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return nil
	}
	now := time.Now()
	if state := p.entries[key]; state != nil {
		newSubtitle := v.SubtitleURL != "" && state.subtitleURL == ""
		if newSubtitle && !state.finished {
			state.subtitleURL = v.SubtitleURL
		}
		if !state.finished || now.Before(state.expires) && !(state.needsSubtitle && newSubtitle) {
			state.used = now
			return state
		}
		delete(p.entries, key)
	}
	if len(p.entries) >= p.conf.CacheEntries {
		oldest := ""
		for k, state := range p.entries {
			if state.finished && (oldest == "" || state.used.Before(p.entries[oldest].used)) {
				oldest = k
			}
		}
		if oldest == "" {
			return nil
		}
		delete(p.entries, oldest)
	}
	state := &entry{done: make(chan struct{}), used: now, subtitleURL: v.SubtitleURL}
	select {
	case p.queue <- job{v, cookie, state}:
		p.entries[key] = state
		return state
	default:
		return nil
	}
}

func (p *bilijump) Run(ctx context.Context, runtimeClient *http.Client) error {
	p.mu.Lock()
	if p.running || p.stopped || runtimeClient == nil {
		p.mu.Unlock()
		return errors.New("bilijump worker requires one activation and a runtime client")
	}
	p.running = true
	p.mu.Unlock()
	// Keep the runtime transport (including dae routing), but never inherit a
	// cookie jar or follow redirects carrying credentials to another endpoint.
	client := *runtimeClient
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var workers sync.WaitGroup
	for i := 0; i < p.conf.Workers; i++ {
		workers.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case task := <-p.queue:
					if ctx.Err() != nil {
						return
					}
					budget, cancel := context.WithTimeout(ctx, p.conf.TaskTimeout)
					p.mu.Lock()
					task.video.SubtitleURL = task.entry.subtitleURL
					p.mu.Unlock()
					ads, err := p.recognize(budget, &client, task.video, task.cookie)
					p.mu.Lock()
					// A DmView response can arrive while an early playback job
					// is discovering subtitles. Consume that new input once,
					// within the same budget, before publishing a failure.
					if errors.Is(err, errSubtitleMetadata) && budget.Err() == nil && task.video.SubtitleURL == "" && task.entry.subtitleURL != "" {
						task.video.SubtitleURL = task.entry.subtitleURL
						p.mu.Unlock()
						ads, err = p.recognize(budget, &client, task.video, task.cookie)
						p.mu.Lock()
					}
					cancel()
					task.entry.ads, task.entry.success, task.entry.finished = ads, err == nil, true
					task.entry.needsSubtitle = errors.Is(err, errSubtitleMetadata)
					ttl := p.conf.CacheTTL
					if err != nil {
						ttl = p.conf.RetryAfter
					}
					task.entry.expires = time.Now().Add(ttl)
					close(task.entry.done)
					p.mu.Unlock()
					if err == nil {
						p.saveCache()
					} else if ctx.Err() == nil && p.log != nil {
						p.log(fmt.Sprintf("cid %d: %v; original danmaku retained", task.video.CID, err))
					}
				}
			}
		})
	}
	<-ctx.Done()
	p.mu.Lock()
	p.stopped = true
	p.cookies = make(map[string]credential)
	p.mu.Unlock()
	workers.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, state := range p.entries {
		if !state.finished {
			state.finished = true
			close(state.done)
		}
	}
	for len(p.queue) > 0 {
		<-p.queue
	}
	return nil
}
