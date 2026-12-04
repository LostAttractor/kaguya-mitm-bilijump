// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

func TestGoogleCloudASRChunkBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		duration float64
		calls    int
		reason   string
		want     []subtitle
	}{
		{"exact limit", 60, 1, "", []subtitle{{59.75, 60, "first"}}},
		{"silent middle", 120.25, 3, "", []subtitle{{59.75, 60, "first"}, {120.125, 120.25, "last"}}},
		{"all silent", 120.25, 3, "asr_no_speech", nil},
		{"failed middle", 120.25, 2, "http_error", nil},
		{"combined text too large", 120.25, 2, "invalid_response", nil},
		{"corrected duration", 120.25, 1, "", nil},
		{"canceled", 120.25, 1, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t, asrTestConfig(t, "google_cloud"))
			p.budget = membuffer.NewBudget(16 << 20)
			pcmBytes := int(tc.duration*audioSampleRate) * 2
			wav := make([]byte, wavHeaderSize+pcmBytes)
			copy(wav, fixtureAudio[:wavHeaderSize])
			binary.LittleEndian.PutUint32(wav[4:], uint32(len(wav)-8))
			binary.LittleEndian.PutUint32(wav[40:], uint32(pcmBytes))
			for i := range wav[wavHeaderSize:] {
				wav[wavHeaderSize+i] = byte(i/googleCloudChunkPCMBytes + 1)
			}
			audio, err := membuffer.Copy(wav, p.budget)
			if err != nil {
				t.Fatal(err)
			}
			defer audio.Close()
			task := &job{entry: &entry{Duration: 1800}}
			calls := 0
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				i := calls
				calls++
				if calls > tc.calls {
					t.Fatal("transcription uploaded beyond authorized chunks")
				}
				var body struct {
					Content []byte `json:"content"`
				}
				if err := json.UnmarshalRead(req.Body, &body); err != nil {
					t.Fatal(err)
				}
				start := i * googleCloudChunkPCMBytes
				end := min(start+googleCloudChunkPCMBytes, pcmBytes)
				size := wavHeaderSize + end - start
				if actual := body.Content; len(actual) != size || binary.LittleEndian.Uint32(actual[4:]) != uint32(size-8) ||
					binary.LittleEndian.Uint32(actual[40:]) != uint32(end-start) || !bytes.Equal(actual[:4], wav[:4]) ||
					!bytes.Equal(actual[8:40], wav[8:40]) || !bytes.Equal(actual[wavHeaderSize:], wav[wavHeaderSize+start:wavHeaderSize+end]) {
					t.Fatalf("chunk %d did not preserve WAV headers and sample coverage", i)
				}
				if tc.name == "corrected duration" {
					p.mu.Lock()
					task.entry.Duration = 119
					p.mu.Unlock()
				} else if tc.name == "canceled" {
					cancel()
				}
				if tc.name == "combined text too large" {
					return rawASRResponse(`{"results":[{"alternatives":[{"words":[{"startOffset":"1s","endOffset":"2s","word":"` + strings.Repeat("x", maxTranscript/2+1) + `"}]}]}]}`), nil
				}
				if tc.name == "all silent" || i == 1 && tc.name == "silent middle" {
					return rawASRResponse(`{"results":[]}`), nil
				}
				if i == 1 {
					resp := rawASRResponse(`{}`)
					resp.StatusCode = http.StatusServiceUnavailable
					return resp, nil
				}
				if i == 0 {
					return rawASRResponse(`{"results":[{"resultEndOffset":"60s","alternatives":[{"transcript":"first","words":[{"startOffset":"59.75s","endOffset":"60s","word":"first"}]}]}]}`), nil
				}
				return rawASRResponse(`{"results":[{"resultEndOffset":"0.25s","alternatives":[{"transcript":"last","words":[{"startOffset":"0.125s","endOffset":"0.25s","word":"last"}]}]}]}`), nil
			})}
			progress := googleChunkProgress{window: timeline.Segment{End: tc.duration}}
			err = p.transcribeGoogleChunks(ctx, client, task, audio, &progress)
			switch {
			case tc.reason != "":
				if err == nil {
					t.Fatalf("expected %s", tc.reason)
				}
				if detail, ok := errors.AsType[*failure](requestFailure("transcription", err, "")); !ok || detail.kind != tc.reason {
					t.Fatalf("unexpected error: %v", err)
				}
			case tc.name == "corrected duration":
				if err == nil || !errors.Is(requestFailure("transcription", err, ""), errRecognitionPolicyStopped) {
					t.Fatalf("duration correction did not stop transcription: %v", err)
				}
			case tc.name == "canceled":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancellation did not stop transcription: %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
			}
			if err == nil && !slices.Equal(progress.lines, tc.want) || calls != tc.calls || p.budget.Status().Used != int64(len(wav)) {
				t.Fatalf("lines=%+v, calls=%d, budget=%+v", progress.lines, calls, p.budget.Status())
			}
		})
	}
}

