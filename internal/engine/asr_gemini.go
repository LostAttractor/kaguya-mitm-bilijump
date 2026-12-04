// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
)

func geminiUpload(model string) (prefix, suffix string, err error) {
	if !strings.HasPrefix(model, "models/") {
		model = "models/" + model
	}
	encodedModel, err := json.Marshal(model)
	if err != nil {
		return "", "", err
	}
	return `{"model":` + string(encodedModel) + `,"store":false,"generation_config":{"transcription_config":{"mode":{"type":"verbatim","timestamp_granularities":["word"]}}},"input":[{"type":"audio","mime_type":"audio/wav","data":"`, `"}]}`, nil
}

func geminiSubtitles(data []byte, duration float64) ([]subtitle, error) {
	var interaction struct {
		Status string           `json:"status"`
		Errors []jsontext.Value `json:"errors"`
		Steps  []struct {
			Type    string `json:"type"`
			Content []struct {
				Type        string  `json:"type"`
				Text        *string `json:"text"`
				Annotations []struct {
					Type  string         `json:"type"`
					Text  string         `json:"text"`
					Start jsontext.Value `json:"start_offset"`
					End   jsontext.Value `json:"end_offset"`
				} `json:"annotations"`
			} `json:"content"`
		} `json:"steps"`
	}
	invalid := &failure{kind: "invalid_response", message: "invalid Gemini timestamped transcription response"}
	if json.Unmarshal(data, &interaction) != nil || interaction.Status == "" {
		return nil, invalid
	}
	if interaction.Status != "completed" || len(interaction.Errors) > 0 {
		return nil, &failure{kind: "asr_api_error", message: "Gemini transcription did not complete successfully"}
	}
	var transcript transcriptionResponse
	var words []transcriptionWord
	for _, step := range interaction.Steps {
		if step.Type != "model_output" {
			continue
		}
		for _, content := range step.Content {
			if content.Type != "text" {
				continue
			}
			if content.Text == nil {
				return nil, invalid
			}
			transcript.Text = content.Text
			start := len(words)
			for _, annotation := range content.Annotations {
				if annotation.Type != "word_info" {
					continue
				}
				if len(words) >= 20000 || strings.TrimSpace(annotation.Text) == "" {
					return nil, invalid
				}
				words = append(words, transcriptionWord{googleASROffset(annotation.Start), googleASROffset(annotation.End), annotation.Text})
			}
			if !googleASRCoversText(*content.Text, words[start:]) {
				return nil, invalid
			}
		}
	}
	if len(words) > 0 {
		return googleASRWordSubtitles(words, duration, invalid)
	}
	transcript.Words = &words
	return transcript.subtitles(duration)
}
