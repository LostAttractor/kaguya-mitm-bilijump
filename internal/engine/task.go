// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	"example.com/dae-mitm-bilijump/internal/biliwire"
	"example.com/dae-mitm-bilijump/internal/timeline"
)

type entry struct {
	taskStatus
	done            chan struct{}
	cacheReady      chan struct{}      // Protected by p.mu; nil after lookup or task completion.
	ads             []timeline.Segment // Immutable after completion.
	expires         time.Time
	used            time.Time
	subtitleURL     string
	durationChecked bool // A cached result gets at most one metadata lookup per activation.
	result          *resultRecord
	durationFailure *durationRequirement
	danmaku         *danmakuProgress
}

func (e *entry) finished() bool { return e.State != stateQueued && e.State != stateRunning }

func (e *entry) canRecoverDuration() bool {
	return (e.State == stateFailed || e.State == stateRetryWait) && e.durationFailure != nil && e.durationFailure.satisfied(e.Duration)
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
	key          string // Same video, configuration and credential isolation as entries.
	video        biliwire.Video
	cookie       string
	entry        *entry
	tokens       *int64
	metadata     *observedMetadata
	durationOnly bool // Enrich a completed disk result without rerunning recognition.
}

// Recovery is derived from the terminal outcome and stage, not mirrored flags.
func (e *entry) failedAt(stage string) bool {
	return e.finished() && e.State != stateSuccess && e.State != stateSkipped && e.Stage == stage
}

func (e *entry) needsSubtitle() bool {
	return e.failedAt("subtitle_metadata") || e.failedAt("subtitle_download")
}

// Caller holds p.mu. Completion state and counters change together.
func (p *bilijump) finishTaskLocked(state *entry, ads []timeline.Segment, err error, canceled bool) taskStatus {
	// Metadata can change while recognition is running. Publish only intervals
	// valid for the latest duration; short videos still follow the skip policy.
	if err == nil && !shortVideo(state.Duration) {
		if validationErr := validateAdvertisementDuration(ads, state.Duration); validationErr != nil {
			err, ads = validationErr, nil
		}
	}
	state.durationFailure = nil
	state.ads, state.Ads = ads, len(ads)
	state.FinishedAt = time.Now()
	state.expires = state.FinishedAt.Add(p.conf.CacheTTL)
	switch {
	case err == nil && shortVideo(state.Duration):
		state.State, state.Reason = stateSkipped, "short_video"
		state.ads, state.Ads = []timeline.Segment{}, 0
	case err == nil:
		state.State = stateSuccess
	case canceled:
		state.State = stateCanceled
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
	switch state.State {
	case stateSkipped:
		p.totals.Skipped++
	case stateSuccess:
		p.totals.Succeeded++
		if state.Source == "model" && p.conf.CloudCache && p.conf.CloudWriteback {
			state.CloudWrite = "pending"
			p.cloud.Pending++
		}
	case stateNoSubtitle:
		p.totals.NoSubtitle++
	case stateMissingCookie:
		p.totals.MissingCookie++
	case stateInvalidCookie:
		p.totals.InvalidCookie++
	case stateFailed, stateRetryWait:
		if state.Reason != "bilibili_cooldown" {
			p.totals.Failed++
		}
	}
	state.finishCacheLookup()
	return state.snapshot()
}

func (p *bilijump) taskKey(source, cookie string, v biliwire.Video) string {
	// Include the prompt/provider/model and credential context. Negative
	// results from anonymous viewing must not suppress a newly logged-in job.
	id := v.BVID
	if v.Aid != 0 {
		id = strconv.FormatUint(v.Aid, 10)
	}
	identity := strings.Join([]string{recognitionPrompt, p.conf.APIURL, p.conf.Model, source, cookie, id, strconv.FormatUint(v.CID, 10)}, "\x00")
	hash := sha256.Sum256([]byte(p.conf.cloudNamespace() + p.conf.asrNamespace() + identity))
	key := hex.EncodeToString(hash[:])
	return key
}
