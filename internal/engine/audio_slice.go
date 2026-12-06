// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

const (
	audioRangeChunk    = 32 << 10
	audioRangeRequests = 1024
	audioSampleRate    = 16000
	wavHeaderSize      = 44
)

func shouldRetryAudioMirror(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || errors.Is(err, membuffer.ErrBudgetExhausted) {
		return false
	}
	if detail, ok := errors.AsType[*failure](err); ok {
		if detail.kind == "audio_too_large" || strings.Contains(detail.message, "ffmpeg is required") || strings.Contains(detail.message, "ffprobe is required") {
			return false
		}
	}
	return true
}

func (p *bilijump) sliceAudioCandidates(ctx context.Context, source *audioRangeSource, endpoints []string, window timeline.Segment, hasFallback bool) (*membuffer.View, error) {
	var lastErr error
	for i, endpoint := range endpoints {
		attemptCtx := ctx
		var cancel context.CancelFunc
		if i < len(endpoints)-1 || hasFallback {
			remaining := p.conf.TaskTimeout
			if deadline, ok := ctx.Deadline(); ok {
				remaining = time.Until(deadline)
			}
			if perMirror := min(remaining/2, 20*time.Second); perMirror > 0 {
				attemptCtx, cancel = context.WithTimeout(ctx, perMirror)
			}
		}
		// The previous bridge has stopped. Reset object identity but retain the window's read budget.
		source.endpoint, source.size, source.etag = endpoint, 0, ""
		view, err := p.sliceAudio(attemptCtx, source, window)
		if cancel != nil {
			cancel()
		}
		if err == nil {
			return view, nil
		}
		lastErr = err
		if !shouldRetryAudioMirror(ctx, err) {
			break
		}
	}
	return nil, lastErr
}

