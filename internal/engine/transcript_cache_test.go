// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
)

type transcriptFixture struct {
	video, subtitles, audio, downloads, asr atomic.Int32
}

func (f *transcriptFixture) client(t *testing.T, c config, model func(*http.Request) (*http.Response, error)) *http.Client {
	t.Helper()
	client := fixtureClient(t, model, func(r *http.Request) {
		if r.URL.Path == "/x/web-interface/view" {
			f.video.Add(1)
		}
	})
	var audio []byte
	if c.ASRProvider != "" {
		audio = fixtureM4A(t, fixtureDuration)
	}
	original := client.Transport
	client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/x/player/wbi/v2":
			f.subtitles.Add(1)
			if c.ASRProvider != "" {
				return rawASRResponse(`{"code":-101}`), nil
			}
		case r.URL.Path == "/x/player/wbi/playurl":
			f.audio.Add(1)
			return audioMetadataFixture(), nil
		case r.URL.Hostname() == "audio.bilivideo.com":
			f.downloads.Add(1)
			return serveAudioRange(r, audio), nil
		case r.URL.Hostname() == "aisubtitle.hdslb.com":
			f.downloads.Add(1)
		case r.URL.Hostname() == "asr.test":
			f.asr.Add(1)
			result := `{"text":"sponsor promotion","segments":[{"start":10,"end":20,"text":"sponsor promotion"}]}`
			if c.ASRProvider == "cloudflare" {
				result = `{"success":true,"result":` + result + `}`
			}
			return rawASRResponse(result), nil
		}
		return original.RoundTrip(r)
	})
	return client
}

