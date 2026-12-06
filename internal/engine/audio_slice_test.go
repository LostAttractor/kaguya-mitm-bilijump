// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

// fixtureM4A 生成真实 AAC，每 30 秒递增 440 Hz，供切片及上传测试复用。
func fixtureM4A(t *testing.T, duration float64) []byte {
	t.Helper()
	return fixtureM4ALayout(t, duration, "+faststart")
}

func fixtureM4ALayout(t *testing.T, duration float64, flags string) []byte {
	t.Helper()
	return generateM4AFixture(t, flags, "-threads", "1", "-f", "lavfi",
		"-i", fmt.Sprintf("aevalsrc=0.3*sin(2*PI*(440+440*floor(t/30))*t):s=16000:d=%f", duration),
		"-c:a", "aac", "-b:a", "64k")
}

func generateM4AFixture(t *testing.T, flags string, options ...string) []byte {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("real AAC integration test requires ffmpeg")
	}
	path := filepath.Join(t.TempDir(), "fixture.m4a")
	args := append([]string{"-nostdin", "-hide_banner", "-loglevel", "error"}, options...)
	args = append(args, "-threads", "1", "-movflags", flags, path)
	cmd := exec.CommandContext(t.Context(), ffmpeg, args...)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate AAC fixture: %v: %s", err, output)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// serveAudioRange 模拟 runtime transport，不监听网络，也不接受整轨请求。
func serveAudioRange(r *http.Request, data []byte) *http.Response {
	var start, end int64
	_, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end)
	if r.Method != http.MethodGet || err != nil || start < 0 || end < start || end >= int64(len(data)) {
		return &http.Response{StatusCode: http.StatusRequestedRangeNotSatisfiable, Header: make(http.Header), Body: http.NoBody}
	}
	body := data[start : end+1]
	return &http.Response{
		StatusCode:    http.StatusPartialContent,
		Header:        http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", start, end, len(data))}, "Etag": {`"fixture"`}},
		ContentLength: int64(len(body)), Body: io.NopCloser(bytes.NewReader(body)),
	}
}

func audioRangeClient(data []byte) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return serveAudioRange(r, data), nil
	})}
}

func TestSliceAudioRealSeekAndLayouts(t *testing.T) {
	for _, tc := range []struct{ name, flags string }{{"moov first", "+faststart"}, {"moov last", "0"}} {
		t.Run(tc.name, func(t *testing.T) {
			data := fixtureM4ALayout(t, 180, tc.flags)
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			var downloaded, requests atomic.Int64
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Accept-Encoding") != "identity" {
					t.Error("CDN request leaked credentials or enabled compression")
				}
				resp := serveAudioRange(r, data)
				downloaded.Add(resp.ContentLength)
				requests.Add(1)
				return resp, nil
			})}
			window := timeline.Segment{Start: 121, End: 124}
			view, err := p.sliceAudio(t.Context(), p.audioSource(client, "https://audio.bilivideo.com/fixture?secret=private-token"), window)
			if err != nil {
				t.Fatal(err)
			}
			assertSliceWAV(t, view.Bytes(), 3, 2200)
			view.Close()
			if downloaded.Load() >= int64(len(data)) || downloaded.Load() > int64(p.conf.ASRMaxAudioBytes) || requests.Load() >= audioRangeRequests {
				t.Fatalf("not an on-demand seek: read=%d size=%d requests=%d", downloaded.Load(), len(data), requests.Load())
			}
			if p.budget.Status().Used != 0 {
				t.Fatal("slice leaked memory budget")
			}
			t.Logf("read %d of %d source bytes using %d requests", downloaded.Load(), len(data), requests.Load())
		})
	}
}

