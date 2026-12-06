// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

// windowCounts 统计长视频夹具观察到的外部调用。
type windowCounts struct{ calls, downloads, writes int }

// transcriptLines 生成覆盖整个视频的十秒字幕。
func transcriptLines(duration float64) []subtitle {
	var lines []subtitle
	for at := 0.; at < duration; at += 10 {
		lines = append(lines, subtitle{at, at + 10, "sponsor promotion"})
	}
	return lines
}

// windowClient 提供固定字幕轨道, 云缓存永远未命中; model 收到从 1 开始的调用序号。
func windowClient(t *testing.T, lines []subtitle, model func(*http.Request, int) (*http.Response, error)) (*http.Client, *windowCounts) {
	t.Helper()
	count := new(windowCounts)
	client := fixtureClient(t, func(r *http.Request) (*http.Response, error) {
		count.calls++
		return model(r, count.calls)
	}, nil)
	base := client.Transport
	client.Transport = cacheTransport(t, func(_ *http.Request, query cacheQuery) (*http.Response, error) {
		if query.SQL != cloudSelectSQL {
			count.writes++
		}
		return d1Response(), nil
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() == "aisubtitle.hdslb.com" {
			count.downloads++
			return jsonResponse(map[string]any{"body": lines}), nil
		}
		return base.RoundTrip(r)
	}))
	return client, count
}

// recognitionVideo 准备已知时长的视频; 长视频从中段恢复, 不应先扫描开头。
// 元数据本身不触发付费识别。
func recognitionVideo(t *testing.T, duration float64) (p *bilijump, v biliwire.Video, key string, start uint64) {
	t.Helper()
	conf := cloudTestConfig(t)
	conf.ASRProvider, conf.ASRModel = "openai", "whisper-1"
	conf.CloudTimeout = time.Millisecond // 工作协程未运行, 首个响应只等到云查询超时。
	conf.CacheFile = filepath.Join(t.TempDir(), "results.json")
	p = newTestPlugin(t, conf)
	v = biliwire.Video{Aid: 100, CID: 200}
	key = p.taskKey("192.0.2.1", "", v)
	p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: duration})
	p.observeVideo("192.0.2.1", "", v)
	if len(p.queue) != 0 || p.entries[key].State != stateObserved {
		t.Fatal("metadata started paid recognition")
	}
	if duration > 720 {
		start = 1800000
	}
	return p, v, key, start
}

func TestNativeSubtitlesRecognizeWholeVideoOnce(t *testing.T) {
	for _, duration := range []float64{720, 7200} {
		t.Run(fmt.Sprintf("duration=%g", duration), func(t *testing.T) {
			p, v, key, start := recognitionVideo(t, duration)
			// 即使允许 ASR, 原生字幕仍不应读取音频或依赖 ffmpeg。
			t.Setenv("PATH", "")
			lines := transcriptLines(duration)
			client, count := windowClient(t, lines, func(r *http.Request, _ int) (*http.Response, error) {
				input := requestModelInput(t, r)
				if input.Source != "bilibili" || !slices.Equal(input.Subtitles, lines) || input.Target != (timeline.Segment{End: duration}) {
					t.Errorf("native subtitles did not produce one whole-video request: %+v", input)
				}
				return modelResponse(fmt.Sprintf(`{"ads":[{"start_time":40,"end_time":50,"ad_content":"测试广告"},{"start_time":%g,"end_time":%g}]}`, duration-40, duration-30)), nil
			})
			response := callRange(t, p, v.CID, biliwire.DMRequest{Index: start/360000 + 1, PullMode: 1, PS: start}, []uint64{start, start + 360000})
			response.Body.Close()
			if len(p.queue) != 1 {
				t.Fatal("current demand was not queued once")
			}
			p.runTask(t.Context(), client, <-p.queue)
			state := p.entries[key]
			if count.calls != 1 || count.downloads != 1 || len(p.queue) != 0 || state.State != stateSuccess || state.result == nil || p.results.lookup(key, time.Now()) == nil || count.writes != 1 || p.cloud.Pending != 0 {
				t.Fatalf("native whole-video result was not published once: state=%+v counts=%+v queue=%d", state.snapshot(), count, len(p.queue))
			}
			ads := state.advertisements()
			if len(ads) != 2 || ads[0].Summary != "测试广告" || ads[1].Start != duration-40 {
				t.Fatalf("whole-video answer lost distant advertisements: %+v", ads)
			}
			expires := state.expires
			for _, at := range []uint64{0, start, uint64(duration*1000) - 15000} {
				response := callRange(t, p, v.CID, biliwire.DMRequest{PullMode: 1, PS: at, PE: at + 15000}, nil)
				response.Body.Close()
			}
			if len(p.queue) != 0 || p.entries[key] != state || state.expires != expires || count.calls != 1 {
				t.Fatal("later blocks repeated whole-video recognition or renewed its result")
			}
			if err := p.results.Flush(); err != nil {
				t.Fatal(err)
			}
			fresh := newTestPlugin(t, p.conf)
			fresh.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: duration})
			if restored := fresh.enqueueKey(key, "", v, start); restored.State != stateSuccess || len(fresh.queue) != 0 || !slices.Equal(restored.advertisements(), ads) {
				t.Fatal("whole-video native result did not survive persistent-cache reload")
			}
		})
	}
}

