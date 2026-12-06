// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
)

var errRecognitionPolicyStopped = errors.New("recognition stopped by short-video policy")

type entry struct {
	taskStatus
	done                chan struct{}
	cacheReady          chan struct{}      // Protected by p.mu; nil after lookup or task completion.
	ads                 []timeline.Segment // Immutable after completion.
	expires             time.Time
	used                time.Time
	cloudMissUntil      time.Time
	subtitleURL         string
	subtitleAttempted   string
	subtitleHandoffUsed bool
	policyHandoffUsed   bool
	position            uint64 // 冻结本次识别目标后不再改变。
	demand              timeline.Window
	blocks              []recognitionResult // At most current and next; immutable ads, independent expiry.
	durationChecked     bool                // A cached result gets at most one metadata lookup per activation.
	result              *resultRecord
	durationFailure     *durationRequirement
	danmaku             [2]*danmakuProgress
}

func (e *entry) finished() bool { return e.State != stateQueued && e.State != stateRunning }

func (e *entry) canRecoverDuration() bool {
	if !e.finished() {
		return false
	}
	if (e.State == stateFailed || e.State == stateRetryWait) && e.durationFailure.satisfied(e.Duration) {
		return true
	}
	return slices.ContainsFunc(e.blocks, func(block recognitionResult) bool {
		return block.window.Start >= e.demand.Start && block.window.Start < e.demand.End && block.durationFailure.satisfied(e.Duration)
	})
}

func (e *entry) canRecoverPolicy() bool {
	return !e.policyHandoffUsed && !shortVideo(e.Duration) && (e.State == stateSkipped || e.State == stateCanceled && e.Reason == "policy_changed")
}

func (e *entry) canRecoverSubtitle() bool {
	return e.State != stateCanceled && !e.subtitleHandoffUsed && e.needsSubtitle() && e.subtitleURL != "" && e.subtitleURL != e.subtitleAttempted
}

// Caller holds p.mu. Wake first responses once a cloud miss permits local
// recognition, or after a terminal result (including a cloud hit) is published.
func (e *entry) finishCacheLookup() {
	if e.cacheReady != nil {
		close(e.cacheReady)
		e.cacheReady = nil
	}
}

type job struct {
	key           string // Same video, configuration and credential isolation as entries.
	video         biliwire.Video
	cookie        string
	entry         *entry
	progressCloud *progressCloudLookup // Set when queued during a ViewProgress lookup.
	durationOnly  bool                 // Enrich a completed disk result without rerunning recognition.
}

// Recovery is derived from the terminal outcome and stage, not mirrored flags.
func (e *entry) failedAt(stage string) bool {
	return e.finished() && e.State != stateSuccess && e.State != statePartial && e.State != stateSkipped && e.State != stateObserved && e.Stage == stage
}

func (e *entry) needsSubtitle() bool {
	return e.failedAt("subtitle_metadata") || e.failedAt("subtitle_download")
}

