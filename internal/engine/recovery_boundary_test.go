// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

func TestBusyRecognitionRetainsExpiredRefresh(t *testing.T) {
	for _, failed := range []bool{false, true} {
		for _, seek := range []bool{false, true} {
			t.Run(fmt.Sprintf("failed=%t/seek=%t", failed, seek), func(t *testing.T) {
				p := newTestPlugin(t, testConfig(t))
				v := biliwire.Video{Aid: 100, CID: 200}
				key := p.taskKey("client", "", v)
				p.recordMetadata("client", "", v, observedMetadata{Duration: 1800})
				state := &entry{State: stateRunning, Duration: 1800, RecognitionWindow: recognitionWindow(360000, 1800), demand: timeline.Window{End: 720000}, blocks: []recognitionResult{{window: recognitionWindow(0, 1800), expires: time.Now().Add(-time.Second), complete: !failed, failed: failed}}}
				p.entries[key] = state
				if p.enqueueKey(key, "", v, 0) != state || len(p.queue) != 0 {
					t.Fatal("busy request replaced the running task")
				}
				want := uint64(0)
				if seek {
					want = 1080000
					p.enqueueKey(key, "", v, want)
				}
				p.finishTaskLocked(state, []timeline.Segment{}, nil, false)
				next := p.enqueueKey(key, "", v, noRecognitionPosition)
				if next == state || len(p.queue) != 1 || next.position != want {
					t.Fatalf("lost latest refresh: queued=%d position=%d want=%d", len(p.queue), next.position, want)
				}
				next.RecognitionWindow = recognitionWindow(want, next.Duration)
				p.finishTaskLocked(next, []timeline.Segment{}, nil, false)
				<-p.queue
				p.enqueueKey(key, "", v, noRecognitionPosition)
				if len(p.queue) != 0 {
					t.Fatal("consumed refresh restarted automatically")
				}
			})
		}
	}
}

func TestBlockDurationRecoverySurvivesNextCompletion(t *testing.T) {
	for _, recoverWhileBusy := range []bool{false, true} {
		t.Run(fmt.Sprintf("busy=%t", recoverWhileBusy), func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			v := biliwire.Video{Aid: 100, CID: 200}
			key := p.taskKey("client", "", v)
			state := &entry{State: stateRunning, Duration: 600, RecognitionWindow: recognitionWindow(0, 600), demand: timeline.Window{End: 720000}}
			p.entries[key] = state
			p.finishTaskLocked(state, nil, validateAdvertisementDuration([]timeline.Segment{{Start: 300, End: 700}}, 600), false)
			state.State, state.RecognitionWindow = stateRunning, recognitionWindow(360000, 600)
			if recoverWhileBusy {
				p.recordMetadata("client", "", v, observedMetadata{Duration: 900})
			}
			p.finishTaskLocked(state, []timeline.Segment{}, nil, false)
			p.recordMetadata("client", "", v, observedMetadata{Duration: 900})
			if len(p.queue) != 1 || p.entries[key].position != 0 {
				t.Fatalf("block A recovery lost after B: queued=%d state=%+v", len(p.queue), p.entries[key].snapshot())
			}
		})
	}
}

func TestSubtitleURLAtFinalPreparationFailureRecovers(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	v := biliwire.Video{Aid: 100, CID: 200, SubtitleURL: "https://aisubtitle.hdslb.com/1.json"}
	key := p.taskKey("client", "", v)
	p.recordMetadata("client", "", v, observedMetadata{Duration: 720})
	p.enqueue("client", "", v)
	attempts, models := 0, 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() == "aisubtitle.hdslb.com" {
			attempts++
			if attempts <= 2 {
				fresh := v
				fresh.SubtitleURL = fmt.Sprintf("https://aisubtitle.hdslb.com/%d.json", attempts+1)
				p.observeVideo("client", "", fresh)
				response := jsonResponse(map[string]any{})
				response.StatusCode = http.StatusForbidden
				return response, nil
			}
			if r.URL.Path != "/3.json" {
				t.Fatalf("recovery replayed old URL: %s", r.URL.Path)
			}
			return jsonResponse(map[string]any{"body": []subtitle{{0, 720, "synthetic transcript"}}}), nil
		}
		models++
		return modelResponse(`{"ads":[]}`), nil
	})}
	p.runTask(t.Context(), client, <-p.queue)
	if len(p.queue) != 1 {
		t.Fatalf("late URL was consumed without recovery: attempts=%d state=%+v", attempts, p.entries[key].snapshot())
	}
	p.runTask(t.Context(), client, <-p.queue)
	if attempts != 3 || models != 1 || len(p.queue) != 0 || p.entries[key].State != stateSuccess {
		t.Fatalf("unexpected recovery: subtitles=%d models=%d queued=%d state=%s", attempts, models, len(p.queue), p.entries[key].State)
	}
}