// 调度单测复用已验证 ASR 输入; 真正的切片和取得顺序由 ASR 管线测试覆盖。
func seedASRTranscript(p *bilijump, key string, duration float64, parts ...transcriptPart) {
	if len(parts) == 0 {
		parts = []transcriptPart{{Window: timeline.Segment{End: duration}, Subtitles: transcriptLines(duration)}}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.transcripts.put(key, transcriptInput{AID: 100, BVID: bvidForAid(100), Title: "fixture video", Duration: duration, TranscriptSource: "openai", TranscriptionModel: "whisper-1", Parts: parts}, time.Now(), time.Hour, p.conf.CacheEntries)
}

func TestRecognitionContextCompletesCrossingAdWithoutLookahead(t *testing.T) {
	media := fixtureM4A(t, 1800)
	conf := asrTestConfig(t, "openai")
	conf.CloudCache, conf.CloudWriteback, conf.CloudAPIURL, conf.CloudAPIKey = true, true, "https://cache.test/query", "cloud-secret"
	conf.CacheFile = filepath.Join(t.TempDir(), "results.json")
	p := newTestPlugin(t, conf)
	p.budget = membuffer.NewBudget(64 << 20)
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "", v)
	p.recordMetadata("client", "", v, observedMetadata{Duration: 1800})
	seedASRTranscript(p, key, 1800, transcriptPart{Window: timeline.Segment{End: 362}, Subtitles: []subtitle{{300, 362, "推广尚未结束"}}})
	client, count := windowClient(t, nil, func(r *http.Request, call int) (*http.Response, error) {
		input := requestModelInput(t, r)
		want := timeline.Segment{End: 360}
		if call == 3 {
			want = timeline.Segment{Start: 360, End: 720}
		}
		if call > 3 || input.Target != want {
			t.Fatalf("context expansion changed or authorized a target: %+v, call=%d", input.Target, call)
		}
		if call == 1 {
			return modelResponse(`{"ads":[],"need_context":"after"}`), nil
		}
		if len(input.Parts) != 2 || input.Parts[1].Window != (timeline.Segment{Start: 360, End: 722}) {
			t.Fatalf("next block was not acquired and reused: %+v", input.Parts)
		}
		return modelResponse(`{"ads":[{"start_time":300,"end_time":420}]}`), nil
	})
	base := client.Transport
	transcriptions := 0
	client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/x/player/wbi/playurl":
			return rawASRResponse(`{"code":0,"data":{"aid":100,"cid":200,"dash":{"audio":[{"id":30216,"base_url":"https://audio.bilivideo.com/fixture"}]}}}`), nil
		case r.URL.Hostname() == "audio.bilivideo.com":
			return serveAudioRange(r, media), nil
		case r.URL.Hostname() == "asr.test":
			transcriptions++
			wav := inspectTranscriptionRequest(t, r, p.conf)
			if len(wav) != 44+362*32000 {
				t.Fatalf("unexpected context audio duration: %d bytes", len(wav))
			}
			return rawASRResponse(`{"segments":[{"start":58,"end":60,"text":"推广结束，回到正题"}]}`), nil
		}
		return base.RoundTrip(r)
	})
	state := p.enqueueKey(key, "", v, 0)
	p.runTask(t.Context(), client, <-p.queue)
	if count.calls != 2 || transcriptions != 1 || len(p.queue) != 0 || state.State != statePartial || state.demand != (timeline.Window{End: 360000}) || len(state.blocks) != 1 || !state.blocks[0].complete || state.blocks[0].window != state.demand {
		t.Fatalf("context became a new demand or failed to finish the current target: %+v calls=%d ASR=%d", state.snapshot(), count.calls, transcriptions)
	}
	if ads := state.advertisements(); !slices.Equal(ads, []timeline.Segment{{Start: 300, End: 420}}) {
		t.Fatalf("crossing advertisement was clipped or lost: %+v", ads)
	}
	if state.result != nil || p.results.lookup(key, time.Now()) != nil || count.writes != 0 || p.cloud.Pending != 0 {
		t.Fatal("context expansion published a whole-video result")
	}
	p.enqueueKey(key, "", v, 360000)
	p.runTask(t.Context(), client, <-p.queue)
	if count.calls != 3 || transcriptions != 1 || len(p.queue) != 0 || count.writes != 0 || p.budget.Status().Used != 0 {
		t.Fatalf("later demand repeated ASR or leaked resources: model=%d ASR=%d", count.calls, transcriptions)
	}
}