func assertSliceWAV(t *testing.T, data []byte, duration, frequency float64) {
	t.Helper()
	want := 44 + int(math.Round(duration*audioSampleRate))*2
	if len(data) != want || string(data[:4]) != "RIFF" || string(data[8:16]) != "WAVEfmt " ||
		binary.LittleEndian.Uint32(data[4:]) != uint32(len(data)-8) || binary.LittleEndian.Uint32(data[40:]) != uint32(len(data)-44) ||
		binary.LittleEndian.Uint16(data[20:]) != 1 || binary.LittleEndian.Uint16(data[22:]) != 1 || binary.LittleEndian.Uint32(data[24:]) != audioSampleRate || binary.LittleEndian.Uint16(data[34:]) != 16 {
		t.Fatalf("invalid WAV, length=%d expected=%d", len(data), want)
	}
	if frequency == 0 {
		return
	}
	// 跳过编码边缘，用实际 PCM 的过零频率检验 seek 的绝对位置。
	start, end := audioSampleRate/4, min((len(data)-44)/2, audioSampleRate*5/4)
	crossings := 0
	for i := start + 1; i < end; i++ {
		a := int16(binary.LittleEndian.Uint16(data[44+2*(i-1):]))
		b := int16(binary.LittleEndian.Uint16(data[44+2*i:]))
		if a <= 0 && b > 0 {
			crossings++
		}
	}
	got := float64(crossings) * audioSampleRate / float64(end-start)
	if math.Abs(got-frequency) > 5 {
		t.Fatalf("wrong seek tone: got %.1f Hz want %.1f", got, frequency)
	}
}

func TestSliceAudioSixMinuteWAV(t *testing.T) {
	data := fixtureM4A(t, 360)
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	client := audioRangeClient(data)
	view, err := p.sliceAudio(t.Context(), p.audioSource(client, "https://audio.bilivideo.com/fixture"), timeline.Segment{End: 360})
	if err != nil {
		t.Fatal(err)
	}
	assertSliceWAV(t, view.Bytes(), 360, 440)
	view.Close()
	if p.budget.Status().Used != 0 {
		t.Fatal("WAV leaked memory budget")
	}
}

func TestAudioRangeValidationAndBudget(t *testing.T) {
	data := bytes.Repeat([]byte("a"), 64)
	for _, tc := range []struct {
		name   string
		mutate func(*http.Response)
	}{
		{"ignored range", func(r *http.Response) { r.StatusCode = 200 }},
		{"redirect", func(r *http.Response) { r.StatusCode = 302; r.Header.Set("Location", "https://private.test/") }},
		{"wrong start", func(r *http.Response) { r.Header.Set("Content-Range", "bytes 1-8/64") }},
		{"wrong end", func(r *http.Response) { r.Header.Set("Content-Range", "bytes 0-8/64") }},
		{"unknown size", func(r *http.Response) { r.Header.Set("Content-Range", "bytes 0-7/*") }},
		{"bad size", func(r *http.Response) { r.Header.Set("Content-Range", "bytes 0-7/7") }},
		{"wrong length", func(r *http.Response) { r.ContentLength = 9 }},
		{"compressed", func(r *http.Response) { r.Header.Set("Content-Encoding", "gzip") }},
		{"truncated", func(r *http.Response) { r.Body = io.NopCloser(strings.NewReader("short")) }},
		{"overflow", func(r *http.Response) {
			r.ContentLength = -1
			r.Body = io.NopCloser(strings.NewReader("private response body"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			var requests int
			var closed atomic.Int32
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				resp := serveAudioRange(r, data)
				tc.mutate(resp)
				resp.Body = &countClosedBody{ReadCloser: resp.Body, closed: &closed}
				return resp, nil
			})}
			source := p.audioSource(client, "https://audio.bilivideo.com/fixture?private-token")
			view, err := source.fetch(t.Context(), 0, 7)
			view.Close()
			if err == nil || strings.Contains(err.Error(), "private") {
				t.Fatalf("unsafe or missing error: %v", err)
			}
			if requests != 1 || closed.Load() != 1 || p.budget.Status().Used != 0 {
				t.Fatal("range response or budget leaked")
			}
		})
	}
	for _, tc := range []struct{ change, field string }{
		{"size", "size"}, {"etag", "etag"}, {"missing etag", "etag_removed"}, {"weak etag", "etag"},
	} {
		t.Run("changed "+tc.change, func(t *testing.T) {
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			calls := 0
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				resp := serveAudioRange(r, data)
				calls++
				if calls == 2 {
					if r.Header.Get("If-Match") != `"fixture"` {
						t.Error("missing object precondition")
					}
					switch tc.change {
					case "size":
						resp.Header.Set("Content-Range", "bytes 8-15/65")
					case "etag":
						resp.Header.Set("ETag", `"changed"`)
					case "missing etag":
						resp.Header.Del("ETag")
					case "weak etag":
						resp.Header.Set("ETag", `W/"fixture"`)
					}
				}
				return resp, nil
			})}
			s := p.audioSource(client, "https://audio.bilivideo.com/fixture")
			v, err := s.fetch(t.Context(), 0, 7)
			v.Close()
			if err != nil {
				t.Fatal(err)
			}
			v, err = s.fetch(t.Context(), 8, 15)
			v.Close()
			if err == nil || !strings.Contains(err.Error(), "fields="+tc.field) || strings.Contains(err.Error(), `"changed"`) || p.budget.Status().Used != 0 {
				t.Fatalf("object change lacked safe diagnostics or leaked budget: %v", err)
			}
		})
	}
}

