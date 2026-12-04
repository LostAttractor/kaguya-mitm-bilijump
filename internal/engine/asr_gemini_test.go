// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestGeminiUpload(t *testing.T) {
	for _, model := range []string{"gemini-3.5-transcribe", "models/gemini-3.5-transcribe"} {
		prefix, suffix, err := geminiUpload(model)
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Model string `json:"model"`
			Store *bool  `json:"store"`
			Input []struct {
				Type string `json:"type"`
				MIME string `json:"mime_type"`
				Data []byte `json:"data"`
			} `json:"input"`
			Generation struct {
				Transcription struct {
					Mode struct {
						Type        string   `json:"type"`
						Granularity []string `json:"timestamp_granularities"`
					} `json:"mode"`
				} `json:"transcription_config"`
			} `json:"generation_config"`
		}
		if err := json.Unmarshal([]byte(prefix+"UklGRg=="+suffix), &got); err != nil {
			t.Fatal(err)
		}
		if got.Model != "models/gemini-3.5-transcribe" || got.Store == nil || *got.Store || len(got.Input) != 1 ||
			got.Input[0].Type != "audio" || got.Input[0].MIME != "audio/wav" || string(got.Input[0].Data) != "RIFF" ||
			got.Generation.Transcription.Mode.Type != "verbatim" || !slices.Equal(got.Generation.Transcription.Mode.Granularity, []string{"word"}) {
			t.Fatalf("unexpected Gemini request: %+v", got)
		}
	}
}

func TestGeminiSubtitles(t *testing.T) {
	const first = `{"type":"model_output","content":[{"type":"text","text":"Hello world","annotations":[{"type":"word_info","text":"Hello","start_offset":"0s","end_offset":"0.400s"},{"type":"word_info","text":"world","start_offset":"0.500s","end_offset":"0.800s"}]}]}`
	const second = `{"type":"model_output","content":[{"type":"text","text":"Again","annotations":[{"type":"word_info","text":"Again","start_offset":"2.000000001s","end_offset":"2.500s"}]}]}`
	const untimed = `{"type":"model_output","content":[{"type":"text","text":"Missing"}]}`
	for _, tc := range []struct {
		name string
		body string
		kind string
		want []subtitle
	}{
		{"timed words", `{"status":"completed","steps":[` + first + `,` + second + `]}`, "", []subtitle{{0, 0.8, "Hello world"}, {2.000000001, 2.5, "Again"}}},
		{"silence", `{"status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":""}]}]}`, "asr_no_speech", nil},
		{"unfinished", `{"status":"requires_continuation","steps":[` + first + `]}`, "asr_api_error", nil},
		{"diagnostic", `{"status":"completed","steps":[` + first + `],"errors":[{"code":"partial_decode"}]}`, "asr_api_error", nil},
		{"untimed continuation", `{"status":"completed","steps":[` + first + `,` + untimed + `]}`, "invalid_response", nil},
		{"partial annotations in final block", `{"status":"completed","steps":[` + first + `,` + strings.Replace(second, `"text":"Again"`, `"text":"Again, more"`, 1) + `]}`, "invalid_response", nil},
		{"case mismatch", `{"status":"completed","steps":[` + strings.Replace(first, `"text":"Hello world"`, `"text":"hello world"`, 1) + `]}`, "invalid_response", nil},
		{"symbol mismatch", `{"status":"completed","steps":[` + strings.Replace(first, `"text":"Hello world"`, `"text":"Hello $world"`, 1) + `]}`, "invalid_response", nil},
		{"Chinese punctuation and point word", `{"status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"\u672c\u671f\uff0c\u8d5e\u52a9\uff01","annotations":[{"type":"word_info","text":"\u672c\u671f","start_offset":"0s","end_offset":"0.5s"},{"type":"word_info","text":"\u8d5e\u52a9","start_offset":"0.5s","end_offset":"0.5s"}]}]}]}`, "", []subtitle{{0, 0.5, "\u672c\u671f \u8d5e\u52a9"}}},
		{"untimed Chinese word", `{"status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"\u672c\u671f\uff0c\u8d5e\u52a9\uff01","annotations":[{"type":"word_info","text":"\u672c\u671f","start_offset":"0s","end_offset":"0.5s"}]}]}]}`, "invalid_response", nil},
		{"point words only", `{"status":"completed","steps":[` + strings.ReplaceAll(second, `2.500s`, `2.000000001s`) + `]}`, "invalid_response", nil},
		{"invalid duration", `{"status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"x","annotations":[{"type":"word_info","text":"x","start_offset":"1ms","end_offset":"1s"}]}]}]}`, "invalid_response", nil},
		{"missing duration", `{"status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"x","annotations":[{"type":"word_info","text":"x","end_offset":"1s"}]}]}]}`, "invalid_response", nil},
		{"missing output", `{"status":"completed","steps":[]}`, "invalid_response", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := geminiSubtitles([]byte(tc.body), 3)
			if tc.kind != "" {
				failed, ok := errors.AsType[*failure](err)
				if !ok || failed.kind != tc.kind || len(got) != 0 {
					t.Fatalf("subtitles = %+v, err = %#v, want %s", got, err, tc.kind)
				}
			} else if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("subtitles = %+v, err = %v, want %+v", got, err, tc.want)
			}
		})
	}
}