func TestRecognitionContextRetryDoesNotFollowCachedFrontier(t *testing.T) {
	p, v, key, _ := recognitionVideo(t, 1800)
	seedASRTranscript(p, key, 1800, transcriptPart{Window: timeline.Segment{End: 1082}, Subtitles: []subtitle{{0, 1082, "原目标和两个补充块的缓存"}}})
	client, count := windowClient(t, nil, func(r *http.Request, call int) (*http.Response, error) {
		input := requestModelInput(t, r)
		if call == 1 {
			return &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		if input.Target.Start == 360 {
			return modelResponse(`{"ads":[]}`), nil
		}
		if input.Target != (timeline.Segment{End: 360}) || len(input.Options) != 0 {
			t.Fatalf("retry or seek expanded from the cached frontier: %+v", input.Options)
		}
		return modelResponse(`{"ads":[],"need_context":"after"}`), nil
	})
	first := p.enqueueKey(key, "", v, 0)
	p.runTask(t.Context(), client, <-p.queue)
	if first.State != stateRetryWait || len(p.queue) != 0 {
		t.Fatal("retryable model failure was not held for a new demand")
	}
	first.RetryAt = time.Now().Add(-time.Second)
	first.expires = first.RetryAt
	for _, at := range []uint64{0, 360000, 0} {
		state := p.enqueueKey(key, "", v, at)
		if len(p.queue) != 1 {
			t.Fatal("retry or seek was not queued exactly once")
		}
		p.runTask(t.Context(), client, <-p.queue)
		if at == 0 && (state == first || state.State != stateFailed || state.Reason != "context_budget_exhausted") {
			t.Fatalf("cached frontier was treated as permission for another block: %+v", state.snapshot())
		}
		if len(p.queue) != 0 {
			t.Fatal("context exhaustion automatically repeated the task")
		}
	}
	if count.calls != 4 || count.downloads != 0 || count.writes != 0 {
		t.Fatalf("cached context caused duplicate or out-of-bounds work: %+v", count)
	}
}

func TestASRAuthorizedBlocksRemainSeparateRequests(t *testing.T) {
	for _, duration := range []float64{720, 7200} {
		t.Run(fmt.Sprintf("duration=%g", duration), func(t *testing.T) {
			p, v, key, start := recognitionVideo(t, duration)
			seedASRTranscript(p, key, duration)
			at := float64(start) / 1000
			var targets []timeline.Segment
			client, count := windowClient(t, nil, func(r *http.Request, call int) (*http.Response, error) {
				input := requestModelInput(t, r)
				targets = append(targets, input.Target)
				if input.Source != "openai" || input.Target.End-input.Target.Start != 360 {
					t.Errorf("ASR merged authorized targets: %+v", input.Target)
				}
				if call == 2 && len(p.entries[key].advertisements()) != 1 {
					t.Error("next block started before publishing the current result")
				}
				return modelResponse(fmt.Sprintf(`{"ads":[{"start_time":%g,"end_time":%g,"ad_content":"测试广告"}]}`, input.Target.Start+40, input.Target.Start+50)), nil
			})
			response := callRange(t, p, v.CID, biliwire.DMRequest{Index: start/360000 + 1, PullMode: 1, PS: start}, []uint64{start, start + 360000})
			response.Body.Close()
			p.runTask(t.Context(), client, <-p.queue)
			state := p.entries[key]
			if state.State != stateQueued || count.calls != 1 || len(p.queue) != 1 || len(state.advertisements()) != 1 || len(state.blocks) != 1 || !state.blocks[0].complete {
				t.Fatalf("current block was not published before prefetch: %+v", state.snapshot())
			}
			p.runTask(t.Context(), client, <-p.queue)
			if want := []timeline.Segment{{Start: at, End: at + 360}, {Start: at + 360, End: at + 720}}; !slices.Equal(targets, want) || count.calls != 2 || count.downloads != 0 || len(p.queue) != 0 {
				t.Fatalf("ASR did not honor two fixed targets: targets=%v counts=%+v queue=%d", targets, count, len(p.queue))
			}
			if state.State != statePartial || state.result != nil || p.results.lookup(key, time.Now()) != nil || count.writes != 0 || p.cloud.Pending != 0 || state.snapshot().SkipMode != skipPartialResult {
				t.Fatalf("multiple local rounds became whole-video success: %+v", state.snapshot())
			}
			for i, block := range state.blocks {
				if block.window != recognitionWindow(start+uint64(i)*360000, duration) || !block.complete || block.failed || len(block.ads) != 1 || block.ads[0].Summary != "测试广告" {
					t.Fatalf("separate block result was lost: %+v", block)
				}
			}
			if len(state.blocks) != 2 || len(state.advertisements()) != 2 {
				t.Fatal("two authorized blocks did not retain both results")
			}
		})
	}
}

// 冻结之后才送达的成功响应授权下一块: 它独立排队、独立记录成败, 不并入正在进行的请求,
// 也不影响当前块已经确认的广告。
func TestRecognitionNextBlockOutcomeIsIndependent(t *testing.T) {
	for _, duration := range []float64{720, 7200} {
		for _, failNext := range []bool{false, true} {
			t.Run(fmt.Sprintf("duration=%g/fail_next=%t", duration, failNext), func(t *testing.T) {
				p, v, key, start := recognitionVideo(t, duration)
				seedASRTranscript(p, key, duration)
				// 直接请求当前块而不经过弹幕响应, 所以冻结时下一块尚未授权。
				p.enqueueKey(key, "", v, start)
				if len(p.queue) != 1 {
					t.Fatal("current block was not queued once")
				}
				var targets []timeline.Segment
				var prefix string
				client, count := windowClient(t, nil, func(r *http.Request, call int) (*http.Response, error) {
					input := requestModelInput(t, r)
					targets = append(targets, input.Target)
					if call == 1 {
						prefix = input.Prefix
					} else if input.Prefix != prefix {
						t.Error("fixed prompt or video data changed between targets")
					}
					at := float64(start)/1000 + float64(call-1)*360
					switch call {
					case 1:
						response := callRange(t, p, v.CID, biliwire.DMRequest{PullMode: 1, PS: start + 10000, PE: start + 25000}, nil)
						response.Body.Close()
					case 2:
						// 下一块扫描期间, 当前块的结果仍可投递。
						response := callRange(t, p, v.CID, biliwire.DMRequest{PullMode: 1, PS: start + 40000, PE: start + 50000}, nil)
						raw, err := io.ReadAll(response.Body)
						response.Body.Close()
						if err != nil || !strings.Contains(string(raw), biliwire.ManualCueText) || strings.Contains(string(raw), biliwire.AutomaticCueText) {
							t.Fatalf("lost current advertisement while prefetching: %v", err)
						}
						if failNext {
							response := modelResponse(`{"ads":[]}`)
							response.StatusCode = http.StatusTooManyRequests
							return response, nil
						}
					}
					return modelResponse(fmt.Sprintf(`{"ads":[{"start_time":%g,"end_time":%g}]}`, at+40, at+50)), nil
				})
				p.runTask(t.Context(), client, <-p.queue)
				if len(p.queue) != 1 {
					t.Fatal("response delivered during the first request did not arrange the next block")
				}
				p.runTask(t.Context(), client, <-p.queue)
				state := p.entries[key]
				want := statePartial
				if failNext {
					want = stateRetryWait
				}
				at := float64(start) / 1000
				wantTargets := []timeline.Segment{{Start: at, End: at + 360}, {Start: at + 360, End: min(at+720, duration)}}
				if state.State != want || count.calls != 2 || count.downloads != 0 || len(p.queue) != 0 || len(state.blocks) > 2 || !slices.Equal(targets, wantTargets) {
					t.Fatalf("unexpected work: state=%+v calls=%d downloads=%d queue=%d targets=%v", state.snapshot(), count.calls, count.downloads, len(p.queue), targets)
				}
				if state.result != nil || p.results.lookup(key, time.Now()) != nil || count.writes != 0 || p.cloud.Pending != 0 {
					t.Fatal("partial result entered whole-video persistence")
				}
				if state.snapshot().SkipMode != skipPartialResult || len(state.advertisements()) == 0 {
					t.Fatal("next-block outcome hid current confirmed advertisements")
				}
				expires := state.blocks[0].expires
				for range 3 {
					response := callRange(t, p, v.CID, biliwire.DMRequest{PullMode: 1, PS: start + 60000, PE: start + 75000}, nil)
					response.Body.Close()
				}
				if len(p.queue) != 0 || state.blocks[0].expires != expires {
					t.Fatal("repeated demand renewed a result or bypassed cooldown")
				}
			})
		}
	}
}

// 多次跳转只消费最新 ASR 需求, 不扫描中间块。
func TestRecognitionCoalescesSeeksAndStopsAtVideoEnd(t *testing.T) {
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "", v)
	p.recordMetadata("client", "", v, observedMetadata{Duration: 3600})
	seedASRTranscript(p, key, 3600,
		transcriptPart{Window: timeline.Segment{End: 362}, Subtitles: []subtitle{{10, 20, "first block"}}},
		transcriptPart{Window: timeline.Segment{Start: 3238, End: 3600}, Subtitles: []subtitle{{3250, 3260, "last block"}}},
	)
	state := p.enqueueKey(key, "", v, 0)
	var targets []timeline.Segment
	client := fixtureClient(t, func(r *http.Request) (*http.Response, error) {
		targets = append(targets, requestModelInput(t, r).Target)
		if len(targets) == 1 {
			for _, at := range []uint64{720000, 1800000, 3240000} {
				p.enqueueKey(key, "", v, at)
				p.advanceRecognition(key, "", v, state, timeline.Window{Start: at, End: at + 15000})
			}
			// A response that started before the seeks must not replace their latest demand.
			p.advanceRecognition(key, "", v, state, timeline.Window{Start: 0, End: 15000})
			if len(p.queue) != 0 {
				t.Fatal("seeks appended multiple jobs")
			}
		}
		return modelResponse(`{"ads":[]}`), nil
	}, nil)
	p.runTask(t.Context(), client, <-p.queue)
	if state.State != statePartial || len(p.queue) != 1 {
		t.Fatal("latest seek was lost")
	}
	p.runTask(t.Context(), client, <-p.queue)
	if want := []timeline.Segment{{Start: 0, End: 360}, {Start: 3240, End: 3600}}; !slices.Equal(targets, want) || len(p.queue) != 0 || p.entries[key].RecognitionWindow.End != 3600000 {
		t.Fatalf("lookahead advanced beyond the video or scanned skipped blocks: targets=%v queue=%d", targets, len(p.queue))
	}
}