func TestAudioETagKind(t *testing.T) {
	for _, tc := range []struct{ tag, kind string }{
		{"", "absent"}, {`"opaque"`, "strong"}, {`""`, "strong"}, {`"*"`, "strong"},
		{`"a,b"`, "strong"}, {"\"\xff\"", "strong"}, {`"a\b"`, "strong"},
		{`W/"opaque"`, "weak"}, {`W/""`, "weak"},
		{"*", "invalid"}, {"opaque", "invalid"}, {`w/"opaque"`, "invalid"},
		{`"a", "b"`, "invalid"}, {`"a\"b"`, "invalid"}, {`"a b"`, "invalid"},
		{"\"a\tb\"", "invalid"}, {"\"a\x7fb\"", "invalid"}, {`"a`, "invalid"},
		{`"a" `, "invalid"}, {"W/", "invalid"},
	} {
		if got := audioETagKind(tc.tag); got != tc.kind {
			t.Errorf("tag %q: got %s, want %s", tc.tag, got, tc.kind)
		}
	}
}

func TestAudioRangeValidatorSemantics(t *testing.T) {
	const before = "Sun, 06 Nov 1994 08:49:37 GMT"
	const after = "Sun, 06 Nov 1994 08:49:38 GMT"
	for _, tc := range []struct {
		name, beforeTag, afterTag, kind, beforeDate, afterDate, field string
	}{
		{"strong changed date", `"private-etag"`, `"private-etag"`, "strong", before, after, ""},
		{"strong added date", `"private-etag"`, `"private-etag"`, "strong", "", after, ""},
		{"strong removed date", `"private-etag"`, `"private-etag"`, "strong", before, "", ""},
		{"strong invalid date", `"private-etag"`, `"private-etag"`, "strong", before, "private-date", ""},
		{"weak changed date", `W/"private-etag"`, `W/"private-etag"`, "weak", before, after, ""},
		{"absent changed date across CDN slices", "", "", "absent", before, after, ""},
		{"absent earlier date across CDN slices", "", "", "absent", after, before, ""},
		{"absent added date", "", "", "absent", "", after, ""},
		{"absent removed date", "", "", "absent", before, "", ""},
		{"invalid changed date", "", "", "absent", "private-date", "private-other-date", ""},
		{"no validators", "", "", "absent", "", "", ""},
		{"weak tag only", `W/"private-etag"`, `W/"private-etag"`, "weak", "", "", ""},
		{"wildcard not strong", "*", "*", "invalid", before, after, ""},
		{"unquoted not strong", "private-etag", "private-etag", "invalid", before, after, ""},
		{"tag list not strong", `"private-etag", "another"`, `"private-etag", "another"`, "invalid", before, after, ""},
		{"etag added", "", `"private-etag"`, "absent", before, after, "etag_added"},
		{"etag removed", `"private-etag"`, "", "strong", before, before, "etag_removed"},
		{"weak etag changed", `W/"private-etag"`, `W/"other-etag"`, "weak", before, before, "etag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			var calls int
			var closed atomic.Int32
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				resp := serveAudioRange(r, bytes.Repeat([]byte("a"), 64))
				resp.Header.Del("ETag")
				tag := tc.beforeTag
				modified := tc.beforeDate
				calls++
				if calls == 1 {
					if r.Header.Get("If-Match") != "" || r.Header.Get("If-Unmodified-Since") != "" {
						t.Error("first request fabricated a precondition")
					}
				} else {
					tag = tc.afterTag
					modified = tc.afterDate
					match := ""
					if tc.kind == "strong" {
						match = tc.beforeTag
					}
					if r.Header.Get("If-Match") != match || r.Header.Get("If-Unmodified-Since") != "" {
						t.Error("incorrect validator precondition")
					}
				}
				if tag != "" {
					resp.Header.Set("ETag", tag)
				}
				if modified != "" {
					resp.Header.Set("Last-Modified", modified)
				}
				resp.Body = &countClosedBody{ReadCloser: resp.Body, closed: &closed}
				return resp, nil
			})}
			source := p.audioSource(client, "https://audio.bilivideo.com/fixture?private-url")
			view, err := source.fetch(t.Context(), 0, 7)
			view.Close()
			if err != nil {
				t.Fatal(err)
			}
			view, err = source.fetch(t.Context(), 8, 15)
			view.Close()
			wantBytes := int64(16)
			if tc.field == "" {
				if err != nil {
					t.Fatalf("valid range sequence rejected: %v", err)
				}
			} else {
				wantBytes = 8
				if err == nil {
					t.Fatal("changed ETag validator accepted")
				}
				for _, want := range []string{"fields=" + tc.field, "etag=" + tc.kind, "range=8-15", "requests=2 bytes=8"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("missing diagnostic %q: %v", want, err)
					}
				}
				if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "1994") {
					t.Fatal("validator or URL leaked in diagnostics")
				}
			}
			if calls != 2 || closed.Load() != 2 || source.downloaded != wantBytes || p.budget.Status().Used != 0 {
				t.Fatalf("range accounting or ownership: calls=%d closed=%d bytes=%d budget=%+v", calls, closed.Load(), source.downloaded, p.budget.Status())
			}
		})
	}
}