func TestLLMRetryReusesTranscriptWithoutPrerequisiteRequests(t *testing.T) {
	for _, provider := range []string{"subtitles", "openai", "cloudflare"} {
		for _, failure := range []string{"503", "429", "timeout", "body-timeout"} {
			t.Run(provider+"/"+failure, func(t *testing.T) {
				c := testConfig(t)
				c.TaskTimeout = 200 * time.Millisecond
				if provider != "subtitles" {
					c = asrTestConfig(t, provider)
					c.TaskTimeout = 2 * time.Second
				}
				p := newTestPlugin(t, c)
				var calls atomic.Int32
				var firstInput []byte
				entered, release := make(chan struct{}), make(chan struct{})
				var fixture transcriptFixture
				client := fixture.client(t, c, func(r *http.Request) (*http.Response, error) {
					body, err := r.GetBody()
					if err != nil {
						return nil, err
					}
					raw, err := io.ReadAll(body)
					body.Close()
					if err != nil {
						return nil, err
					}
					if calls.Add(1) == 1 {
						firstInput = raw
						if failure == "timeout" {
							<-r.Context().Done()
							return nil, r.Context().Err()
						}
						if failure == "body-timeout" {
							return &http.Response{StatusCode: http.StatusOK, Body: deadlineBody{r.Context()}}, nil
						}
						status, _ := strconv.Atoi(failure)
						return &http.Response{StatusCode: status, Body: http.NoBody}, nil
					}
					if !bytes.Equal(firstInput, raw) {
						t.Error("retry changed the validated LLM input")
					}
					close(entered)
					select {
					case <-release:
						return modelResponse(`{"ads":[{"start_time":10,"end_time":20}]}`), nil
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				})
				stop := startWorker(t, p, client)
				v := biliwire.Video{Aid: 100, CID: 200}
				first := p.enqueue("client", "SESSDATA=fixture", v)
				await(t, first.done)
				if first.State != stateRetryWait || first.Stage != "model" {
					t.Fatalf("expected retriable model failure: %+v", first.taskStatus)
				}
				downloads := fixture.downloads.Load()
				if downloads == 0 {
					t.Fatal("first attempt did not obtain a transcript")
				}
				if p.enqueue("client", "SESSDATA=fixture", v) != first {
					t.Fatal("transcript caching bypassed LLM retry backoff")
				}
				p.mu.Lock()
				first.expires = time.Now().Add(-time.Second)
				p.mu.Unlock()
				retry := p.enqueue("client", "SESSDATA=fixture", v)
				await(t, entered)
				var concurrent sync.WaitGroup
				for range 12 {
					concurrent.Go(func() {
						if p.enqueue("client", "SESSDATA=fixture", v) != retry {
							t.Error("concurrent request started another retry")
						}
					})
				}
				concurrent.Wait()
				close(release)
				await(t, retry.done)
				if retry.State != stateSuccess || retry.Attempt != 2 || !retry.TranscriptCached || retry.MetadataSource != "transcript_cache" || !reflect.DeepEqual(retry.ads, []timeline.Segment{{Start: 10, End: 20}}) {
					t.Fatalf("retry did not use cached input: %+v", retry.taskStatus)
				}
				if calls.Load() != 2 || fixture.video.Load() != 1 || fixture.subtitles.Load() != 1 || fixture.downloads.Load() != downloads {
					t.Fatalf("repeated prerequisites: model=%d video=%d subtitles=%d downloads=%d", calls.Load(), fixture.video.Load(), fixture.subtitles.Load(), fixture.downloads.Load())
				}
				if provider != "subtitles" && (fixture.audio.Load() != 1 || fixture.asr.Load() != 1 || retry.TranscriptSource != provider || retry.TranscriptionModel != p.conf.ASRModel) {
					t.Fatal("ASR was repeated or cached ASR provenance was lost")
				}
				if provider == "subtitles" && (retry.TranscriptSource != "bilibili" || retry.TranscriptionModel != "") {
					t.Fatal("cached native subtitles lost their source or were marked as ASR")
				}
				stop()
				if len(p.transcripts.entries) != 0 || p.transcripts.bytes != 0 {
					t.Fatal("worker shutdown retained transcripts")
				}
			})
		}
	}
}

func TestEmptyNativeSubtitleLLMRetryReusesASR(t *testing.T) {
	for _, track := range []string{`{"body":[]}`, `{"body":[{"from":0,"to":1,"content":" \n"}]}`} {
		t.Run(track, func(t *testing.T) {
			c := asrTestConfig(t, "openai")
			p := newTestPlugin(t, c)
			v := biliwire.Video{Aid: 100, CID: 200, SubtitleURL: "https://aisubtitle.hdslb.com/empty.json?token=private-empty-track"}
			var fixture transcriptFixture
			modelCalls, subtitleCalls := 0, 0
			client := fixture.client(t, c, func(r *http.Request) (*http.Response, error) {
				modelCalls++
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Contains(raw, []byte("private-empty-track")) {
					t.Error("model input exposed the checked subtitle URL")
				}
				if modelCalls == 1 {
					return &http.Response{StatusCode: http.StatusTooManyRequests, Body: http.NoBody}, nil
				}
				return modelResponse(`{"ads":[]}`), nil
			})
			original := client.Transport
			client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Hostname() == "aisubtitle.hdslb.com" {
					subtitleCalls++
					return rawASRResponse(track), nil
				}
				return original.RoundTrip(r)
			})
			first := p.enqueue("client", "", v)
			p.runTask(t.Context(), client, <-p.queue)
			if first.State != stateRetryWait || first.Stage != "model" || fixture.asr.Load() != 1 {
				t.Fatalf("empty native track did not reach ASR and model: %+v", first.taskStatus)
			}
			p.mu.Lock()
			first.expires = time.Now().Add(-time.Second)
			p.mu.Unlock()
			retry := p.enqueue("client", "", v)
			p.runTask(t.Context(), client, <-p.queue)
			if retry.State != stateSuccess || !retry.TranscriptCached || modelCalls != 2 || subtitleCalls != 1 || fixture.asr.Load() != 1 || fixture.audio.Load() != 1 {
				t.Fatalf("retry repeated empty native/ASR prerequisites: state=%+v model=%d subtitle=%d ASR=%d audio=%d", retry.taskStatus, modelCalls, subtitleCalls, fixture.asr.Load(), fixture.audio.Load())
			}
		})
	}
}