// 原生字幕的静音空洞不代表文档缺失, 仍一次全片完成且不因新地址重做。
func TestNativeSubtitleSilenceStillCompletesWholeVideo(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "", v)
	p.recordMetadata("client", "", v, observedMetadata{Duration: 3600})
	state := p.enqueueKey(key, "", v, 1800000)
	var targets []timeline.Segment
	client := fixtureClient(t, func(r *http.Request) (*http.Response, error) {
		targets = append(targets, requestModelInput(t, r).Target)
		return modelResponse(`{"ads":[]}`), nil
	}, nil)
	p.runTask(t.Context(), client, <-p.queue)
	if state.State != stateSuccess || state.needsSubtitle() || !slices.Equal(targets, []timeline.Segment{{End: 3600}}) {
		t.Fatalf("target without cues treated as failure: %+v targets=%v", state.snapshot(), targets)
	}
	v.SubtitleURL = "https://aisubtitle.hdslb.com/bfs/subtitle/refreshed.json"
	p.observeVideo("client", "", v)
	if p.entries[key] != state || len(p.queue) != 0 {
		t.Fatal("new subtitle URL restarted a completed block")
	}
}

// 开始于目标之前的完整广告保持完整并记在目标块上, 不会被截断到目标内。
func TestRecognitionKeepsAdStartingBeforeTarget(t *testing.T) {
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	v := biliwire.Video{Aid: 100, CID: 200}
	p.recordMetadata("client", "", v, observedMetadata{Duration: 1800})
	key := p.taskKey("client", "", v)
	seedASRTranscript(p, key, 1800)
	state := p.enqueueKey(key, "", v, 360000)
	client := fixtureClient(t, func(r *http.Request) (*http.Response, error) {
		if target := requestModelInput(t, r).Target; target != (timeline.Segment{Start: 360, End: 720}) {
			t.Errorf("unexpected target %+v", target)
		}
		return modelResponse(`{"ads":[{"start_time":300,"end_time":420}]}`), nil
	}, nil)
	p.runTask(t.Context(), client, <-p.queue)
	want := []timeline.Segment{{Start: 300, End: 420}}
	if state.State != statePartial || !slices.Equal(state.advertisements(), want) || len(state.blocks) != 1 || state.blocks[0].window != recognitionWindow(360000, 1800) || !slices.Equal(state.blocks[0].ads, want) {
		t.Fatalf("crossing advertisement was clipped or misplaced: %+v blocks=%+v", state.snapshot(), state.blocks)
	}
}

