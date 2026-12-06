// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/session"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/terminaltext"
)

type taskStatus struct {
	BVID               string             `json:"bvid,omitempty"`
	AID                uint64             `json:"aid"`
	CID                uint64             `json:"cid"`
	Title              string             `json:"title,omitempty"`
	State              string             `json:"state"`
	Stage              string             `json:"stage,omitempty"`
	Reason             string             `json:"reason,omitempty"`
	Error              string             `json:"error,omitempty"`
	Attempt            int                `json:"attempt"`
	Source             string             `json:"source,omitempty"`
	Model              string             `json:"model,omitempty"`
	MetadataSource     string             `json:"metadata_source,omitempty"`
	MetadataError      string             `json:"metadata_error,omitempty"`
	Duration           float64            `json:"duration,omitzero"`
	RecognitionWindow  timeline.Window    `json:"recognition_window,omitzero"`
	ReadyWindows       []timeline.Window  `json:"ready_windows,omitempty"`
	Usage              *modelUsage        `json:"usage,omitzero"`
	AdFraction         float64            `json:"ad_fraction,omitzero"`
	SkipMode           string             `json:"skip_mode,omitempty"`
	RequestedModel     string             `json:"requested_model,omitempty"`
	TranscriptSource   string             `json:"transcript_source,omitempty"`
	TranscriptionModel string             `json:"transcription_model,omitempty"`
	TranscriptCached   bool               `json:"transcript_cached,omitzero"`
	TranscriptWindows  []timeline.Segment `json:"transcript_windows,omitempty"`
	CloudWrite         string             `json:"cloud_write,omitempty"`
	CloudError         string             `json:"cloud_error,omitempty"`
	Ads                int                `json:"ads"`
	QueuedAt           time.Time          `json:"queued_at,omitzero"`
	StartedAt          time.Time          `json:"started_at,omitzero"`
	StageStartedAt     time.Time          `json:"stage_started_at,omitzero"`
	FinishedAt         time.Time          `json:"finished_at,omitzero"`
	RetryAt            time.Time          `json:"retry_at,omitzero"`
	ElapsedMS          int64              `json:"elapsed_ms"`
	StageElapsedMS     int64              `json:"stage_elapsed_ms,omitzero"`
}

// Segment seconds remain exact in JSON; only the text display is rounded.
type taskReport struct {
	taskStatus
	Segments []timeline.Segment `json:"segments,omitempty"`
	Danmaku  *danmakuStatus     `json:"danmaku,omitempty"`
	Chapters *danmakuStatus     `json:"chapters,omitempty"`
	// Present only for a video with multiple request contexts. The first is
	// the representative shown in the table; each retains its own outcome.
	Contexts []taskContext `json:"contexts,omitempty"`
}

type taskContext struct {
	taskStatus
	Segments []timeline.Segment `json:"segments,omitempty"`
	Danmaku  *danmakuStatus     `json:"danmaku,omitempty"`
	Chapters *danmakuStatus     `json:"chapters,omitempty"`
}

type totals struct {
	Started       uint64 `json:"started"`
	Succeeded     uint64 `json:"succeeded"`
	Partial       uint64 `json:"partial"`
	Failed        uint64 `json:"failed"`
	Retries       uint64 `json:"retries"`
	NoSubtitle    uint64 `json:"no_subtitle"`
	MissingCookie uint64 `json:"missing_cookie"`
	InvalidCookie uint64 `json:"invalid_cookie"`
	Injected      uint64 `json:"injected"`
	Skipped       uint64 `json:"skipped"`
}