func TestLateShortPolicyStopsNextPaidStage(t *testing.T) {
	media := fixtureM4A(t, 720)
	for _, stage := range []string{"audio_download", "asr", "context"} {
		t.Run(stage, func(t *testing.T) {
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			p.budget = membuffer.NewBudget(64 << 20)
			state := &entry{AID: 100, Duration: 720, State: stateRunning}
			task := &job{key: "policy", video: biliwire.Video{Aid: 100, CID: 200}, entry: state}
			input := transcriptInput{AID: 100, Duration: 720, TranscriptSource: "openai"}
			if stage == "context" {
				input.Parts = []transcriptPart{{Window: timeline.Segment{End: 362}, Subtitles: []subtitle{{0, 1, "synthetic context"}}}}
			}
			models, uploads, audioRequests := 0, 0, 0
			makeShort := func() {
				p.mu.Lock()
				state.Duration = 90
				p.mu.Unlock()
			}
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Path == "/x/player/wbi/playurl":
					return rawASRResponse(`{"code":0,"data":{"aid":100,"cid":200,"dash":{"audio":[{"id":30216,"base_url":"https://audio.bilivideo.com/fixture"}]}}}`), nil
				case r.URL.Hostname() == "audio.bilivideo.com":
					audioRequests++
					if stage == "audio_download" {
						makeShort()
					}
					return serveAudioRange(r, media), nil
				case r.URL.Hostname() == "asr.test":
					uploads++
					inspectTranscriptionRequest(t, r, p.conf)
					makeShort()
					return rawASRResponse(`{"text":"synthetic","segments":[{"start":0,"end":1,"text":"synthetic"}]}`), nil
				default:
					models++
					makeShort()
					return modelResponse(`{"ads":[],"need_context":"after"}`), nil
				}
			})}
			ads, err := p.identifyAds(t.Context(), client, task, input)
			wantModels, wantUploads := 0, 0
			if stage == "context" {
				wantModels = 1
			}
			if stage == "asr" {
				wantUploads = 1
			}
			if !errors.Is(err, errRecognitionPolicyStopped) || ads != nil || models != wantModels || uploads != wantUploads || stage == "context" && audioRequests != 0 {
				t.Fatalf("policy leaked a paid stage: ads=%v err=%v models=%d uploads=%d audio=%d", ads, err, models, uploads, audioRequests)
			}
			p.finishTaskLocked(state, ads, err, false)
			if state.State != stateSkipped || len(state.blocks) != 0 || p.totals.Succeeded != 0 || p.budget.Status().Used != 0 {
				t.Fatalf("stopped recognition published success or leaked memory: %+v", state.snapshot())
			}
		})
	}
}

func TestPolicyStopHandoffIsBounded(t *testing.T) {
	for _, beforePublication := range []bool{false, true} {
		t.Run(fmt.Sprintf("before=%t", beforePublication), func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			v := biliwire.Video{Aid: 100, CID: 200}
			key := p.taskKey("client", "", v)
			state := &entry{State: stateRunning, Duration: 90, demand: recognitionWindow(0, 720), RecognitionWindow: recognitionWindow(0, 720)}
			p.entries[key] = state
			if beforePublication {
				state.Duration = 720
			}
			p.finishTaskLocked(state, nil, errRecognitionPolicyStopped, false)
			if state.State == stateSuccess || state.State == statePartial || beforePublication && state.State == stateSkipped {
				t.Fatal("stopped preparation became a recognition result")
			}
			p.recordMetadata("client", "", v, observedMetadata{Duration: 720})
			if len(p.queue) != 1 {
				t.Fatal("unfinished demand was not handed off")
			}
			next := (<-p.queue).entry
			p.finishTaskLocked(next, nil, errRecognitionPolicyStopped, false)
			p.recordMetadata("client", "", v, observedMetadata{Duration: 90})
			p.recordMetadata("client", "", v, observedMetadata{Duration: 720})
			p.enqueueKey(key, "", v, noRecognitionPosition)
			if len(p.queue) != 0 || next.canRecoverPolicy() {
				t.Fatal("metadata flapping replenished automatic handoff")
			}
			p.enqueueKey(key, "", v, 0)
			if len(p.queue) != 1 {
				t.Fatal("renewed external demand could not recover stopped work")
			}
		})
	}
}

func TestSubtitleRecoveryHandoffIsBounded(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	v := biliwire.Video{Aid: 100, CID: 200, SubtitleURL: "https://aisubtitle.hdslb.com/1.json"}
	key := p.taskKey("client", "", v)
	p.recordMetadata("client", "", v, observedMetadata{Duration: 720})
	p.enqueueKey(key, "", v, 0)
	attempts := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		attempts++
		fresh := v
		fresh.SubtitleURL = fmt.Sprintf("https://aisubtitle.hdslb.com/%d.json", attempts+1)
		p.observeVideo("client", "", fresh)
		return &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header), Body: http.NoBody}, nil
	})}
	for range 2 {
		if len(p.queue) != 1 {
			t.Fatal("expected the initial task and one recovery handoff")
		}
		p.runTask(t.Context(), client, <-p.queue)
	}
	if attempts != 4 || len(p.queue) != 0 {
		t.Fatalf("URL churn extended background work: attempts=%d queued=%d", attempts, len(p.queue))
	}
	v.SubtitleURL = ""
	p.enqueueKey(key, "", v, 0)
	if len(p.queue) != 1 {
		t.Fatal("new external demand could not use the pending URL")
	}
}

func TestSubtitleHandoffSurvivesFullQueue(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	v := biliwire.Video{Aid: 100, CID: 200, SubtitleURL: "https://aisubtitle.hdslb.com/new.json"}
	key := p.taskKey("client", "", v)
	state := &entry{State: stateFailed, Stage: "subtitle_download", Duration: 720, expires: time.Now().Add(time.Hour), subtitleURL: v.SubtitleURL, subtitleAttempted: "https://aisubtitle.hdslb.com/old.json", demand: recognitionWindow(0, 720)}
	p.entries[key] = state
	for len(p.queue) < cap(p.queue) {
		p.queue <- job{}
	}
	p.observeVideo("client", "", v)
	if p.entries[key] != state || !state.canRecoverSubtitle() {
		t.Fatal("failed admission consumed pending subtitle recovery")
	}
	for len(p.queue) > 0 {
		<-p.queue
	}
	p.observeVideo("client", "", v)
	if len(p.queue) != 1 || p.entries[key] == state || !p.entries[key].subtitleHandoffUsed {
		t.Fatal("repeated observation did not admit the pending URL once")
	}
}