// 一次授权最多触发一次扫描: 失败或过期的块在冷却内不会被自动重扫。
func TestRecognitionAuthorizationDoesNotLoop(t *testing.T) {
	// 两块冻结前后授权均应各自尝试一次, 不因失败/过期自主重试。
	for _, name := range []string{"both_fail", "current_fails", "next_fails", "expires_during_scan"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conf := asrTestConfig(t, "openai")
				if name == "expires_during_scan" {
					conf.CacheTTL, conf.RetryAfter = time.Second, time.Second
				}
				p := newTestPlugin(t, conf)
				v := biliwire.Video{Aid: 100, CID: 200}
				key := p.taskKey("client", "", v)
				p.recordMetadata("client", "", v, observedMetadata{Duration: 1800})
				seedASRTranscript(p, key, 1800)
				state := p.enqueueKey(key, "", v, 0)
				preauthorized := name == "both_fail"
				if preauthorized {
					p.advanceRecognition(key, "", v, state, timeline.Window{Start: 0, End: 15000})
				}
				var targets []timeline.Segment
				client := fixtureClient(t, func(r *http.Request) (*http.Response, error) {
					targets = append(targets, requestModelInput(t, r).Target)
					call := len(targets)
					if !preauthorized && call == 1 {
						p.advanceRecognition(key, "", v, state, timeline.Window{Start: 0, End: 15000})
					}
					if name == "expires_during_scan" {
						time.Sleep(2 * time.Second)
						p.recordMetadata("client", "", v, observedMetadata{Duration: 1800})
					}
					if preauthorized || name == "current_fails" && call == 1 || name == "next_fails" && call == 2 {
						return modelResponse("not json"), nil
					}
					return modelResponse(`{"ads":[]}`), nil
				}, nil)
				for range 4 { // Bound the regression itself even if autonomous scheduling loops.
					if len(p.queue) == 0 {
						break
					}
					p.runTask(t.Context(), client, <-p.queue)
				}
				want := []timeline.Segment{{Start: 0, End: 360}, {Start: 360, End: 720}}
				if !slices.Equal(targets, want) || len(p.queue) != 0 {
					t.Fatalf("one authorization repeated scans: targets=%v queued=%d", targets, len(p.queue))
				}
				if name != "expires_during_scan" {
					for range 3 {
						p.enqueueKey(key, "", v, 0)
					}
					if len(p.queue) != 0 {
						t.Fatal("repeated request bypassed failed-block cache")
					}
				} else {
					p.enqueueKey(key, "", v, 0)
					if len(p.queue) != 1 {
						t.Fatal("fresh demand could not refresh an expired block")
					}
				}
			})
		})
	}
}