// sliceAudio 只返回样本数经过验证的完整窗口；真实 CDN 地址从不传给子进程。
func (p *bilijump) sliceAudio(ctx context.Context, source *audioRangeSource, window timeline.Segment) (*membuffer.View, error) {
	endpoint, ok := allowedAudio(source.endpoint)
	if !ok {
		return nil, &failure{kind: "audio_unavailable", message: "unsupported audio URL"}
	}
	duration := window.End - window.Start
	if !(window.Start >= 0 && timeline.ValidDuration(window.End) && timeline.ValidDuration(duration)) {
		return nil, &failure{kind: "audio_unavailable", message: "invalid audio window"}
	}
	samples := int64(math.Round(duration * audioSampleRate))
	wavBytes := wavHeaderSize + samples*2
	if samples < 1 || wavBytes > int64(p.conf.ASRMaxAudioBytes) {
		return nil, &failure{kind: "audio_too_large", message: "audio window WAV exceeds asr_max_audio_bytes"}
	}
	binaryPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, &failure{kind: "audio_unavailable", message: "ffmpeg is required for audio slicing"}
	}
	ctx, timeout := context.WithTimeout(ctx, p.conf.TaskTimeout)
	defer timeout()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	source.endpoint = endpoint
	probe, err := source.fetch(ctx, 0, 0)
	probe.Close()
	if err != nil {
		return nil, err
	}
	localURL, closeBridge, err := source.bridge(ctx, cancel)
	if err != nil {
		return nil, err
	}
	defer closeBridge()

	output := membuffer.Buffer{Budget: p.budget, Limit: wavBytes}
	defer output.Close()
	var header [wavHeaderSize]byte
	copy(header[:], "RIFF")
	copy(header[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(header[16:], 16)
	binary.LittleEndian.PutUint16(header[20:], 1)
	binary.LittleEndian.PutUint16(header[22:], 1)
	binary.LittleEndian.PutUint32(header[24:], audioSampleRate)
	binary.LittleEndian.PutUint32(header[28:], audioSampleRate*2)
	binary.LittleEndian.PutUint16(header[32:], 2)
	binary.LittleEndian.PutUint16(header[34:], 16)
	copy(header[36:], "data")
	setWAVLengths(&header, int(samples*2))
	if _, err := output.Write(header[:]); err != nil {
		return nil, err
	}
	args := []string{
		"-nostdin", "-hide_banner", "-loglevel", "error", "-xerror",
		"-filter_threads", "1", "-filter_complex_threads", "1", "-threads", "1",
		"-err_detect", "explode",
	}
	// Preserve media PTS; AAC packet durations need not equal decoded sample counts.
	start := int64(math.Round(window.Start * audioSampleRate))
	seek := max(int64(0), start-2*audioSampleRate)
	args = append(args, "-copyts", "-seek_timestamp", "1")
	if seek > 0 {
		args = append(args, "-ss", strconv.FormatFloat(float64(seek)/audioSampleRate, 'f', 9, 64))
	}
	filter := fmt.Sprintf("asetpts=PTS-round(%d/(%d*TB)),aresample=%d:async=1:first_pts=0:min_comp=0:min_hard_comp=0,atrim=start_sample=%d:end_sample=%d,asetpts=PTS-STARTPTS",
		seek, audioSampleRate, audioSampleRate, start-seek, start-seek+samples)
	args = append(args, "-i", localURL, "-af", filter,
		"-map", "0:a:0", "-vn", "-sn", "-dn", "-threads", "1", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", "-f", "s16le", "pipe:1")
	cmd := audioCommand(ctx, binaryPath, args...)
	writer := audioOutput{buffer: &output, cancel: cancel}
	cmd.Stdout = writer
	if err := cmd.Run(); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		return nil, &failure{kind: "audio_unavailable", message: "ffmpeg could not decode the audio window"}
	}
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	if int64(output.Len()) != wavBytes {
		actual := int64(output.Len()-len(header)) / 2
		end, err := p.audioEnd(ctx, source, localURL)
		if err != nil {
			return nil, err
		}
		// Rounding the source and resampled endpoints can differ by one sample.
		if (output.Len()-len(header))%2 != 0 || end > start+samples || actual < max(int64(0), end-start)-1 {
			return nil, &failure{kind: "invalid_response", message: fmt.Sprintf("incomplete audio window: expected=%d decoded=%d track_end=%d samples", samples, actual, end)}
		}
		var silence [audioRangeChunk]byte
		for int64(output.Len()) < wavBytes {
			if _, err := writer.Write(silence[:min(int64(len(silence)), wavBytes-int64(output.Len()))]); err != nil {
				return nil, context.Cause(ctx)
			}
		}
	}
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	return output.View(), nil
}

func setWAVLengths(header *[wavHeaderSize]byte, pcmBytes int) {
	binary.LittleEndian.PutUint32(header[4:], uint32(wavHeaderSize+pcmBytes-8))
	binary.LittleEndian.PutUint32(header[40:], uint32(pcmBytes))
}

// Both tools use the same restricted MOV input through the local bridge.
func audioCommand(ctx context.Context, binaryPath string, args ...string) *exec.Cmd {
	args = append([]string{
		"-protocol_whitelist", "http,tcp", "-f", "mov",
		"-enable_drefs", "0", "-use_absolute_path", "0", "-ignore_chapters", "1",
	}, args...)
	cmd := exec.CommandContext(ctx, binaryPath, args...)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		key = strings.ToLower(key)
		if key != "ffreport" && !strings.HasSuffix(key, "_proxy") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Stderr = io.Discard
	return cmd
}

type audioOutput struct {
	buffer *membuffer.Buffer
	cancel context.CancelCauseFunc
}

func (o audioOutput) Write(data []byte) (int, error) {
	n, err := o.buffer.Write(data)
	if err != nil {
		o.cancel(&failure{kind: "audio_too_large", message: "audio output exceeds sample or memory budget"})
	}
	return n, err
}

type audioRangeSource struct {
	mu                      sync.Mutex
	client                  *http.Client
	endpoint                string
	budget                  *membuffer.Budget
	limit, downloaded, size int64
	requests                int
	etag                    string
}

func (p *bilijump) audioSource(client *http.Client, endpoint string) *audioRangeSource {
	return &audioRangeSource{client: (plugin.RuntimeServices{HTTPClient: client}).IsolatedHTTPClient(), endpoint: endpoint, budget: p.budget, limit: int64(p.conf.ASRMaxAudioBytes)}
}

// A wildcard, list or malformed tag must not become an identity precondition.
func audioETagKind(value string) string {
	if value == "" {
		return "absent"
	}
	value, weak := strings.CutPrefix(value, "W/")
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return "invalid"
	}
	for i := 1; i < len(value)-1; i++ {
		if c := value[i]; c < 0x21 || c == '"' || c == 0x7f {
			return "invalid"
		}
	}
	if weak {
		return "weak"
	}
	return "strong"
}

