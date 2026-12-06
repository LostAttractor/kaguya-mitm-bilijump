// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/config_parser"
)

func TestUnsupportedResponsesRemainByteIdentical(t *testing.T) {
	for _, name := range []string{"http-encoding", "grpc-encoding", "multiple-frames", "truncated", "invalid-protobuf", "nonzero-header", "nonzero-trailer", "oversize", "gzip-expansion", "already-injected"} {
		t.Run(name, func(t *testing.T) {
			response := dmResponse()
			raw, _ := io.ReadAll(response.Body)
			response.Body.Close()
			switch name {
			case "http-encoding":
				response.Header.Set("Content-Encoding", "br")
			case "grpc-encoding":
				response.Header.Set("Grpc-Encoding", "zstd")
			case "multiple-frames":
				raw = append(frame(nil, false), frame(nil, false)...)
				response.Header.Del("Content-Encoding")
			case "truncated":
				raw = []byte{0, 0, 0, 0, 1}
				response.Header.Del("Content-Encoding")
			case "invalid-protobuf":
				raw = frame([]byte{0xff}, false)
				response.Header.Del("Content-Encoding")
			case "nonzero-header":
				response.Header.Set("Grpc-Status", "7")
			case "nonzero-trailer":
				response.Trailer.Set("Grpc-Status", "7")
			case "oversize":
				raw = bytes.Repeat([]byte{42}, biliwire.MaxBody+100)
			case "gzip-expansion":
				raw = zipped(bytes.Repeat([]byte{42}, biliwire.MaxBody+100))
			case "already-injected":
				raw = frame(biliwire.Airborne(200, 12000, 20000, biliwire.AutomaticCueText), false)
				response.Header.Del("Content-Encoding")
			}
			response.Body = io.NopCloser(bytes.NewReader(raw))
			before := response.Header.Clone()
			controlled := plugin.NewHTTPResponse(response, testBodyMemory)
			injectResponse(controlled, 200, 1, []timeline.Segment{{Start: 10, End: 20}})
			response = takeResponse(t, controlled)
			got, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || !bytes.Equal(got, raw) || response.Header.Get("Etag") != before.Get("Etag") || response.Header.Get("Content-Encoding") != before.Get("Content-Encoding") {
				t.Fatal("fallback changed response bytes or headers")
			}
		})
	}
}

func TestMalformedRequestsDoNotCreateWork(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	malformed := [][]byte{{0, 0, 0}, frame([]byte{0xff}, false), frame(biliwire.AppendNumber(nil, 2, 200), false), bytes.Repeat([]byte{1}, (64<<10)+100)}
	for _, index := range []uint64{0, 241} {
		payload := biliwire.AppendNumber(biliwire.AppendNumber(biliwire.AppendNumber(biliwire.AppendNumber(nil, 1, 100), 2, 200), 3, 1), 4, index)
		malformed = append(malformed, frame(payload, false))
	}
	for _, raw := range malformed {
		r := dmRequest(context.Background(), 200, 1)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		r.Header.Del("Grpc-Encoding")
		response := callMobile(t, p, r, func(r *http.Request) (*http.Response, error) {
			got, _ := io.ReadAll(r.Body)
			r.Body.Close()
			if !bytes.Equal(got, raw) {
				t.Error("fallback lost request bytes")
			}
			return dmResponse(), nil
		})
		response.Body.Close()
	}
	if len(p.entries) != 0 || len(p.queue) != 0 {
		t.Fatal("invalid request created recognition work")
	}
}