func TestRecognitionReadyDemandDoesNotRestartFailedPreparation(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "", v)
	state := &entry{State: stateRetryWait, Stage: "subtitle_download", Duration: 1800, expires: time.Now().Add(-time.Second), blocks: []recognitionResult{{
		window: recognitionWindow(720000, 1800), ads: []timeline.Segment{}, complete: true, expires: time.Now().Add(time.Hour),
	}}}
	p.entries[key] = state
	if p.enqueueKey(key, "", v, 720000) != state || len(p.queue) != 0 {
		t.Fatal("a satisfied demand restarted preparation outside the requested block")
	}
	v.SubtitleURL = "https://aisubtitle.hdslb.com/fresh.json"
	p.observeVideo("client", "", v)
	if len(p.queue) != 0 || state.subtitleURL != v.SubtitleURL {
		t.Fatal("fresh metadata restarted satisfied demand or lost its subtitle URL")
	}
	state.State, state.Stage = stateFailed, "model"
	state.RecognitionWindow = recognitionWindow(1080000, state.Duration)
	state.durationFailure = &durationRequirement{failedDuration: 1200, minimumDuration: 1500}
	if p.enqueue("client", "", v) != state || len(p.queue) != 0 {
		t.Fatal("metadata recovery restarted an already satisfied demand")
	}
}