func TestCachedASRChecksOnlyUnprovenSubtitleURLs(t *testing.T) {
	for _, response := range []string{"empty", "http-failure", "missing-body", "invalid-timestamps"} {
		t.Run(response, func(t *testing.T) {
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			task := &job{key: "fixture", entry: &entry{AID: 100, Duration: 720, subtitleURL: "https://aisubtitle.hdslb.com/first"}}
			seedASRTranscript(p, task.key, 720, transcriptPart{Window: timeline.Segment{End: 720}, Subtitles: []subtitle{{10, 20, "cached ASR"}}})
			calls := 0
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Path == "/new" {
					return rawASRResponse(`{"body":[{"from":10,"to":20,"content":"native upgrade"}]}`), nil
				}
				switch response {
				case "http-failure":
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
				case "missing-body":
					return rawASRResponse(`{}`), nil
				case "invalid-timestamps":
					return rawASRResponse(`{"body":[{"from":5,"to":1,"content":" "}]}`), nil
				default:
					return rawASRResponse(`{"body":[]}`), nil
				}
			})}
			for range 2 {
				input, err := p.prepareTranscript(t.Context(), client, task)
				if response == "empty" {
					if err != nil || input.TranscriptSource != "openai" || input.checkedEmptySubtitleURL != task.entry.subtitleURL {
						t.Fatalf("empty native track lost ASR/evidence: %+v, %v", input, err)
					}
				} else if err == nil {
					t.Fatal("ordinary subtitle failure was treated as empty-track evidence")
				}
			}
			wantCalls := 2
			if response == "empty" {
				wantCalls = 1
			}
			if calls != wantCalls {
				t.Fatalf("same URL downloads=%d, want %d", calls, wantCalls)
			}
			task.entry.subtitleURL = "https://aisubtitle.hdslb.com/new"
			input, err := p.prepareTranscript(t.Context(), client, task)
			if err != nil || calls != wantCalls+1 || input.TranscriptSource != "bilibili" || input.checkedEmptySubtitleURL != "" || input.Parts[0].Subtitles[0].Content != "native upgrade" {
				t.Fatalf("new native URL did not replace cached ASR: %+v, %v", input, err)
			}
		})
	}
}

func TestCheckedEmptySubtitleCacheDoesNotRenewOrResurrect(t *testing.T) {
	for _, disappearance := range []string{"live", "expired", "evicted"} {
		t.Run(disappearance, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newTestPlugin(t, asrTestConfig(t, "openai"))
				p.conf.CacheTTL = time.Minute
				task := &job{key: "fixture", entry: &entry{AID: 100, Duration: 720, subtitleURL: "https://aisubtitle.hdslb.com/private-empty-track"}}
				p.cacheTranscript(task, transcriptInput{AID: 100, Duration: 720, TranscriptSource: "openai"}, transcriptPart{Window: timeline.Segment{End: 720}, Subtitles: []subtitle{{10, 20, "cached ASR"}}}, nil)
				before := p.transcripts.entries[task.key]
				time.Sleep(time.Second)
				client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					switch disappearance {
					case "expired":
						time.Sleep(time.Minute)
					case "evicted":
						p.mu.Lock()
						p.transcripts.remove(task.key)
						p.mu.Unlock()
					}
					return rawASRResponse(`{"body":[]}`), nil
				})}
				input, err := p.prepareTranscript(t.Context(), client, task)
				if err != nil {
					t.Fatal(err)
				}
				if raw, err := json.Marshal(input); err != nil || bytes.Contains(raw, []byte("private-empty-track")) {
					t.Fatalf("private provenance was serialized: %s, %v", raw, err)
				}
				after, ok := p.transcripts.entries[task.key]
				if disappearance == "live" {
					if !ok || after.expires != before.expires || after.bytes-before.bytes != len(task.entry.subtitleURL) || p.transcripts.bytes != after.bytes || after.input.checkedEmptySubtitleURL != task.entry.subtitleURL {
						t.Fatal("provenance changed TTL or escaped the cache byte budget")
					}
				} else if ok || p.transcripts.bytes != 0 {
					t.Fatal("empty-track evidence resurrected a disappeared ASR cache entry")
				}
			})
		})
	}
}

