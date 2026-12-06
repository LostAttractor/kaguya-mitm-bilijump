// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/session"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/config_parser"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	log "github.com/sirupsen/logrus"
	"google.golang.org/protobuf/encoding/protowire"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

var testBodyMemory = membuffer.NewBudget(256 << 20)

func decodeFixture(t testing.TB, raw []byte, h http.Header) ([]byte, error) {
	t.Helper()
	budget := membuffer.NewBudget(32 << 20)
	defer func() {
		if budget.Status().Used != 0 {
			t.Errorf("fixture retained codec memory: %+v", budget.Status())
		}
	}()
	view, err := membuffer.Copy(raw, budget)
	if err != nil {
		return nil, err
	}
	message, err := biliwire.ReadMessage(t.Context(), view, h)
	if err != nil {
		return nil, err
	}
	defer message.Close()
	return bytes.Clone(message.Payload()), nil
}

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	return f(r)
}

func testConfig(t *testing.T) config {
	t.Helper()
	sections, err := config_parser.Parse(`bilijump { cloud_cache: false api_url: 'https://model.test/v1/chat/completions' model: 'fixture' api_key: 'model-secret' }`)
	if err != nil {
		t.Fatal(err)
	}
	conf, err := parseConfig(sections[0])
	if err != nil {
		t.Fatal(err)
	}
	return conf
}

func newTestPlugin(t *testing.T, conf config) *bilijump {
	t.Helper()
	if err := conf.validate(); err != nil {
		t.Fatal(err)
	}
	p, err := newPlugin(t.Context(), conf, plugin.RuntimeServices{BodyMemory: testBodyMemory})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func startWorker(t *testing.T, p *bilijump, client *http.Client) func() {
	t.Helper()
	p.httpClient = client
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("worker did not stop")
		}
	})
	t.Cleanup(stop)
	return stop
}

func await(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for fixture")
	}
}

func jsonResponse(value any) *http.Response {
	raw, _ := json.Marshal(value)
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw))}
}

// A single recognition block, so default fixtures complete automatically.
// Tests about longer videos set their duration explicitly.
const fixtureDuration = 300

type modelInput struct {
	Title     string                      `json:"title"`
	Duration  float64                     `json:"duration"`
	Source    string                      `json:"transcript_source"`
	Subtitles []subtitle                  `json:"subtitles"`
	Parts     []transcriptPart            `json:"-"`
	Target    timeline.Segment            `json:"-"`
	Options   map[string]timeline.Segment `json:"-"`
	Prefix    string                      `json:"-"`
}

func decodeModelInput(raw []byte) (input modelInput, ok bool) {
	var request struct {
		Messages  []struct{ Role, Content string }
		Stream    *bool
		MaxTokens int `json:"max_completion_tokens"`
	}
	if json.Unmarshal(raw, &request) != nil || len(request.Messages) < 3 || request.Stream == nil || *request.Stream || request.MaxTokens != 8192 {
		return input, false
	}
	last := len(request.Messages) - 1
	for i, message := range request.Messages {
		role := "user"
		if i == 0 || i == last {
			role = "system"
		}
		if message.Role != role {
			return input, false
		}
	}
	var target struct {
		Target  timeline.Segment            `json:"target"`
		Options map[string]timeline.Segment `json:"context_options"`
	}
	var fields map[string]json.RawMessage
	if request.Messages[0].Content != recognitionPrompt || json.Unmarshal([]byte(request.Messages[1].Content), &input) != nil || json.Unmarshal([]byte(request.Messages[last].Content), &target) != nil || target.Options == nil {
		return input, false
	}
	if json.Unmarshal([]byte(request.Messages[last].Content), &fields) != nil || len(fields) != 2 || fields["target"] == nil || fields["context_options"] == nil {
		return input, false
	}
	clear(fields)
	if json.Unmarshal([]byte(request.Messages[1].Content), &fields) != nil || fields["title"] == nil || fields["duration"] == nil || fields["transcript_source"] == nil {
		return input, false
	}
	if input.Source == "bilibili" {
		if len(request.Messages) != 3 || len(fields) != 4 || fields["subtitles"] == nil || len(target.Options) != 0 || target.Target != (timeline.Segment{End: input.Duration}) {
			return input, false
		}
	} else {
		if input.Source == "" || len(fields) != 3 || last < 3 {
			return input, false
		}
		for _, message := range request.Messages[2:last] {
			var part transcriptPart
			clear(fields)
			if json.Unmarshal([]byte(message.Content), &part) != nil || json.Unmarshal([]byte(message.Content), &fields) != nil || len(fields) != 2 || fields["coverage"] == nil || fields["subtitles"] == nil || part.Window.Start < 0 || part.Window.End <= part.Window.Start || part.Window.End > input.Duration {
				return input, false
			}
			input.Parts = append(input.Parts, part)
			input.Subtitles = append(input.Subtitles, part.Subtitles...)
		}
		for direction, window := range target.Options {
			if direction != "before" && direction != "after" || window.Start < 0 || window.End <= window.Start || window.End > input.Duration {
				return input, false
			}
		}
	}
	input.Target, input.Options = target.Target, target.Options
	input.Prefix = request.Messages[0].Content + "\x00" + request.Messages[1].Content
	return input, true
}