type countClosedBody struct {
	io.ReadCloser
	closed *atomic.Int32
}

func (b *countClosedBody) Close() error { b.closed.Add(1); return b.ReadCloser.Close() }

func TestAudioRangeCredentialsAndLimits(t *testing.T) {
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	jar, _ := cookiejar.New(nil)
	u, _ := url.Parse("https://audio.bilivideo.com/fixture")
	jar.SetCookies(u, []*http.Cookie{{Name: "SESSDATA", Value: "private"}})
	var calls int
	client := &http.Client{Jar: jar, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("credentials leaked")
		}
		return serveAudioRange(r, bytes.Repeat([]byte("a"), 64)), nil
	})}
	for _, tc := range []struct {
		name     string
		bytes    int64
		requests int
		budget   int64
	}{
		{"bytes", 8, 0, 1 << 20}, {"requests", 1024, audioRangeRequests, 1 << 20}, {"memory", 1024, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p.budget = membuffer.NewBudget(tc.budget)
			s := p.audioSource(client, u.String())
			s.limit = tc.bytes
			s.requests = tc.requests
			view, err := s.fetch(t.Context(), 0, 7)
			view.Close()
			if err == nil || p.budget.Status().Used != 0 || s.downloaded > s.limit {
				t.Fatal("range budget was not enforced or released")
			}
		})
	}
	p.budget = membuffer.NewBudget(1 << 20)
	s := p.audioSource(client, u.String())
	v, err := s.fetch(t.Context(), 0, 7)
	v.Close()
	if err != nil || calls != 2 || client.Jar != jar {
		t.Fatalf("isolated runtime client: %v calls=%d", err, calls)
	}
}

