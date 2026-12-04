// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
)

func TestCloudDurationValidationKeepsOnlyLocalCues(t *testing.T) {
	for _, known := range []bool{false, true} {
		for _, local := range []bool{false, true} {
			t.Run(fmt.Sprintf("known=%t/local=%t", known, local), func(t *testing.T) {
				c := cloudTestConfig(t)
				c.CloudWriteback = false
				if !local {
					c.APIURL, c.APIKey, c.Model = "", "", ""
				}
				p := newTestPlugin(t, c)
				v := biliwire.Video{Aid: 100, CID: 200}
				if known {
					p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 300})
				}
				var models, lookups atomic.Int32
				client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
					models.Add(1)
					return modelResponse(`{"ads":[{"start_time":10,"end_time":20}]}`), nil
				}, nil)
				next := client.Transport
				client.Transport = cacheTransport(t, func(_ *http.Request, q cacheQuery) (*http.Response, error) {
					if q.SQL != cloudSelectSQL {
						t.Error("read-only result was uploaded")
					}
					return d1Response(map[string]any{"data": `{"ads":[{"start_time":290,"end_time":600}]}`}), nil
				}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch {
					case r.URL.Path == "/x/web-interface/view":
						lookups.Add(1)
						return policyMetadata(300), nil
					case r.URL.Hostname() == "aisubtitle.hdslb.com":
						return jsonResponse(map[string]any{"body": []subtitle{{0, 300, "sponsor promotion"}}}), nil
					default:
						return next.RoundTrip(r)
					}
				}))
				stop := startWorker(t, p, client)
				state := p.enqueue("192.0.2.1", "", v)
				await(t, state.done)
				got := p.Report().(report)
				if got.CloudCache.Hits != 0 || got.CloudCache.ReadFailed != 1 || got.CloudCache.Misses != 0 || got.CloudCache.Pending != 0 {
					t.Fatalf("invalid cloud row counted as usable: %+v", got.CloudCache)
				}
				if known && lookups.Load() != 0 || !known && lookups.Load() != 1 {
					t.Fatalf("wrong metadata lookup count: %d", lookups.Load())
				}
				cues := readCues(t, callMobile(t, p, dmRequest(t.Context(), 200, 1), nil))
				if local {
					if state.State != stateSuccess || state.Source != "model" || models.Load() != 1 || len(cues) != 1 || cues[0].End != 20000 {
						t.Fatalf("invalid cloud row did not fall back locally: %+v cues=%v models=%d", state.snapshot(), cues, models.Load())
					}
				} else if state.State != stateFailed || state.Reason != "invalid_response" || state.Ads != 0 || len(cues) != 0 || models.Load() != 0 || !state.durationFailure.satisfied(720) {
					t.Fatalf("cloud-only invalid row lost duration evidence or became a cue: %+v cues=%v", state.snapshot(), cues)
				}
				stop()
			})
		}
	}
}

func TestModelCompletionRevalidatesLatestDuration(t *testing.T) {
	for _, duration := range []float64{300, 120, 119.999, 90} {
		t.Run(fmt.Sprintf("duration=%g", duration), func(t *testing.T) {
			p := newTestPlugin(t, cloudTestConfig(t))
			v := biliwire.Video{Aid: 100, CID: 200}
			const seen = 360 // The longest video that one block covers completely.
			p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: seen})
			var writes atomic.Int32
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
				// The model saw a six-minute video, but the App corrects it before completion.
				p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: duration})
				return modelResponse(`{"ads":[{"start_time":290,"end_time":350}]}`), nil
			}, nil)
			client.Transport = cacheTransport(t, func(_ *http.Request, q cacheQuery) (*http.Response, error) {
				if q.SQL != cloudSelectSQL {
					writes.Add(1)
				}
				return d1Response(), nil
			}, client.Transport)
			stop := startWorker(t, p, client)
			state := p.enqueue("192.0.2.1", "", v)
			await(t, state.done)
			got := p.Report().(report)
			wantState, wantReason := stateFailed, "invalid_response"
			if shortVideo(duration) {
				wantState, wantReason = stateSkipped, "short_video"
			}
			if state.State != wantState || state.Reason != wantReason || state.Ads != 0 || state.CloudWrite != "" || got.Totals.Succeeded != 0 || got.CloudCache.Pending != 0 {
				t.Fatalf("completion trusted stale duration: %+v want=%s/%s", state.snapshot(), wantState, wantReason)
			}
			if state.durationFailure.satisfied(seen) == shortVideo(duration) {
				t.Fatalf("completion classified duration recovery incorrectly: %+v", state.durationFailure)
			}
			if hasCue(t, callMobile(t, p, dmRequest(t.Context(), 200, 1), nil)) {
				t.Fatal("invalid model result generated a skip cue")
			}
			stop()
			if writes.Load() != 0 {
				t.Fatal("invalid result was uploaded despite final validation")
			}
		})
	}
}

