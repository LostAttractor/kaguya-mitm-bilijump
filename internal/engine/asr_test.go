// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/pkg/config_parser"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

// Two self-contained 16-bit mono PCM samples at 16 kHz for upload-only tests.
var fixtureAudio = []byte("RIFF\x28\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x04\x00\x00\x00\x00\x00\x01\x00")

func asrTestConfig(t *testing.T, provider string) config {
	c := testConfig(t)
	c.ASRProvider, c.ASRAPIKey = provider, "asr-secret"
	c.ASRAPIURL = "https://asr.test/v1/audio/transcriptions"
	switch provider {
	case "cloudflare":
		c.ASRAPIURL = "https://asr.test/client/v4/accounts/fixture/ai/run"
	case "gemini":
		c.ASRAPIURL = "https://asr.test/v1beta/interactions"
	case "google_cloud":
		c.ASRAPIURL = "https://asr.test/v2/projects/fixture/locations/us/recognizers/_:recognize"
	}
	return c
}

func rawASRResponse(raw string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw))}
}

func audioMetadataFixture() *http.Response {
	return rawASRResponse(fmt.Sprintf(`{"code":0,"data":{"aid":100,"cid":200,"timelength":%d,"dash":{"audio":[{"id":30216,"codecs":"mp4a.40.2","bandwidth":64000,"base_url":"https://audio.bilivideo.com/audio.m4s?secret=signed"}]}}}`, fixtureDuration*1000))
}

func transcribeFixture(t *testing.T, p *bilijump, ctx context.Context, client *http.Client) ([]subtitle, error) {
	t.Helper()
	audio, err := membuffer.Copy(fixtureAudio, p.budget)
	if err != nil {
		t.Fatal(err)
	}
	defer audio.Close()
	return p.transcribe(ctx, client, audio, fixtureDuration)
}

// A transport may close the request body asynchronously after returning an
// early response. Keep the body until the test explicitly completes that work.
type deferredBodyTransport struct {
	body   io.ReadCloser
	length int64
}

func (d *deferredBodyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	d.body, d.length = r.Body, r.ContentLength
	return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
}

func TestGeminiSixMinuteUploadFits32MiB(t *testing.T) {
	const seconds = 360
	p := newTestPlugin(t, asrTestConfig(t, "gemini"))
	p.budget = membuffer.NewBudget(32 << 20)
	wav := make([]byte, wavHeaderSize+seconds*audioSampleRate*2)
	copy(wav, fixtureAudio)
	setWAVLengths((*[wavHeaderSize]byte)(wav), len(wav)-wavHeaderSize)
	audio, err := membuffer.Copy(wav, p.budget)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil || n != r.ContentLength || n <= int64(base64.StdEncoding.EncodedLen(len(wav))) {
			t.Fatalf("incomplete upload: bytes=%d declared=%d err=%v", n, r.ContentLength, err)
		}
		return rawASRResponse(`{"status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"hi","annotations":[{"type":"word_info","text":"hi","start_offset":"0s","end_offset":"1s"}]}]}]}`), nil
	})}
	lines, err := p.transcribe(t.Context(), client, audio, seconds)
	audio.Close()
	if err != nil || len(lines) != 1 || p.budget.Status().Used != 0 {
		t.Fatalf("six-minute upload: lines=%v err=%v budget=%+v", lines, err, p.budget.Status())
	}
}

func TestASRUploadBudgetFollowsTransportOwnership(t *testing.T) {
	for _, model := range []string{"whisper-1", cloudflareWhisperTurbo, cloudflareWhisper} {
		t.Run(model, func(t *testing.T) {
			provider := "cloudflare"
			if model == "whisper-1" {
				provider = "openai"
			}
			c := asrTestConfig(t, provider)
			c.ASRModel = model
			p := newTestPlugin(t, c)
			p.budget = membuffer.NewBudget(1 << 20)
			audio, err := membuffer.Copy(fixtureAudio, p.budget)
			if err != nil {
				t.Fatal(err)
			}
			transport := &deferredBodyTransport{}
			_, err = p.transcribe(t.Context(), &http.Client{Transport: transport}, audio, fixtureDuration)
			audio.Close()
			if err == nil || transport.body == nil {
				t.Fatal("expected an early HTTP failure after constructing the upload")
			}
			defer transport.body.Close()
			if p.budget.Status().Used == 0 {
				t.Fatal("upload memory was released while the transport still owned its body")
			}
			data, err := io.ReadAll(transport.body)
			transport.body.Close()
			if err != nil || int64(len(data)) != transport.length || p.budget.Status().Used != 0 {
				t.Fatalf("upload ownership: bytes=%d length=%d err=%v budget=%+v", len(data), transport.length, err, p.budget.Status())
			}
		})
	}
}

