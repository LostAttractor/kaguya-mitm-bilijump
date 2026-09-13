// SPDX-License-Identifier: AGPL-3.0-only
package bilijump

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	log "github.com/sirupsen/logrus"
)

type biliAPIStatus struct {
	Requests       uint64    `json:"requests"`
	Rejected       uint64    `json:"rejected"`
	Suppressed     uint64    `json:"suppressed"`
	MetadataReused uint64    `json:"metadata_reused"`
	CooldownUntil  time.Time `json:"cooldown_until,omitzero"`
	LastRejection  string    `json:"last_rejection,omitempty"`
}

type biliAPIResponse interface {
	apiCode() *int
	apiVoucher() string
}

func verificationFailure(stage string) *failure {
	return &failure{kind: "verification_required", retryable: true, message: stage + ": Bilibili requested verification (v_voucher)"}
}

// Only background metadata lookups pass through this gate. Cloud, subtitles,
// models and the App's own traffic retain their original routing/concurrency.
// Serialize API lookups so a 412 cannot be followed by a burst from all workers.
func (p *bilijump) fetchBiliJSON(ctx context.Context, client *http.Client, stage, endpoint, cookie string, out biliAPIResponse) error {
	select {
	case p.apiGate <- struct{}{}:
		defer func() { <-p.apiGate }()
	case <-ctx.Done():
		return requestFailure(stage, ctx.Err(), cookie)
	}
	if ctx.Err() != nil {
		return requestFailure(stage, ctx.Err(), cookie)
	}
	p.mu.Lock()
	if time.Now().Before(p.api.CooldownUntil) {
		p.api.Suppressed++
		until, cause := p.api.CooldownUntil, p.api.LastRejection
		p.mu.Unlock()
		return &failure{kind: "bilibili_cooldown", retryable: true, retryAt: until, message: stage + ": additional Bilibili API requests paused after " + cause}
	}
	p.api.Requests++
	p.mu.Unlock()
	err := fetchJSON(ctx, client, "GET", endpoint, cookie, "", nil, out)
	rejected := false
	if status, ok := errors.AsType[httpStatusError](err); ok && (status == 412 || status == 429) {
		rejected = true
	}
	if err == nil && out.apiCode() != nil && *out.apiCode() != 0 {
		code := *out.apiCode()
		err = biliFailure(stage, code, cookie)
		rejected = code == -412 || code == -352 || code == -509
	}
	if err == nil && out.apiVoucher() != "" {
		err, rejected = verificationFailure(stage), true
	}
	if err == nil {
		return nil
	}
	result := requestFailure(stage, err, cookie)
	if rejected {
		cause := err.Error()
		if out.apiCode() != nil && *out.apiCode() != 0 {
			cause = fmt.Sprintf("Bilibili API code %d", *out.apiCode())
		}
		p.mu.Lock()
		p.api.Rejected++
		p.api.LastRejection = cause
		p.api.CooldownUntil = time.Now().Add(p.conf.RetryAfter)
		until := p.api.CooldownUntil
		p.mu.Unlock()
		if detail, ok := errors.AsType[*failure](result); ok {
			detail.retryAt = until
		}
		if p.log != nil {
			p.log.WithFields(log.Fields{"error": cause, "retry_at": until.Format(time.RFC3339)}).Warn("Bilibili API rejected the request; pausing additional API requests for this instance")
		}
	}
	return result
}

func renderBiliAPI(s biliAPIStatus) string {
	line := fmt.Sprintf("Bilibili API: requests=%d playback_metadata_reused=%d rejected=%d suppressed=%d", s.Requests, s.MetadataReused, s.Rejected, s.Suppressed)
	if time.Now().Before(s.CooldownUntil) {
		line += fmt.Sprintf("; cooldown until %s (%s)", s.CooldownUntil.Format(time.RFC3339), safeTitle(s.LastRejection))
	}
	return line
}