func TestTranscriptPreparationPropagatesShortVideoPolicy(t *testing.T) {
	for _, stage := range []string{"metadata", "subtitle", "cache", "audio"} {
		t.Run(stage, func(t *testing.T) {
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			task := &job{key: "fixture", video: biliwire.Video{Aid: 100, CID: 200}, entry: &entry{AID: 100, Duration: 720, subtitleURL: "https://aisubtitle.hdslb.com/fixture"}}
			if stage == "metadata" {
				task.entry.Duration = 0
			} else if stage == "cache" || stage == "audio" {
				task.entry.Duration = 60
				seedASRTranscript(p, task.key, 60, transcriptPart{Window: timeline.Segment{End: 60}})
			}
			calls := 0
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if stage == "metadata" && r.URL.Path == "/x/web-interface/view" {
					return rawASRResponse(`{"code":0,"data":{"aid":100,"cid":200,"duration":60}}`), nil
				}
				if stage == "subtitle" && r.URL.Hostname() == "aisubtitle.hdslb.com" {
					p.mu.Lock()
					task.entry.Duration = 60
					p.mu.Unlock()
					return rawASRResponse(`{"body":[{"from":10,"to":20,"content":"native track"}]}`), nil
				}
				t.Error("short-video policy allowed another preparation request")
				return &http.Response{StatusCode: http.StatusInternalServerError, Body: http.NoBody}, nil
			})}
			var err error
			if stage == "audio" {
				err = p.prepareAudioContext(t.Context(), client, task, &transcriptInput{Duration: 720}, timeline.Segment{End: 360})
			} else {
				_, err = p.prepareTranscript(t.Context(), client, task)
			}
			wantCalls := 1
			if stage == "cache" || stage == "audio" {
				wantCalls = 0
			}
			if !errors.Is(err, errRecognitionPolicyStopped) || calls != wantCalls {
				t.Fatalf("short video became empty success or continued preparation: error=%v calls=%d", err, calls)
			}
		})
	}
}

func TestTranscriptCacheExpiryAndLRUEviction(t *testing.T) {
	var cache transcriptCache
	now := time.Now()
	cache.put("a", transcriptInput{Title: "a"}, now, time.Hour, 2)
	cache.put("b", transcriptInput{Title: "b"}, now.Add(time.Second), time.Hour, 2)
	if input, ok := cache.get("a", now.Add(2*time.Second)); !ok || input.Title != "a" {
		t.Fatal("missing cached transcript")
	}
	cache.put("c", transcriptInput{Title: "c"}, now.Add(3*time.Second), time.Hour, 2)
	if _, ok := cache.get("b", now.Add(4*time.Second)); ok || len(cache.entries) != 2 {
		t.Fatal("cache did not evict the least recently used transcript")
	}
	if _, ok := cache.get("a", now.Add(time.Hour)); ok || len(cache.entries) != 1 {
		t.Fatal("cache hits extended TTL or expired entries were retained")
	}
	cache.get("missing", now.Add(2*time.Hour))
	if len(cache.entries) != 0 || cache.bytes != 0 {
		t.Fatal("expiry did not release cache storage")
	}
}

func TestTranscriptCacheBoundsRetainedBytes(t *testing.T) {
	var cache transcriptCache
	now := time.Now()
	for i := range maxTranscriptCacheBytes/maxTranscript + 1 {
		data := transcriptInput{Parts: []transcriptPart{{Window: timeline.Segment{End: 1}, Subtitles: []subtitle{{0, 1, ""}}}}}
		data.Parts[0].Subtitles[0].Content = strings.Repeat("a", maxTranscript-data.size())
		cache.put(strconv.Itoa(i), data, now.Add(time.Duration(i)*time.Second), time.Hour, 512)
		if cache.bytes > maxTranscriptCacheBytes {
			t.Fatal("transcript cache exceeded its byte budget")
		}
	}
	if _, ok := cache.entries["0"]; ok || cache.bytes != maxTranscriptCacheBytes {
		t.Fatal("byte pressure did not evict the oldest entry")
	}
	cache.put("oversize", transcriptInput{Title: strings.Repeat("a", maxTranscriptCacheBytes)}, now, time.Hour, 512)
	if _, ok := cache.entries["oversize"]; ok {
		t.Fatal("oversized transcript was cached")
	}
}

