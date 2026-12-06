// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/session"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/pkg/terminaltext"
	log "github.com/sirupsen/logrus"
)

const (
	stateObserved      = "awaiting_danmaku"
	stateQueued        = "queued"
	stateRunning       = "running"
	stateSuccess       = "success"
	statePartial       = "partial"
	stateSkipped       = "skipped"
	stateNoSubtitle    = "no_subtitle"
	stateMissingCookie = "missing_cookie"
	stateInvalidCookie = "invalid_cookie"
	stateRetryWait     = "retry_wait"
	stateFailed        = "failed"
	stateCanceled      = "canceled"
)

type failure struct {
	kind      string
	retryable bool
	message   string
	retryAt   time.Time
	duration  *durationRequirement
}

func (e *failure) Error() string { return e.message }

type httpStatusError int

func (e httpStatusError) Error() string { return fmt.Sprintf("HTTP status %d", e) }

func loginFailure(cookie string) error {
	if !session.HasSession(cookie) {
		return &failure{kind: stateMissingCookie, message: "no SESSDATA Cookie available; subtitle availability is unknown; configure cookie_env or capture a logged-in browser request"}
	}
	return &failure{kind: stateInvalidCookie, message: "Bilibili requires login despite the supplied SESSDATA; refresh the login Cookie"}
}

func requestFailure(stage string, err error, cookie string) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return &failure{kind: "timeout", retryable: true, message: stage + ": task deadline exceeded"}
	}
	if status, ok := errors.AsType[httpStatusError](err); ok {
		if (stage == "video_metadata" || stage == "subtitle_metadata" || stage == "audio_metadata") && status == 401 {
			return loginFailure(cookie)
		}
		kind := "http_error"
		if status == 412 {
			kind = "request_rejected"
		}
		if status == 429 {
			kind = "rate_limited"
		}
		if status == 401 || status == 403 {
			switch stage {
			case "model":
				kind = "model_auth"
			case "subtitle_download":
				kind = "subtitle_auth"
			case "transcription":
				kind = "asr_auth"
			}
		}
		return &failure{kind: kind, retryable: status == 408 || status == 412 || status == 429 || status >= 500,
			message: stage + ": " + err.Error()}
	}
	if _, ok := errors.AsType[*failure](err); ok || errors.Is(err, errRecognitionPolicyStopped) {
		return err
	}
	return &failure{kind: "request_error", retryable: true, message: stage + ": " + err.Error()}
}

// BV encoding constants and permutation: https://github.com/Colerar/abv/blob/main/src/lib.rs
const (
	bvAlphabet = "FcwAPNKTMug3GV5Lj7EJnHpWsx4tb8haYeviqBz6rkCy12mUSDQX9RdoZf"
	bvXOR      = 23442827791579
	aidLimit   = 1 << 51
)

var bvDigits = [...]int{9, 7, 5, 6, 4, 8, 3, 10, 11} // Most significant first.

// Derive the identifier before network access, so metadata failures still show a BV.
func bvidForAid(aid uint64) string {
	if aid == 0 || aid >= aidLimit {
		return ""
	}
	out := []byte("BV1000000000")
	value := (aidLimit | aid) ^ bvXOR
	for _, i := range slices.Backward(bvDigits[:]) {
		out[i] = bvAlphabet[value%58]
		value /= 58
	}
	return string(out)
}

func aidForBVID(bvid string) uint64 {
	if len(bvid) != 12 || !strings.HasPrefix(bvid, "BV1") {
		return 0
	}
	var value uint64
	for _, i := range bvDigits {
		digit := strings.IndexByte(bvAlphabet, bvid[i])
		if digit < 0 {
			return 0
		}
		value = value*58 + uint64(digit)
	}
	value ^= bvXOR
	if value <= aidLimit || value >= 2*aidLimit {
		return 0
	}
	return value - aidLimit
}

func (p *bilijump) logTask(level log.Level, message string, status taskStatus, fields log.Fields) {
	p.logTaskWith(p.log, level, message, status, fields)
}