type transcriptionStatus struct {
	Enabled  bool   `json:"enabled"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
}

type report struct {
	ConfiguredModel string              `json:"configured_model,omitempty"`
	TaskTimeoutMS   int64               `json:"task_timeout_ms,omitzero"`
	Transcription   transcriptionStatus `json:"transcription"`
	DanmakuWindowMS int64               `json:"danmaku_window_ms,omitzero"`
	DanmakuPrefixMS int64               `json:"danmaku_prefix_ms,omitzero"`
	BilibiliAPI     biliAPIStatus       `json:"bilibili_api"`
	Cookies         session.Status      `json:"cookies"`
	CloudCache      cloudStatus         `json:"cloud_cache"`
	Observed        int                 `json:"awaiting_danmaku"`
	Queued          int                 `json:"queued"`
	Running         int                 `json:"running"`
	Cached          int                 `json:"cached"`
	Partial         int                 `json:"partial"`
	Skipped         int                 `json:"skipped"`
	RetryWait       int                 `json:"retry_wait"`
	Failed          int                 `json:"failed"`
	NoSubtitle      int                 `json:"no_subtitle"`
	MissingCookie   int                 `json:"missing_cookie"`
	InvalidCookie   int                 `json:"invalid_cookie"`
	Totals          totals              `json:"totals"`
	Tasks           []taskReport        `json:"tasks"`
}

// Health reports runtime degradation without exposing credentials or client addresses.
func (p *bilijump) Health() plugin.HealthStatus {
	now := time.Now()
	cookies := p.cookies.Report(now)

	p.mu.Lock()
	stopped := p.stopped
	cooldownUntil := p.api.CooldownUntil
	lastRejection := p.api.LastRejection
	invalidCookie := p.invalidCookie
	cloudReadFails := p.cloudConsecutiveReadFails
	cloudOnly := p.conf.CloudCache && p.conf.APIURL == ""
	localNoASR := p.conf.APIURL != "" && p.conf.ASRProvider == ""
	missingCookies := 0
	for _, e := range p.entries {
		if e.finished() && e.State != stateRetryWait && !now.Before(e.expires) {
			continue
		}
		if e.State == stateMissingCookie {
			missingCookies++
		}
	}
	p.mu.Unlock()

	if stopped {
		return plugin.Degraded("plugin stopped")
	}
	if now.Before(cooldownUntil) {
		if reason := terminaltext.Line(lastRejection); reason != "" {
			return plugin.Degraded("bilibili api cooldown: " + reason)
		}
		return plugin.Degraded("bilibili api cooldown active")
	}
	if invalidCookie {
		return plugin.Degraded("bilibili login cookie invalid or expired")
	}
	if localNoASR && missingCookies > 0 && !cookies.ConfiguredSession && cookies.CachedSessions == 0 {
		return plugin.Degraded("bilibili login cookie missing")
	}
	if cloudOnly && cloudReadFails > 0 || cloudReadFails >= 3 {
		return plugin.Degraded("cloud cache read failing")
	}
	if p.cookies.HasSaveError() {
		return plugin.Degraded("cookie persistence failing")
	}
	if p.results.hasSaveError() {
		return plugin.Degraded("result cache persistence failing")
	}
	return plugin.Healthy()
}

// Report groups tasks by video, retaining all request contexts within a group.
// It includes all active videos and at most 20 recent completed videos.
// Counters still describe live task entries, not grouped table rows;
// Totals are cumulative since this activation.
// Video context is intentional. Credentials, client addresses and subtitle URLs
// never leave the plugin through this report.
func (p *bilijump) Report() any {
	cookies := p.cookies.Report(time.Now())
	p.mu.Lock()
	status := report{ConfiguredModel: terminaltext.Line(p.conf.Model), TaskTimeoutMS: p.conf.TaskTimeout.Milliseconds(), CloudCache: p.cloud, BilibiliAPI: p.api, Totals: p.totals, Tasks: make([]taskReport, 0)}
	status.Transcription = transcriptionStatus{
		Enabled: p.conf.ASRProvider != "", Provider: p.conf.ASRProvider, Model: terminaltext.Line(p.conf.ASRModel),
	}
	status.DanmakuWindowMS = danmakuInterval.Milliseconds()
	status.DanmakuPrefixMS = danmakuPrefix.Milliseconds()
	type keyedTask struct {
		key string
		taskReport
	}
	tasks := make([]keyedTask, 0, len(p.entries))
	now := time.Now()
	status.Cookies = cookies
	for key, e := range p.entries {
		if e.finished() && e.State != stateRetryWait && !now.Before(e.expires) {
			continue
		}
		switch e.State {
		case stateObserved:
			status.Observed++
		case stateQueued:
			status.Queued++
		case stateRunning:
			status.Running++
		case stateSuccess:
			status.Cached++
		case statePartial:
			status.Partial++
		case stateSkipped:
			status.Skipped++
		case stateRetryWait:
			status.RetryWait++
		case stateFailed:
			status.Failed++
		case stateNoSubtitle:
			status.NoSubtitle++
		case stateMissingCookie:
			status.MissingCookie++
		case stateInvalidCookie:
			status.InvalidCookie++
		}
		task := taskReport{taskStatus: e.snapshot(), Segments: slices.Clone(e.advertisements()), Danmaku: danmakuSnapshot(e, now, clientAirborne), Chapters: danmakuSnapshot(e, now, clientChapters)}
		if cached, ok := p.transcripts.entries[key]; ok && now.Before(cached.expires) {
			for _, part := range cached.input.Parts {
				task.TranscriptWindows = append(task.TranscriptWindows, part.Window)
			}
		}
		if task.BVID == "" {
			task.BVID = bvidForAid(task.AID)
		}
		if !task.StartedAt.IsZero() {
			end := task.FinishedAt
			if end.IsZero() {
				end = now
			}
			task.ElapsedMS = end.Sub(task.StartedAt).Milliseconds()
			if !task.StageStartedAt.IsZero() {
				task.StageElapsedMS = max(0, end.Sub(task.StageStartedAt).Milliseconds())
			}
		}
		if !e.finished() || !task.FinishedAt.IsZero() || task.Danmaku != nil || task.Chapters != nil {
			tasks = append(tasks, keyedTask{key, task})
		}
	}
	p.mu.Unlock()

	// Prefer a running task, then a queued task, otherwise the latest attempt.
	// The private cache key breaks timestamp ties without exposing credentials
	// or addresses, and prevents map iteration from changing the chosen row.
	slices.SortFunc(tasks, func(a, b keyedTask) int {
		if x, y := taskPriority(a.State), taskPriority(b.State); x != y {
			return cmp.Compare(x, y)
		}
		if x, y := taskReportTime(a.taskReport), taskReportTime(b.taskReport); !x.Equal(y) {
			return y.Compare(x)
		}
		return strings.Compare(a.key, b.key)
	})
	groups := make([]taskReport, 0, len(tasks))
	indices := make(map[string]int)
	for _, task := range tasks {
		key := taskVideoKey(task.taskStatus, task.key)
		if index, ok := indices[key]; ok {
			group := &groups[index]
			if len(group.Contexts) == 0 {
				group.Contexts = append(group.Contexts, taskContext{group.taskStatus, slices.Clone(group.Segments), cloneDanmaku(group.Danmaku), cloneDanmaku(group.Chapters)})
			}
			group.Contexts = append(group.Contexts, taskContext{task.taskStatus, task.Segments, task.Danmaku, task.Chapters})
			// A video title can be filled from another context. State, model,
			// intervals and timings always belong to the selected attempt.
			if group.Title == "" {
				group.Title = task.Title
			}
		} else {
			indices[key] = len(groups)
			groups = append(groups, task.taskReport)
		}
	}
	recent := make([]taskReport, 0, len(groups))
	for _, group := range groups {
		if taskPriority(group.State) < 2 {
			status.Tasks = append(status.Tasks, group)
		} else {
			recent = append(recent, group)
		}
	}
	slices.SortStableFunc(status.Tasks, func(a, b taskReport) int { return a.QueuedAt.Compare(b.QueuedAt) })
	slices.SortStableFunc(recent, func(a, b taskReport) int {
		return taskReportTime(b).Compare(taskReportTime(a))
	})
	if len(recent) > 20 {
		recent = recent[:20]
	}
	status.Tasks = append(status.Tasks, recent...)
	return status
}

func taskPriority(state string) int {
	switch state {
	case stateRunning:
		return 0
	case stateQueued:
		return 1
	default:
		return 2
	}
}

func taskAttemptTime(task taskStatus) time.Time {
	if !task.QueuedAt.IsZero() {
		return task.QueuedAt
	}
	if !task.StartedAt.IsZero() {
		return task.StartedAt
	}
	return task.FinishedAt
}

func taskReportTime(task taskReport) time.Time {
	if when := taskAttemptTime(task.taskStatus); !when.IsZero() {
		return when
	}
	// Disk results have no recognition timestamps. A newly observed response
	// should still make their delivery diagnostics visible among recent tasks.
	var latest time.Time
	for _, observation := range []*danmakuStatus{task.Danmaku, task.Chapters} {
		if observation == nil {
			continue
		}
		for _, when := range []time.Time{observation.LastResponseAt, observation.ChaptersReturnedAt} {
			if when.After(latest) {
				latest = when
			}
		}
	}
	return latest
}

func taskVideoKey(task taskStatus, fallback string) string {
	if task.CID == 0 {
		return "entry:" + fallback
	}
	bvid := task.BVID
	if bvid == "" {
		bvid = bvidForAid(task.AID)
	}
	if bvid != "" {
		return fmt.Sprintf("bv:%s:%d", bvid, task.CID)
	}
	if task.AID != 0 {
		return fmt.Sprintf("av:%d:%d", task.AID, task.CID)
	}
	return "entry:" + fallback
}
