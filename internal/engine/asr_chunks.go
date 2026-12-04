// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

// A 60-second 16 kHz mono PCM WAV is also below the 10 MB synchronous limit.
const googleCloudChunkSeconds = 60

const googleCloudChunkPCMBytes = googleCloudChunkSeconds * audioSampleRate * 2

type googleChunkProgress struct {
	key     string
	expires time.Time
	window  timeline.Segment
	chunks  int
	lines   []subtitle
}

func (p *bilijump) transcribeGoogleChunks(ctx context.Context, client *http.Client, task *job, audio *membuffer.View, progress *googleChunkProgress) error {
	wav := audio.Bytes()
	audioStart := progress.window.Start + float64(progress.chunks*googleCloudChunkSeconds)
	duration := progress.window.End - audioStart
	if !timeline.ValidDuration(duration) || len(wav) <= wavHeaderSize || int64(len(wav)) != wavHeaderSize+2*int64(math.Round(duration*audioSampleRate)) {
		return &failure{kind: "invalid_response", message: "invalid WAV length for transcription"}
	}
	pcm := wav[wavHeaderSize:]
	textBytes := 0
	for _, line := range progress.lines {
		textBytes += len(line.Content)
	}
	for start := 0; start < len(pcm); start += googleCloudChunkPCMBytes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if p.taskIsShort(task) {
			return errRecognitionPolicyStopped
		}
		end := min(start+googleCloudChunkPCMBytes, len(pcm))
		offset := float64(start/2) / audioSampleRate
		length := min(float64((end-start)/2)/audioSampleRate, duration-offset)
		chunk := audio
		if len(pcm) > googleCloudChunkPCMBytes {
			var err error
			chunk, err = p.googleCloudWAVChunk([wavHeaderSize]byte(wav), pcm[start:end])
			if err != nil {
				return err
			}
		}
		result, err := p.transcribe(ctx, client, chunk, length)
		if chunk != audio {
			chunk.Close()
		}
		if err != nil {
			if detail, ok := errors.AsType[*failure](err); !ok || detail.kind != "asr_no_speech" {
				return err
			}
		}
		for _, line := range result {
			textBytes += len(line.Content)
			if textBytes > maxTranscript {
				return &failure{kind: "invalid_response", message: "transcription exceeds the model input limit"}
			}
			line.From += audioStart + offset
			line.To += audioStart + offset
			progress.lines = append(progress.lines, line)
		}
		if end-start == googleCloudChunkPCMBytes {
			progress.chunks++
		}
	}
	if len(progress.lines) == 0 {
		return &failure{kind: "asr_no_speech", message: "transcription returned no speech; advertisement recognition skipped"}
	}
	return nil
}

func (p *bilijump) googleCloudWAVChunk(header [wavHeaderSize]byte, pcm []byte) (*membuffer.View, error) {
	setWAVLengths(&header, len(pcm))
	r := io.MultiReader(bytes.NewReader(header[:]), bytes.NewReader(pcm))
	view, err := membuffer.ReadExact(r, int64(wavHeaderSize+len(pcm)), p.budget)
	if err != nil {
		view.Close()
		return nil, errors.New("transcription upload memory budget exhausted")
	}
	return view, nil
}