func (p *bilijump) logTaskWith(logger *log.Entry, level log.Level, message string, status taskStatus, fields log.Fields) {
	if logger == nil {
		return
	}
	values := log.Fields{"cid": status.CID}
	if status.BVID != "" {
		values["bvid"] = status.BVID
	} else {
		values["aid"] = status.AID
	}
	if status.Attempt > 1 {
		values["attempt"] = status.Attempt
	}
	if status.MetadataSource != "" {
		values["metadata_source"] = status.MetadataSource
	}
	if status.Duration > 0 {
		values["duration"] = status.Duration
	}
	if status.SkipMode != "" {
		values["skip_mode"] = status.SkipMode
		values["ad_fraction"] = status.AdFraction
	}
	if status.TranscriptSource != "" {
		values["transcript_source"] = status.TranscriptSource
	}
	if status.TranscriptionModel != "" {
		values["transcription_model"] = status.TranscriptionModel
	}
	if status.TranscriptCached {
		values["transcript_cached"] = true
	}
	if status.Title != "" {
		values["title"] = status.Title
	}
	if status.State == stateRunning && !status.StartedAt.IsZero() {
		values["elapsed"] = time.Since(status.StartedAt).Round(time.Millisecond).String()
	}
	if status.Source != "" {
		values["source"] = status.Source
		if status.Source == "model" && status.Model != "" {
			values["source"] = status.Model
			if status.RequestedModel != "" && status.RequestedModel != status.Model {
				values["requested_model"] = status.RequestedModel
			}
		} else if status.Model != "" {
			values["model"] = status.Model
		}
	}
	maps.Copy(values, fields)
	logger.WithFields(values).Log(level, message)
}

func (p *bilijump) stage(task *job, stage string) {
	p.mu.Lock()
	task.entry.Stage = stage
	task.entry.StageStartedAt = time.Now()
	snapshot := task.entry.snapshot()
	p.mu.Unlock()
	p.logTask(log.InfoLevel, stageAction(stage), snapshot, nil)
}

func stageService(stage string) string {
	switch stage {
	case "video_metadata", "subtitle_metadata", "audio_metadata":
		return "Bilibili API"
	case "subtitle_download":
		return "subtitle CDN"
	case "audio_download":
		return "audio CDN"
	case "transcription":
		return "transcription API"
	case "model":
		return "model API"
	case "cloud_cache":
		return "shared cache"
	default:
		return "recognition service"
	}
}

func taskErrorDetail(task taskStatus) string {
	detail := task.Error
	return terminaltext.Line(strings.TrimPrefix(detail, task.Stage+": "))
}

// Keep status and daemon diagnostics consistent, without guessing why a server
// rejected a request or exposing response bodies, credentials or signed URLs.
func taskRecoveryHint(task taskStatus) string {
	switch {
	case task.State == stateMissingCookie:
		return "Configure cookie_env or capture a logged-in request containing SESSDATA."
	case task.State == stateInvalidCookie:
		return "Refresh the login Cookie."
	case task.Reason == "model_auth":
		return "Check api_key/api_key_env and permission to use the configured model."
	case task.Reason == "asr_auth" && task.TranscriptSource == "google_cloud":
		return "Check asr_google_credentials_env or the configured access token, and permissions on the recognizer and quota project."
	case task.Reason == "asr_auth":
		return "Check asr_api_key/asr_api_key_env and permission to use the transcription model."
	case task.Stage == "transcription" && task.Reason == "invalid_response":
		return "The transcription API must return segment or word timestamps in seconds. Plain text is insufficient."
	case task.Reason == "audio_too_large":
		return "Audio range reads or the WAV segment exceed asr_max_audio_bytes; a six-minute WAV needs about 11 MiB. Whole-track fallback is disabled."
	case task.Reason == "context_budget_exhausted":
		return "The available transcript cannot establish the advertisement boundary within the permitted context ranges; this target will not automatically request more context."
	case task.Reason == "bilibili_cooldown":
		return "Extra Bilibili API requests are paused for this instance. Playback metadata and shared-cache results remain usable."
	case task.Reason == "rate_limited":
		return "Reduce request frequency or workers before retrying."
	case task.Reason == "verification_required":
		return "Check Bilibili's verification prompt in its client/browser. Captured playback/subtitle metadata can be reused; wait for cooldown before retrying the API."
	case task.Reason == "request_rejected":
		return "Check " + stageService(task.Stage) + " access through Kaguya's selected outbound (download_dial); it may differ from the App's outbound. Avoid repeated retries after a rejection."
	case task.Reason == "subtitle_auth":
		return "The signed subtitle URL may have expired. Reopen the video to obtain fresh subtitle metadata."
	case task.Reason == "timeout":
		return "Check " + stageService(task.Stage) + " latency; cloud_timeout bounds shared queries, task_timeout separately bounds subtitle preparation, each audio segment and each model call."
	case task.Reason == "request_error":
		return "Check connectivity to the " + stageService(task.Stage) + " through Kaguya's selected outbound."
	case task.Reason == "cache_miss":
		return "Configure api_url and model to recognize videos missing from the shared cache."
	case task.Stage == "cloud_cache" && task.Reason == "invalid_response":
		return "Shared-cache intervals do not fit this video. Configure api_url and model for local recognition."
	case task.Stage == "model" && (task.Reason == "invalid_response" || task.Reason == "recognition_error"):
		return "Check that the model API returns a complete response with valid advertisement time ranges."
	default:
		return ""
	}
}

