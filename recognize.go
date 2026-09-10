// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"context"
	"net/http"
)

const maxBody = 4 << 20
const maxTranscript = 256 << 10
const maxSegments = 128
const maxVideoSeconds = 24 * 60 * 60

func (p *bilijump) recognize(ctx context.Context, client *http.Client, task *job) ([]segment, error) {
	metadata, err := p.videoMetadata(ctx, client, task)
	if err != nil {
		return nil, err
	}
	subtitles, err := p.readSubtitles(ctx, client, task, metadata.Duration)
	if err != nil {
		return nil, err
	}
	return p.identifyAds(ctx, client, task, metadata.Duration, subtitles)
}
