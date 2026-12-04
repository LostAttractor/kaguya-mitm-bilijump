// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

func TestParseRecognitionResponse(t *testing.T) {
	for _, content := range []string{
		`not json`, `{}`, `{"ads":null}`, `{"ads":[{}]}`,
		`{"ads":[{"start_time":-1,"end_time":20}]}`,
		`{"ads":[{"start_time":20,"end_time":10}]}`,
		`{"ads":[{"end_time":20}]}`, `{"ads":[{"start_time":null,"end_time":20}]}`,
		`{"ads":[{"start_time":"NaN","end_time":20}]}`, `{"ads":[{"start_time":10,"end_time":"Inf"}]}`,
		fmt.Sprintf(`{"ads":[{"start_time":10,"end_time":%d}]}`, timeline.MaxVideoSeconds+1),
		`{"ads":[]} trailing text`, `{"ads":[],"need_context":true}`,
	} {
		if _, _, err := parseRecognitionResponse(content); err == nil {
			t.Errorf("accepted invalid result %s", content)
		}
	}
	ads, needContext, err := parseRecognitionResponse("```json\n" + `{"ads":[{"start_time":"15","end_time":"25","product_name":"耳机","ad_content":"介绍降噪"},{"start_time":10,"end_time":20,"product_name":" 耳机 ","ad_content":"耳机推广"}],"msg":"识别到广告"}` + "\n```")
	if err != nil || needContext != nil || !slices.Equal(ads, []timeline.Segment{{Start: 10, End: 25, ProductName: "耳机", Summary: "耳机推广；介绍降噪"}}) {
		t.Fatalf("interval normalization failed: %v %v %v", ads, needContext, err)
	}
	for _, tc := range []struct {
		field string
		want  *string
	}{
		{"", nil}, {`,"need_context":null`, nil},
		{`,"need_context":"before"`, new("before")}, {`,"need_context":"after"`, new("after")},
		{`,"need_context":""`, new("")},
	} {
		ads, needContext, err := parseRecognitionResponse(`{"ads":[]` + tc.field + `}`)
		if err != nil || ads == nil || len(ads) != 0 || !reflect.DeepEqual(needContext, tc.want) {
			t.Errorf("context field %s changed: ads=%v need=%v err=%v", tc.field, ads, needContext, err)
		}
	}
}

func fullModelInput(duration float64, lines []subtitle) transcriptInput {
	return transcriptInput{Duration: duration, TranscriptSource: "bilibili", Parts: []transcriptPart{{Window: timeline.Segment{End: duration}, Subtitles: lines}}}
}

func TestModelUsesFullSubtitleTarget(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	full := []subtitle{{0, 20, "正常教学"}, {300, 420, "耳机赞助推广"}, {900, 1000, "课程赞助推广"}, {1780, 1800, "教学总结"}}
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		input := requestModelInput(t, r)
		if input.Duration != 1800 || input.Title != "合成视频" || input.Source != "bilibili" || !slices.Equal(input.Subtitles, full) || input.Target != (timeline.Segment{End: 1800}) {
			t.Fatalf("full subtitle context or target changed: %+v", input)
		}
		calls++
		return jsonResponse(map[string]any{
			"model": "resolved-model", "usage": map[string]any{"prompt_tokens": 5515, "completion_tokens": 45, "total_tokens": 5560, "prompt_tokens_details": map[string]int{"cached_tokens": 0}},
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": `{"ads":[{"start_time":300,"end_time":420,"ad_content":"推广耳机，介绍降噪功能"},{"start_time":900,"end_time":1000,"ad_content":"推广录音课程"}]}`}}},
		}), nil
	})}
	task := &job{entry: &entry{Duration: 1800, Title: "合成视频", position: 720000}}
	ads, err := p.identifyAds(t.Context(), client, task, fullModelInput(1800, full))
	if err != nil || calls != 1 || len(ads) != 2 || ads[0].Summary == "" || ads[1].End != 1000 {
		t.Fatalf("ads=%+v err=%v calls=%d", ads, err, calls)
	}
	want := &modelUsage{InputTokens: new(int64(5515)), OutputTokens: new(int64(45)), TotalTokens: new(int64(5560)), CachedTokens: new(int64(0))}
	if !reflect.DeepEqual(task.entry.Usage, want) || task.entry.Model != "resolved-model" || task.entry.RequestedModel != "fixture" || task.entry.Source != "model" {
		t.Fatalf("model metadata lost: %+v", task.entry.taskStatus)
	}
}