func TestAudioBridgeRangeSemantics(t *testing.T) {
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	data := bytes.Repeat([]byte("abcd"), 20000)
	client := audioRangeClient(data)
	s := p.audioSource(client, "https://audio.bilivideo.com/fixture")
	v, err := s.fetch(t.Context(), 0, 0)
	v.Close()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	local, closeBridge, err := s.bridge(ctx, cancel)
	if err != nil {
		t.Fatal(err)
	}
	defer closeBridge()
	localClient := &http.Client{Transport: &http.Transport{Proxy: nil}}
	defer localClient.CloseIdleConnections()
	for _, tc := range []struct {
		method, span        string
		code, start, length int
	}{
		{"GET", "", 200, 0, len(data)}, {"HEAD", "", 200, 0, len(data)}, {"HEAD", "bytes=3-42", 200, 0, len(data)},
		{"GET", "bytes=17-", 206, 17, len(data) - 17}, {"GET", "bytes=-11", 206, len(data) - 11, 11},
		{"GET", "bytes=3-42", 206, 3, 40}, {"GET", "bytes=79997-999999", 206, 79997, 3},
		{"GET", "bytes=80000-", 416, 0, 0}, {"GET", "bytes=1-2,3-4", 416, 0, 0},
		{"GET", "bytes=-0", 416, 0, 0}, {"GET", "bytes=4-3", 416, 0, 0}, {"POST", "", 405, 0, 0},
	} {
		t.Run(tc.method+tc.span, func(t *testing.T) {
			req, _ := http.NewRequestWithContext(t.Context(), tc.method, local, nil)
			req.Header.Set("Range", tc.span)
			resp, err := localClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || resp.StatusCode != tc.code {
				t.Fatalf("bridge response: code=%d err=%v", resp.StatusCode, err)
			}
			if tc.code == 200 || tc.code == 206 {
				if resp.ContentLength != int64(tc.length) {
					t.Fatalf("wrong full range length: %d", resp.ContentLength)
				}
				if tc.method != "HEAD" && !bytes.Equal(body, data[tc.start:tc.start+tc.length]) {
					t.Fatal("wrong range contents")
				}
			}
		})
	}
}

func TestSliceAudioFailureCleanup(t *testing.T) {
	data := fixtureM4A(t, 60)
	for _, name := range []string{"low upload limit", "CDN byte limit", "memory limit", "truncated media", "canceled", "deadline", "missing ffmpeg"} {
		t.Run(name, func(t *testing.T) {
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var bytesRead atomic.Int64
			var opened, closed atomic.Int32
			var once sync.Once
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				resp := serveAudioRange(r, data)
				if r.Header.Get("Range") != "bytes=0-0" {
					switch name {
					case "canceled":
						once.Do(cancel)
						<-r.Context().Done()
						return nil, r.Context().Err()
					case "deadline":
						<-r.Context().Done()
						return nil, r.Context().Err()
					case "truncated media":
						resp.Body = io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("x"), int(resp.ContentLength))))
					}
				}
				opened.Add(1)
				bytesRead.Add(resp.ContentLength)
				resp.Body = &countClosedBody{ReadCloser: resp.Body, closed: &closed}
				return resp, nil
			})}
			window := timeline.Segment{Start: 31, End: 32}
			switch name {
			case "low upload limit":
				p.conf.ASRMaxAudioBytes = 32000
			case "CDN byte limit":
				p.conf.ASRMaxAudioBytes = 32045
			case "memory limit":
				p.budget = membuffer.NewBudget(64)
			case "deadline":
				p.conf.TaskTimeout = 100 * time.Millisecond
			case "missing ffmpeg":
				t.Setenv("PATH", t.TempDir())
			}
			view, err := p.sliceAudio(ctx, p.audioSource(client, "https://audio.bilivideo.com/fixture?private-token"), window)
			view.Close()
			if err == nil || strings.Contains(err.Error(), "private") {
				t.Fatalf("unsafe or missing failure: %v", err)
			}
			if name == "canceled" && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if name == "deadline" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			if name == "low upload limit" || name == "missing ffmpeg" {
				if opened.Load() != 0 {
					t.Fatal("failed preflight performed network access")
				}
			}
			if opened.Load() != closed.Load() || bytesRead.Load() > int64(p.conf.ASRMaxAudioBytes) || p.budget.Status().Used != 0 {
				t.Fatalf("failure leaked resources: opened=%d closed=%d bytes=%d memory=%d", opened.Load(), closed.Load(), bytesRead.Load(), p.budget.Status().Used)
			}
		})
	}
}