func inspectTranscriptionRequest(t *testing.T, r *http.Request, c config) []byte {
	t.Helper()
	auth, key, project := "Bearer asr-secret", "", ""
	if c.ASRProvider == "gemini" {
		auth, key = "", "asr-secret"
	} else if c.ASRProvider == "google_cloud" {
		project = "fixture"
	}
	if r.Method != http.MethodPost || r.Header.Get("Authorization") != auth || r.Header.Get("x-goog-api-key") != key || r.Header.Get("x-goog-user-project") != project || r.Header.Get("Cookie") != "" || r.Header.Get("Referer") != "" {
		t.Error("transcription headers did not isolate credentials")
	}
	var audio []byte
	if c.ASRProvider != "cloudflare" && r.URL.String() != c.ASRAPIURL {
		t.Error("changed the configured complete transcription endpoint")
	}
	switch c.ASRProvider {
	case "openai":
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			return nil
		}
		defer r.MultipartForm.RemoveAll()
		for field, want := range map[string]string{"model": c.ASRModel, "response_format": "verbose_json", "timestamp_granularities[]": "segment"} {
			if got := r.FormValue(field); got != want {
				t.Errorf("form %s=%q, want %q", field, got, want)
			}
		}
		if _, ok := r.MultipartForm.Value["language"]; ok {
			t.Error("transcription must leave language detection to the service")
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return nil
		}
		defer file.Close()
		if header.Filename != "audio.wav" || header.Header.Get("Content-Type") != "audio/wav" {
			t.Error("missing WAV format metadata")
		}
		audio, _ = io.ReadAll(file)
	case "gemini", "google_cloud":
		var payload struct {
			Content []byte `json:"content"`
			Input   []struct {
				Data []byte `json:"data"`
			} `json:"input"`
		}
		if r.Header.Get("Content-Type") != "application/json" || json.UnmarshalRead(r.Body, &payload) != nil {
			t.Fatal("invalid Google transcription upload")
		}
		audio = payload.Content
		if c.ASRProvider == "gemini" {
			if len(payload.Input) != 1 {
				t.Fatal("expected a single inline audio input")
			}
			audio = payload.Input[0].Data
		}
	case "cloudflare":
		if r.URL.String() != c.ASRAPIURL+"/"+c.ASRModel {
			t.Errorf("unexpected Cloudflare endpoint %s", r.URL)
		}
		if c.ASRModel == cloudflareWhisper {
			if r.Header.Get("Content-Type") != "application/octet-stream" {
				t.Error("legacy Whisper needs binary audio")
			}
			audio, _ = io.ReadAll(r.Body)
		} else {
			var input map[string]string
			if err := json.UnmarshalRead(r.Body, &input); err != nil {
				t.Error(err)
			}
			if input["task"] != "transcribe" || r.Header.Get("Content-Type") != "application/json" {
				t.Error("unexpected Cloudflare transcription options")
			}
			if _, ok := input["language"]; ok {
				t.Error("transcription must leave language detection to the service")
			}
			var err error
			audio, err = base64.StdEncoding.DecodeString(input["audio"])
			if err != nil {
				t.Error(err)
			}
		}
	}
	if len(audio) < 44 || string(audio[:4]) != "RIFF" || string(audio[8:16]) != "WAVEfmt " || binary.LittleEndian.Uint32(audio[4:8]) != uint32(len(audio)-8) || binary.LittleEndian.Uint16(audio[20:22]) != 1 || binary.LittleEndian.Uint16(audio[22:24]) != 1 || binary.LittleEndian.Uint32(audio[24:28]) != 16000 || binary.LittleEndian.Uint16(audio[34:36]) != 16 || string(audio[36:40]) != "data" || binary.LittleEndian.Uint32(audio[40:44]) != uint32(len(audio)-44) {
		t.Error("transcription did not receive a complete 16 kHz mono PCM WAV")
	}
	return audio
}