func TestModelRejectsInvalidTargetResults(t *testing.T) {
	for _, answer := range []string{
		`{"ads":[{"start_time":300,"end_time":1801}]}`,
		`{"ads":[{"start_time":800,"end_time":900}]}`,
		`{"ads":[{"start_time":300,"end_time":360}]}`,
		`{"ads":[{"start_time":720,"end_time":800}]}`,
		`{"ads":[{"start_time":100,"end_time":420}]}`,
		`{"ads":[],"need_context":"elsewhere"}`, `{"ads":[],"need_context":""}`,
	} {
		t.Run(answer, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			calls := 0
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return modelResponse(answer), nil
			})}
			task := &job{entry: &entry{Duration: 1800, position: 360000}}
			input := transcriptInput{Duration: 1800, TranscriptSource: "openai", Parts: []transcriptPart{
				{Window: timeline.Segment{Start: 358, End: 722}, Subtitles: []subtitle{{360, 400, "合成转写"}}},
				{Window: timeline.Segment{End: 200}, Subtitles: []subtitle{{100, 150, "此前转写"}}},
			}}
			ads, err := p.identifyAds(t.Context(), client, task, input)
			if err == nil || ads != nil || calls != 1 {
				t.Fatalf("ads=%+v err=%v calls=%d", ads, err, calls)
			}
		})
	}
}

func TestModelAcceptsCoveredBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		end          float64
	}{
		{"native_subtitle_gap", "bilibili", 900},
		{"asr_subtitle_gap", "openai", 900},
		{"asr_video_end", "openai", 1800},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			calls := 0
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				calls++
				return modelResponse(fmt.Sprintf(`{"ads":[{"start_time":300,"end_time":%g,"ad_content":"合成推广"}]}`, tc.end)), nil
			})}
			task := &job{entry: &entry{Duration: 1800, position: 360000}}
			input := fullModelInput(1800, []subtitle{{300, 320, "推广开始"}, {tc.end - 20, tc.end, "推广结束"}})
			input.TranscriptSource = tc.source
			ads, err := p.identifyAds(t.Context(), client, task, input)
			if err != nil || calls != 1 || !slices.Equal(ads, []timeline.Segment{{Start: 300, End: tc.end, Summary: "合成推广"}}) {
				t.Fatalf("covered advertisement was rejected or clipped: %+v %v calls=%d", ads, err, calls)
			}
		})
	}
}

func TestModelBoundsFullContextAndRequestTime(t *testing.T) {
	t.Run("input_limit", func(t *testing.T) {
		p := newTestPlugin(t, testConfig(t))
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("oversized input called the model")
			return nil, nil
		})}
		task := &job{entry: &entry{Duration: 1800}}
		ads, err := p.identifyAds(t.Context(), client, task, fullModelInput(1800, []subtitle{{0, 1800, strings.Repeat("x", maxTranscript)}}))
		if err == nil || ads != nil {
			t.Fatalf("ads=%+v err=%v", ads, err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			conf := testConfig(t)
			conf.TaskTimeout = time.Second
			p := newTestPlugin(t, conf)
			calls := 0
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				<-r.Context().Done()
				return nil, r.Context().Err()
			})}
			task := &job{entry: &entry{Duration: 1800}}
			start := time.Now()
			ads, err := p.identifyAds(t.Context(), client, task, fullModelInput(1800, []subtitle{{0, 1800, "合成字幕"}}))
			if err == nil || ads != nil || calls != 1 || time.Since(start) != time.Second {
				t.Fatalf("ads=%+v err=%v calls=%d elapsed=%v", ads, err, calls, time.Since(start))
			}
		})
	})
}

func TestModelUsageIsOptionalAndIncludesTruncatedCalls(t *testing.T) {
	for _, tc := range []struct {
		name, finish string
		usage        any
		want         *modelUsage
	}{
		{"missing", "stop", nil, nil},
		{"zero", "stop", map[string]int{"total_tokens": 0}, &modelUsage{TotalTokens: new(int64(0))}},
		{"invalid", "stop", map[string]string{"total_tokens": "not a number"}, nil},
		{"negative", "stop", map[string]int{"total_tokens": -1}, nil},
		{"truncated", "length", map[string]int{"total_tokens": 9000}, &modelUsage{TotalTokens: new(int64(9000))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return jsonResponse(map[string]any{"usage": tc.usage, "choices": []any{map[string]any{"finish_reason": tc.finish, "message": map[string]string{"content": `{"ads":[]}`}}}}), nil
			})}
			task := &job{entry: &entry{Duration: 1800}}
			ads, err := p.identifyAds(t.Context(), client, task, fullModelInput(1800, []subtitle{{0, 1800, "合成字幕"}}))
			if (err != nil) != (tc.finish == "length") || !reflect.DeepEqual(task.entry.Usage, tc.want) || err != nil && ads != nil {
				t.Fatalf("ads=%+v err=%v usage=%+v", ads, err, task.entry.Usage)
			}
		})
	}
}

