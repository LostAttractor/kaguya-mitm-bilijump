// SPDX-License-Identifier: AGPL-3.0-only
package bilijump

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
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
		newMetadata := state.needsMetadata && validDuration(state.duration)
		if newMetadata && v.SubtitleURL == "" {
			v.SubtitleURL = state.subtitleURL
		}
		newSubtitle := v.SubtitleURL != "" && v.SubtitleURL != state.subtitleURL
		if newSubtitle && !state.finished() {
			state.subtitleURL = v.SubtitleURL
		}
		if !state.finished() || now.Before(state.expires) && !(state.needsSubtitle && newSubtitle) && !newMetadata {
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
	p.mu.Lock()
	if p.running || p.stopped || runtimeClient == nil {
		p.mu.Unlock()
		return errors.New("bilijump worker requires one activation and a runtime client")
	}
	p.running = true
	p.mu.Unlock()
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
	state := task.entry
	state.ads, state.Ads = ads, len(ads)
	state.needsSubtitle = subtitleFailure(err, state.Stage)
	state.needsMetadata = err != nil && state.Stage == "video_metadata"
	state.FinishedAt = time.Now()
	ttl := p.conf.CacheTTL
	level, message := log.InfoLevel, "recognition completed"
	if err == nil {
		state.State = stateSuccess
		p.totals.Succeeded++
	} else if ctx.Err() != nil {
		state.State = stateCanceled
		message = "recognition canceled"
	} else {
		state.State, state.Reason, state.Error = stateFailed, "recognition_error", err.Error()
		var detail *failure
		if errors.As(err, &detail) {
			state.Reason = detail.kind
			if detail.retryable {
				state.State = stateRetryWait
				ttl = p.conf.RetryAfter
				state.RetryAt = state.FinishedAt.Add(ttl)
				if !detail.retryAt.IsZero() {
					state.RetryAt = detail.retryAt
					ttl = max(0, state.RetryAt.Sub(state.FinishedAt))
				}
			}
			switch detail.kind {
			case stateNoSubtitle, stateMissingCookie, stateInvalidCookie:
				state.State = detail.kind
			}
		}
		level, message = log.WarnLevel, "recognition failed while "+stageAction(state.Stage)
		switch state.State {
		case stateNoSubtitle:
			p.totals.NoSubtitle++
			level, message = log.InfoLevel, "no subtitles available; recognition skipped"
		case stateMissingCookie:
			p.totals.MissingCookie++
			message = "login Cookie missing; cannot determine subtitle availability; configure cookie_env or capture a logged-in Cookie"
		case stateInvalidCookie:
			p.totals.InvalidCookie++
			message = "login Cookie not accepted; refresh the Cookie and try again"
		default:
			if state.Reason == "bilibili_cooldown" {
				level, message = log.InfoLevel, "waiting for Bilibili API cooldown; no API request sent"
			} else {
				p.totals.Failed++
			}
		}
	}
	if state.State == stateSuccess && state.Source == "model" && p.conf.CloudCache && p.conf.CloudWriteback {
		state.CloudWrite = "pending"
		p.cloud.Pending++
	}
	state.expires = state.FinishedAt.Add(ttl)
	snapshot = state.taskStatus
	p.mu.Unlock()
	fields := log.Fields{"elapsed": snapshot.FinishedAt.Sub(snapshot.StartedAt).Round(time.Millisecond).String()}
	if !snapshot.StageStartedAt.IsZero() {
		fields["step_elapsed"] = snapshot.FinishedAt.Sub(snapshot.StageStartedAt).Round(time.Millisecond).String()
	}
	if snapshot.State == stateSuccess {
		fields["ads"] = snapshot.Ads
		if snapshot.Source == "cloud" {
			message = "shared cache hit"
		}
		if snapshot.Ads == 0 {
			message += "; no ads found"
		} else {
			fields["ranges"] = strings.Join(adTimeRanges(ads), ",")
		}
	}
	if snapshot.State == stateFailed || snapshot.State == stateRetryWait {
		fields["error"] = taskErrorDetail(snapshot)
		fields["service"] = stageService(snapshot.Stage)
		if hint := taskRecoveryHint(snapshot); hint != "" {
			fields["hint"] = hint
		}
	}
	if !snapshot.RetryAt.IsZero() {
		fields["retry_after"] = max(0, snapshot.RetryAt.Sub(snapshot.FinishedAt)).Round(time.Second).String()
		fields["retry_at"] = snapshot.RetryAt.Format(time.RFC3339)
		message += "; waiting for a new matching request after cooldown"
	}
	p.logTask(level, message, snapshot, fields)
	p.mu.Lock()
	p.warnLateDanmakuLocked(state)
	p.mu.Unlock()
	// Publish completion after its diagnostic, so status/tests can observe both.
	close(state.done)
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
	return err != nil && (errors.Is(err, errSubtitleMetadata) || stage == "subtitle_download")
}

func (p *bilijump) taskKey(source, cookie string, v video) string {
	// Include the prompt/provider/model and credential context. Negative
	// results from anonymous viewing must not suppress a newly logged-in job.
	identity := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%s\x00%d", recognitionPrompt, p.conf.APIURL, p.conf.Model, source, cookie, v.Aid, v.BVID, v.CID)
	if v.Aid != 0 {
		// A player response may carry both identifiers; mobile requests use aid.
		identity = fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%d", recognitionPrompt, p.conf.APIURL, p.conf.Model, source, cookie, v.Aid, v.CID)
	}
	hash := sha256.Sum256([]byte(p.conf.cloudNamespace() + identity))
	key := hex.EncodeToString(hash[:])
	return key
}
