// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
)

func googleCloudUpload(model, language string) (prefix, suffix string, err error) {
	config, err := json.Marshal(struct {
		Model     string          `json:"model"`
		Languages []string        `json:"languageCodes"`
		Decoding  struct{}        `json:"autoDecodingConfig"`
		Features  map[string]bool `json:"features"`
	}{Model: model, Languages: []string{language}, Features: map[string]bool{"enableWordTimeOffsets": true}})
	if err != nil {
		return "", "", errors.New("invalid Google Cloud transcription configuration")
	}
	// Replace named recognizer defaults, especially cumulative diarization words.
	return `{"configMask":"*","config":` + string(config) + `,"content":"`, `"}`, nil
}

func googleCloudSubtitles(data []byte, duration float64) ([]subtitle, error) {
	var response *struct {
		Results []struct {
			Alternatives []struct {
				Transcript *string `json:"transcript"`
				Words      []struct {
					Word  string         `json:"word"`
					Start jsontext.Value `json:"startOffset"`
					End   jsontext.Value `json:"endOffset"`
				} `json:"words"`
			} `json:"alternatives"`
		} `json:"results"`
		Metadata *struct{}                 `json:"metadata"`
		Extra    map[string]jsontext.Value `json:",embed"`
	}
	invalid := &failure{kind: "invalid_response", message: "Google Cloud transcription requires words with valid timestamps"}
	if err := json.Unmarshal(data, &response); err != nil || response == nil {
		return nil, invalid
	}
	if _, failed := response.Extra["error"]; failed {
		return nil, &failure{kind: "asr_api_error", message: "Google Cloud transcription did not return a successful result"}
	}
	if len(response.Results) == 0 {
		if len(response.Extra) != 0 {
			return nil, invalid
		}
		return nil, &failure{kind: "asr_no_speech", message: "transcription returned no speech; advertisement recognition skipped"}
	}
	var words []transcriptionWord
	for _, result := range response.Results {
		if len(result.Alternatives) == 0 {
			return nil, invalid
		}
		best := result.Alternatives[0]
		if len(best.Words) == 0 || len(best.Words) > 20000-len(words) {
			return nil, invalid
		}
		start := len(words)
		for _, word := range best.Words {
			start, end := googleASROffset(word.Start), googleASROffset(word.End)
			if start == nil || end == nil || strings.TrimSpace(word.Word) == "" {
				return nil, invalid
			}
			words = append(words, transcriptionWord{Start: start, End: end, Word: word.Word})
		}
		if best.Transcript != nil && !googleASRCoversText(*best.Transcript, words[start:]) {
			return nil, invalid
		}
	}
	return googleASRWordSubtitles(words, duration, invalid)
}