func TestModelAppendsBoundedAudioContext(t *testing.T) {
	media := fixtureM4A(t, 1800)
	for _, tc := range []struct {
		name       string
		position   uint64
		known      timeline.Segment
		directions [2]string
		added      [2]timeline.Segment
		ad         timeline.Segment
		exhausted  bool
	}{
		{"both_directions", 360000, timeline.Segment{Start: 358, End: 722}, [2]string{"before", "after"}, [2]timeline.Segment{{End: 360}, {Start: 720, End: 1082}}, timeline.Segment{Start: 350, End: 730}, false},
		{"forward_twice", 0, timeline.Segment{End: 362}, [2]string{"after", "after"}, [2]timeline.Segment{{Start: 360, End: 722}, {Start: 720, End: 1082}}, timeline.Segment{Start: 300, End: 900}, false},
		{"backward_twice", 1080000, timeline.Segment{Start: 1078, End: 1442}, [2]string{"before", "before"}, [2]timeline.Segment{{Start: 718, End: 1080}, {Start: 358, End: 720}}, timeline.Segment{Start: 500, End: 1100}, false},
		{"exhausted", 360000, timeline.Segment{Start: 358, End: 722}, [2]string{"after", "after"}, [2]timeline.Segment{{Start: 720, End: 1082}, {Start: 1080, End: 1442}}, timeline.Segment{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			p.budget = membuffer.NewBudget(64 << 20)
			input := transcriptInput{AID: 100, Duration: 1800, TranscriptSource: "openai", Parts: []transcriptPart{{Window: tc.known, Subtitles: []subtitle{{tc.known.Start, tc.known.Start + 1, "已有转写"}}}}}
			task := &job{key: "context", video: biliwire.Video{Aid: 100, CID: 200}, entry: &entry{AID: 100, Duration: 1800, position: tc.position}}
			calls, transcriptions := 0, 0
			var previous []modelMessage
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Path == "/x/player/wbi/playurl":
					return rawASRResponse(`{"code":0,"data":{"aid":100,"cid":200,"dash":{"audio":[{"id":30216,"base_url":"https://audio.bilivideo.com/fixture"}]}}}`), nil
				case r.URL.Hostname() == "audio.bilivideo.com":
					return serveAudioRange(r, media), nil
				case r.URL.Hostname() == "asr.test":
					if transcriptions >= len(tc.added) {
						t.Fatal("context expansion exceeded its block budget")
					}
					window := tc.added[transcriptions]
					wav := inspectTranscriptionRequest(t, r, p.conf)
					if float64(len(wav)-44)/32000 != window.End-window.Start {
						t.Fatalf("ASR received the wrong context duration: %d bytes for %+v", len(wav), window)
					}
					transcriptions++
					return rawASRResponse(`{"text":"补充上下文","segments":[{"start":0,"end":1,"text":"补充上下文"}]}`), nil
				}
				defer r.Body.Close()
				var request struct {
					Messages []modelMessage `json:"messages"`
				}
				if err := json.UnmarshalRead(r.Body, &request); err != nil {
					t.Fatal(err)
				}
				if calls > 0 && !reflect.DeepEqual(previous[:len(previous)-1], request.Messages[:len(previous)-1]) {
					t.Fatal("new context changed the previously supplied prefix")
				}
				if len(request.Messages) != 4+calls {
					t.Fatalf("expected append-only context, messages=%d calls=%d", len(request.Messages), calls)
				}
				previous = request.Messages
				current := requestModelInput(t, r)
				if current.Target != (timeline.Segment{Start: float64(tc.position) / 1000, End: float64(tc.position)/1000 + 360}) {
					t.Fatal("context expansion changed the recognition target")
				}
				for i, part := range current.Parts[1:] {
					if part.Window != tc.added[i] {
						t.Fatalf("context was not appended in acquisition order: %+v", current.Parts)
					}
				}
				answer := `{"ads":[],"need_context":"before"}`
				if calls < 2 {
					direction := tc.directions[calls]
					if _, ok := current.Options[direction]; !ok {
						t.Fatalf("missing adjacent block option: %+v", current.Options)
					}
					answer = fmt.Sprintf(`{"ads":[],"need_context":%q}`, direction)
				} else {
					if len(current.Options) != 0 {
						t.Fatal("exhausted task still offers context expansion")
					}
					if !tc.exhausted {
						answer = fmt.Sprintf(`{"ads":[{"start_time":%g,"end_time":%g}]}`, tc.ad.Start, tc.ad.End)
					}
				}
				calls++
				return jsonResponse(map[string]any{"usage": map[string]int{"total_tokens": 10}, "choices": []any{map[string]any{"message": map[string]string{"content": answer}}}}), nil
			})}
			ads, err := p.identifyAds(t.Context(), client, task, input)
			if calls != 3 || transcriptions != 2 || !reflect.DeepEqual(task.entry.Usage, &modelUsage{TotalTokens: new(int64(30))}) {
				t.Fatalf("unbounded requests or incorrect usage: model=%d asr=%d usage=%+v err=%v", calls, transcriptions, task.entry.Usage, err)
			}
			if tc.exhausted {
				failure, ok := errors.AsType[*failure](err)
				if !ok || failure.kind != "context_budget_exhausted" || failure.retryable || ads != nil {
					t.Fatalf("exhaustion was published as completion: ads=%+v err=%v", ads, err)
				}
			} else if err != nil || len(ads) != 1 || ads[0] != tc.ad {
				t.Fatalf("boundary was not completed: %+v %v", ads, err)
			}
			if p.budget.Status().Used != 0 {
				t.Fatal("context request retained body memory")
			}
		})
	}
}

