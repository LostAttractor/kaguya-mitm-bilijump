// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
)

func TestAdvertisementDurationFailureRequiresValidIntervals(t *testing.T) {
	for name, ads := range map[string][]timeline.Segment{
		"missing":       nil,
		"global bound":  {{Start: 290, End: timeline.MaxVideoSeconds + 1}},
		"mixed defects": {{Start: 290, End: 600}, {Start: -1, End: 20}},
	} {
		t.Run(name, func(t *testing.T) {
			detail, ok := errors.AsType[*failure](validateAdvertisementDuration(ads, 300))
			if !ok || detail.kind != "invalid_response" || detail.duration != nil {
				t.Fatalf("invalid structure gained duration recovery: %+v", detail)
			}
		})
	}
	ads := []timeline.Segment{{Start: 590, End: 600}, {Start: 290, End: 550}}
	for _, duration := range []float64{0, 600, 720, timeline.MaxVideoSeconds} {
		if err := validateAdvertisementDuration(ads, duration); err != nil {
			t.Fatalf("valid or unknown duration %g rejected: %v", duration, err)
		}
	}
	if err := validateAdvertisementDuration([]timeline.Segment{}, 300); err != nil {
		t.Fatal(err)
	}
	detail, ok := errors.AsType[*failure](validateAdvertisementDuration(ads, 300))
	if !ok || detail.kind != "invalid_response" || detail.duration == nil || detail.retryable {
		t.Fatalf("pure duration mismatch lacks recovery evidence: %+v", detail)
	}
	for _, duration := range []float64{0, -1, 120, 300, 500, 599.999, math.NaN(), math.Inf(1), timeline.MaxVideoSeconds + 1} {
		if detail.duration.satisfied(duration) {
			t.Fatalf("insufficient or invalid duration %g satisfied recovery", duration)
		}
	}
	for _, duration := range []float64{90, 119.999, 600, 720, timeline.MaxVideoSeconds} {
		if !detail.duration.satisfied(duration) {
			t.Fatalf("corrected duration %g did not satisfy recovery", duration)
		}
	}
	var absent *durationRequirement
	if absent.satisfied(720) {
		t.Fatal("missing evidence allowed recovery")
	}
}

func durationRecoveryClient(t *testing.T, model func(*http.Request) (*http.Response, error)) *http.Client {
	t.Helper()
	client := fixtureClient(t, model, nil)
	next := client.Transport
	client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() == "aisubtitle.hdslb.com" {
			return jsonResponse(map[string]any{"body": []subtitle{{0, 300, "sponsor promotion"}}}), nil
		}
		return next.RoundTrip(r)
	})
	return client
}

// Execute accepted jobs synchronously so duplicate metadata is tested while the
// replacement is queued, without sleeps or a second worker racing assertions.
func runQueuedDurationTask(t *testing.T, p *bilijump, client *http.Client) *entry {
	t.Helper()
	select {
	case task := <-p.queue:
		p.runTask(t.Context(), client, task)
		await(t, task.entry.done)
		return task.entry
	default:
		t.Fatal("expected an accepted duration recovery task")
		return nil
	}
}

