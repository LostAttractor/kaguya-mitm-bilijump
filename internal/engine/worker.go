// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"context"
	"net/http"
	"sync"
	"time"

	"example.com/dae-mitm-bilijump/internal/biliwire"
	"example.com/dae-mitm-bilijump/internal/session"
	"example.com/dae-mitm-bilijump/internal/timeline"
	log "github.com/sirupsen/logrus"
)

func (p *bilijump) enqueue(source, cookie string, v biliwire.Video) *entry {
	key := p.taskKey(source, cookie, v)
	var message string
	var level log.Level
	var snapshot taskStatus
	p.mu.Lock()
	defer func() {
		p.mu.Unlock()
		if message != "" {
			p.logTask(level, message, snapshot, nil)
		}
		if snapshot.State == stateSkipped {
			p.saveCache()
		}
	}()
	if p.stopped {
		return nil
	}
	now := time.Now()
	attempt := 1
	var progress *danmakuProgress
	if v.BVID == "" {
		v.BVID = bvidForAid(v.Aid)
	}
	if state := p.entries[key]; state != nil {
		progress = state.danmaku
		p.applyMetadataLocked(key, state)
		newMetadata := state.failedAt("video_metadata") && timeline.ValidDuration(state.Duration)
		longerVideo := state.State == stateSkipped && !shortVideo(state.Duration)
		if newMetadata && v.SubtitleURL == "" {
			v.SubtitleURL = state.subtitleURL
		}
		newSubtitle := v.SubtitleURL != "" && v.SubtitleURL != state.subtitleURL
		if newSubtitle && !state.finished() {
			state.subtitleURL = v.SubtitleURL
		}
		needsDuration := state.State == stateSuccess && state.Source == "cache" && len(state.ads) > 0 && !timeline.ValidDuration(state.Duration) && !state.durationChecked
		if needsDuration && now.Before(state.expires) {
			select {
			case p.queue <- job{key: key, video: v, cookie: cookie, entry: state, durationOnly: true}:
				state.durationChecked = true
			default:
			}
		}
		if !state.finished() || now.Before(state.expires) && !(state.needsSubtitle() && newSubtitle) && !newMetadata && !longerVideo {
			state.used = now
			if state.BVID == "" {
				state.BVID, state.AID, state.CID = v.BVID, v.Aid, v.CID
			}
			return state
		}
		if state.State == stateRetryWait || state.State == stateFailed {
			attempt = state.Attempt + 1
		}
	}
	if p.entries[key] == nil && len(p.entries) >= p.conf.CacheEntries {
		oldest := ""
		for k, state := range p.entries {
			if state.finished() && (oldest == "" || state.used.Before(p.entries[oldest].used)) {
				oldest = k
			}
		}
		if oldest == "" {
			return nil
		}
		delete(p.entries, oldest)
	}
	state := &entry{done: make(chan struct{}), used: now, subtitleURL: v.SubtitleURL, State: stateQueued, BVID: v.BVID, AID: v.Aid, CID: v.CID, Attempt: attempt, QueuedAt: now}
	if p.conf.CloudCache {
		state.cacheReady = make(chan struct{})
	}
	p.applyMetadataLocked(key, state)
	if shortVideo(state.Duration) {
		state.danmaku = progress
		if progress != nil {
			progress.owner = state
		}
		p.entries[key] = state
		snapshot = p.finishTaskLocked(state, nil, nil, false)
		close(state.done)
		level, message = log.InfoLevel, "short video; recognition skipped"
		return state
	}
	select {
	case p.queue <- job{key: key, video: v, cookie: cookie, entry: state}:
		state.danmaku = progress
		if progress != nil {
			progress.owner = state
		}
		p.entries[key] = state
		level, message, snapshot = log.InfoLevel, "recognition queued", state.snapshot()
		return state
	default:
		level, message, snapshot = log.WarnLevel, "queue full; recognition skipped", state.snapshot()
		return nil
	}
}

func (p *bilijump) Run(ctx context.Context, runtimeClient *http.Client) error {
	// The Host activates each plugin once with its runtime client.
	client := *runtimeClient
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var workers sync.WaitGroup
	for range p.conf.Workers {
		workers.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case task := <-p.queue:
					if ctx.Err() != nil {
						return
					}
					p.runTask(ctx, &client, task)
				}
			}
		})
	}
	p.cookies.Run(ctx)
	p.mu.Lock()
	p.stopped = true
	p.metadata = make(map[string]observedMetadata)
	p.mu.Unlock()
	workers.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.transcripts = transcriptCache{}
	p.danmakuCache.clear()
	for _, state := range p.entries {
		if !state.finished() {
			state.State, state.FinishedAt = stateCanceled, time.Now()
			state.finishCacheLookup()
			close(state.done)
		}
	}
	for len(p.queue) > 0 {
		<-p.queue
	}
	return nil
}

func (p *bilijump) runTask(ctx context.Context, client *http.Client, task job) {
	budget, cancel := context.WithTimeout(ctx, p.conf.TaskTimeout)
	defer cancel()
	if task.durationOnly {
		p.resolveResultDuration(budget, client, &task, task.entry.ads)
		p.saveCache()
		return
	}
	p.mu.Lock()
	task.entry.State, task.entry.StartedAt = stateRunning, time.Now()
	task.video.SubtitleURL = task.entry.subtitleURL
	p.totals.Started++
	if task.entry.Attempt > 1 {
		p.totals.Retries++
	}
	snapshot := task.entry.snapshot()
	p.mu.Unlock()
	p.logTask(log.InfoLevel, "recognition started", snapshot, log.Fields{"has_cookie": session.HasSession(task.cookie), "task_timeout": p.conf.TaskTimeout.String()})
	ads, err := p.recognizeWithCache(budget, client, &task)
	p.mu.Lock()
	if subtitleFailure(err, task.entry.Stage) && budget.Err() == nil && task.entry.subtitleURL != "" && task.video.SubtitleURL != task.entry.subtitleURL {
		task.video.SubtitleURL = task.entry.subtitleURL
		p.mu.Unlock()
		ads, err = p.recognize(budget, client, &task)
		p.mu.Lock()
	}
	snapshot = p.finishTaskLocked(task.entry, ads, err, ctx.Err() != nil)
	p.mu.Unlock()
	p.logTaskCompletion(snapshot, ads)
	p.mu.Lock()
	warnings := takeDanmakuWarnings(task.entry)
	p.mu.Unlock()
	p.logDanmakuWarnings(snapshot, warnings)
	// Publish completion after its diagnostic, so status/tests can observe both.
	close(task.entry.done)
	if err == nil {
		p.saveCache()
		if snapshot.CloudWrite == "pending" {
			p.storeCloud(ctx, client, &task, ads)
		}
	}
}

// A fresh signed subtitle URL may recover discovery or download failures,
// but must never restart a model call that has already run.
func subtitleFailure(err error, stage string) bool {
	return err != nil && (stage == "subtitle_metadata" || stage == "subtitle_download")
}