func TestASRUploadPreservesWAVForEveryProvider(t *testing.T) {
	for _, model := range []string{"whisper-1", cloudflareWhisperTurbo, cloudflareWhisper} {
		t.Run(model, func(t *testing.T) {
			provider := "cloudflare"
			if model == "whisper-1" {
				provider = "openai"
			}
			c := asrTestConfig(t, provider)
			c.ASRModel = model
			p := newTestPlugin(t, c)
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if audio := inspectTranscriptionRequest(t, r, p.conf); !bytes.Equal(audio, fixtureAudio) {
					t.Error("upload wrapper changed WAV bytes")
				}
				response := `{"segments":[{"start":10,"end":20,"text":"ad"}]}`
				if provider == "cloudflare" {
					response = `{"success":true,"result":` + response + `}`
				}
				return rawASRResponse(response), nil
			})}
			if lines, err := transcribeFixture(t, p, t.Context(), client); err != nil || len(lines) != 1 {
				t.Fatalf("WAV upload failed: lines=%v err=%v", lines, err)
			}
		})
	}
}

func TestASRFallbackPipelineAndCloudWriteback(t *testing.T) {
	audio := fixtureM4A(t, fixtureDuration)
	for _, provider := range []string{"openai", "cloudflare", "cloudflare-legacy", "gemini", "google_cloud"} {
		t.Run(provider, func(t *testing.T) {
			c := asrTestConfig(t, strings.TrimSuffix(provider, "-legacy"))
			if provider == "cloudflare-legacy" {
				c.ASRModel = cloudflareWhisper
			}
			uploadSeconds, wantUploads := fixtureDuration, 1
			if provider == "google_cloud" {
				uploadSeconds, wantUploads = 60, fixtureDuration/60
			}
			c.CloudCache, c.CloudWriteback, c.CloudAPIURL, c.CloudAPIKey = true, true, "https://cache.test/query", "cloud-secret"
			p := newTestPlugin(t, c)
			p.budget = membuffer.NewBudget(64 << 20)
			var transcriptions, models, writes atomic.Int32
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
				models.Add(1)
				return modelResponse(`{"ads":[{"start_time":10,"end_time":20}]}`), nil
			}, nil)
			original := client.Transport
			client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Path == "/x/player/wbi/v2":
					return rawASRResponse(`{"code":0,"data":{"aid":100,"cid":200,"need_login_subtitle":false,"subtitle":{"subtitles":[]}}}`), nil
				case r.URL.Path == "/x/player/wbi/playurl":
					if r.URL.Query().Get("avid") != "100" || r.URL.Query().Get("cid") != "200" || r.Header.Get("Cookie") != "SESSDATA=secret-session" || r.Header.Get("Authorization") != "" {
						t.Error("audio metadata request lost identity or credential isolation")
					}
					return audioMetadataFixture(), nil
				case r.URL.Hostname() == "audio.bilivideo.com":
					if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Referer") != "https://www.bilibili.com/" {
						t.Error("audio CDN headers did not isolate credentials")
					}
					return serveAudioRange(r, audio), nil
				case r.URL.Hostname() == "asr.test":
					transcriptions.Add(1)
					wav := inspectTranscriptionRequest(t, r, p.conf)
					if len(wav) != 44+uploadSeconds*audioSampleRate*2 {
						t.Errorf("unexpected WAV duration: %d bytes", len(wav))
					}
					result := `{"text":"sponsor promotion","segments":[{"start":10,"end":20,"text":"sponsor promotion"}]}`
					if provider == "cloudflare-legacy" {
						result = `{"text":"sponsor promotion","words":[{"start":10,"end":12,"word":"sponsor"},{"start":12,"end":14,"word":"promotion"}]}`
					}
					if c.ASRProvider == "cloudflare" {
						result = `{"success":true,"errors":[],"result":` + result + `}`
					} else if provider == "gemini" {
						result = `{"status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"sponsor","annotations":[{"type":"word_info","text":"sponsor","start_offset":"10s","end_offset":"20s"}]}]}]}`
					} else if provider == "google_cloud" {
						result = `{"results":[{"alternatives":[{"transcript":"sponsor","words":[{"word":"sponsor","startOffset":"10s","endOffset":"20s"}]}]}]}`
					}
					return rawASRResponse(result), nil
				}
				return original.RoundTrip(r)
			})
			client.Transport = cacheTransport(t, func(_ *http.Request, q cacheQuery) (*http.Response, error) {
				if q.SQL == cloudSelectSQL {
					return d1Response(), nil
				}
				writes.Add(1)
				if q.SQL != cloudUpsertSQL || len(q.Params) != 9 || string(q.Params[6]) != `"音频"` || string(q.Params[4]) != `""` {
					t.Error("ASR result was not written as audio recognition without transcript text")
				}
				return d1Response(), nil
			}, client.Transport)
			stop := startWorker(t, p, client)
			v := biliwire.Video{Aid: 100, CID: 200}
			state := p.enqueue("client", "SESSDATA=secret-session", v)
			await(t, state.done)
			waitCloudWrites(t, p)
			if state.State != stateSuccess || state.TranscriptSource != c.ASRProvider || !reflect.DeepEqual(state.ads, []timeline.Segment{{Start: 10, End: 20}}) {
				t.Fatalf("ASR did not reach advertisement recognition: %+v", state.taskStatus)
			}
			if p.enqueue("client", "SESSDATA=secret-session", v) != state || int(transcriptions.Load()) != wantUploads || models.Load() != 1 || writes.Load() != 1 {
				t.Fatal("successful ASR result was not cached")
			}
			stop()
			if p.budget.Status().Used != 0 {
				t.Fatal("ASR retained its audio/upload/response buffers")
			}
		})
	}
}