func TestSliceAudioFragmentedWithoutIndexIsBounded(t *testing.T) {
	data := fixtureM4ALayout(t, 180, "empty_moov+frag_keyframe+default_base_moof+skip_trailer")
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	p.conf.ASRMaxAudioBytes = 256 << 10
	var downloaded atomic.Int64
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp := serveAudioRange(r, data)
		downloaded.Add(resp.ContentLength)
		return resp, nil
	})}
	view, err := p.sliceAudio(t.Context(), p.audioSource(client, "https://audio.bilivideo.com/fixture"), timeline.Segment{Start: 121, End: 124})
	if err == nil {
		assertSliceWAV(t, view.Bytes(), 3, 2200)
	}
	view.Close()
	if downloaded.Load() > int64(p.conf.ASRMaxAudioBytes) || downloaded.Load() >= int64(len(data)) || p.budget.Status().Used != 0 {
		t.Fatalf("unbounded fragmented scan: read=%d size=%d err=%v", downloaded.Load(), len(data), err)
	}
	t.Logf("fragmented seek: bytes=%d error=%v", downloaded.Load(), err)
}

func TestAudioHTTPRangeRejectsInvalidSyntax(t *testing.T) {
	for _, span := range []string{"bytes=+1-2", "bytes=1--2", "bytes=-", "bytes=0-1/10", "items=0-1", "bytes=0-" + strconv.FormatUint(math.MaxUint64, 10)} {
		if _, _, _, ok := audioHTTPRange(span, 100); ok {
			t.Errorf("accepted %q", span)
		}
	}
}

func TestSliceAudioSampleAlignment(t *testing.T) {
	data := fixtureM4A(t, 95)
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-threads", "1", "-i", "pipe:0", "-ac", "1", "-ar", "16000", "-f", "s16le", "pipe:1")
	cmd.Stdin = bytes.NewReader(data)
	full, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	client := audioRangeClient(data)
	for _, window := range []timeline.Segment{{Start: 0, End: 0.1}, {Start: 0.0125, End: 1.1}, {Start: 29.875, End: 30.125}, {Start: 93.1, End: 95}} {
		view, err := p.sliceAudio(t.Context(), p.audioSource(client, "https://audio.bilivideo.com/fixture"), window)
		if err != nil {
			t.Fatalf("window %+v: %v", window, err)
		}
		start := int(math.Round(window.Start*audioSampleRate)) * 2
		end := start + len(view.Bytes()) - 44
		if !bytes.Equal(view.Bytes()[44:], full[start:end]) {
			t.Errorf("window %+v did not preserve exact source sample alignment", window)
		}
		view.Close()
	}
	if p.budget.Status().Used != 0 {
		t.Fatal("sample alignment test leaked memory")
	}
}

func TestAudioBridgeDisconnectCancelsUpstream(t *testing.T) {
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	started := make(chan struct{})
	var closed atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Range") == "bytes=0-0" {
			return serveAudioRange(r, make([]byte, 65536)), nil
		}
		close(started)
		return &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {"bytes 0-32767/65536"}, "Etag": {`"fixture"`}}, ContentLength: 32768, Body: &countClosedBody{ReadCloser: deadlineBody{ctx: r.Context()}, closed: &closed}}, nil
	})}
	s := p.audioSource(client, "https://audio.bilivideo.com/fixture")
	v, err := s.fetch(t.Context(), 0, 0)
	v.Close()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	local, closeBridge, err := s.bridge(ctx, cancel)
	if err != nil {
		t.Fatal(err)
	}
	defer closeBridge()
	requestCtx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	localClient := &http.Client{Transport: &http.Transport{Proxy: nil}}
	defer localClient.CloseIdleConnections()
	done := make(chan error, 1)
	go func() {
		req, _ := http.NewRequestWithContext(requestCtx, "GET", local, nil)
		resp, err := localClient.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream request not started")
	}
	disconnect()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("disconnected request succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("disconnect did not cancel request")
	}
	// 显式关闭后断言，确保正在读取的响应体也已退出并归还预算。
	closeBridge()
	if closed.Load() != 1 || p.budget.Status().Used != 0 {
		t.Fatal("disconnect leaked upstream body or budget")
	}
}

