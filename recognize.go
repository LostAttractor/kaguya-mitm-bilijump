// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"context"
	"errors"
	"net/http"
)

const maxBody = 4 << 20
const maxTranscript = 256 << 10
const maxSegments = 128
const maxVideoSeconds = 24 * 60 * 60

func (p *bilijump) recognize(ctx context.Context, client *http.Client, task *job) ([]segment, error) {
	if input, ok := p.cachedTranscript(task); ok {
		p.stage(task, "transcript_cache")
		return p.identifyAds(ctx, client, task, input.Duration, input.Subtitles)
	}
	metadata, err := p.videoMetadata(ctx, client, task)
	if err != nil {
		return nil, err
	}
	subtitles, err := p.readSubtitles(ctx, client, task, metadata.Duration)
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
