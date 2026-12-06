// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"slices"
	"strings"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"github.com/LostAttractor/kaguya/pkg/terminaltext"
)

type transcriptionSegment struct {
	Start *float64 `json:"start"`
	End   *float64 `json:"end"`
	Text  string   `json:"text"`
}

type transcriptionWord struct {
	Start *float64 `json:"start"`
	End   *float64 `json:"end"`
	Word  string   `json:"word"`
}

type transcriptionResponse struct {
	Text     *string                 `json:"text"`
	Segments *[]transcriptionSegment `json:"segments"`
	Words    *[]transcriptionWord    `json:"words"`
	Duration *float64                `json:"duration"`
	Info     *struct {
		Duration *float64 `json:"duration"`
	} `json:"transcription_info"`
}

func (p *bilijump) transcribeAudio(ctx context.Context, client *http.Client, task *job, duration float64, window timeline.Segment, progress *googleChunkProgress) ([]subtitle, error) {
	if p.taskIsShort(task) {
		return nil, errRecognitionPolicyStopped
	}
	ctx, cancel := context.WithTimeout(ctx, p.conf.TaskTimeout)
	defer cancel()
	p.mu.Lock()
	task.entry.TranscriptSource = p.conf.ASRProvider
	task.entry.TranscriptionModel = terminaltext.Line(p.conf.ASRModel)
	p.mu.Unlock()
	remaining := window
	if progress != nil {
		remaining.Start += float64(progress.chunks * googleCloudChunkSeconds)
	}
	var audio *membuffer.View
	var err error
	source := p.audioSource(client, "")
	observed := p.observedAudioURLs(task)
	if len(observed) > 0 {
		p.stage(task, "audio_download")
		audio, err = p.sliceAudioCandidates(ctx, source, observed, remaining, true)
		if err != nil && (len(observed) >= maxAudioCandidates || !shouldRetryAudioMirror(ctx, err)) {
			return nil, requestFailure("audio_download", err, "")
		}
	}
	if audio == nil {
		restoreAudioDownloadStage := func() {
			p.mu.Lock()
			task.entry.Stage, task.entry.StageStartedAt = "audio_download", time.Now()
			p.mu.Unlock()
		}
		endpoints, urlErr := p.audioURLs(ctx, client, task, duration)
		if urlErr != nil {
			if err != nil {
				restoreAudioDownloadStage()
				return nil, requestFailure("audio_download", err, "")
			}
			return nil, urlErr
		}
		if len(observed) > 0 {
			endpoints = slices.DeleteFunc(endpoints, func(u string) bool {
				return slices.Contains(observed, u)
			})
			if len(endpoints) == 0 && err != nil {
				restoreAudioDownloadStage()
				return nil, requestFailure("audio_download", err, "")
			}
		}
		p.stage(task, "audio_download")
		audio, err = p.sliceAudioCandidates(ctx, source, endpoints[:min(len(endpoints), maxAudioCandidates-len(observed))], remaining, false)
		if err != nil {
			return nil, requestFailure("audio_download", err, "")
		}
	}
	defer audio.Close()
	if p.taskIsShort(task) {
		return nil, errRecognitionPolicyStopped
	}
	p.stage(task, "transcription")
	if progress != nil {
		if err := p.transcribeGoogleChunks(ctx, client, task, audio, progress); err != nil {
			return nil, requestFailure("transcription", err, "")
		}
		return progress.lines, nil
	}
	lines, err := p.transcribe(ctx, client, audio, window.End-window.Start)
	if err != nil {
		return nil, requestFailure("transcription", err, "")
	}
	for i := range lines {
		lines[i].From += window.Start
		lines[i].To += window.Start
	}
	return lines, nil
}