func TestSliceAudioProcessIsolation(t *testing.T) {
	dir := t.TempDir()
	capture := filepath.Join(dir, "arguments")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$AUDIO_TEST_CAPTURE\"\nprintf '%s' \"$HTTP_PROXY$http_proxy$HTTPS_PROXY$https_proxy$ALL_PROXY$all_proxy$NO_PROXY$no_proxy$FFREPORT\" >> \"$AUDIO_TEST_CAPTURE\"\nprintf 'private-token signed-url stderr' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("AUDIO_TEST_CAPTURE", capture)
	for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy", "FFREPORT"} {
		t.Setenv(key, "private-proxy")
	}
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	client := audioRangeClient([]byte("fixture"))
	view, err := p.sliceAudio(t.Context(), p.audioSource(client, "https://audio.bilivideo.com/file?private-token"), timeline.Segment{Start: 3, End: 4})
	view.Close()
	if err == nil || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "stderr") {
		t.Fatalf("unsafe process failure: %v", err)
	}
	raw, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	args := string(raw)
	for _, required := range []string{"-nostdin\n", "-threads\n1\n", "-protocol_whitelist\nhttp,tcp\n", "-f\nmov\n", "-enable_drefs\n0\n", "-use_absolute_path\n0\n", "http://127.0.0.1:", "-f\ns16le\npipe:1"} {
		if !strings.Contains(args, required) {
			t.Errorf("missing process restriction %q", required)
		}
	}
	if strings.Contains(args, "private") || strings.Contains(args, "bilivideo") || p.budget.Status().Used != 0 {
		t.Fatal("process exposed CDN or proxy configuration, or leaked budget")
	}
}

func TestSliceAudioResamplesStereo(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			data := generateM4AFixture(t, "+faststart", "-f", "lavfi",
				"-i", fmt.Sprintf("sine=frequency=997:sample_rate=%d:duration=8", rate), "-ac", "2", "-c:a", "aac")
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			client := audioRangeClient(data)
			for _, window := range []timeline.Segment{{Start: 0, End: 8}, {Start: 3.125, End: 6.875}, {Start: 7, End: 8}} {
				view, err := p.sliceAudio(t.Context(), p.audioSource(client, "https://audio.bilivideo.com/fixture"), window)
				if err != nil {
					t.Fatalf("window %+v: %v", window, err)
				}
				assertSliceWAV(t, view.Bytes(), window.End-window.Start, 997)
				view.Close()
			}
			if p.budget.Status().Used != 0 {
				t.Fatal("stereo resampling leaked memory budget")
			}
		})
	}
}

type interruptedAudioProbe struct{}

func (interruptedAudioProbe) Read(p []byte) (int, error) {
	p[0] = 0
	return 1, io.ErrUnexpectedEOF
}

func TestAudioMirrorProbeFailureSharesDownloadBudget(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg required before audio probe")
	}
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	endpoints := []string{"https://first.bilivideo.com/fixture", "https://backup.bilivideo.cn/fixture"}
	for _, tc := range []struct {
		name      string
		byteLimit int64
		wantCalls int
	}{
		{"read failure tries backup", 3, 2},
		{"backup shares bytes already downloaded", 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Hostname() == "first.bilivideo.com" {
					return &http.Response{
						StatusCode:    http.StatusPartialContent,
						Header:        http.Header{"Content-Range": {"bytes 0-0/8"}},
						ContentLength: 1,
						Body:          io.NopCloser(interruptedAudioProbe{}),
					}, nil
				}
				return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
			})}
			source := p.audioSource(client, "")
			source.limit = tc.byteLimit
			view, err := p.sliceAudioCandidates(t.Context(), source, endpoints, timeline.Segment{End: 1}, false)
			view.Close()
			if err == nil || calls != tc.wantCalls || source.downloaded != 1 || source.requests != calls {
				t.Fatalf("err=%v, calls=%d, downloaded=%d, requests=%d", err, calls, source.downloaded, source.requests)
			}
		})
	}
}