func TestCompletedResultTracksLateDurationWithoutCompletingAgain(t *testing.T) {
	p := newTestPlugin(t, cloudTestConfig(t))
	v := biliwire.Video{Aid: 100, CID: 200}
	p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 720})
	var queries atomic.Int32
	startWorker(t, p, &http.Client{Transport: cacheTransport(t, func(_ *http.Request, q cacheQuery) (*http.Response, error) {
		queries.Add(1)
		if q.SQL != cloudSelectSQL {
			t.Error("cloud result was uploaded again")
		}
		return d1Response(map[string]any{"data": `{"ads":[{"start_time":290,"end_time":600}]}`}), nil
	}, nil)})
	state := p.enqueue("192.0.2.1", "", v)
	await(t, state.done)
	ads := slices.Clone(state.ads)
	finishedAt, attempt, done := state.FinishedAt, state.Attempt, state.done
	before := p.Report().(report).Totals
	for _, duration := range []float64{720, 300, 720} {
		p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: duration})
		_, cues := readRange(t, callRange(t, p, 200, biliwire.DMRequest{Index: 1, PS: 0, PE: 360000, PullMode: 1}, []uint64{0, 360000}))
		got := p.Report().(report)
		status := got.Tasks[0]
		if duration == 300 {
			if len(cues) != 0 || status.SkipMode != skipInvalidResult || status.AdFraction != 0 {
				t.Fatalf("late shorter duration still allowed a cue: %+v cues=%v", status, cues)
			}
			if !strings.Contains(playbackDescription(status.taskStatus), "no skip cues") || status.Danmaku == nil || len(status.Danmaku.Ads) != 0 {
				t.Fatalf("diagnostics still advise invalid delivery: %+v", status)
			}
			p.mu.Lock()
			pending := state.danmaku[0].pendingAds(state.ads, timeline.Window{Start: 0, End: 360000})
			p.mu.Unlock()
			if len(pending) != 0 {
				t.Fatal("invalid result still has pending advertisements")
			}
		} else if status.SkipMode != skipAutomatic || len(cues) != 1 || cues[0].End != 600000 {
			t.Fatalf("valid cross-window target was truncated or blocked: %+v cues=%v", status, cues)
		}
		if !slices.Equal(state.ads, ads) || state.State != stateSuccess || state.FinishedAt != finishedAt || state.Attempt != attempt || state.done != done {
			t.Fatal("late duration mutated or recompleted the immutable result")
		}
		if got.Totals.Started != before.Started || got.Totals.Succeeded != before.Succeeded || got.Totals.Failed != before.Failed || got.Totals.Skipped != before.Skipped || got.Totals.Retries != before.Retries || queries.Load() != 1 {
			t.Fatalf("late duration recounted or reran recognition: %+v", got.Totals)
		}
	}
}

func TestCloudWriteRevalidatesAndReleasesPending(t *testing.T) {
	for _, duration := range []float64{300, 90} {
		t.Run(fmt.Sprintf("duration=%g", duration), func(t *testing.T) {
			p := newTestPlugin(t, cloudTestConfig(t))
			ads := []timeline.Segment{{Start: 290, End: 600}}
			state := &entry{State: stateRunning, Source: "model", Duration: 720}
			p.mu.Lock()
			p.finishTaskLocked(state, ads, nil, false)
			state.Duration = duration
			p.mu.Unlock()
			if state.CloudWrite != "pending" || p.cloud.Pending != 1 {
				t.Fatal("test did not start with a pending successful result")
			}
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Error("late-invalid result reached cloud HTTP transport")
				return d1Response(), nil
			})}
			for range 2 {
				p.storeCloud(t.Context(), client, &job{entry: state}, ads)
			}
			wantWrite := skipInvalidResult
			if shortVideo(duration) {
				wantWrite = skipShortVideo
			}
			if state.State != stateSuccess || state.CloudWrite != wantWrite || state.CloudError != "" || p.cloud.Pending != 0 || p.cloud.WriteFailed != 0 || p.cloud.Written != 0 || p.totals.Succeeded != 1 || p.totals.Failed != 0 {
				t.Fatalf("validation changed completion or HTTP counters: %+v cloud=%+v", state.snapshot(), p.cloud)
			}
		})
	}
}