func TestRecognitionCarriesCrossingAdWithoutRenewal(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	expires := time.Now().Add(time.Hour)
	state := &entry{Duration: 1800, blocks: []recognitionResult{{
		window: recognitionWindow(0, 1800), ads: []timeline.Segment{{Start: 300, End: 1100}}, expires: expires, complete: true,
	}}}
	for _, at := range []uint64{360000, 720000, 1080000} {
		state.RecognitionWindow = recognitionWindow(at, state.Duration)
		state.demand = timeline.Window{Start: at, End: at + 720000}
		p.mu.Lock()
		p.finishTaskLocked(state, []timeline.Segment{}, nil, false)
		p.mu.Unlock()
		ads := state.advertisements()
		// 跨越相邻块的广告也会记在未尝试的下一块上, 但任何块都不能延长它的寿命。
		renewed := slices.ContainsFunc(state.blocks, func(block recognitionResult) bool { return block.expires != expires })
		if len(state.blocks) == 0 || len(state.blocks) > 2 || renewed || len(ads) != 1 || ads[0].Start != 300 || ads[0].End != 1100 {
			t.Fatalf("crossing advertisement lost or renewed at %d: %+v", at, state.blocks)
		}
	}
	for i := range state.blocks {
		state.blocks[i].expires = time.Now().Add(-time.Second)
	}
	if len(state.advertisements()) != 0 {
		t.Fatal("expired carried advertisement was revived")
	}
}

func TestRecognitionInvalidCarriedAdPreservesCooldown(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	retryAt := time.Now().Add(time.Minute)
	state := &entry{Duration: 450, RecognitionWindow: recognitionWindow(360000, 450), blocks: []recognitionResult{{
		window: recognitionWindow(0, 720), ads: []timeline.Segment{{Start: 300, End: 500}}, expires: time.Now().Add(time.Hour), complete: true,
	}}}
	p.mu.Lock()
	p.finishTaskLocked(state, nil, &failure{kind: "rate_limited", retryable: true, retryAt: retryAt}, false)
	p.mu.Unlock()
	if state.State != stateRetryWait || state.RetryAt != retryAt || state.canRecoverDuration() || len(state.advertisements()) != 0 {
		t.Fatalf("invalid carried interval replaced the model cooldown: %+v", state.snapshot())
	}
}

