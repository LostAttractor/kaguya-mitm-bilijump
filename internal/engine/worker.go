// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/session"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	log "github.com/sirupsen/logrus"
)

// Metadata can retain a fresh subtitle URL without starting paid recognition.
func (p *bilijump) observeVideo(source, cookie string, v biliwire.Video) {
	key := p.taskKey(source, cookie, v)
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return
	}
	state := p.entries[key]
	if state == nil {
		victim, available := p.cacheVictimLocked(key)
		if !available {
			p.mu.Unlock()
			return
		}
		now := time.Now()
		state = &entry{State: stateObserved, AID: v.Aid, BVID: v.BVID, CID: v.CID, position: noRecognitionPosition, used: now, expires: now.Add(p.conf.CacheTTL), done: make(chan struct{})}
		close(state.done)
		delete(p.entries, victim)
		p.entries[key] = state
	}
	p.applyMetadataLocked(key, state)
	if v.SubtitleURL != "" {
		state.subtitleURL = v.SubtitleURL
	}
	recover := state.canRecoverSubtitle()
	v.SubtitleURL = "" // Admission consumes the latest observation, not this request snapshot.
	p.mu.Unlock()
	if recover {
		p.enqueue(source, cookie, v)
	}
}

func (p *bilijump) enqueue(source, cookie string, v biliwire.Video) *entry {
	return p.enqueueKey(p.taskKey(source, cookie, v), cookie, v, noRecognitionPosition)
}

type enqueueCarry struct {
	attempt             int
	position            uint64
	progress            [2]*danmakuProgress
	blocks              []recognitionResult
	policyHandoffUsed   bool
	subtitleHandoffUsed bool
}

func (p *bilijump) installEntryLocked(key, victim string, state *entry, progress [2]*danmakuProgress) {
	state.danmaku = progress
	for _, observation := range progress {
		if observation != nil {
			observation.owner = state
		}
	}
	if victim != "" {
		delete(p.entries, victim)
	}
	p.entries[key] = state
}

func (p *bilijump) enqueueKey(key, cookie string, v biliwire.Video, position uint64) *entry {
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
	if v.BVID == "" {
		v.BVID = bvidForAid(v.Aid)
	}
	previous := p.entries[key]
	var demand timeline.Window
	if previous != nil {
		demand = previous.demand
		if v.SubtitleURL == "" {
			v.SubtitleURL = previous.subtitleURL
		}
	}
	refresh := position != noRecognitionPosition
	if refresh {
		wanted := recognitionWindow(position, 0)
		if !demand.Valid() || demand.Start != wanted.Start {
			demand = wanted
		}
	} else if !demand.Valid() {
		demand = recognitionWindow(0, 0)
	}
	if !p.promoteCachedLocked(key, previous, now) {
		return nil
	}
	carry := enqueueCarry{attempt: 1, position: demand.Start}
	if existing := p.entries[key]; existing != nil {
		var reused *entry
		reused, carry = p.reuseEntryLocked(key, cookie, &v, existing, demand, refresh, now)
		if reused != nil {
			return reused
		}
	}
	var state *entry
	state, level, message, snapshot = p.commitEntryLocked(key, cookie, v, demand, carry, now)
	return state
}

// Caller holds p.mu. Promotes a valid disk-cached result over a missing or stale entry.
// Returns false only if promotion is blocked because the entry cache is full of active tasks.
func (p *bilijump) promoteCachedLocked(key string, previous *entry, now time.Time) bool {
	if previous != nil && (!previous.finished() || (previous.State == stateSuccess || previous.State == stateSkipped) && previous.playbackPolicy().mode != skipInvalidResult && now.Before(previous.expires)) {
		return true
	}
	state := p.cachedEntryLocked(key, now)
	if state == nil {
		return true
	}
	victim, available := p.cacheVictimLocked(key)
	if !available {
		return false
	}
	var progress [2]*danmakuProgress
	if previous != nil {
		progress = previous.danmaku
	}
	p.installEntryLocked(key, victim, state, progress)
	return true
}

