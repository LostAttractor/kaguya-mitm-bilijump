// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"encoding/json/jsontext"
	"strings"
	"unicode"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
)

func googleASROffset(value jsontext.Value) *float64 {
	var offset durationpb.Duration
	if value.Kind() != '"' || protojson.Unmarshal(value, &offset) != nil {
		return nil
	}
	return new(float64(offset.Seconds) + float64(offset.Nanos)/1e9)
}

func googleASRCoversText(text string, words []transcriptionWord) bool {
	keep := func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsPunct(r) {
			return -1
		}
		return r
	}
	remaining := strings.Map(keep, text)
	for _, word := range words {
		var ok bool
		remaining, ok = strings.CutPrefix(remaining, strings.Map(keep, word.Word))
		if !ok {
			return false
		}
	}
	return remaining == ""
}

// Google can round short words to a single instant. Attach their text to a
// neighboring timed word instead of making a zero-width subtitle or dropping it.
func googleASRWordSubtitles(words []transcriptionWord, duration float64, invalid *failure) ([]subtitle, error) {
	if !timeline.ValidDuration(duration) {
		return nil, invalid
	}
	first, previous, textBytes := -1, float64(-1), 0
	for i, word := range words {
		if word.Start == nil || word.End == nil {
			return nil, invalid
		}
		start, end := *word.Start, *word.End
		if start < 0 || end < start || end > duration+1 || start < previous || start > duration || start == duration && end > start {
			return nil, invalid
		}
		previous = start
		textBytes += len(strings.TrimSpace(word.Word))
		if textBytes > maxTranscript {
			return nil, &failure{kind: "invalid_response", message: "transcription exceeds the model input limit"}
		}
		if first < 0 && end > start {
			first = i
		}
	}
	if first < 0 {
		return nil, invalid
	}
	n := 0
	for start, timed := 0, first; timed < len(words); {
		next := timed + 1
		for next < len(words) && *words[next].Start == *words[next].End {
			next++
		}
		end := next
		if next < len(words) {
			midpoint := (*words[timed].End + *words[next].Start) / 2
			for end > timed+1 && *words[end-1].Start > midpoint {
				end--
			}
		}
		word := words[timed]
		if end-start > 1 {
			var text strings.Builder
			for _, part := range words[start:end] {
				if text.Len() > 0 {
					text.WriteByte(' ')
				}
				text.WriteString(strings.TrimSpace(part.Word))
			}
			word.Word = text.String()
			word.Start = words[start].Start
			word.End = new(max(*word.End, *words[end-1].End))
		}
		words[n] = word
		n++
		start, timed = end, next
	}
	words = words[:n]
	return (transcriptionResponse{Words: &words}).subtitles(duration)
}
