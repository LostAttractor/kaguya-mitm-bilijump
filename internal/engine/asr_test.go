// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"example.com/dae-mitm-bilijump/internal/biliwire"
	"example.com/dae-mitm-bilijump/internal/timeline"
	"github.com/daeuniverse/dae/pkg/config_parser"
	"github.com/daeuniverse/dae/pkg/membuffer"
)

var fixtureAudio = []byte("\x00\x00\x00\x18ftypM4A fixture audio")

func asrTestConfig(t *testing.T, provider string) config {
	c := testConfig(t)
	c.ASRProvider, c.ASRAPIKey = provider, "asr-secret"
	c.ASRAPIURL = "https://asr.test/v1/audio/transcriptions"
	if provider == "cloudflare" {
		c.ASRAPIURL = "https://asr.test/client/v4/accounts/fixture/ai/run"
	}
	return c
}

func rawASRResponse(raw string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw))}
}

func audioMetadataFixture() *http.Response {
	return rawASRResponse(`{"code":0,"data":{"aid":100,"cid":200,"timelength":720000,"dash":{"audio":[{"id":30216,"codecs":"mp4a.40.2","bandwidth":64000,"base_url":"https://audio.bilivideo.com/audio.m4s?secret=signed"}]}}}`)
}

func transcribeFixture(t *testing.T, p *bilijump, ctx context.Context, client *http.Client) ([]subtitle, error) {
	t.Helper()
	audio, err := membuffer.Copy(fixtureAudio, p.budget)
	if err != nil {
		t.Fatal(err)
	}
	defer audio.Close()
	return p.transcribe(ctx, client, audio, 720)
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
			_, err = p.transcribe(t.Context(), &http.Client{Transport: transport}, audio, 720)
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

func inspectTranscriptionRequest(t *testing.T, r *http.Request, c config) {
	t.Helper()
	if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer asr-secret" || r.Header.Get("Cookie") != "" || r.Header.Get("Referer") != "" {
		t.Error("transcription headers did not isolate credentials")
	}
	var audio []byte
	if c.ASRProvider == "openai" {
		if r.URL.String() != c.ASRAPIURL {
			t.Error("changed the configured complete transcription endpoint")
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			return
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
			return
		}
		defer file.Close()
		if header.Filename != "audio.m4a" || header.Header.Get("Content-Type") != "audio/mp4" {
			t.Error("missing M4A format metadata")
		}
		audio, _ = io.ReadAll(file)
	} else {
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
	if !bytes.Equal(audio, fixtureAudio) {
		t.Error("transcription did not receive the complete downloaded audio")
	}
}

func TestASRFallbackPipelineAndCloudWriteback(t *testing.T) {
	for _, provider := range []string{"openai", "cloudflare", "cloudflare-legacy"} {
		t.Run(provider, func(t *testing.T) {
			c := asrTestConfig(t, "openai")
			if strings.HasPrefix(provider, "cloudflare") {
				c = asrTestConfig(t, "cloudflare")
			}
			if provider == "cloudflare-legacy" {
				c.ASRModel = cloudflareWhisper
			}
			c.CloudCache, c.CloudWriteback, c.CloudAPIURL, c.CloudAPIKey = true, true, "https://cache.test/query", "cloud-secret"
			p := newTestPlugin(t, c)
			p.budget = membuffer.NewBudget(1 << 20)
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
					return rawASRResponse(string(fixtureAudio)), nil
				case r.URL.Hostname() == "asr.test":
					transcriptions.Add(1)
					inspectTranscriptionRequest(t, r, p.conf)
					result := `{"text":"sponsor promotion","segments":[{"start":10,"end":20,"text":"sponsor promotion"}]}`
					if provider == "cloudflare-legacy" {
						result = `{"text":"sponsor promotion","words":[{"start":10,"end":12,"word":"sponsor"},{"start":12,"end":14,"word":"promotion"}]}`
					}
					if c.ASRProvider == "cloudflare" {
						result = `{"success":true,"errors":[],"result":` + result + `}`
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
			if p.enqueue("client", "SESSDATA=secret-session", v) != state || transcriptions.Load() != 1 || models.Load() != 1 || writes.Load() != 1 {
				t.Fatal("successful ASR result was not cached")
			}
			stop()
			if p.budget.Status().Used != 0 {
				t.Fatal("ASR retained its audio/upload/response buffers")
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
		{"past video", "openai", `{"segments":[{"start":10,"end":722,"text":"ad"}]}`, "invalid_response"},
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
	for _, status := range []int{200, 302, 401, 429} {
		c := asrTestConfig(t, "openai")
		p := newTestPlugin(t, c)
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
				return rawASRResponse(string(fixtureAudio)), nil
			case r.URL.Hostname() == "asr.test":
				response := rawASRResponse(`{"text":"sponsor promotion without timestamps"}`)
				response.StatusCode = status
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
		stop()
		if state.Stage != "transcription" || state.State == stateSuccess || state.ads != nil || state.Source == "model" {
			t.Fatalf("failed transcription became an advertisement result: %+v", state.taskStatus)
		}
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
}