// Account for upload buffers alongside the downloaded audio in the host's
// shared body budget. No credentials, signed URLs or audio are persisted.
func (p *bilijump) transcribe(ctx context.Context, client *http.Client, audio *membuffer.View, duration float64) ([]subtitle, error) {
	data := audio.Bytes()
	body := membuffer.Buffer{Budget: p.budget, Limit: int64(base64.StdEncoding.EncodedLen(len(data))) + 16384}
	defer body.Close()
	endpoint, contentType := p.conf.ASRAPIURL, "application/json"
	var prefix, suffix string
	var err error
	switch p.conf.ASRProvider {
	case "openai":
		writer := multipart.NewWriter(&body)
		for _, field := range []struct{ name, value string }{
			{"model", p.conf.ASRModel}, {"response_format", "verbose_json"},
			{"timestamp_granularities[]", "segment"},
		} {
			if err := writer.WriteField(field.name, field.value); err != nil {
				return nil, errors.New("transcription upload memory budget exhausted")
			}
		}
		part, err := writer.CreatePart(textproto.MIMEHeader{
			"Content-Disposition": {`form-data; name="file"; filename="audio.wav"`},
			"Content-Type":        {"audio/wav"},
		})
		if err != nil {
			return nil, errors.New("transcription upload memory budget exhausted")
		}
		if _, err := part.Write(data); err != nil {
			return nil, errors.New("transcription upload memory budget exhausted")
		}
		if err := writer.Close(); err != nil {
			return nil, errors.New("transcription upload memory budget exhausted")
		}
		contentType = writer.FormDataContentType()
	case "cloudflare":
		endpoint = strings.TrimRight(endpoint, "/") + "/" + p.conf.ASRModel
		if p.conf.ASRModel == cloudflareWhisper {
			// This model accepts raw binary; a JSON []byte would be base64,
			// whereas its JSON interface requires an array of byte integers.
			return p.callTranscription(ctx, client, endpoint, "application/octet-stream", audio, duration)
		}
		prefix, suffix = `{"task":"transcribe","audio":"`, `"}`
	case "gemini":
		prefix, suffix, err = geminiUpload(p.conf.ASRModel)
	case "google_cloud":
		prefix, suffix, err = googleCloudUpload(p.conf.ASRModel, p.conf.ASRLanguage)
	default:
		return nil, errors.New("unsupported transcription provider")
	}
	if err != nil {
		return nil, err
	}
	if prefix != "" {
		if err := body.Grow(len(prefix) + base64.StdEncoding.EncodedLen(len(data)) + len(suffix)); err != nil {
			return nil, errors.New("transcription upload memory budget exhausted")
		}
		if _, err := body.Write([]byte(prefix)); err != nil {
			return nil, errors.New("transcription upload memory budget exhausted")
		}
		encoder := base64.NewEncoder(base64.StdEncoding, &body)
		if _, err := encoder.Write(data); err != nil {
			return nil, errors.New("transcription upload memory budget exhausted")
		}
		if err := encoder.Close(); err != nil {
			return nil, errors.New("transcription upload memory budget exhausted")
		}
		if _, err := body.Write([]byte(suffix)); err != nil {
			return nil, errors.New("transcription upload memory budget exhausted")
		}
	}
	view := body.View()
	defer view.Close()
	return p.callTranscription(ctx, client, endpoint, contentType, view, duration)
}