func TestASRSegmentPipelineUsesOnlyDemandedAudioAndAbsoluteTimes(t *testing.T) {
	const duration = 1800
	audio := fixtureM4A(t, duration)
	for _, provider := range []string{"openai", "cloudflare"} {
		t.Run(provider, func(t *testing.T) {
			c := asrTestConfig(t, provider)
			c.CacheFile = filepath.Join(t.TempDir(), "results.json")
			c.CloudCache, c.CloudWriteback, c.CloudAPIURL, c.CloudAPIKey = true, true, "https://cache.test/query", "cloud-secret"
			p := newTestPlugin(t, c)
			p.budget = membuffer.NewBudget(64 << 20)
			v := biliwire.Video{Aid: 100, CID: 200}
			key := p.taskKey("client", "", v)
			p.recordMetadata("client", "", v, observedMetadata{Duration: duration})
			windows := []timeline.Segment{{Start: 718, End: 1082}, {Start: 1080, End: 1442}, {End: 362}}
			targets := []timeline.Segment{{Start: 720, End: 1080}, {Start: 1080, End: 1440}, {End: 360}}
			var models, transcriptions, writes int
			var seconds float64
			var downloads atomic.Int64
			var prefix string
			var previousParts []transcriptPart
			client := fixtureClient(t, func(r *http.Request) (*http.Response, error) {
				input := requestModelInput(t, r)
				call := models
				models++
				if call >= len(targets) {
					t.Fatal("recognition scanned an unauthorized block")
				}
				if input.Source != provider || input.Target != targets[call] || len(input.Parts) != call+1 || transcriptions != models {
					t.Fatalf("model did not receive one newly acquired demanded slice: %+v", input)
				}
				if call == 0 {
					prefix = input.Prefix
				} else if prefix != input.Prefix || !reflect.DeepEqual(input.Parts[:call], previousParts) {
					t.Error("later acquisition reordered or changed the model prefix")
				}
				previousParts = input.Parts
				for i, part := range input.Parts {
					wantLine := subtitle{From: windows[i].Start + 10, To: windows[i].Start + 20, Content: "sponsor promotion"}
					if part.Window != windows[i] || !slices.Equal(part.Subtitles, []subtitle{wantLine}) {
						t.Fatalf("local transcription timestamps or coverage were not mapped to video time: %+v", part)
					}
				}
				at := windows[call].Start + 10
				return modelResponse(fmt.Sprintf(`{"ads":[{"start_time":%g,"end_time":%g,"ad_content":"分段广告"}]}`, at, at+10)), nil
			}, nil)
			base := client.Transport
			client.Transport = cacheTransport(t, func(_ *http.Request, q cacheQuery) (*http.Response, error) {
				if q.SQL != cloudSelectSQL {
					writes++
				}
				return d1Response(), nil
			}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Path == "/x/player/wbi/v2":
					return rawASRResponse(`{"code":-101}`), nil
				case r.URL.Path == "/x/player/wbi/playurl":
					return rawASRResponse(fmt.Sprintf(`{"code":0,"data":{"aid":100,"cid":200,"timelength":%d,"dash":{"audio":[{"id":30216,"codecs":"mp4a.40.2","bandwidth":64000,"base_url":"https://audio.bilivideo.com/audio.m4s"}]}}}`, duration*1000)), nil
				case r.URL.Hostname() == "audio.bilivideo.com":
					downloads.Add(1)
					return serveAudioRange(r, audio), nil
				case r.URL.Hostname() == "asr.test":
					if transcriptions >= len(windows) {
						t.Fatal("ASR transcribed an unauthorized or cached range")
					}
					window := windows[transcriptions]
					wav := inspectTranscriptionRequest(t, r, p.conf)
					length := float64(len(wav)-44) / (16000 * 2)
					if length != window.End-window.Start {
						t.Fatalf("uploaded whole track or wrong audio window: duration=%g want=%g", length, window.End-window.Start)
					}
					seconds += length
					transcriptions++
					result := fmt.Sprintf(`{"duration":%g,"segments":[{"start":10,"end":20,"text":"sponsor promotion"}]}`, length)
					if provider == "cloudflare" {
						result = `{"success":true,"result":` + result + `}`
					}
					return rawASRResponse(result), nil
				}
				return base.RoundTrip(r)
			}))
			p.enqueueKey(key, "", v, 720000)
			p.runTask(t.Context(), client, <-p.queue)
			if models != 1 || transcriptions != 1 || len(p.queue) != 0 || p.entries[key].State != statePartial {
				t.Fatal("first demand transcribed the next block without authorization")
			}
			p.advanceRecognition(key, "", v, p.entries[key], timeline.Window{Start: 720000, End: 735000})
			if len(p.queue) != 1 {
				t.Fatal("delivered current block did not authorize one lookahead")
			}
			p.runTask(t.Context(), client, <-p.queue)
			if models != 2 || transcriptions != 2 || len(p.queue) != 0 || len(p.entries[key].advertisements()) != 2 {
				t.Fatal("lookahead repeated current transcription or lost current results")
			}
			p.enqueueKey(key, "", v, 0) // seek 不补扫 360..720, 也不重排已取得的片段。
			p.runTask(t.Context(), client, <-p.queue)
			state := p.entries[key]
			if models != 3 || transcriptions != 3 || seconds != 1088 || len(p.queue) != 0 || state.State != statePartial || state.result != nil || p.results.lookup(key, time.Now()) != nil || writes != 0 || p.cloud.Pending != 0 {
				t.Fatalf("partial demand escaped its work/publication bounds: state=%+v models=%d ASR=%d seconds=%g writes=%d", state.snapshot(), models, transcriptions, seconds, writes)
			}
			cached := p.transcripts.entries[key].input
			if missing := cached.missing(timeline.Segment{End: 1442}); !slices.Equal(missing, []timeline.Segment{{Start: 362, End: 718}}) {
				t.Fatalf("seek filled unknown skipped audio: %+v", missing)
			}
			before := downloads.Load()
			if before == 0 {
				t.Fatal("segmented pipeline did not decode real range-served audio")
			}
			for range 3 {
				p.enqueueKey(key, "", v, 0)
			}
			if len(p.queue) != 0 || downloads.Load() != before || transcriptions != 3 {
				t.Fatal("completed demand repeated paid transcription")
			}
			if err := p.results.Flush(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(c.CacheFile); !os.IsNotExist(err) {
				t.Fatalf("partial ASR created a persistent full-video result: %v", err)
			}
			if p.budget.Status().Used != 0 {
				t.Fatal("segmented ASR retained audio/upload buffers")
			}
		})
	}
}