// Caller holds p.mu. Updates an existing entry's demand/metadata and returns it
// if it should stay active; otherwise returns carry-over state for a replacement attempt.
func (p *bilijump) reuseEntryLocked(key, cookie string, v *biliwire.Video, state *entry, demand timeline.Window, refresh bool, now time.Time) (*entry, enqueueCarry) {
	carry := enqueueCarry{attempt: 1, position: demand.Start}
	state.demand = demand
	if refresh {
		state.policyHandoffUsed, state.subtitleHandoffUsed = false, false
		state.blocks = slices.DeleteFunc(state.blocks, func(block recognitionResult) bool {
			return block.window.Start >= demand.Start && block.window.Start < demand.End && !now.Before(block.expires)
		})
	}
	carry.blocks = slices.Clone(state.blocks)
	carry.policyHandoffUsed, carry.subtitleHandoffUsed = state.policyHandoffUsed, state.subtitleHandoffUsed
	if v.SubtitleURL != "" {
		state.subtitleURL = v.SubtitleURL
	}
	if !state.finished() && !state.RecognitionWindow.Valid() {
		if next, needed := state.nextRecognition(now, refresh); needed {
			state.position = next
		}
	}
	carry.progress = state.danmaku
	previousDuration := state.Duration
	p.applyMetadataLocked(key, state)
	if state.Duration != previousDuration {
		p.updateResultLocked(state)
	}
	newMetadata := state.failedAt("video_metadata") && timeline.ValidDuration(state.Duration) || state.canRecoverDuration()
	longerVideo := state.canRecoverPolicy()
	newSubtitle := state.canRecoverSubtitle()
	needsDuration := state.State == stateSuccess && state.Source == "cache" && len(state.ads) > 0 && !timeline.ValidDuration(state.Duration) && !state.durationChecked
	if needsDuration && now.Before(state.expires) {
		select {
		case p.queue <- job{key: key, video: *v, cookie: cookie, entry: state, durationOnly: true}:
			state.durationChecked = true
		default:
		}
	}
	next, needed := state.nextRecognition(now, refresh)
	if needed {
		carry.position = next
	}
	if !needed && !(newMetadata && shortVideo(state.Duration)) {
		state.used = now
		return state, carry
	}
	newWindow := needed && (state.State == statePartial || state.State == stateObserved || state.State == stateFailed && (state.RecognitionWindow.Valid() || state.Reason == "recognition_position"))
	if !state.finished() || now.Before(state.expires) && (state.result == nil || state.result.Valid()) && !newSubtitle && !newMetadata && !longerVideo && !newWindow {
		state.used = now
		if state.result != nil {
			p.results.touch(state.result, now)
		}
		if state.BVID == "" {
			state.BVID, state.AID, state.CID = v.BVID, v.Aid, v.CID
		}
		return state, carry
	}
	carry.policyHandoffUsed = carry.policyHandoffUsed || longerVideo
	carry.subtitleHandoffUsed = carry.subtitleHandoffUsed || newSubtitle
	if state.State == stateRetryWait || state.State == stateFailed {
		carry.attempt = state.Attempt + 1
	}
	// A new attempt must rediscover a rejected signature, but keep a newer observation.
	if state.Reason == "subtitle_auth" && v.SubtitleURL == state.subtitleAttempted {
		v.SubtitleURL = ""
	}
	return nil, carry
}

