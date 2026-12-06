// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"math"
	"os/exec"
	"strconv"
	"strings"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

// Only a declared, indexed endpoint can turn a short decode into known silence.
func (p *bilijump) audioEnd(ctx context.Context, source *audioRangeSource, localURL string) (int64, error) {
	binaryPath, err := exec.LookPath("ffprobe")
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return 0, cause
		}
		return 0, &failure{kind: "audio_unavailable", message: "ffprobe is required to verify the audio track end"}
	}
	index, err := source.movieIndex(ctx)
	if err != nil {
		return 0, err
	}
	output := membuffer.Buffer{Budget: p.budget, Limit: 4096}
	defer output.Close()
	cmd := audioCommand(ctx, binaryPath,
		"-v", "error", "-read_intervals", "%+#1", "-select_streams", "a:0",
		"-show_entries", "stream=id,start_pts,duration_ts,time_base,nb_frames", "-of", "json", "-i", localURL)
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return 0, cause
		}
		return 0, &failure{kind: "audio_unavailable", message: "ffprobe could not verify the audio track end"}
	}
	if cause := context.Cause(ctx); cause != nil {
		return 0, cause
	}
	view := output.View()
	defer view.Close()
	var metadata struct {
		Streams []struct {
			ID       string `json:"id"`
			Start    *int64 `json:"start_pts"`
			Duration int64  `json:"duration_ts"`
			TimeBase string `json:"time_base"`
			Frames   string `json:"nb_frames"`
		} `json:"streams"`
	}
	invalid := &failure{kind: "invalid_response", message: "audio track has no valid declared endpoint"}
	if json.Unmarshal(view.Bytes(), &metadata) != nil || len(metadata.Streams) != 1 {
		return 0, invalid
	}
	stream := metadata.Streams[0]
	if index != nil {
		track, err := strconv.ParseUint(stream.ID, 0, 32)
		if err != nil || uint32(track) != index.track {
			return 0, &failure{kind: "invalid_response", message: "audio segment index does not identify the selected track"}
		}
		return index.end, nil
	}
	numerator, denominator, ok := strings.Cut(stream.TimeBase, "/")
	n, nErr := strconv.ParseInt(numerator, 10, 64)
	d, dErr := strconv.ParseInt(denominator, 10, 64)
	frames, framesErr := strconv.ParseUint(stream.Frames, 10, 64)
	if !ok || nErr != nil || dErr != nil || framesErr != nil || n <= 0 || d <= 0 || frames == 0 || stream.Start == nil || stream.Duration <= 0 {
		return 0, invalid
	}
	unit := float64(n) / float64(d)
	start, duration := float64(*stream.Start)*unit, float64(stream.Duration)*unit
	end := start + duration
	if math.Abs(start) > timeline.MaxVideoSeconds || !timeline.ValidDuration(duration) || !timeline.ValidDuration(end) {
		return 0, invalid
	}
	return int64(math.Round(end * audioSampleRate)), nil
}

type audioBox struct {
	kind       string
	start, end int64
}

// Skip payloads using box sizes; every header read shares the source's budgets.
func (s *audioRangeSource) audioBox(ctx context.Context, offset, end int64) (audioBox, error) {
	invalid := &failure{kind: "invalid_response", message: "invalid audio container box"}
	if offset < 0 || end-offset < 8 {
		return audioBox{}, invalid
	}
	view, err := s.fetch(ctx, offset, offset+min(16, end-offset)-1)
	if err != nil {
		return audioBox{}, err
	}
	defer view.Close()
	data := view.Bytes()
	size, header := uint64(binary.BigEndian.Uint32(data)), uint64(8)
	switch size {
	case 0:
		s.mu.Lock()
		fileEnd := s.size
		s.mu.Unlock()
		if end != fileEnd {
			return audioBox{}, invalid
		}
		size = uint64(end - offset)
	case 1:
		if len(data) < 16 {
			return audioBox{}, invalid
		}
		size, header = binary.BigEndian.Uint64(data[8:]), 16
	}
	if size < header || size > uint64(end-offset) {
		return audioBox{}, invalid
	}
	return audioBox{kind: string(data[4:8]), start: offset + int64(header), end: offset + int64(size)}, nil
}

type audioSegmentIndex struct {
	track uint32
	end   int64 // Original media time, in output samples.
}