func TestASRResponsesRequireTimestampsAndSuccessfulEnvelope(t *testing.T) {
	for _, tc := range []struct{ name, provider, response, reason string }{
		{"plain text JSON", "openai", `{"text":"sponsor promotion"}`, "invalid_response"},
		{"missing start", "openai", `{"segments":[{"end":20,"text":"ad"}]}`, "invalid_response"},
		{"negative", "openai", `{"segments":[{"start":-1,"end":20,"text":"ad"}]}`, "invalid_response"},
		{"reversed", "openai", `{"segments":[{"start":20,"end":10,"text":"ad"}]}`, "invalid_response"},
		{"past video", "openai", fmt.Sprintf(`{"segments":[{"start":10,"end":%d,"text":"ad"}]}`, fixtureDuration+2), "invalid_response"},
		{"partial decode", "openai", `{"duration":30,"segments":[{"start":10,"end":20,"text":"ad"}]}`, "invalid_response"},
		{"partial Cloudflare decode", "cloudflare", `{"success":true,"result":{"transcription_info":{"duration":30},"segments":[{"start":10,"end":20,"text":"ad"}]}}`, "invalid_response"},
		{"unordered", "openai", `{"segments":[{"start":10,"end":20,"text":"ad"},{"start":0,"end":1,"text":"intro"}]}`, "invalid_response"},
		{"empty segments with text", "openai", `{"text":"ad","segments":[]}`, "invalid_response"},
		{"no speech", "openai", `{"text":"","segments":[]}`, "asr_no_speech"},
		{"non JSON", "openai", `private server error`, "invalid_response"},
		{"duplicate fields", "openai", `{"text":"ad","text":"different"}`, "invalid_response"},
		{"failed envelope", "cloudflare", `{"success":false,"errors":[{"message":"private server error"}]}`, "asr_api_error"},
		{"no envelope", "cloudflare", `{"text":"ad","segments":[]}`, "asr_api_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t, asrTestConfig(t, tc.provider))
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return rawASRResponse(tc.response), nil
			})}
			_, err := transcribeFixture(t, p, t.Context(), client)
			failure, ok := errors.AsType[*failure](err)
			if !ok || failure.kind != tc.reason || strings.Contains(err.Error(), "private") {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

func TestASRHTTPFailuresAndCancellation(t *testing.T) {
	for _, status := range []int{401, 403, 429, 503, 302} {
		p := newTestPlugin(t, asrTestConfig(t, "openai"))
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: make(http.Header), Body: http.NoBody}, nil
		})}
		_, err := transcribeFixture(t, p, t.Context(), client)
		f, ok := errors.AsType[*failure](requestFailure("transcription", err, ""))
		if !ok || f.retryable != (status == 429 || status == 503) || (status == 401 || status == 403) && f.kind != "asr_auth" {
			t.Fatalf("HTTP %d: %v", status, f)
		}
	}
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	if _, err := transcribeFixture(t, p, ctx, client); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lost task cancellation: %v", err)
	}
}