func (p *bilijump) callTranscription(ctx context.Context, client *http.Client, endpoint, contentType string, body *membuffer.View, duration float64) ([]subtitle, error) {
	credential := p.conf.ASRAPIKey
	if p.conf.googleCredentials != nil {
		var err error
		credential, err = p.googleAccessToken(ctx, client)
		if err != nil {
			return nil, err
		}
	}
	// Each transport reader owns a budget reference until EOF/Close, even when
	// an early response returns before the transport finishes with the upload.
	reader := body.Open()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, reader)
	if err != nil {
		reader.Close()
		return nil, errors.New("invalid transcription request URL")
	}
	req.ContentLength = int64(len(body.Bytes()))
	req.GetBody = func() (io.ReadCloser, error) { return body.Open(), nil }
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	if p.conf.ASRProvider == "gemini" {
		req.Header.Set("x-goog-api-key", credential)
	} else if credential != "" {
		req.Header.Set("Authorization", "Bearer "+credential)
	}
	if p.conf.ASRProvider == "google_cloud" {
		project, _, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/v2/projects/"), "/")
		req.Header.Set("x-goog-user-project", project)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, transportFailure(ctx, err, "transcription HTTP request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, httpStatusError(resp.StatusCode)
	}
	view, err := membuffer.Read(resp.Body, biliwire.MaxBody, p.budget)
	defer view.Close()
	if err != nil {
		if errors.Is(err, membuffer.ErrTooLarge) {
			return nil, &failure{kind: "invalid_response", message: "oversized transcription response"}
		}
		if errors.Is(err, membuffer.ErrBudgetExhausted) {
			return nil, errors.New("transcription response memory budget exhausted")
		}
		return nil, transportFailure(ctx, err, "transcription response read failed")
	}
	var transcript transcriptionResponse
	switch p.conf.ASRProvider {
	case "gemini":
		return geminiSubtitles(view.Bytes(), duration)
	case "google_cloud":
		return googleCloudSubtitles(view.Bytes(), duration)
	case "cloudflare":
		var envelope struct {
			Success *bool                  `json:"success"`
			Errors  []any                  `json:"errors"`
			Result  *transcriptionResponse `json:"result"`
		}
		if json.Unmarshal(view.Bytes(), &envelope) != nil {
			return nil, &failure{kind: "invalid_response", message: "invalid Cloudflare transcription JSON"}
		}
		if envelope.Success == nil || !*envelope.Success || len(envelope.Errors) != 0 || envelope.Result == nil {
			return nil, &failure{kind: "asr_api_error", message: "Cloudflare transcription did not return a successful result"}
		}
		transcript = *envelope.Result
	default:
		if json.Unmarshal(view.Bytes(), &transcript) != nil {
			return nil, &failure{kind: "invalid_response", message: "invalid transcription JSON"}
		}
	}
	return transcript.subtitles(duration)
}

func (r transcriptionResponse) subtitles(duration float64) ([]subtitle, error) {
	invalid := &failure{kind: "invalid_response", message: "transcription requires complete text segments or words with valid timestamps"}
	// Providers that report the input duration let us detect a partial decode.
	// Absence of speech near the end alone is not evidence of truncation.
	lengths := []*float64{r.Duration}
	if r.Info != nil {
		lengths = append(lengths, r.Info.Duration)
	}
	for _, length := range lengths {
		if length != nil && (!timeline.ValidDuration(*length) || math.Abs(*length-duration) > 2) {
			return nil, &failure{kind: "invalid_response", message: "transcription duration does not match the audio segment"}
		}
	}
	var parts []transcriptionSegment
	words := false
	if r.Segments != nil && len(*r.Segments) > 0 {
		parts = *r.Segments
	} else if r.Words != nil && len(*r.Words) > 0 {
		if len(*r.Words) > 20000 {
			return nil, invalid
		}
		words = true
		for _, word := range *r.Words {
			parts = append(parts, transcriptionSegment{word.Start, word.End, word.Word})
		}
	} else if r.Text != nil && strings.TrimSpace(*r.Text) == "" && (r.Segments != nil || r.Words != nil) {
		return nil, &failure{kind: "asr_no_speech", message: "transcription returned no speech; advertisement recognition skipped"}
	} else {
		return nil, invalid
	}
	if len(parts) > 20000 || !timeline.ValidDuration(duration) {
		return nil, invalid
	}
	var lines []subtitle
	textBytes, previous := 0, float64(-1)
	for _, part := range parts {
		if part.Start == nil || part.End == nil {
			return nil, invalid
		}
		start, end := *part.Start, *part.End
		if !(start >= 0 && start < duration && end > start && end <= duration+1 && start >= previous) {
			return nil, invalid
		}
		previous = start
		content := strings.TrimSpace(part.Text)
		if content == "" {
			continue
		}
		textBytes += len(content)
		if textBytes > maxTranscript {
			return nil, &failure{kind: "invalid_response", message: "transcription exceeds the model input limit"}
		}
		end = min(end, duration)
		if words && len(lines) > 0 {
			last := &lines[len(lines)-1]
			if end-last.From <= 5 && start-last.To <= 1 && len(last.Content)+len(content) < 160 {
				last.To = max(last.To, end)
				last.Content += " " + content
				continue
			}
		}
		lines = append(lines, subtitle{start, end, content})
	}
	if len(lines) == 0 {
		return nil, invalid
	}
	return lines, nil
}
