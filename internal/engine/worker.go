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
	return p.enqueueKey(p.taskKey(source, cookie, v), cookie, v)
}

func (p *bilijump) enqueueKey(key, cookie string, v biliwire.Video) *entry {
	p.mu.Lock()
	stopped := p.stopped
	p.mu.Unlock()
	if stopped {
		return nil
	}
	p.results.load()
	var message string
	var level log.Level
	var snapshot taskStatus
	p.mu.Lock()
	defer func() {
		p.mu.Unlock()
		if message != "" {
			p.logTask(level, message, snapshot, nil)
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
	previous := p.entries[key]
	if previous == nil || previous.finished() && (previous.State != stateSuccess && previous.State != stateSkipped || previous.playbackPolicy().mode == skipInvalidResult || !now.Before(previous.expires)) {
		if state := p.cachedEntryLocked(key, now); state != nil {
			victim, available := p.cacheVictimLocked(key)
			if !available {
				return nil
			}
			if previous != nil {
				state.danmaku = previous.danmaku
				if state.danmaku != nil {
					state.danmaku.owner = state
				}
			}
			delete(p.entries, victim)
			delete(p.entries, key)
			p.entries[key] = state
		}
	}
	if state := p.entries[key]; state != nil {
		progress = state.danmaku
		previousDuration := state.Duration
		p.applyMetadataLocked(key, state)
		if state.Duration != previousDuration {
			p.updateResultLocked(state)
		}
		newMetadata := state.failedAt("video_metadata") && timeline.ValidDuration(state.Duration) || state.canRecoverDuration()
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
		if !state.finished() || now.Before(state.expires) && (state.result == nil || state.result.Valid()) && !(state.needsSubtitle() && newSubtitle) && !newMetadata && !longerVideo {
			state.used = now
			if state.result != nil {
				p.results.touch(state.result, now)
			}
			if state.BVID == "" {
				state.BVID, state.AID, state.CID = v.BVID, v.Aid, v.CID
			}
			return state
		}
		if state.State == stateRetryWait || state.State == stateFailed {
			attempt = state.Attempt + 1
		}
	}
	victim, available := p.cacheVictimLocked(key)
	if !available {
		return nil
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
		delete(p.entries, victim)
		delete(p.entries, key)
		p.entries[key] = state
		snapshot = p.finishTaskLocked(state, nil, nil, false)
		p.rememberResultLocked(key, state)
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
		delete(p.entries, victim)
		delete(p.entries, key)
		p.entries[key] = state
		level, message, snapshot = log.InfoLevel, "recognition queued", state.snapshot()
		return state
	default:
		level, message, snapshot = log.WarnLevel, "queue full; recognition skipped", state.snapshot()
		return nil
	}
}

// Choose under p.mu, but commit eviction only after accepting the replacement.
func (p *bilijump) cacheVictimLocked(key string) (string, bool) {
	if p.entries[key] != nil || len(p.entries) < p.conf.CacheEntries {
		return "", true
	}
	oldest := ""
	for key, state := range p.entries {
		if state.finished() && (oldest == "" || state.used.Before(p.entries[oldest].used)) {
			oldest = key
		}
	}
	return oldest, oldest != ""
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
	settled := make(chan struct{})
	var maintenance sync.WaitGroup
	maintenance.Go(func() { maintainState(ctx, settled, p.cookies.Load, p.cookies.Flush) })
	maintenance.Go(func() { maintainState(ctx, settled, p.results.load, p.results.Flush) })
	<-ctx.Done()
	p.mu.Lock()
	p.stopped = true
	p.metadata = make(map[string]observedMetadata)
	p.mu.Unlock()
	workers.Wait()
	p.mu.Lock()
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
	p.mu.Unlock()
	close(settled)
	maintenance.Wait()
	return nil
}

// A store has one maintenance owner per activation, including its final save.
// Neither another store's I/O nor recognition completion runs on this goroutine.
func maintainState(ctx context.Context, settled <-chan struct{}, load func(), flush func() error) {
	if ctx.Err() == nil {
		load()
	}
	ticks := time.Tick(time.Second)
	for {
		select {
		case <-ctx.Done():
			<-settled
			_ = flush()
			return
		case <-ticks:
			_ = flush()
		}
	}
}

func (p *bilijump) runTask(ctx context.Context, client *http.Client, task job) {
	budget, cancel := context.WithTimeout(ctx, p.conf.TaskTimeout)
	defer cancel()
	if task.durationOnly {
		p.mu.Lock()
		current := p.entries[task.key] == task.entry && time.Now().Before(task.entry.expires) && (task.entry.result == nil || task.entry.result.Valid())
		p.mu.Unlock()
		if !current {
			return
		}
		p.resolveResultDuration(budget, client, &task, task.entry.ads)
		p.mu.Lock()
		if p.entries[task.key] == task.entry && time.Now().Before(task.entry.expires) {
			p.updateResultLocked(task.entry)
		}
		p.mu.Unlock()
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
	p.rememberResultLocked(task.key, task.entry)
	recoverDuration := task.entry.canRecoverDuration() && budget.Err() == nil && ctx.Err() == nil
	p.mu.Unlock()
	p.logTaskCompletion(snapshot, ads)
	p.mu.Lock()
	warnings := takeDanmakuWarnings(task.entry)
	p.mu.Unlock()
	p.logDanmakuWarnings(snapshot, warnings)
	// Publish completion after its diagnostic, so status/tests can observe both.
	close(task.entry.done)
	if recoverDuration {
		p.enqueueKey(task.key, task.cookie, task.video)
	}
	if snapshot.CloudWrite == "pending" {
		p.storeCloud(ctx, client, &task, ads)
	}
}

// A fresh signed subtitle URL may recover discovery or download failures,
// but must never restart a model call that has already run.
func subtitleFailure(err error, stage string) bool {
	return err != nil && (stage == "subtitle_metadata" || stage == "subtitle_download")
}