func TestASRFailureDoesNotBecomeRecognitionResult(t *testing.T) {
	audio := fixtureM4A(t, fixtureDuration)
	for _, outcome := range []struct {
		status int
		body   string
	}{
		{200, `{"text":"sponsor promotion without timestamps"}`},
		{200, `{"text":"","segments":[]}`},
		{302, `{}`}, {401, `{}`}, {429, `{}`},
	} {
		c := asrTestConfig(t, "openai")
		p := newTestPlugin(t, c)
		var transcriptions atomic.Int32
		client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
			t.Error("failed transcription reached the advertisement model")
			return modelResponse(`{"ads":[]}`), nil
		}, nil)
		original := client.Transport
		client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Path == "/x/player/wbi/v2":
				return rawASRResponse(`{"code":-101}`), nil
			case r.URL.Path == "/x/player/wbi/playurl":
				return audioMetadataFixture(), nil
			case r.URL.Hostname() == "audio.bilivideo.com":
				return serveAudioRange(r, audio), nil
			case r.URL.Hostname() == "asr.test":
				transcriptions.Add(1)
				response := rawASRResponse(outcome.body)
				response.StatusCode = outcome.status
				response.Header.Set("Location", "https://redirect.test/private")
				return response, nil
			case r.URL.Hostname() == "redirect.test":
				t.Error("transcription request followed a redirect")
				return nil, errors.New("unexpected redirect")
			}
			return original.RoundTrip(r)
		})
		stop := startWorker(t, p, client)
		state := p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 200})
		await(t, state.done)
		p.mu.Lock()
		cached := len(p.transcripts.entries)
		p.mu.Unlock()
		if cached != 0 {
			t.Error("failed transcription entered the input cache")
		}
		if state.Stage != "transcription" || state.State == stateSuccess || state.ads != nil || state.Source == "model" {
			t.Fatalf("failed transcription became an advertisement result: %+v", state.taskStatus)
		}
		if outcome.body == `{"text":"","segments":[]}` && (state.Reason != "asr_no_speech" || state.State != stateFailed) {
			t.Fatalf("no speech was not a terminal explicit failure: %+v", state.snapshot())
		}
		for range 3 {
			if p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 200}) != state {
				t.Fatal("repeated demand restarted a failed/no-speech transcription")
			}
		}
		stop()
		if transcriptions.Load() != 1 || len(p.queue) != 0 {
			t.Fatal("failed transcription triggered autonomous paid retries")
		}
	}
}

