// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/pkg/terminaltext"
)

func (p *bilijump) recognize(ctx context.Context, client *http.Client, task *job) ([]timeline.Segment, error) {
	input, err := p.prepareTranscript(ctx, client, task)
	if err != nil {
		return nil, err
	}
	if p.taskIsShort(task) {
		return nil, errRecognitionPolicyStopped
	}
	return p.identifyAds(ctx, client, task, input)
}

func (p *bilijump) prepareTranscript(ctx context.Context, client *http.Client, task *job) (transcriptInput, error) {
	ctx, cancel := context.WithTimeout(ctx, p.conf.TaskTimeout)
	defer cancel()
	input, cached := p.cachedTranscript(task)
	p.mu.Lock()
	subtitleURL := task.entry.subtitleURL
	p.mu.Unlock()
	if p.taskIsShort(task) {
		return transcriptInput{}, errRecognitionPolicyStopped
	}
	if cached && (input.TranscriptSource == "bilibili" || subtitleURL == "" || subtitleURL == input.checkedEmptySubtitleURL) {
		p.stage(task, "transcript_cache")
		return input, nil
	}
	if !cached {
		metadata, err := p.videoMetadata(ctx, client, task)
		if err != nil {
			return transcriptInput{}, err
		}
		p.mu.Lock()
		input = transcriptInput{AID: task.entry.AID, BVID: task.entry.BVID, Title: task.entry.Title, Duration: metadata.Duration}
		p.mu.Unlock()
	}
	if p.taskIsShort(task) {
		return transcriptInput{}, errRecognitionPolicyStopped
	}
	subtitles, err := p.readSubtitles(ctx, client, task, input.Duration)
	p.mu.Lock()
	freshSubtitle := err != nil && ctx.Err() == nil && !shortVideo(task.entry.Duration) && task.entry.subtitleURL != "" && task.entry.subtitleAttempted != task.entry.subtitleURL
	p.mu.Unlock()
	if freshSubtitle {
		// 新观察到的字幕 URL 在同一准备预算内重试一次。
		subtitles, err = p.readSubtitles(ctx, client, task, input.Duration)
	}
	if p.taskIsShort(task) {
		return transcriptInput{}, errRecognitionPolicyStopped
	}
	if err == nil {
		input.TranscriptSource, input.TranscriptionModel = "bilibili", ""
		input.checkedEmptySubtitleURL = ""
		part := transcriptPart{Window: timeline.Segment{End: input.Duration}, Subtitles: subtitles}
		input.Parts = []transcriptPart{part}
		p.cacheTranscript(task, input, part, nil)
		return input, nil
	}
	if p.conf.ASRProvider == "" || ctx.Err() != nil || !canTranscribe(err) {
		return transcriptInput{}, err
	}
	input.TranscriptSource, input.TranscriptionModel = p.conf.ASRProvider, terminaltext.Line(p.conf.ASRModel)
	p.mu.Lock()
	task.entry.TranscriptSource, task.entry.TranscriptionModel = input.TranscriptSource, input.TranscriptionModel
	if errors.Is(err, errEmptySubtitle) {
		input.checkedEmptySubtitleURL = task.entry.subtitleAttempted
		// Existing ASR may cover the whole request, so no new part will save this evidence.
		now := time.Now()
		if previous, ok := p.transcripts.get(task.key, now); ok {
			previous.checkedEmptySubtitleURL = input.checkedEmptySubtitleURL
			p.transcripts.put(task.key, previous, now, p.conf.CacheTTL, p.conf.CacheEntries)
		}
	}
	p.mu.Unlock()
	return input, nil
}

func (p *bilijump) prepareAudioContext(ctx context.Context, client *http.Client, task *job, input *transcriptInput, window timeline.Segment) error {
	for _, missing := range input.missing(window) {
		if p.taskIsShort(task) {
			return errRecognitionPolicyStopped
		}
		// 相邻缓存片段也保留少量重叠，避免在同一语句中间无缝硬切。
		missing.Start = max(window.Start, missing.Start-2)
		missing.End = min(window.End, missing.End+2)
		var progress *googleChunkProgress
		var completed int
		if p.conf.ASRProvider == "google_cloud" {
			progress = p.googleChunkProgress(task, input.Duration, missing)
			completed = progress.chunks
		}
		lines, err := p.transcribeAudio(ctx, client, task, input.Duration, missing, progress)
		if err != nil {
			if progress != nil && ctx.Err() == nil {
				p.cacheGoogleChunkFailure(progress, completed, err)
			}
			return err
		}
		part := transcriptPart{Window: missing, Subtitles: lines}
		input.Parts = append(input.Parts, part)
		p.cacheTranscript(task, *input, part, progress)
	}
	return nil
}

func canTranscribe(err error) bool {
	detail, ok := errors.AsType[*failure](err)
	if !ok {
		return false
	}
	switch detail.kind {
	case stateNoSubtitle, stateMissingCookie, stateInvalidCookie, "subtitle_unavailable":
		return true
	default:
		return false
	}
}