func TestFailuresBackOffWithoutBecomingNoAdResults(t *testing.T) {
	for _, failure := range []string{"invalid-result", "no-subtitle", "timeout", "redirect", "wrong-page"} {
		t.Run(failure, func(t *testing.T) {
			conf := testConfig(t)
			conf.TaskTimeout = 30 * time.Millisecond
			p := newTestPlugin(t, conf)
			var calls atomic.Int32
			client := fixtureClient(t, func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				if failure == "timeout" {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				if failure == "redirect" {
					return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"https://unexpected.test/secret"}}, Body: http.NoBody}, nil
				}
				return modelResponse(`{"msg":"not a recognition result"}`), nil
			}, nil)
			transport := client.Transport
			client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Hostname() == "unexpected.test" {
					t.Error("worker followed a credential-bearing redirect")
				}
				if failure == "no-subtitle" && r.URL.Path == "/x/player/wbi/v2" {
					return jsonResponse(map[string]any{"code": -101}), nil
				}
				return transport.RoundTrip(r)
			})
			stop := startWorker(t, p, client)
			v := biliwire.Video{Aid: 100, CID: 200}
			if failure == "wrong-page" {
				v.CID = 999
			}
			first := p.enqueue("client", "", v)
			await(t, first.done)
			if first.State == stateSuccess || first.expires.IsZero() || p.enqueue("client", "", v) != first {
				t.Fatal("failure was treated as success or retried without backoff")
			}
			p.mu.Lock()
			first.expires = time.Now().Add(-time.Second)
			for i := range first.blocks {
				first.blocks[i].expires = first.expires
			}
			p.mu.Unlock()
			second := p.enqueueKey(p.taskKey("client", "", v), "", v, 0)
			if second == first {
				t.Fatal("expired failure did not allow retry")
			}
			await(t, second.done)
			stop()
			if (failure == "no-subtitle" || failure == "wrong-page") && calls.Load() != 0 {
				t.Fatal("model was called without a valid transcript")
			}
		})
	}
}

func TestSubtitleURLBoundary(t *testing.T) {
	for _, raw := range []string{"http://aisubtitle.hdslb.com/a", "https://hdslb.com.evil.test/a", "https://evil.test/a", "https://127.0.0.1/a", "https://user:secret@hdslb.com/a", "https://hdslb.com:8080/a"} {
		if _, ok := allowedSubtitle(raw); ok {
			t.Errorf("accepted subtitle URL %s", raw)
		}
	}
	if got, ok := allowedSubtitle("//aisubtitle.hdslb.com/a?token=signed"); !ok || got != "https://aisubtitle.hdslb.com/a?token=signed" {
		t.Fatal("rejected Bilibili subtitle URL")
	}
}

func TestConfigValidationKeepsSecretsOutOfErrors(t *testing.T) {
	for _, setting := range []string{"workers: 'private-value'", "unknown: 'private-value'", "model: 'private-value' model: 'again'", "nested { token: 'private-value' }"} {
		sections, err := config_parser.Parse("bilijump { " + setting + " }")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parseConfig(sections[0]); err == nil || strings.Contains(err.Error(), "private-value") {
			t.Fatalf("unexpected diagnostic: %v", err)
		}
	}
	conf := testConfig(t)
	conf.APIKey = ""
	conf.APIKeyEnv = "BILIJUMP_FIXTURE_KEY"
	conf.CookieEnv = "BILIJUMP_FIXTURE_COOKIE"
	t.Setenv(conf.APIKeyEnv, "env-key")
	t.Setenv(conf.CookieEnv, "SESSDATA=env-session")
	p := newTestPlugin(t, conf)
	if p.conf.APIKey != "env-key" || p.conf.Cookie != "SESSDATA=env-session" {
		t.Fatal("environment credentials were not resolved")
	}
	conf.APIKey = "inline-key"
	if err := conf.validate(); err == nil {
		t.Fatal("conflicting secret sources accepted")
	}
}

func TestCloudflareASRRejectsTrailingEmptyQuery(t *testing.T) {
	conf := asrTestConfig(t, "cloudflare")
	conf.ASRAPIURL = "https://api.cloudflare.com/client/v4/accounts/acct/ai/run?"
	if err := conf.validate(); err == nil {
		t.Fatal("cloudflare asr_api_url with trailing empty query was accepted")
	}
}

func TestParseRecognitionResponseCodeFences(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"plain", `{"ads":[{"start_time":10,"end_time":25}]}`},
		{"lf json", "```json\n{\"ads\":[{\"start_time\":10,\"end_time\":25}]}\n```"},
		{"crlf json", "```json\r\n{\"ads\":[{\"start_time\":10,\"end_time\":25}]}\r\n```"},
		{"uppercase JSON", "```JSON\n{\"ads\":[{\"start_time\":10,\"end_time\":25}]}\n```"},
		{"unlabeled fence", "```\n{\"ads\":[{\"start_time\":10,\"end_time\":25}]}\n```"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ads, need, err := parseRecognitionResponse(tc.content)
			if err != nil || need != nil || len(ads) != 1 || ads[0].Start != 10 || ads[0].End != 25 {
				t.Fatalf("parseRecognitionResponse(%q): ads=%+v need=%v err=%v", tc.content, ads, need, err)
			}
		})
	}
}
