// SPDX-License-Identifier: AGPL-3.0-only
package bilijump

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

func (p *bilijump) enqueue(source, cookie string, v video) *entry {
	key := p.taskKey(source, cookie, v)
	p.mu.Lock()
	defer p.mu.Unlock()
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
		newMetadata := state.failedAt("video_metadata") && validDuration(state.duration)
		if newMetadata && v.SubtitleURL == "" {
			v.SubtitleURL = state.subtitleURL
		}
		newSubtitle := v.SubtitleURL != "" && v.SubtitleURL != state.subtitleURL
		if newSubtitle && !state.finished() {
			state.subtitleURL = v.SubtitleURL
		}
		if !state.finished() || now.Before(state.expires) && !(state.needsSubtitle() && newSubtitle) && !newMetadata {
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
	state := &entry{done: make(chan struct{}), used: now, subtitleURL: v.SubtitleURL, taskStatus: taskStatus{State: stateQueued, BVID: v.BVID, AID: v.Aid, CID: v.CID, Attempt: attempt, QueuedAt: now}}
	p.applyMetadataLocked(key, state)
	select {
	case p.queue <- job{video: v, cookie: cookie, entry: state}:
		state.danmaku = progress
		if progress != nil {
			progress.owner = state
		}
		p.entries[key] = state
		p.logTask(log.InfoLevel, "recognition queued", state.taskStatus, nil)
		return state
	default:
		p.logTask(log.WarnLevel, "queue full; recognition skipped", state.taskStatus, nil)
		return nil
	}
}

func (p *bilijump) Run(ctx context.Context, runtimeClient *http.Client) error {
	// The Host activates each plugin once with its runtime client.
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
					p.runTask(ctx, &client, task)
				}
			}
		})
	}
	<-ctx.Done()
	p.mu.Lock()
	p.stopped = true
	p.cookies = make(map[string]credential)
	p.metadata = make(map[string]observedMetadata)
	p.mu.Unlock()
	workers.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, state := range p.entries {
		if !state.finished() {
			state.State, state.FinishedAt = stateCanceled, time.Now()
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
	p.mu.Lock()
	task.entry.State, task.entry.StartedAt = stateRunning, time.Now()
	task.video.SubtitleURL = task.entry.subtitleURL
	p.totals.Started++
	if task.entry.Attempt > 1 {
		p.totals.Retries++
	}
	snapshot := task.entry.taskStatus
	p.mu.Unlock()
	p.logTask(log.InfoLevel, "recognition started", snapshot, log.Fields{"has_cookie": hasSession(task.cookie), "task_timeout": p.conf.TaskTimeout.String()})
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
	p.warnLateDanmakuLocked(task.entry)
	p.mu.Unlock()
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

func (p *bilijump) taskKey(source, cookie string, v video) string {
	// Include the prompt/provider/model and credential context. Negative
	// results from anonymous viewing must not suppress a newly logged-in job.
	id := v.BVID
	if v.Aid != 0 {
		id = strconv.FormatUint(v.Aid, 10)
	}
	identity := strings.Join([]string{recognitionPrompt, p.conf.APIURL, p.conf.Model, source, cookie, id, strconv.FormatUint(v.CID, 10)}, "\x00")
	hash := sha256.Sum256([]byte(p.conf.cloudNamespace() + identity))
	key := hex.EncodeToString(hash[:])
	return key
}