// Fragment duration estimates are not EOF proof; a complete sidx can be.
func (s *audioRangeSource) movieIndex(ctx context.Context) (*audioSegmentIndex, error) {
	s.mu.Lock()
	size := s.size
	s.mu.Unlock()
	unsupported := &failure{kind: "invalid_response", message: "audio has no complete declared EOF index"}
	found, fragmented := false, false
	var index *audioBox
	for offset := int64(0); offset < size; {
		box, err := s.audioBox(ctx, offset, size)
		if err != nil {
			return nil, err
		}
		switch box.kind {
		case "moof":
			if !found || index == nil {
				return nil, unsupported
			}
			return s.readSegmentIndex(ctx, *index, offset, size)
		case "sidx":
			if index != nil {
				return nil, unsupported
			}
			index = new(box)
		case "moov":
			found = true
			for at := box.start; at < box.end; {
				child, err := s.audioBox(ctx, at, box.end)
				if err != nil {
					return nil, err
				}
				fragmented = fragmented || child.kind == "mvex"
				at = child.end
			}
		}
		offset = box.end
	}
	if !found || fragmented {
		return nil, unsupported
	}
	return nil, nil
}

func (s *audioRangeSource) readSegmentIndex(ctx context.Context, box audioBox, first, fileEnd int64) (*audioSegmentIndex, error) {
	invalid := &failure{kind: "invalid_response", message: "unsupported or incomplete audio segment index"}
	length := box.end - box.start
	// A full-box header plus at most uint16 reference_count twelve-byte entries.
	if length < 24 || length > 32+12*math.MaxUint16 {
		return nil, invalid
	}
	buffer := membuffer.Buffer{Budget: s.budget, Limit: length}
	defer buffer.Close()
	for at := box.start; at < box.end; {
		n := min(int64(audioRangeChunk), box.end-at)
		view, err := s.fetch(ctx, at, at+n-1)
		if err != nil {
			return nil, err
		}
		_, err = buffer.Write(view.Bytes())
		view.Close()
		if err != nil {
			return nil, err
		}
		at += n
	}
	view := buffer.View()
	defer view.Close()
	data := view.Bytes()
	track, scale := binary.BigEndian.Uint32(data[4:]), binary.BigEndian.Uint32(data[8:])
	if data[1] != 0 || data[2] != 0 || data[3] != 0 || track == 0 || scale == 0 {
		return nil, invalid
	}
	var ticks, offset uint64
	var at int
	switch data[0] {
	case 0:
		ticks, offset = uint64(binary.BigEndian.Uint32(data[12:])), uint64(binary.BigEndian.Uint32(data[16:]))
		at = 20
	case 1:
		if len(data) < 32 {
			return nil, invalid
		}
		ticks, offset = binary.BigEndian.Uint64(data[12:]), binary.BigEndian.Uint64(data[20:])
		at = 28
	default:
		return nil, invalid
	}
	count := int(binary.BigEndian.Uint16(data[at+2:]))
	if binary.BigEndian.Uint16(data[at:]) != 0 || count == 0 || len(data) != at+4+12*count || offset > uint64(fileEnd-box.end) || box.end+int64(offset) != first {
		return nil, invalid
	}
	position := first
	var firstEnd, lastStart int64
	for i := 0; i < count; i++ {
		entryOffset := at + 4 + 12*i
		reference, duration := binary.BigEndian.Uint32(data[entryOffset:]), binary.BigEndian.Uint32(data[entryOffset+4:])
		if reference>>31 != 0 || reference == 0 || duration == 0 || int64(reference) > fileEnd-position || uint64(duration) > math.MaxUint64-ticks {
			return nil, invalid
		}
		ticks += uint64(duration)
		if i == 0 {
			firstEnd = position + int64(reference)
		}
		lastStart = position
		position += int64(reference)
	}
	seconds := float64(ticks) / float64(scale)
	if position != fileEnd || !timeline.ValidDuration(seconds) {
		return nil, invalid
	}
	verifyFragment := func(start, end int64) error {
		fragment := false
		for pos := start; pos < end; {
			child, err := s.audioBox(ctx, pos, end)
			if err != nil {
				return err
			}
			if child.kind == "sidx" || child.kind == "moov" {
				return invalid
			}
			fragment = fragment || child.kind == "moof"
			pos = child.end
		}
		if !fragment {
			return invalid
		}
		return nil
	}
	if err := verifyFragment(first, firstEnd); err != nil {
		return nil, err
	}
	if count > 1 {
		if err := verifyFragment(lastStart, fileEnd); err != nil {
			return nil, err
		}
	}
	end := int64(math.Round(seconds * audioSampleRate))
	if end == 0 {
		return nil, invalid
	}
	return &audioSegmentIndex{track: track, end: end}, nil
}