// Caller holds p.mu. Completion state and counters change together.
func (p *bilijump) finishTaskLocked(state *entry, ads []timeline.Segment, err error, canceled bool) taskStatus {
	now := time.Now()
	blockExpiry := now.Add(p.conf.CacheTTL)
	policyStopped := errors.Is(err, errRecognitionPolicyStopped)
	if window := state.RecognitionWindow; window.Valid() && !policyStopped {
		for _, block := range state.blocks {
			if !now.Before(block.expires) {
				continue
			}
			for _, ad := range block.ads {
				if ad.Start < float64(window.Start)/1000 && ad.End > float64(window.Start)/1000 {
					ads = append(slices.Clip(ads), ad)
					if block.expires.Before(blockExpiry) {
						blockExpiry = block.expires
					}
				}
			}
		}
		if ads != nil {
			var mergeErr error
			ads, mergeErr = timeline.Normalize(ads, timeline.MaxVideoSeconds)
			if mergeErr != nil {
				err = mergeErr
			}
		}
	}
	// Metadata can change while recognition is running. Publish only intervals
	// valid for the latest duration; short videos still follow the skip policy.
	if (err == nil || ads != nil) && !shortVideo(state.Duration) {
		if validationErr := validateAdvertisementDuration(ads, state.Duration); validationErr != nil {
			ads = nil
			if err == nil {
				err = validationErr
			}
		}
	}
	state.durationFailure = nil
	state.ads, state.Ads = ads, len(ads)
	state.FinishedAt = now
	if err == nil && state.Source == "cache" && state.result != nil && !shortVideo(state.Duration) {
		// Preserve the shared record's original expiry lifetime.
	} else {
		state.result = nil
		state.expires = state.FinishedAt.Add(p.conf.CacheTTL)
	}
	switch {
	case (err == nil || policyStopped && !canceled) && shortVideo(state.Duration):
		state.State, state.Reason = stateSkipped, "short_video"
		state.ads, state.Ads = []timeline.Segment{}, 0
	case err == nil && state.RecognitionWindow.Valid() && (state.RecognitionWindow.Start != 0 || !timeline.ValidDuration(state.Duration) || float64(state.RecognitionWindow.End)/1000 < state.Duration):
		state.State = statePartial
	case err == nil:
		state.State = stateSuccess
	case canceled:
		state.State = stateCanceled
	case policyStopped:
		state.State, state.Reason = stateCanceled, "policy_changed"
	default:
		state.State, state.Reason, state.Error = stateFailed, "recognition_error", err.Error()
		if detail, ok := errors.AsType[*failure](err); ok {
			state.Reason, state.durationFailure = detail.kind, detail.duration
			if detail.retryable {
				state.State = stateRetryWait
				state.RetryAt = detail.retryAt
				if state.RetryAt.IsZero() {
					state.RetryAt = state.FinishedAt.Add(p.conf.RetryAfter)
				}
				state.expires = state.RetryAt
			}
			switch detail.kind {
			case stateNoSubtitle, stateMissingCookie, stateInvalidCookie:
				state.State = detail.kind
			}
		}
	}
	if state.State == stateSuccess || state.State == stateSkipped {
		state.blocks = nil
	} else if state.RecognitionWindow.Valid() && !policyStopped {
		state.recordRecognition(ads, blockExpiry, err == nil)
	}
	switch state.State {
	case stateSkipped:
		p.totals.Skipped++
		p.outcomes.Record("recognition", "skipped_short")
	case statePartial:
		p.totals.Partial++
		p.outcomes.Record("recognition", "partial")
	case stateSuccess:
		p.totals.Succeeded++
		p.outcomes.Record("recognition", "succeeded")
		if state.Source == "model" && p.conf.CloudCache && p.conf.CloudWriteback {
			state.CloudWrite = "pending"
			p.cloud.Pending++
		}
	case stateNoSubtitle:
		p.totals.NoSubtitle++
		p.outcomes.Record("recognition", "no_subtitle")
	case stateMissingCookie:
		p.totals.MissingCookie++
		p.outcomes.Record("recognition", "missing_cookie")
	case stateInvalidCookie:
		p.totals.InvalidCookie++
		p.invalidCookie = true
		p.outcomes.Record("recognition", "invalid_cookie")
	case stateFailed, stateRetryWait:
		if state.Reason != "bilibili_cooldown" {
			p.totals.Failed++
		}
		if state.State == stateRetryWait {
			p.outcomes.Record("recognition", "retry_wait")
		} else {
			p.outcomes.Record("recognition", "failed")
		}
	case stateCanceled:
		p.outcomes.Record("recognition", "canceled")
	}
	state.finishCacheLookup()
	return state.snapshot()
}

func (p *bilijump) taskKey(source, cookie string, v biliwire.Video) string {
	// Include the prompt/provider/model and credential context. Negative
	// results from anonymous viewing must not suppress a newly logged-in job.
	id := v.BVID
	if v.Aid == 0 {
		v.Aid = aidForBVID(v.BVID)
	}
	if v.Aid != 0 {
		id = strconv.FormatUint(v.Aid, 10)
	}
	identity := strings.Join([]string{recognitionPrompt, p.conf.APIURL, p.conf.Model, source, cookie, id, strconv.FormatUint(v.CID, 10)}, "\x00")
	hash := sha256.Sum256([]byte(p.conf.cloudNamespace() + p.conf.asrNamespace() + identity))
	key := hex.EncodeToString(hash[:])
	return key
}