// For model handlers: the input of the request being answered.
func requestModelInput(t *testing.T, r *http.Request) modelInput {
	t.Helper()
	body, err := r.GetBody()
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	raw, _ := io.ReadAll(body)
	input, ok := decodeModelInput(raw)
	if !ok {
		t.Fatalf("invalid model request: %s", raw)
	}
	return input
}

// Replaces the subtitle track of a client for videos longer than the default
// fixture with ten-second regular lines through duration seconds.
func withSubtitleTrack(client *http.Client, duration int) {
	base := client.Transport
	client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		response, err := base.RoundTrip(r) // Keeps the fixture's credential checks.
		if err != nil || r.URL.Hostname() != "aisubtitle.hdslb.com" {
			return response, err
		}
		response.Body.Close()
		var lines []subtitle
		for at := 0; at < duration; at += 10 {
			lines = append(lines, subtitle{float64(at), float64(min(at+10, duration)), "regular content"})
		}
		return jsonResponse(map[string]any{"body": lines}), nil
	})
}

// Only the fixed Bilibili hosts and a synthetic model are reachable. This
// fixture exercises the entire pipeline without submitting real credentials.
func fixtureClient(t *testing.T, model func(*http.Request) (*http.Response, error), inspect func(*http.Request)) *http.Client {
	t.Helper()
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if inspect != nil {
			inspect(r)
		}
		switch r.URL.Hostname() {
		case "api.bilibili.com":
			if r.Header.Get("Authorization") != "" {
				t.Error("model credential leaked to Bilibili")
			}
			switch r.URL.Path {
			case "/x/web-interface/view":
				return jsonResponse(map[string]any{"code": 0, "data": map[string]any{"aid": 100, "cid": 200, "title": "fixture video", "duration": fixtureDuration, "pages": []any{map[string]any{"cid": 200, "duration": fixtureDuration}, map[string]any{"cid": 201, "duration": fixtureDuration}}}}), nil
			case "/x/player/wbi/v2":
				return jsonResponse(map[string]any{"code": 0, "data": map[string]any{"subtitle": map[string]any{"subtitles": []any{map[string]string{"subtitle_url": "//aisubtitle.hdslb.com/fixture.json"}}}}}), nil
			}
		case "aisubtitle.hdslb.com":
			if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
				t.Error("credentials leaked to subtitle CDN")
			}
			return jsonResponse(map[string]any{"body": []subtitle{{0, 10, "regular content"}, {10, 20, "sponsor promotion"}, {20, fixtureDuration, "regular content"}}}), nil
		case "model.test":
			if r.Method != "POST" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "Bearer model-secret" {
				t.Error("unexpected model headers")
			}
			raw, _ := io.ReadAll(r.Body)
			if input, ok := decodeModelInput(raw); bytes.Contains(raw, []byte("SESSDATA")) || !ok || len(input.Subtitles) == 0 || input.Target.End <= input.Target.Start {
				t.Error("unexpected model input")
			}
			return model(r)
		}
		return nil, fmt.Errorf("unexpected fixture endpoint")
	})}
}

