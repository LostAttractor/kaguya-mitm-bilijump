// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"example.com/dae-mitm-bilijump/internal/biliwire"
	"example.com/dae-mitm-bilijump/internal/timeline"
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
			return rawASRResponse(string(fixtureAudio)), nil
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
				if provider != "subtitles" {
					c = asrTestConfig(t, provider)
				}
				c.TaskTimeout = 200 * time.Millisecond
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
				if calls.Load() != 2 || fixture.video.Load() != 1 || fixture.subtitles.Load() != 1 || fixture.downloads.Load() != 1 {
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
		data := transcriptInput{Subtitles: []subtitle{{0, 1, ""}}}
		data.Subtitles[0].Content = strings.Repeat("a", maxTranscript-data.size())
		cache.put(strconv.Itoa(i), data, now.Add(time.Duration(i)*time.Second), time.Hour, 512)
		if cache.bytes > maxTranscriptCacheBytes {
			t.Fatal("transcript cache exceeded its byte budget")
		}
	}
	if _, ok := cache.entries["0"]; ok || cache.bytes != maxTranscriptCacheBytes {
		t.Fatal("byte pressure did not evict the oldest entry")
	}
	cache.put("oversize", transcriptInput{Title: strings.Repeat("a", maxTranscript)}, now, time.Hour, 512)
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
	p.cacheTranscript(task, 720, lines)
	lines[0].Content = "changed after caching"
	input, hit := p.cachedTranscript(task)
	if !hit || input.Subtitles[0].Content != "private transcript" {
		t.Fatal("cache did not own an immutable subtitle snapshot")
	}
	input.Subtitles[0].Content = "changed after reading"
	if input, hit := p.cachedTranscript(task); !hit || input.Subtitles[0].Content != "private transcript" {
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
	p.saveCache()
	raw, err := os.ReadFile(c.CacheFile)
	if err != nil || strings.Contains(string(raw), "private transcript") || string(raw) != "{}" {
		t.Fatalf("transcripts reached the persistent result cache: %s, %v", raw, err)
	}
	fresh := newTestPlugin(t, c)
	if _, hit := fresh.cachedTranscript(task); hit {
		t.Fatal("a new plugin instance inherited nonpersistent transcripts")
	}
	report, _ := json.Marshal(p.Report())
	if bytes.Contains(report, []byte("private transcript")) {
		t.Fatal("status exposed cached transcript content")
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	p.cacheTranscript(task, 720, lines)
	if len(p.transcripts.entries) != 0 || p.transcripts.bytes != 0 {
		t.Fatal("closed plugin retained or accepted cached transcripts")
	}
}

func TestTranscriptCacheRejectsChangedPlaybackDuration(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	task := &job{key: "fixture", entry: &entry{AID: 100}}
	p.cacheTranscript(task, 720, []subtitle{{10, 20, "sponsor promotion"}})
	task.entry.Duration = 720.125
	if _, hit := p.cachedTranscript(task); !hit {
		t.Fatal("whole-second and millisecond metadata invalidated the transcript")
	}
	task.entry.Duration = 360
	if _, hit := p.cachedTranscript(task); hit || p.transcripts.bytes != 0 {
		t.Fatal("cached transcript was reused with a different playback timeline")
	}
}