// Use the same action wording in progress and failure messages.
func stageAction(stage string) string {
	switch stage {
	case "transcript_cache":
		return "using cached transcript"
	case "cloud_cache":
		return "checking shared cache"
	case "playback_metadata":
		return "using video info from playback"
	case "video_metadata":
		return "fetching video info"
	case "subtitle_metadata":
		return "checking subtitle availability"
	case "subtitle_download":
		return "downloading subtitles"
	case "audio_metadata":
		return "fetching audio info"
	case "audio_download":
		return "fetching and slicing audio"
	case "transcription":
		return "transcribing audio"
	case "model":
		return "calling the model to identify ads"
	default:
		return "recognizing ads"
	}
}

func (p *bilijump) logTaskCompletion(status taskStatus, ads []timeline.Segment) {
	level, message := log.InfoLevel, "recognition completed"
	fields := log.Fields{"elapsed": status.FinishedAt.Sub(status.StartedAt).Round(time.Millisecond).String()}
	if !status.StageStartedAt.IsZero() {
		fields["step_elapsed"] = status.FinishedAt.Sub(status.StageStartedAt).Round(time.Millisecond).String()
	}
	switch status.State {
	case stateSkipped:
		message = "short video; recognition skipped"
	case stateSuccess:
		fields["ads"] = status.Ads
		if status.Source == "cloud" {
			message = "shared cache hit"
		}
		if status.Ads == 0 {
			message += "; no ads found"
		} else {
			fields["ranges"] = strings.Join(adTimeRanges(ads), ",")
		}
	case statePartial:
		message = "recognition block completed"
		fields["start_ms"], fields["end_ms"] = status.RecognitionWindow.Start, status.RecognitionWindow.End
		fields["ads"] = status.Ads
	case stateCanceled:
		message = "recognition canceled"
	case stateNoSubtitle:
		message = "no subtitles available; recognition skipped"
	case stateMissingCookie:
		level, message = log.WarnLevel, "login Cookie missing; cannot determine subtitle availability; configure cookie_env or capture a logged-in Cookie"
	case stateInvalidCookie:
		level, message = log.WarnLevel, "login Cookie not accepted; refresh the Cookie and try again"
	case stateFailed, stateRetryWait:
		level, message = log.WarnLevel, "recognition failed while "+stageAction(status.Stage)
		if status.Reason == "bilibili_cooldown" {
			level, message = log.InfoLevel, "waiting for Bilibili API cooldown; no API request sent"
		}
		fields["error"] = taskErrorDetail(status)
		fields["service"] = stageService(status.Stage)
		if hint := taskRecoveryHint(status); hint != "" {
			fields["hint"] = hint
		}
	}
	if !status.RetryAt.IsZero() {
		fields["retry_after"] = max(0, status.RetryAt.Sub(status.FinishedAt)).Round(time.Second).String()
		fields["retry_at"] = status.RetryAt.Format(time.RFC3339)
		message += "; waiting for a new matching request after cooldown"
	}
	p.logTask(level, message, status, fields)
}