func modelResponse(content string) *http.Response {
	return jsonResponse(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": content}}}})
}

func frame(payload []byte, compressed bool) []byte {
	out := make([]byte, 5)
	if compressed {
		out[0] = 1
	}
	binary.BigEndian.PutUint32(out[1:], uint32(len(payload)))
	return append(out, payload...)
}

func zipped(raw []byte) []byte {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, _ = w.Write(raw)
	_ = w.Close()
	return b.Bytes()
}

func dmRequest(ctx context.Context, cid, index uint64) *http.Request {
	var raw []byte
	for _, field := range [][2]uint64{{1, 100}, {2, cid}, {3, 1}, {4, index}, {99, 42}} {
		raw = biliwire.AppendNumber(raw, protowire.Number(field[0]), field[1])
	}
	r, _ := http.NewRequestWithContext(ctx, "POST", "https://grpc.biliapi.net"+dmSegmentPath, bytes.NewReader(frame(zipped(raw), true)))
	r.Header.Set("Content-Type", "application/grpc")
	r.Header.Set("Grpc-Encoding", "gzip")
	return r
}

func dmResponse() *http.Response {
	// Keep a normal element and an unknown top-level field byte-for-byte.
	elem := biliwire.AppendString(nil, 7, "ordinary danmaku")
	payload := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), elem)
	payload = biliwire.AppendNumber(payload, 99, 42)
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}, "Grpc-Encoding": {"gzip"}, "Content-Encoding": {"gzip"}, "Etag": {"old"}}, Trailer: http.Header{"Grpc-Status": {"0"}, "Fixture-Trailer": {"keep"}}, Body: io.NopCloser(bytes.NewReader(zipped(frame(zipped(payload), true))))}
}

func callMobile(t *testing.T, p *bilijump, r *http.Request, next func(*http.Request) (*http.Response, error)) *http.Response {
	t.Helper()
	if next == nil {
		next = func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			defer r.Body.Close()
			if _, err := decodeFixture(t, raw, r.Header); err != nil {
				t.Error("request body was not preserved")
			}
			return dmResponse(), nil
		}
	}
	response, err := callHTTP(t, p, plugin.Flow{Source: netip.MustParseAddrPort("192.0.2.1:1234")}, r, next)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func callHTTP(t *testing.T, p *bilijump, flow plugin.Flow, raw *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	t.Helper()
	request, forward := plugin.NewHostHTTPRequest(raw, plugin.HTTPRequestOptions{Budget: p.budget})
	defer request.Body().Close()
	logger := p.log
	if logger == nil {
		silent := log.New()
		silent.SetOutput(io.Discard)
		logger = log.NewEntry(silent)
	}
	ex := (&plugin.HTTPExchange{Request: request, Flow: flow}).WithStep("", logger, nil)
	response, err := p.handleHTTP(raw.Context(), ex, func(_ context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
		wire, err := forward()
		if err != nil {
			return nil, err
		}
		response, err := next(wire)
		if err != nil {
			return nil, err
		}
		return e.NewResponse(response), nil
	})
	if err != nil {
		return nil, err
	}
	wire, _, err := plugin.TakeHTTPResponse(response)
	if err != nil {
		response.Close()
	}
	return wire, err
}

func takeResponse(t *testing.T, response *plugin.HTTPResponse) *http.Response {
	t.Helper()
	wire, _, err := plugin.TakeHTTPResponse(response)
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

func hasCue(t *testing.T, response *http.Response) bool {
	t.Helper()
	raw, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	payload, err := decodeFixture(t, raw, response.Header)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(payload, []byte("ordinary danmaku")) || !bytes.Contains(payload, biliwire.AppendNumber(nil, 99, 42)) || response.Trailer.Get("Fixture-Trailer") != "keep" {
		t.Fatal("original fields or trailers changed")
	}
	return bytes.Contains(payload, []byte("airborne:20000"))
}

func TestAsyncSingleflightAndCachedMobileCues(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	startWorker(t, p, fixtureClient(t, func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		return modelResponse(`{"ads":[{"start_time":10,"end_time":20}]}`), nil
	}, nil))
	if hasCue(t, callMobile(t, p, dmRequest(context.Background(), 200, 1), nil)) {
		t.Fatal("injected pending result")
	}
	await(t, entered)
	state := p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
	var requests sync.WaitGroup
	for range 12 {
		requests.Go(func() {
			if hasCue(t, callMobile(t, p, dmRequest(context.Background(), 200, 1), nil)) {
				t.Error("pending result unexpectedly ready")
			}
		})
	}
	returned := make(chan struct{})
	go func() { requests.Wait(); close(returned) }()
	await(t, returned)
	if calls.Load() != 1 {
		t.Fatal("same video started duplicate model tasks")
	}
	close(release)
	await(t, state.done)
	response := callMobile(t, p, dmRequest(context.Background(), 200, 1), nil)
	if !hasCue(t, response) || response.Header.Get("Content-Encoding") != "" || response.Header.Get("Etag") != "" {
		t.Fatal("cached result not injected or stale body headers retained")
	}
	if hasCue(t, callMobile(t, p, dmRequest(context.Background(), 200, 2), nil)) {
		t.Fatal("cue inserted into the wrong six-minute segment")
	}
}