func TestGoogleCloudASRRetryResumesVerifiedChunks(t *testing.T) {
	const duration = 180
	media := fixtureM4A(t, duration)
	p := newTestPlugin(t, asrTestConfig(t, "google_cloud"))
	p.budget = membuffer.NewBudget(32 << 20)
	video := biliwire.Video{Aid: 100, CID: 200}
	task := &job{key: p.taskKey("client", "", video), video: video, entry: &entry{AID: 100, Duration: duration}}
	window := timeline.Segment{Start: 18.125, End: 158.25}
	input := transcriptInput{Duration: duration, TranscriptSource: "google_cloud"}
	var lengths []float64
	var tail []byte
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Hostname() {
		case "api.bilibili.com":
			return rawASRResponse(`{"code":0,"data":{"aid":100,"cid":200,"dash":{"audio":[{"id":30216,"base_url":"https://audio.bilivideo.com/fixture"}]}}}`), nil
		case "audio.bilivideo.com":
			return serveAudioRange(r, media), nil
		case "asr.test":
			defer r.Body.Close()
			wav := inspectTranscriptionRequest(t, r, p.conf)
			lengths = append(lengths, float64(len(wav)-wavHeaderSize)/(audioSampleRate*2))
			switch len(lengths) {
			case 1:
				return rawASRResponse(`{"results":[{"alternatives":[{"words":[{"word":"first","startOffset":"1s","endOffset":"2s"}]}]}]}`), nil
			case 2:
				return rawASRResponse(`{}`), nil
			case 3:
				tail = wav
				resp := rawASRResponse(`{}`)
				resp.StatusCode = http.StatusTooManyRequests
				return resp, nil
			case 4:
				if !bytes.Equal(tail, wav) {
					t.Fatal("retry changed the boundaries or samples of the failed chunk")
				}
				return rawASRResponse(`{"results":[{"alternatives":[{"words":[{"word":"last","startOffset":"0.25s","endOffset":"0.5s"}]}]}]}`), nil
			}
		}
		t.Fatalf("unexpected request: %s", r.URL)
		return nil, errors.New("unexpected request")
	})}
	err := p.prepareAudioContext(t.Context(), client, task, &input, window)
	progress := p.googleChunkProgress(task, duration, window)
	if detail, ok := errors.AsType[*failure](err); !ok || detail.kind != "rate_limited" ||
		progress.chunks != 2 || !slices.Equal(input.missing(window), []timeline.Segment{window}) || len(input.Parts) != 0 {
		t.Fatalf("transient failure did not isolate verified progress: progress=%+v input=%+v err=%v", progress, input, err)
	}
	if _, hit := p.cachedTranscript(task); hit {
		t.Fatal("incomplete coverage was visible to the model as cached transcript")
	}
	if p.googleChunkProgress(task, duration+1, window).chunks != 0 ||
		p.googleChunkProgress(task, duration, timeline.Segment{Start: window.Start + 1, End: window.End}).chunks != 0 ||
		p.googleChunkProgress(&job{key: p.taskKey("client", "SESSDATA=other", video)}, duration, window).chunks != 0 {
		t.Fatal("progress was reused across a changed duration, window or credential")
	}
	if err := p.prepareAudioContext(t.Context(), client, task, &input, window); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(lengths, []float64{60, 60, 20.125, 20.125}) || p.budget.Status().Used != 0 {
		t.Fatalf("the retry did not upload only the failed chunk: lengths=%v budget=%+v", lengths, p.budget.Status())
	}
	want := []subtitle{{19.125, 20.125, "first"}, {138.375, 138.625, "last"}}
	cached, hit := p.cachedTranscript(task)
	if !hit || len(cached.Parts) != 1 || cached.Parts[0].Window != window || !slices.Equal(cached.Parts[0].Subtitles, want) ||
		!p.transcripts.entries[task.key].expires.Equal(progress.expires) || p.googleChunkProgress(task, duration, window).chunks != 0 {
		t.Fatalf("completed retry did not publish one part under the original expiry: %+v", cached)
	}
}

func TestGoogleCloudASRRetryCannotRestoreStaleProgress(t *testing.T) {
	for _, name := range []string{"expired", "evicted"} {
		t.Run(name, func(t *testing.T) {
			p := newTestPlugin(t, asrTestConfig(t, "google_cloud"))
			task := &job{key: "fixture"}
			window := timeline.Segment{End: 180}
			progress := p.googleChunkProgress(task, window.End, window)
			progress.chunks = 1
			err := &failure{kind: "http_error", retryable: true}
			p.cacheGoogleChunkFailure(progress, 0, err)
			progress = p.googleChunkProgress(task, window.End, window)
			if progress.chunks != 1 || progress.expires.IsZero() {
				t.Fatal("missing initial progress")
			}
			if name == "expired" {
				cached := p.transcripts.entries[progress.key]
				progress.expires = time.Now().Add(-time.Second)
				cached.expires = progress.expires
				p.transcripts.entries[progress.key] = cached
			} else {
				p.transcripts.remove(progress.key)
			}
			progress.chunks++
			p.cacheGoogleChunkFailure(progress, 1, err)
			p.cacheTranscript(task, transcriptInput{TranscriptSource: "google_cloud"}, transcriptPart{Window: window}, progress)
			if _, hit := p.cachedTranscript(task); hit || p.googleChunkProgress(task, window.End, window).chunks != 0 {
				t.Fatal("an in-flight snapshot restored expired or evicted data")
			}
		})
	}
}