func TestTranscriptCacheIsolationLifetimeAndOwnership(t *testing.T) {
	c := asrTestConfig(t, "openai")
	c.CacheFile = filepath.Join(t.TempDir(), "results.json")
	p := newTestPlugin(t, c)
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "SESSDATA=fixture", v)
	task := &job{key: key, video: v, entry: &entry{AID: 100, BVID: bvidForAid(100), Title: "fixture title", TranscriptSource: "openai", TranscriptionModel: "whisper-1"}}
	lines := []subtitle{{10, 20, "private transcript"}}
	part := transcriptPart{Window: timeline.Segment{End: 362}, Subtitles: lines}
	input := transcriptInput{AID: 100, BVID: bvidForAid(100), Title: task.entry.Title, Duration: 720, TranscriptSource: "openai", TranscriptionModel: "whisper-1", checkedEmptySubtitleURL: "https://aisubtitle.hdslb.com/private-empty-track"}
	p.cacheTranscript(task, input, part, nil)
	cachedURL := p.transcripts.entries[key].input.checkedEmptySubtitleURL
	if cachedURL != input.checkedEmptySubtitleURL {
		t.Fatal("cache did not retain the checked-empty URL")
	}
	lines[0].Content = "changed after caching"
	input, hit := p.cachedTranscript(task)
	if !hit || input.Parts[0].Subtitles[0].Content != "private transcript" || input.checkedEmptySubtitleURL != cachedURL {
		t.Fatal("cache did not return an isolated subtitle and provenance snapshot")
	}
	input.Parts[0].Subtitles[0].Content = "changed after reading"
	if input, hit := p.cachedTranscript(task); !hit || input.Parts[0].Subtitles[0].Content != "private transcript" {
		t.Fatal("a caller could mutate the cached transcript")
	}
	for _, other := range []string{
		p.taskKey("other-client", "SESSDATA=fixture", v),
		p.taskKey("client", "SESSDATA=other", v),
		p.taskKey("client", "SESSDATA=fixture", biliwire.Video{Aid: 100, CID: 201}),
	} {
		if _, hit := p.cachedTranscript(&job{key: other, entry: &entry{}}); hit {
			t.Fatal("transcript cache crossed credential or video boundaries")
		}
	}
	if err := p.results.Flush(); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(c.CacheFile); !os.IsNotExist(err) {
		t.Fatalf("transcript-only state created a persistent result cache: %s, %v", raw, err)
	}
	fresh := newTestPlugin(t, c)
	if _, hit := fresh.cachedTranscript(task); hit {
		t.Fatal("a new plugin instance inherited nonpersistent transcripts")
	}
	report, _ := json.Marshal(p.Report())
	if bytes.Contains(report, []byte("private transcript")) || bytes.Contains(report, []byte("private-empty-track")) {
		t.Fatal("status exposed cached transcript content or private provenance")
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	p.cacheTranscript(task, input, part, nil)
	if len(p.transcripts.entries) != 0 || p.transcripts.bytes != 0 {
		t.Fatal("closed plugin retained or accepted cached transcripts")
	}
}

func TestTranscriptCacheRejectsChangedPlaybackDuration(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	task := &job{key: "fixture", entry: &entry{AID: 100}}
	p.cacheTranscript(task, transcriptInput{AID: 100, Duration: 720, TranscriptSource: "bilibili"}, transcriptPart{Window: timeline.Segment{End: 720}, Subtitles: []subtitle{{10, 20, "sponsor promotion"}}}, nil)
	task.entry.Duration = 720.125
	if _, hit := p.cachedTranscript(task); !hit {
		t.Fatal("whole-second and millisecond metadata invalidated the transcript")
	}
	task.entry.Duration = 360
	if _, hit := p.cachedTranscript(task); hit || p.transcripts.bytes != 0 {
		t.Fatal("cached transcript was reused with a different playback timeline")
	}
}