func TestASRSliceFailureDoesNotUploadOrCache(t *testing.T) {
	// A clean fragment EOF cannot prove that the remaining video was silent.
	audio := fixtureM4ALayout(t, fixtureDuration-0.25, "empty_moov+frag_keyframe+default_base_moof")
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	p.budget = membuffer.NewBudget(64 << 20)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/x/player/wbi/playurl":
			return audioMetadataFixture(), nil
		case r.URL.Hostname() == "audio.bilivideo.com":
			return serveAudioRange(r, audio), nil
		default:
			t.Fatal("unverified audio reached a downstream service")
			return nil, errors.New("unexpected downstream request")
		}
	})}
	task := &job{key: "unverified-eof", video: biliwire.Video{Aid: 100, CID: 200}, entry: &entry{AID: 100, Duration: fixtureDuration}}
	input := transcriptInput{AID: 100, Duration: fixtureDuration, TranscriptSource: "openai"}
	err := p.prepareAudioContext(t.Context(), client, task, &input, timeline.Segment{End: fixtureDuration})
	if err == nil || len(input.Parts) != 0 || len(p.transcripts.entries) != 0 || task.entry.Stage != "audio_download" || p.budget.Status().Used != 0 {
		t.Fatalf("failed slice became coverage: err=%v parts=%v cache=%d stage=%s memory=%+v", err, input.Parts, len(p.transcripts.entries), task.entry.Stage, p.budget.Status())
	}
}