func TestRecognitionLookaheadRequiresDeliveredResponse(t *testing.T) {
	for _, chapters := range []bool{false, true} {
		for _, name := range []string{"success", "http_error", "grpc_error", "closed", "malformed", "canceled", "unknown_mode", "invalid_position"} {
			t.Run(fmt.Sprintf("%s/chapters=%t", name, chapters), func(t *testing.T) {
				p := newTestPlugin(t, testConfig(t))
				v := biliwire.Video{Aid: 100, CID: 200}
				key := p.taskKey("192.0.2.1", "", v)
				p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 1800})
				request := biliwire.DMRequest{Index: 1, PullMode: 1}
				if name == "unknown_mode" {
					request.PullMode = 3
				}
				if name == "invalid_position" {
					request.PS = 360000
				}
				r := rangeRequest(t, v.CID, request)
				if chapters {
					r.Header.Set("User-Agent", "bili-universal/91800000")
				}
				var original []byte
				ctx, cancel := context.WithCancel(r.Context())
				defer cancel()
				r = r.WithContext(ctx)
				response := callMobile(t, p, r, func(r *http.Request) (*http.Response, error) {
					r.Body.Close()
					response := rangeResponse([]uint64{0, 360000})
					switch name {
					case "http_error":
						response.StatusCode = http.StatusBadGateway
					case "grpc_error":
						response.Trailer.Set("Grpc-Status", "13")
					case "canceled":
						cancel()
					case "closed", "malformed":
						response.Body.Close()
						payload := []byte{0xff}
						if name == "closed" {
							payload = biliwire.AppendNumber(nil, 2, 1)
						}
						response.Body = io.NopCloser(bytes.NewReader(frame(payload, false)))
					}
					original, _ = io.ReadAll(response.Body)
					response.Body.Close()
					response.Body = io.NopCloser(bytes.NewReader(original))
					return response, nil
				})
				if chapters && name != "success" {
					got, err := io.ReadAll(response.Body)
					if err != nil || !bytes.Equal(got, original) {
						t.Fatal("chapter client danmaku was changed")
					}
				}
				response.Body.Close()
				state := p.entries[key]
				if name == "unknown_mode" || name == "invalid_position" {
					if state != nil || len(p.queue) != 0 {
						t.Fatal("invalid request queued recognition")
					}
					return
				}
				want := uint64(360000)
				if name == "success" {
					want = 720000
				}
				if state == nil || state.demand.End != want {
					t.Fatalf("unexpected lookahead for %s: %+v", name, state)
				}
			})
		}
	}
}

func TestRecognitionLookaheadUsesCachedDanmaku(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("192.0.2.1", "", v)
	p.recordMetadata("192.0.2.1", "", v, observedMetadata{Duration: 1800})
	response := callRange(t, p, v.CID, biliwire.DMRequest{Index: 1, PullMode: 1}, []uint64{0, 360000})
	response.Body.Close()
	// Remove the first response's lookahead to observe the cached response's effect.
	state := p.entries[key]
	state.demand = recognitionWindow(0, state.Duration)
	response = callMobile(t, p, rangeRequest(t, v.CID, biliwire.DMRequest{Index: 1, PullMode: 1, PS: 15000, PE: 30000}), func(*http.Request) (*http.Response, error) {
		t.Fatal("cached interval fetched upstream again")
		return nil, nil
	})
	response.Body.Close()
	if state.demand.End != 720000 || len(p.queue) != 1 {
		t.Fatalf("cached response did not coalesce lookahead: demand=%+v queue=%d", state.demand, len(p.queue))
	}
}

func TestPreparationDoesNotSpendModelTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conf := testConfig(t)
		conf.TaskTimeout = time.Second
		p := newTestPlugin(t, conf)
		client := fixtureClient(t, func(r *http.Request) (*http.Response, error) {
			deadline, ok := r.Context().Deadline()
			if !ok || time.Until(deadline) != time.Second {
				t.Fatal("model inherited preparation budget")
			}
			time.Sleep(750 * time.Millisecond)
			if err := r.Context().Err(); err != nil {
				return nil, err
			}
			return modelResponse(`{"ads":[]}`), nil
		}, func(r *http.Request) {
			if r.URL.Hostname() == "aisubtitle.hdslb.com" {
				time.Sleep(750 * time.Millisecond)
			}
		})
		state := p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 200})
		start := time.Now()
		p.runTask(t.Context(), client, <-p.queue)
		if state.State != stateSuccess || time.Since(start) != 1500*time.Millisecond {
			t.Fatalf("independent bounded phases failed: %+v", state.snapshot())
		}
	})
}

func TestAdvanceRecognitionClampsAtMaxVideoDuration(t *testing.T) {
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "", v)
	lastStart := uint64((timeline.MaxVideoSeconds - timeline.SegmentSeconds) * 1000)
	state := p.enqueueKey(key, "", v, lastStart)
	p.advanceRecognition(key, "", v, state, timeline.Window{Start: lastStart, End: timeline.MaxVideoSeconds * 1000})
	p.mu.Lock()
	got := p.entries[key].demand
	p.mu.Unlock()
	want := timeline.Window{Start: lastStart, End: timeline.MaxVideoSeconds * 1000}
	if !got.Valid() || got != want {
		t.Fatalf("demand overflowed or reset at max duration: got=%+v want=%+v", got, want)
	}
}