func TestTranscriptPartsPreserveCoverageGapsAndAcquisitionOrder(t *testing.T) {
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	task := &job{key: "fixture", entry: &entry{Duration: 1800}}
	input := transcriptInput{Duration: 1800, TranscriptSource: "openai"}
	parts := []transcriptPart{
		{Window: timeline.Segment{Start: 718, End: 1082}, Subtitles: []subtitle{{730, 740, "later acquired first"}}},
		{Window: timeline.Segment{End: 362}, Subtitles: []subtitle{{10, 20, "earlier acquired second"}}},
	}
	for _, part := range parts {
		input.Parts = append(input.Parts, part)
		p.cacheTranscript(task, input, part, nil)
	}
	cached, ok := p.cachedTranscript(task)
	if !ok || !reflect.DeepEqual(cached.Parts, parts) {
		t.Fatalf("acquisition order or coverage changed: %+v", cached.Parts)
	}
	if missing := cached.missing(timeline.Segment{End: 1082}); !slices.Equal(missing, []timeline.Segment{{Start: 362, End: 718}}) {
		t.Fatalf("unknown gap became transcribed audio: %+v", missing)
	}
	if missing := cached.missing(timeline.Segment{Start: 100, End: 200}); len(missing) != 0 {
		t.Fatalf("silence within a validated slice was treated as a gap: %+v", missing)
	}
}

func TestTranscriptAppendDoesNotRenewOrReviveOldParts(t *testing.T) {
	for _, disappearance := range []string{"expired", "evicted"} {
		t.Run(disappearance, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := asrTestConfig(t, "openai")
				c.CacheTTL = time.Minute
				p := newTestPlugin(t, c)
				task := &job{key: "fixture", entry: &entry{Duration: 1800}}
				first := transcriptPart{Window: timeline.Segment{End: 362}, Subtitles: []subtitle{{10, 20, "first private speech"}}}
				input := transcriptInput{Duration: 1800, TranscriptSource: "openai", Parts: []transcriptPart{first}}
				p.cacheTranscript(task, input, first, nil)
				expires := p.transcripts.entries[task.key].expires
				time.Sleep(time.Second)
				second := transcriptPart{Window: timeline.Segment{Start: 358, End: 722}, Subtitles: []subtitle{{370, 380, "second private speech"}}}
				input.Parts = append(input.Parts, second)
				p.cacheTranscript(task, input, second, nil)
				if entry := p.transcripts.entries[task.key]; entry.expires != expires || len(entry.input.Parts) != 2 {
					t.Fatal("append renewed TTL or lost live context")
				}
				if disappearance == "expired" {
					time.Sleep(time.Minute)
				} else {
					p.transcripts.put("another video", transcriptInput{Title: "other"}, time.Now(), time.Minute, 1)
				}
				last := transcriptPart{Window: timeline.Segment{Start: 1078, End: 1442}, Subtitles: []subtitle{{1090, 1100, "new private speech"}}}
				input.Parts = append(input.Parts, last) // 在途快照仍带着已经失效的两片。
				p.cacheTranscript(task, input, last, nil)
				cached, ok := p.cachedTranscript(task)
				if !ok || !reflect.DeepEqual(cached.Parts, []transcriptPart{last}) {
					t.Fatalf("in-flight append revived disappeared input: %+v", cached.Parts)
				}
			})
		})
	}
}