// fetch serializes probes and ranges, counting the extra byte used to detect overflow.
func (s *audioRangeSource) fetch(ctx context.Context, start, end int64) (*membuffer.View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := end - start + 1
	if n <= 0 || start < 0 || n > audioRangeChunk {
		return nil, &failure{kind: "invalid_response", message: "invalid internal audio range"}
	}
	if s.requests >= audioRangeRequests || n+1 > s.limit-s.downloaded {
		return nil, &failure{kind: "audio_too_large", message: "audio range byte or request budget exhausted"}
	}
	s.requests++
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.endpoint, nil)
	if err != nil {
		return nil, errors.New("invalid audio request URL")
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Referer", "https://www.bilibili.com/")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	etagKind := audioETagKind(s.etag)
	if etagKind == "strong" {
		req.Header.Set("If-Match", s.etag)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, transportFailure(ctx, err, "audio range HTTP request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		if resp.StatusCode >= 400 {
			return nil, httpStatusError(resp.StatusCode)
		}
		return nil, &failure{kind: "invalid_response", message: "audio CDN did not return a partial response"}
	}
	span, total, ok := strings.Cut(resp.Header.Get("Content-Range"), "/")
	size, err := strconv.ParseInt(total, 10, 64)
	if !ok || err != nil || total != strconv.FormatInt(size, 10) || span != fmt.Sprintf("bytes %d-%d", start, end) || size <= end ||
		resp.ContentLength >= 0 && resp.ContentLength != n || resp.Uncompressed ||
		resp.Header.Get("Content-Encoding") != "" && resp.Header.Get("Content-Encoding") != "identity" {
		return nil, &failure{kind: "invalid_response", message: "invalid audio partial response headers"}
	}
	// Bilibili slice-cached CDNs often omit ETag and report per-slice cache
	// timestamps in Last-Modified; validate length and ETag rather than dates.
	etag := resp.Header.Get("ETag")
	if s.size != 0 {
		var changed []string
		if size != s.size {
			changed = append(changed, "size")
		}
		if s.etag != etag {
			name := "etag"
			if s.etag == "" {
				name += "_added"
			} else if etag == "" {
				name += "_removed"
			}
			changed = append(changed, name)
		}
		if len(changed) > 0 {
			return nil, &failure{kind: "invalid_response", message: fmt.Sprintf("audio object validators changed between range requests: fields=%s etag=%s range=%d-%d requests=%d bytes=%d", strings.Join(changed, ","), etagKind, start, end, s.requests, s.downloaded)}
		}
	}
	s.size, s.etag = size, etag
	view, err := membuffer.Read(resp.Body, n, s.budget)
	if view != nil {
		s.downloaded += int64(len(view.Bytes()))
	}
	if err != nil {
		view.Close()
		if errors.Is(err, membuffer.ErrTooLarge) {
			return nil, &failure{kind: "invalid_response", message: "audio range body exceeds its declared length"}
		}
		if errors.Is(err, membuffer.ErrBudgetExhausted) {
			return nil, err
		}
		return nil, transportFailure(ctx, err, "audio range read failed")
	}
	if int64(len(view.Bytes())) != n {
		view.Close()
		return nil, &failure{kind: "invalid_response", message: "audio range body is truncated"}
	}
	return view, nil
}

func (s *audioRangeSource) bridge(ctx context.Context, cancel context.CancelCauseFunc) (string, func(), error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", nil, errors.New("could not open local audio bridge")
	}
	path := "/" + rand.Text()
	var guard sync.Mutex
	var handlers sync.WaitGroup
	closed := false
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		MaxHeaderBytes:    4096,
		ErrorLog:          log.New(io.Discard, "", 0),
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			// 限制开放范围的预读；否则内核发送缓冲可能在 seek 前吞掉大量 CDN 数据。
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetWriteBuffer(audioRangeChunk)
			}
			return ctx
		},
	}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		guard.Lock()
		if closed {
			guard.Unlock()
			return
		}
		handlers.Add(1)
		guard.Unlock()
		defer handlers.Done()
		if r.URL.Path != path || r.URL.RawQuery != "" || r.Host != listener.Addr().String() {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		s.mu.Lock()
		size := s.size
		s.mu.Unlock()
		w.Header().Set("Content-Type", "audio/mp4")
		w.Header().Set("Accept-Ranges", "bytes")
		span := r.Header.Get("Range")
		if r.Method == http.MethodHead {
			span = ""
		}
		start, end, partial, valid := audioHTTPRange(span, size)
		if !valid {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		if partial {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
			w.WriteHeader(http.StatusPartialContent)
		}
		if r.Method == http.MethodHead {
			return
		}
		for start <= end {
			if r.Context().Err() != nil {
				return
			}
			last := min(end, start+audioRangeChunk-1)
			view, err := s.fetch(r.Context(), start, last)
			if err != nil {
				if r.Context().Err() == nil {
					cancel(err)
				}
				return
			}
			_, err = w.Write(view.Bytes())
			view.Close()
			if err != nil || http.NewResponseController(w).Flush() != nil {
				return
			}
			start = last + 1
		}
	})
	server.SetKeepAlivesEnabled(false)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			cancel(errors.New("local audio bridge failed"))
		}
	}()
	closeBridge := func() {
		guard.Lock()
		closed = true
		guard.Unlock()
		cancel(nil)
		server.Close()
		<-done
		handlers.Wait()
	}
	return "http://" + listener.Addr().String() + path, closeBridge, nil
}

// audioHTTPRange 对下游保持完整对象语义，内部小块读取不能伪装成缩短的开放区间。
func audioHTTPRange(value string, size int64) (start, end int64, partial, valid bool) {
	if value == "" {
		return 0, size - 1, false, size > 0
	}
	value, ok := strings.CutPrefix(value, "bytes=")
	left, right, cut := strings.Cut(value, "-")
	if !ok || !cut || strings.ContainsAny(value, ",+ \t\r\n") {
		return 0, 0, true, false
	}
	if left == "" {
		n, err := strconv.ParseInt(right, 10, 64)
		return max(0, size-n), size - 1, true, err == nil && n > 0 && size > 0
	}
	start, err := strconv.ParseInt(left, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, true, false
	}
	end = size - 1
	if right != "" {
		last, err := strconv.ParseInt(right, 10, 64)
		if err != nil || last < start {
			return 0, 0, true, false
		}
		end = min(last, end)
	}
	return start, end, true, true
}
