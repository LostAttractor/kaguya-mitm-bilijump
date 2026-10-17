// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"context"
	"errors"
	"net/http"

	"example.com/dae-mitm-bilijump/internal/timeline"
)

func (p *bilijump) recognize(ctx context.Context, client *http.Client, task *job) ([]timeline.Segment, error) {
	if input, ok := p.cachedTranscript(task); ok {
		if p.taskIsShort(task) {
			return []timeline.Segment{}, nil
		}
		p.stage(task, "transcript_cache")
		return p.identifyAds(ctx, client, task, input.Duration, input.Subtitles)
	}
	metadata, err := p.videoMetadata(ctx, client, task)
	if err != nil {
		return nil, err
	}
	if p.taskIsShort(task) {
		return []timeline.Segment{}, nil
	}
	subtitles, err := p.readSubtitles(ctx, client, task, metadata.Duration)
	if p.taskIsShort(task) {
		return []timeline.Segment{}, nil
	}
	if err != nil && p.conf.ASRProvider != "" && ctx.Err() == nil && canTranscribe(err) {
		subtitles, err = p.transcribeAudio(ctx, client, task, metadata.Duration)
	}
	if err != nil {
		return nil, err
	}
	p.cacheTranscript(task, metadata.Duration, subtitles)
	return p.identifyAds(ctx, client, task, metadata.Duration, subtitles)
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