func TestTranscriptStatusCoverageExpiresWithoutExposingText(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTestPlugin(t, asrTestConfig(t, "openai"))
		p.conf.CacheTTL = time.Second
		state := &entry{AID: 100, CID: 200, Duration: 1800, State: stateRunning, TranscriptSource: "openai"}
		task := &job{key: "fixture", entry: state}
		p.entries[task.key] = state
		parts := []transcriptPart{
			{Window: timeline.Segment{Start: 718, End: 1082}, Subtitles: []subtitle{{730, 740, "private cached transcript"}}},
			{Window: timeline.Segment{End: 362}, Subtitles: []subtitle{{10, 20, "private cached transcript"}}},
		}
		for _, part := range parts {
			p.cacheTranscript(task, transcriptInput{Duration: 1800, TranscriptSource: "openai"}, part, nil)
		}
		snapshot := p.Report().(report)
		want := []timeline.Segment{parts[0].Window, parts[1].Window}
		if len(snapshot.Tasks) != 1 || !slices.Equal(snapshot.Tasks[0].TranscriptWindows, want) {
			t.Fatalf("status lost exact acquisition-order coverage: %+v", snapshot.Tasks)
		}
		text, raw := runStatusCommand(t, snapshot, false), runStatusCommand(t, snapshot, true)
		if !strings.Contains(text, "Cached transcript coverage:") || !strings.Contains(raw, `"transcript_windows"`) || strings.Contains(text+raw, "private cached transcript") {
			t.Fatalf("status coverage missing or exposed transcript: %s", text)
		}
		snapshot.Tasks[0].TranscriptWindows[0].Start = 0
		if p.transcripts.entries[task.key].input.Parts[0].Window.Start != 718 {
			t.Fatal("status mutated cached coverage")
		}
		time.Sleep(time.Second)
		expired := p.Report().(report)
		if len(expired.Tasks) != 1 || len(expired.Tasks[0].TranscriptWindows) != 0 || strings.Contains(runStatusCommand(t, expired, false), "Cached transcript coverage:") {
			t.Fatalf("expired cached coverage remained visible: %+v", expired.Tasks)
		}
	})
}

func TestFreshNativeSubtitlesReplacePartialASR(t *testing.T) {
	c := asrTestConfig(t, "openai")
	c.CacheFile = filepath.Join(t.TempDir(), "results.json")
	p := newTestPlugin(t, c)
	v := biliwire.Video{Aid: 100, CID: 200}
	key := p.taskKey("client", "", v)
	p.recordMetadata("client", "", v, observedMetadata{Duration: 1800})
	seedASRTranscript(p, key, 1800, transcriptPart{Window: timeline.Segment{End: 362}, Subtitles: []subtitle{{10, 20, "ASR speech"}}})
	var calls int
	client := fixtureClient(t, func(r *http.Request) (*http.Response, error) {
		calls++
		input := requestModelInput(t, r)
		if calls == 1 {
			if input.Source != "openai" || input.Target != (timeline.Segment{End: 360}) {
				t.Error("initial cached ASR lost its partial target")
			}
			return modelResponse(`{"ads":[{"start_time":10,"end_time":20}]}`), nil
		}
		if input.Source != "bilibili" || input.Target != (timeline.Segment{End: 1800}) || len(input.Parts) != 0 {
			t.Error("fresh native subtitles did not replace partial ASR input")
		}
		return modelResponse(`{"ads":[{"start_time":10,"end_time":20},{"start_time":1400,"end_time":1410}]}`), nil
	}, nil)
	withSubtitleTrack(client, 1800)
	first := p.enqueueKey(key, "", v, 0)
	p.runTask(t.Context(), client, <-p.queue)
	if first.State != statePartial || len(p.queue) != 0 || p.results.lookup(key, time.Now()) != nil {
		t.Fatal("initial ASR block became a complete result")
	}
	v.SubtitleURL = "https://aisubtitle.hdslb.com/fresh.json"
	p.observeVideo("client", "", v)
	state := p.enqueueKey(key, "", v, 720000)
	p.runTask(t.Context(), client, <-p.queue)
	cached := p.transcripts.entries[key].input
	if calls != 2 || state.State != stateSuccess || state.TranscriptSource != "bilibili" || len(state.advertisements()) != 2 || cached.TranscriptSource != "bilibili" || len(cached.Parts) != 1 || cached.Parts[0].Window != (timeline.Segment{End: 1800}) || p.results.lookup(key, time.Now()) == nil {
		t.Fatalf("native replacement did not yield a full result: state=%+v input=%+v", state.snapshot(), cached)
	}
}

func TestGoogleChunkProgressKeyPreservesLongVideoPrecision(t *testing.T) {
	p := newTestPlugin(t, asrTestConfig(t, "google_cloud"))
	task := &job{key: "video-key"}
	a := p.googleChunkProgress(task, 10800.12, timeline.Segment{Start: 10440.12, End: 10800.12})
	b := p.googleChunkProgress(task, 10800.14, timeline.Segment{Start: 10440.14, End: 10800.14})
	if a.key == b.key {
		t.Fatalf("long video progress keys collided: %q", a.key)
	}
}