func TestRequestCancellationDoesNotCancelRecognition(t *testing.T) {
	conf := testConfig(t)
	p := newTestPlugin(t, conf)
	entered, release := make(chan struct{}), make(chan struct{})
	startWorker(t, p, fixtureClient(t, func(r *http.Request) (*http.Response, error) {
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		return modelResponse(`{"ads":[{"start_time":10,"end_time":20}]}`), nil
	}, nil))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	response := callMobile(t, p, dmRequest(ctx, 200, 1), func(*http.Request) (*http.Response, error) {
		await(t, entered)
		cancel()
		return dmResponse(), nil
	})
	if hasCue(t, response) {
		t.Fatal("canceled request got a pending cue")
	}
	if hasCue(t, callMobile(t, p, dmRequest(t.Context(), 200, 1), nil)) {
		t.Fatal("pending model supplied a cue")
	}
	state := p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
	close(release)
	await(t, state.done)
	if !hasCue(t, callMobile(t, p, dmRequest(context.Background(), 200, 1), nil)) {
		t.Fatal("request cancellation canceled shared recognition")
	}
}

func TestQueuedRecognitionDoesNotDelayDanmaku(t *testing.T) {
	conf := testConfig(t)
	p := newTestPlugin(t, conf)
	// A queued job must not delay the response or consume its original body.
	done := make(chan struct{})
	go func() {
		defer close(done)
		if hasCue(t, callMobile(t, p, dmRequest(context.Background(), 200, 1), nil)) {
			t.Error("pending task supplied a cue")
		}
	}()
	await(t, done)
}

func TestQueueBoundAndShutdown(t *testing.T) {
	conf := testConfig(t)
	conf.Workers, conf.QueueSize, conf.CacheEntries = 1, 1, 2
	p := newTestPlugin(t, conf)
	entered := make(chan struct{})
	stop := startWorker(t, p, fixtureClient(t, func(r *http.Request) (*http.Response, error) {
		close(entered)
		<-r.Context().Done()
		return nil, r.Context().Err()
	}, nil))
	first := p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 200})
	await(t, entered)
	second := p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 201})
	if first == nil || second == nil || p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 202}) != nil || p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 200}) != first {
		t.Fatal("queue capacity or singleflight contract violated")
	}
	stop()
	await(t, first.done)
	await(t, second.done)
	if p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 200}) != nil {
		t.Fatal("stopped worker accepted work")
	}
}