// Caller holds p.mu. Commits either a short-video skip or a queued recognition task.
func (p *bilijump) commitEntryLocked(key, cookie string, v biliwire.Video, demand timeline.Window, carry enqueueCarry, now time.Time) (*entry, log.Level, string, taskStatus) {
	victim, available := p.cacheVictimLocked(key)
	if !available {
		return nil, 0, "", taskStatus{}
	}
	state := &entry{
		done: make(chan struct{}), used: now, subtitleURL: v.SubtitleURL,
		policyHandoffUsed: carry.policyHandoffUsed, subtitleHandoffUsed: carry.subtitleHandoffUsed,
		position: carry.position, demand: demand, blocks: carry.blocks,
		State: stateQueued, BVID: v.BVID, AID: v.Aid, CID: v.CID, Attempt: carry.attempt, QueuedAt: now,
	}
	if p.conf.CloudCache {
		state.cacheReady = make(chan struct{})
	}
	p.applyMetadataLocked(key, state)
	// Recovery evidence authorizes this attempt, not another prerequisite failure.
	for i := range carry.blocks {
		block := &carry.blocks[i]
		if block.window.Start == carry.position && block.durationFailure != nil {
			block.durationFailure, block.failed, block.complete = nil, false, false
		}
	}
	if shortVideo(state.Duration) {
		p.installEntryLocked(key, victim, state, carry.progress)
		snapshot := p.finishTaskLocked(state, nil, nil, false)
		p.rememberResultLocked(key, state)
		close(state.done)
		return state, log.InfoLevel, "short video; recognition skipped", snapshot
	}
	select {
	case p.queue <- job{key: key, video: v, cookie: cookie, entry: state}:
		p.installEntryLocked(key, victim, state, carry.progress)
		return state, log.InfoLevel, "recognition queued", state.snapshot()
	default:
		return nil, log.WarnLevel, "queue full; recognition skipped", state.snapshot()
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

func isolateClient(base *http.Client) http.Client {
	if base == nil {
		base = http.DefaultClient
	}
	isolated := *base
	isolated.Jar = nil
	isolated.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return isolated
}

func (p *bilijump) isolatedClient() *http.Client {
	client := isolateClient(p.httpClient)
	return &client
}

func (p *bilijump) Run(ctx context.Context) error {
	client := p.isolatedClient()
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
					p.runTask(ctx, client, task)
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
	if task.durationOnly {
		p.mu.Lock()
		current := p.entries[task.key] == task.entry && time.Now().Before(task.entry.expires) && (task.entry.result == nil || task.entry.result.Valid())
		p.mu.Unlock()
		if !current {
			return
		}
		p.resolveResultDuration(ctx, client, &task)
		p.mu.Lock()
		if p.entries[task.key] == task.entry && time.Now().Before(task.entry.expires) {
			p.updateResultLocked(task.entry)
		}
		p.mu.Unlock()
		return
	}
	p.mu.Lock()
	task.entry.State, task.entry.StartedAt = stateRunning, time.Now()
	p.totals.Started++
	if task.entry.Attempt > 1 {
		p.totals.Retries++
	}
	snapshot := task.entry.snapshot()
	p.mu.Unlock()
	p.logTask(log.InfoLevel, "recognition started", snapshot, log.Fields{"has_cookie": session.HasSession(task.cookie), "task_timeout": p.conf.TaskTimeout.String()})
	ads, err := p.recognizeWithCache(ctx, client, &task)
	p.mu.Lock()
	snapshot = p.finishTaskLocked(task.entry, ads, err, ctx.Err() != nil)
	p.rememberResultLocked(task.key, task.entry)
	recoverPrerequisite := task.entry.canRecoverDuration() || task.entry.canRecoverPolicy() || task.entry.canRecoverSubtitle()
	p.mu.Unlock()
	p.logTaskCompletion(snapshot, ads)
	p.mu.Lock()
	warnings := takeDanmakuWarnings(task.entry)
	p.mu.Unlock()
	p.logDanmakuWarnings(snapshot, warnings)
	// Publish completion after its diagnostic, so status/tests can observe both.
	close(task.entry.done)
	if ctx.Err() == nil && (recoverPrerequisite || snapshot.State == statePartial || snapshot.State == stateFailed && snapshot.RecognitionWindow.Valid()) {
		video := task.video
		video.SubtitleURL = ""
		p.enqueueKey(task.key, task.cookie, video, noRecognitionPosition)
	}
	if snapshot.CloudWrite == "pending" {
		p.storeCloud(ctx, client, &task, ads)
	}
}