func TestDurationFailureRecoversOnlyAfterSufficientMetadata(t *testing.T) {
	// The advertisement ends beyond the first duration. Without a delivered
	// danmaku response, local recognition targets one six-minute block, so its
	// corrected durations stay within it; the cloud hit is a whole-video result
	// and keeps a longer video.
	for _, test := range []struct {
		stage          string
		corrected, end float64
	}{{"completion", 360, 350}, {"model", 360, 350}, {"cloud", 720, 600}, {"completion", 90, 350}} {
		t.Run(fmt.Sprintf("%s/corrected=%g", test.stage, test.corrected), func(t *testing.T) {
			stage, corrected := test.stage, test.corrected
			ad := fmt.Sprintf(`{"ads":[{"start_time":290,"end_time":%g}]}`, test.end)
			c := testConfig(t)
			if stage == "cloud" {
				c = cloudTestConfig(t)
				c.APIURL, c.APIKey, c.Model = "", "", ""
			}
			p := newTestPlugin(t, c)
			v := biliwire.Video{Aid: 100, CID: 200}
			key := p.taskKey("192.0.2.1", "", v)
			initial := float64(300)
			if stage == "completion" {
				initial = 360
			}
			p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: initial})
			calls := 0
			client := durationRecoveryClient(t, func(*http.Request) (*http.Response, error) {
				calls++
				if stage == "completion" && calls == 1 {
					p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 300})
				}
				return modelResponse(ad), nil
			})
			if stage == "cloud" {
				client.Transport = cacheTransport(t, func(_ *http.Request, q cacheQuery) (*http.Response, error) {
					calls++
					if q.SQL != cloudSelectSQL {
						t.Error("cloud result was uploaded")
					}
					return d1Response(map[string]any{"data": ad}), nil
				}, client.Transport)
			}
			failed := p.enqueue("192.0.2.1", "", v)
			runQueuedDurationTask(t, p, client)
			if failed.State != stateFailed || failed.Reason != "invalid_response" || failed.durationFailure == nil || calls != 1 {
				t.Fatalf("missing terminal duration evidence: %+v calls=%d", failed.snapshot(), calls)
			}
			finishedAt, done := failed.FinishedAt, failed.done
			for _, duration := range []float64{300, 300, 340, 340} {
				p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: duration})
				if state := p.enqueue("192.0.2.1", "", v); state != failed || len(p.queue) != 0 {
					t.Fatalf("duration %g retried without satisfying evidence", duration)
				}
			}
			p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: corrected})
			recovered := p.entries[key]
			if recovered == failed || recovered == nil {
				t.Fatal("corrected metadata did not replace the failed entry")
			}
			for range 3 {
				p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: corrected})
				if p.enqueue("192.0.2.1", "", v) != recovered {
					t.Fatal("repeated metadata replaced the recovery entry")
				}
			}
			if shortVideo(corrected) {
				if recovered.State != stateSkipped || calls != 1 || len(p.queue) != 0 || p.totals.Skipped != 1 {
					t.Fatalf("short correction reran recognition: %+v calls=%d", recovered.snapshot(), calls)
				}
			} else {
				if len(p.queue) != 1 || runQueuedDurationTask(t, p, client) != recovered {
					t.Fatal("duration correction did not queue exactly one recovery")
				}
				if recovered.State != stateSuccess || recovered.Ads != 1 || calls != 2 || p.totals.Succeeded != 1 || p.totals.Retries != 1 {
					t.Fatalf("duration recovery did not complete once: %+v calls=%d", recovered.snapshot(), calls)
				}
			}
			p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: corrected})
			if failed.State != stateFailed || failed.FinishedAt != finishedAt || failed.done != done || p.totals.Failed != 1 || recovered.Attempt != 2 || recovered.durationFailure != nil || len(p.queue) != 0 {
				t.Fatal("duration recovery recompleted old entry or retained failure evidence")
			}
		})
	}
}

func TestDurationRecoveryAdmissionCanRetryAfterQueueFull(t *testing.T) {
	c := testConfig(t)
	c.QueueSize = 1
	p := newTestPlugin(t, c)
	v := biliwire.Video{Aid: 100, CID: 200}
	p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 300})
	client := durationRecoveryClient(t, func(*http.Request) (*http.Response, error) {
		return modelResponse(`{"ads":[{"start_time":290,"end_time":350}]}`), nil
	})
	failed := p.enqueue("192.0.2.1", "", v)
	runQueuedDurationTask(t, p, client)
	if other := p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 201}); other == nil || len(p.queue) != 1 {
		t.Fatal("fixture did not fill the queue")
	}
	p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 360})
	if p.entries[p.taskKey("192.0.2.1", "", v)] != failed || !failed.canRecoverDuration() {
		t.Fatal("failed admission discarded the recoverable outcome")
	}
	runQueuedDurationTask(t, p, client)
	recovered := p.enqueue("192.0.2.1", "", v)
	if recovered == nil || recovered == failed {
		t.Fatal("next matching request could not admit recovery")
	}
	runQueuedDurationTask(t, p, client)
	if recovered.State != stateSuccess || recovered.Attempt != 2 || len(p.queue) != 0 {
		t.Fatalf("recovery after a full queue did not complete: %+v", recovered.snapshot())
	}
}

func TestDurationCorrectionBeforeFailurePublication(t *testing.T) {
	for _, corrected := range []float64{360, 90} {
		t.Run(fmt.Sprintf("corrected=%g", corrected), func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			v := biliwire.Video{Aid: 100, CID: 200}
			p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 300})
			calls := 0
			client := durationRecoveryClient(t, func(*http.Request) (*http.Response, error) {
				calls++
				p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: corrected})
				return modelResponse(`{"ads":[{"start_time":290,"end_time":350}]}`), nil
			})
			failed := p.enqueue("192.0.2.1", "", v)
			runQueuedDurationTask(t, p, client)
			recovered := p.entries[p.taskKey("192.0.2.1", "", v)]
			if recovered == failed || recovered == nil {
				t.Fatal("metadata arriving during the model request stranded the duration failure")
			}
			if shortVideo(corrected) {
				if recovered.State != stateSkipped || calls != 1 || len(p.queue) != 0 {
					t.Fatal("early short correction did not skip recognition")
				}
			} else {
				runQueuedDurationTask(t, p, client)
				if recovered.State != stateSuccess || calls != 2 || len(p.queue) != 0 {
					t.Fatalf("early duration correction did not recover exactly once: %+v calls=%d", recovered.snapshot(), calls)
				}
			}
		})
	}
}

