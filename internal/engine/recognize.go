// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"context"
	"errors"
	"net/http"

	"example.com/dae-mitm-bilijump/internal/timeline"
)

func (p *bilijump) recognize(ctx context.Context, client *http.Client, task *job) ([]timeline.Segment, error) {
	input, err := p.prepareTranscript(ctx, client, task)
	if err != nil {
		return nil, err
	}
	if p.taskIsShort(task) {
		return []timeline.Segment{}, nil
	}
	return p.identifyAds(ctx, client, task, input)
}

func (p *bilijump) prepareTranscript(ctx context.Context, client *http.Client, task *job) (transcriptInput, error) {
	ctx, cancel := context.WithTimeout(ctx, p.conf.TaskTimeout)
	defer cancel()
	input, cached := p.cachedTranscript(task)
	p.mu.Lock()
	hasSubtitleURL := task.entry.subtitleURL != ""
	p.mu.Unlock()
	if cached && (input.TranscriptSource == "bilibili" || !hasSubtitleURL) {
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
		return transcriptInput{}, nil
	}
	subtitles, err := p.readSubtitles(ctx, client, task, input.Duration)
	p.mu.Lock()
	freshSubtitle := err != nil && ctx.Err() == nil && !shortVideo(task.entry.Duration) && task.entry.subtitleURL != "" && task.video.SubtitleURL != task.entry.subtitleURL
	p.mu.Unlock()
	if freshSubtitle {
		// 新观察到的字幕 URL 在同一准备预算内重试一次。
		subtitles, err = p.readSubtitles(ctx, client, task, input.Duration)
	}
	if p.taskIsShort(task) {
		return transcriptInput{}, nil
	}
	if err == nil {
		input.TranscriptSource, input.TranscriptionModel = "bilibili", ""
		part := transcriptPart{Window: timeline.Segment{End: input.Duration}, Subtitles: subtitles}
		input.Parts = []transcriptPart{part}
		p.cacheTranscript(task, input, part)
		return input, nil
	}
	if p.conf.ASRProvider == "" || ctx.Err() != nil || !canTranscribe(err) {
		return transcriptInput{}, err
	}
	input.TranscriptSource, input.TranscriptionModel = p.conf.ASRProvider, safeTitle(p.conf.ASRModel)
	p.mu.Lock()
	task.entry.TranscriptSource, task.entry.TranscriptionModel = input.TranscriptSource, input.TranscriptionModel
	p.mu.Unlock()
	return input, nil
}

func (p *bilijump) prepareAudioContext(ctx context.Context, client *http.Client, task *job, input *transcriptInput, window timeline.Segment) error {
	for _, missing := range input.missing(window) {
		// 相邻缓存片段也保留少量重叠，避免在同一语句中间无缝硬切。
		missing.Start = max(window.Start, missing.Start-2)
		missing.End = min(window.End, missing.End+2)
		lines, err := p.transcribeAudio(ctx, client, task, input.Duration, missing)
		if err != nil {
			return err
		}
		part := transcriptPart{Window: missing, Subtitles: lines}
		input.Parts = append(input.Parts, part)
		p.cacheTranscript(task, *input, part)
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