func TestASRConfigAndCacheIsolation(t *testing.T) {
	for _, settings := range []string{
		`asr_provider: unsupported`,
		`asr_api_key: private-value`,
		`asr_provider: openai asr_api_url: 'https://user:private-value@asr.test/'`,
		`asr_provider: openai asr_max_audio_bytes: 0`,
		`asr_provider: openai asr_max_audio_bytes: 26214401`,
		`asr_provider: cloudflare asr_api_url: 'https://asr.test/ai/run'`,
		`asr_provider: cloudflare asr_api_key: private-value asr_api_url: 'https://asr.test/wrong'`,
		`asr_provider: cloudflare asr_api_key: private-value asr_api_url: 'https://asr.test/ai/run' asr_model: other`,
		`asr_provider: gemini`,
		`asr_provider: gemini asr_api_key: private-value asr_api_url: 'http://asr.test/v1beta/interactions'`,
		`asr_provider: google_cloud asr_api_key: private-value asr_api_url: 'http://asr.test/v2/projects/test/locations/us/recognizers/_:recognize'`,
		`asr_provider: openai asr_google_credentials_env: 'BILIJUMP_TEST_CREDENTIALS'`,
		`asr_provider: google_cloud asr_api_key: private-value asr_google_credentials_env: 'BILIJUMP_TEST_CREDENTIALS' asr_api_url: 'https://asr.test/v2/projects/test/locations/us/recognizers/_:recognize'`,
		`asr_provider: gemini asr_api_key: private-value asr_language: en-US`,
		`asr_provider: google_cloud asr_api_key: private-value`,
		`asr_provider: google_cloud asr_api_url: 'https://asr.test/v2/projects/test/locations/us/recognizers/_:recognize'`,
		`asr_provider: google_cloud asr_api_key: private-value asr_api_url: 'https://asr.test/v2/projects/test/locations/us/recognizers/_:batchRecognize'`,
		`asr_provider: google_cloud asr_api_key: private-value asr_api_url: 'https://asr.test/v2/projects/test/locations/us/recognizers/_:recognize' asr_language: 'en_US'`,
	} {
		sections, err := config_parser.Parse(`bilijump { api_url:'https://model.test/chat' model:fixture ` + settings + ` }`)
		if err != nil {
			t.Fatal(err)
		}
		c, err := parseConfig(sections[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := c.validate(); err == nil || strings.Contains(err.Error(), "private-value") {
			t.Fatalf("invalid configuration or credential redaction: %v", err)
		}
	}
	c := asrTestConfig(t, "openai")
	c.ASRAPIURL = "http://127.0.0.1:8080/v1/audio/transcriptions"
	c.ASRAPIKey, c.ASRAPIKeyEnv = "", "BILIJUMP_TEST_ASR_KEY"
	t.Setenv(c.ASRAPIKeyEnv, "asr-secret")
	p := newTestPlugin(t, c)
	if p.conf.ASRAPIKey != "asr-secret" || p.conf.ASRModel != "whisper-1" {
		t.Fatal("missing ASR defaults or environment secret")
	}
	v := biliwire.Video{Aid: 100, CID: 200}
	before := p.taskKey("client", "", v)
	for _, change := range []func(*config){
		func(c *config) { c.ASRProvider = "" },
		func(c *config) { c.ASRAPIKey = "other" },
		func(c *config) { c.ASRModel = "other" },
		func(c *config) { c.ASRAPIURL += "/other" },
		func(c *config) { c.ASRMaxAudioBytes++ },
	} {
		copy := bilijump{conf: p.conf}
		change(&copy.conf)
		if copy.taskKey("client", "", v) == before {
			t.Fatal("ASR configurations shared a cache key")
		}
	}
	gemini := asrTestConfig(t, "gemini")
	gemini.ASRAPIURL = ""
	if err := gemini.validate(); err != nil || gemini.ASRAPIURL != "https://generativelanguage.googleapis.com/v1beta/interactions" || gemini.ASRModel != "gemini-3.5-transcribe" {
		t.Fatalf("invalid Gemini defaults: %v", err)
	}
	cloud := asrTestConfig(t, "google_cloud")
	if err := cloud.validate(); err != nil || cloud.ASRModel != "chirp_3" || cloud.ASRLanguage != "auto" {
		t.Fatalf("invalid Google Cloud defaults: %v", err)
	}
	auto := cloud.asrNamespace()
	cloud.ASRLanguage = "cmn-Hans-CN"
	if auto == cloud.asrNamespace() {
		t.Fatal("different recognition languages shared a cache key")
	}
}

func TestGoogleCloudCredentialsCacheIsolation(t *testing.T) {
	const envName = "BILIJUMP_TEST_GOOGLE_CREDENTIALS"
	key := func(envName, refresh, access string) string {
		t.Helper()
		t.Setenv(envName, fmt.Sprintf(`{"type":"authorized_user","client_id":"app","client_secret":"secret","refresh_token":%q,"access_token":%q}`, refresh, access))
		c := asrTestConfig(t, "google_cloud")
		c.ASRAPIKey, c.ASRGoogleCredentialsEnv = "", envName
		p := newTestPlugin(t, c)
		return p.taskKey("client", "", biliwire.Video{Aid: 100, CID: 200})
	}
	initial := key(envName, "grant-a", "token-1")
	if initial != key(envName+"_RENAMED", "grant-a", "token-2") {
		t.Fatal("access token rotation or renaming the environment variable invalidated the cache")
	}
	if initial == key(envName, "grant-b", "token-1") {
		t.Fatal("a different OAuth grant reused the cache")
	}
	static := newTestPlugin(t, asrTestConfig(t, "google_cloud"))
	if initial == static.taskKey("client", "", biliwire.Video{Aid: 100, CID: 200}) {
		t.Fatal("static and refreshable credentials shared a cache key")
	}
}