func TestDurationRecoveryUsesCurrentDurationWithCachedTranscript(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	v := biliwire.Video{Aid: 100, CID: 200}
	p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 300})
	var durations []float64
	client := durationRecoveryClient(t, func(r *http.Request) (*http.Response, error) {
		body, err := r.GetBody()
		if err != nil {
			t.Fatal(err)
		}
		defer body.Close()
		raw, err := io.ReadAll(body)
		if err != nil {
			t.Fatal(err)
		}
		input, ok := decodeModelInput(raw)
		if !ok {
			t.Fatalf("invalid model request: %s", raw)
		}
		durations = append(durations, input.Duration)
		if len(durations) == 1 {
			p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 300.5})
		}
		return modelResponse(`{"ads":[{"start_time":290,"end_time":300.25}]}`), nil
	})
	p.enqueue("192.0.2.1", "", v)
	failed := runQueuedDurationTask(t, p, client)
	if failed.State != stateFailed || !failed.canRecoverDuration() || len(p.queue) != 1 {
		t.Fatal("fixture did not queue recovery after the first duration correction")
	}
	recovered := runQueuedDurationTask(t, p, client)
	if recovered.State != stateSuccess || !recovered.TranscriptCached || len(durations) != 2 || durations[0] != 300 || durations[1] != 300.5 || len(p.queue) != 0 {
		t.Fatalf("cached duration restarted recovery: durations=%v state=%+v queued=%d", durations, recovered.snapshot(), len(p.queue))
	}
}

func TestDurationCorrectionDoesNotRecoverUnrelatedFailures(t *testing.T) {
	for _, kind := range []string{"json", "structure", "global bound", "incomplete", "auth", "rate limit", "network"} {
		t.Run(kind, func(t *testing.T) {
			c := cloudTestConfig(t)
			p := newTestPlugin(t, c)
			v := biliwire.Video{Aid: 100, CID: 200}
			p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 300})
			calls := 0
			client := durationRecoveryClient(t, func(*http.Request) (*http.Response, error) {
				calls++
				switch kind {
				case "structure":
					return modelResponse(`{"ads":[{"start_time":290,"end_time":600},{"start_time":-1,"end_time":20}]}`), nil
				case "global bound":
					return modelResponse(`{"ads":[{"start_time":290,"end_time":86401}]}`), nil
				case "incomplete":
					return jsonResponse(map[string]any{"choices": []any{}}), nil
				case "auth", "rate limit":
					response := jsonResponse(map[string]any{"error": "private upstream detail"})
					response.StatusCode = http.StatusUnauthorized
					if kind == "rate limit" {
						response.StatusCode = http.StatusTooManyRequests
					}
					return response, nil
				case "network":
					return nil, errors.New("fixture connection failure")
				default:
					return modelResponse("private upstream detail"), nil
				}
			})
			client.Transport = cacheTransport(t, func(*http.Request, cacheQuery) (*http.Response, error) {
				return d1Response(map[string]any{"data": `{"ads":[{"start_time":290,"end_time":600}]}`}), nil
			}, client.Transport)
			failed := p.enqueue("192.0.2.1", "", v)
			runQueuedDurationTask(t, p, client)
			if failed.durationFailure != nil || failed.State != stateFailed && failed.State != stateRetryWait || calls != 1 || strings.Contains(failed.Error, "private upstream detail") {
				t.Fatalf("unrelated failure gained recovery evidence or leaked response: %+v", failed.snapshot())
			}
			retryAt, expires := failed.RetryAt, failed.expires
			for _, duration := range []float64{720, 720, 90} {
				p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: duration})
				if p.enqueue("192.0.2.1", "", v) != failed || len(p.queue) != 0 || failed.RetryAt != retryAt || failed.expires != expires || calls != 1 {
					t.Fatal("duration correction bypassed an unrelated failure or retry deadline")
				}
			}
		})
	}
}

func TestDurationRecoveryStillHonorsAPICooldown(t *testing.T) {
	for _, subtitleKnown := range []bool{false, true} {
		t.Run(fmt.Sprintf("subtitle-known=%v", subtitleKnown), func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			v := biliwire.Video{Aid: 100, CID: 200}
			p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 300})
			calls := 0
			client := durationRecoveryClient(t, func(*http.Request) (*http.Response, error) {
				calls++
				return modelResponse(`{"ads":[{"start_time":290,"end_time":350}]}`), nil
			})
			failed := p.enqueue("192.0.2.1", "", v)
			runQueuedDurationTask(t, p, client)
			if !subtitleKnown {
				failed.subtitleURL = ""
			}
			p.api.CooldownUntil = time.Now().Add(time.Hour)
			p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 360})
			recovered := runQueuedDurationTask(t, p, client)
			if subtitleKnown {
				// Metadata cooldown never gates a known CDN URL or the model.
				if recovered.State != stateSuccess || calls != 2 {
					t.Fatalf("known inputs were blocked by metadata cooldown: %+v", recovered.snapshot())
				}
				return
			}
			if recovered.Reason != "bilibili_cooldown" || recovered.State != stateRetryWait || recovered.durationFailure != nil || calls != 1 {
				t.Fatalf("duration recovery bypassed API cooldown: %+v calls=%d", recovered.snapshot(), calls)
			}
			p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 900})
			if p.enqueue("192.0.2.1", "", v) != recovered || len(p.queue) != 0 {
				t.Fatal("further metadata bypassed API cooldown failure")
			}
		})
	}
}