func TestAudioContextOptionsStayNearTarget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		duration float64
		target   timeline.Segment
		known    []timeline.Segment
		want     map[string]timeline.Segment
	}{
		{"video_start", 1800, timeline.Segment{End: 360}, []timeline.Segment{{End: 362}}, map[string]timeline.Segment{"after": {Start: 360, End: 720}}},
		{"video_end", 1250, timeline.Segment{Start: 1080, End: 1250}, []timeline.Segment{{Start: 1078, End: 1250}}, map[string]timeline.Segment{"before": {Start: 720, End: 1080}}},
		{"short_last_block", 1250, timeline.Segment{Start: 720, End: 1080}, []timeline.Segment{{Start: 718, End: 1082}}, map[string]timeline.Segment{"before": {Start: 360, End: 720}, "after": {Start: 1080, End: 1250}}},
		{"cached_neighbor", 1800, timeline.Segment{End: 360}, []timeline.Segment{{End: 720}}, map[string]timeline.Segment{"after": {Start: 720, End: 1080}}},
		{"unknown_gap", 1800, timeline.Segment{End: 360}, []timeline.Segment{{End: 362}, {Start: 720, End: 1082}}, map[string]timeline.Segment{"after": {Start: 360, End: 720}}},
		{"fixed_radius", 1800, timeline.Segment{End: 360}, []timeline.Segment{{End: 1082}}, map[string]timeline.Segment{}},
		{"cached_history", 1800, timeline.Segment{Start: 720, End: 1080}, []timeline.Segment{{End: 1082}}, map[string]timeline.Segment{"after": {Start: 1080, End: 1440}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := transcriptInput{Duration: tc.duration}
			for _, window := range tc.known {
				input.Parts = append(input.Parts, transcriptPart{Window: window})
			}
			if got := audioContextOptions(input, tc.target); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("context options=%+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestModelUsageDoesNotInventMissingRoundCounts(t *testing.T) {
	for _, missingFirst := range []bool{false, true} {
		p := newTestPlugin(t, testConfig(t))
		task := &job{entry: &entry{}}
		calls := 0
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			var usage any
			if (calls == 0) != missingFirst {
				usage = map[string]int{"total_tokens": 10}
			}
			calls++
			return jsonResponse(map[string]any{"usage": usage, "choices": []any{map[string]any{"message": map[string]string{"content": `{"ads":[]}`}}}}), nil
		})}
		for round := range 2 {
			if _, err := p.completeModel(t.Context(), client, task, nil, round); err != nil {
				t.Fatal(err)
			}
		}
		if task.entry.Usage != nil {
			t.Fatalf("unknown usage became a complete total: %+v", task.entry.Usage)
		}
	}
}