func TestCookieIsolationAndPersistentResults(t *testing.T) {
	conf := testConfig(t)
	conf.CacheFile = filepath.Join(t.TempDir(), "cache.json")
	p := newTestPlugin(t, conf)
	var seenMu sync.Mutex
	seen := make(map[string]bool)
	stop := startWorker(t, p, fixtureClient(t, func(*http.Request) (*http.Response, error) {
		return modelResponse(`{"ads":[]}`), nil
	}, func(r *http.Request) {
		if r.URL.Path == "/x/web-interface/view" {
			seenMu.Lock()
			seen[r.Header.Get("Cookie")] = true
			seenMu.Unlock()
		}
	}))
	for _, client := range []string{"client-a", "client-b", "anonymous"} {
		r, _ := http.NewRequest("GET", "https://www.bilibili.com/", nil)
		if client != "anonymous" {
			r.Header.Set("Cookie", "SESSDATA="+client+"; unrelated=drop")
		}
		p.cookies.SelectFor(client, r)
		if client != "anonymous" {
			r.Header.Set("Cookie", "buvid3=fixture-device")
			if !session.HasSession(p.cookies.SelectFor(client, r)) {
				t.Fatal("device-only request discarded the client login")
			}
		}
		r.Header.Del("Cookie")
		cookie := p.cookies.SelectFor(client, r)
		state := p.enqueue(client, cookie, biliwire.Video{Aid: 100, CID: 200})
		await(t, state.done)
	}
	stop()
	if snapshot := p.Report().(report); snapshot.Cached != 3 || len(snapshot.Tasks) != 1 || len(snapshot.Tasks[0].Contexts) != 3 {
		t.Fatalf("client tasks must stay isolated but share one video row: %+v", snapshot)
	}
	seenMu.Lock()
	if !seen["SESSDATA=client-a"] || !seen["SESSDATA=client-b"] || !seen[""] || len(seen) != 3 {
		t.Error("cookies crossed client boundaries")
	}
	seenMu.Unlock()
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(conf.CacheFile)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("SESSDATA")) || bytes.Contains(raw, []byte("client-a")) || bytes.Contains(raw, []byte("model-secret")) || bytes.Contains(raw, []byte("regular content")) {
		t.Fatal("cache contains credentials, client identities or subtitles")
	}
	info, _ := os.Stat(conf.CacheFile)
	if info.Mode().Perm() != 0600 {
		t.Fatal("cache has unexpected permissions")
	}
	reloaded := newTestPlugin(t, conf)
	state := reloaded.enqueue("client-a", "SESSDATA=client-a", biliwire.Video{Aid: 100, CID: 200})
	if !state.finished() || state.State != stateSuccess || len(state.ads) != 0 || len(reloaded.queue) != 0 {
		t.Fatal("successful no-ad result was not restored")
	}
	conf.Model = "different-model"
	changed := newTestPlugin(t, conf)
	if changed.enqueue("client-a", "SESSDATA=client-a", biliwire.Video{Aid: 100, CID: 200}).finished() {
		t.Fatal("cache crossed model configuration boundaries")
	}
}

func TestObservedPlayerRetainsSubtitleWithoutQueueingModel(t *testing.T) {
	conf := testConfig(t)
	p := newTestPlugin(t, conf)
	r, _ := http.NewRequest("GET", "https://api.bilibili.com/x/player/wbi/v2?aid=100&cid=200", nil)
	r.Header.Set("Cookie", "SESSDATA=fixture")
	response := jsonResponse(map[string]any{"code": 0, "data": map[string]any{"aid": 100, "cid": 200, "subtitle": map[string]any{"subtitles": []any{map[string]string{"subtitle_url": "//aisubtitle.hdslb.com/fixture.json"}}}}})
	original, _ := io.ReadAll(response.Body)
	response.Body = io.NopCloser(bytes.NewReader(original))
	out, err := callHTTP(t, p, plugin.Flow{Source: netip.MustParseAddrPort("192.0.2.1:1234")}, r, func(*http.Request) (*http.Response, error) { return response, nil })
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(out.Body)
	out.Body.Close()
	if !bytes.Equal(raw, original) || len(p.queue) != 0 {
		t.Fatal("player response changed or observation queued paid recognition")
	}
	video := biliwire.Video{Aid: 100, CID: 200}
	observed := p.entries[p.taskKey("192.0.2.1", "SESSDATA=fixture", video)]
	if observed == nil || observed.State != stateObserved || observed.subtitleURL != "https://aisubtitle.hdslb.com/fixture.json" {
		t.Fatalf("observation did not retain the subtitle URL: %+v", observed)
	}
	state := p.enqueue("192.0.2.1", "SESSDATA=fixture", video)
	if len(p.queue) != 1 || state.State != stateQueued || state.subtitleURL != observed.subtitleURL {
		t.Fatal("explicit recognition did not queue the observed video with its subtitle URL")
	}
	startWorker(t, p, fixtureClient(t, func(*http.Request) (*http.Response, error) { return modelResponse(`{"ads":[]}`), nil }, func(r *http.Request) {
		if r.URL.Path == "/x/player/wbi/v2" {
			t.Error("observed subtitle URL was unnecessarily fetched again")
		}
	}))
	await(t, state.done)
	if state.State != stateSuccess {
		t.Fatal("observed subtitle recognition failed")
	}
}
