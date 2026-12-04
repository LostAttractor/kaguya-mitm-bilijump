// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestGoogleCloudUpload(t *testing.T) {
	const model, language = `chirp_3"escape`, "cmn-Hans-CN"
	prefix, suffix, err := googleCloudUpload(model, language)
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		ConfigMask string `json:"configMask"`
		Content    []byte `json:"content"`
		Config     struct {
			Model              string    `json:"model"`
			LanguageCodes      []string  `json:"languageCodes"`
			AutoDecodingConfig *struct{} `json:"autoDecodingConfig"`
			Features           struct {
				EnableWordTimeOffsets bool `json:"enableWordTimeOffsets"`
			} `json:"features"`
		} `json:"config"`
	}
	if err := json.Unmarshal([]byte(prefix+base64.StdEncoding.EncodeToString(fixtureAudio)+suffix), &request, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	c := request.Config
	if c.Model != model || !slices.Equal(c.LanguageCodes, []string{language}) || c.AutoDecodingConfig == nil || !c.Features.EnableWordTimeOffsets || request.ConfigMask != "*" || !bytes.Equal(request.Content, fixtureAudio) {
		t.Fatalf("unexpected Speech-to-Text request: %+v", request)
	}
}

func TestGoogleCloudSubtitles(t *testing.T) {
	response := `{"metadata":{"totalBilledDuration":"12s"},"results":[
		{"alternatives":[{"transcript":"First, result!","words":[
			{"word":"First","startOffset":"0s","endOffset":"0.125s"},
			{"word":"result","startOffset":"0.250s","endOffset":"1.123456789s"}
		]}, {"transcript":"ignore alternative"}]},
		{"alternatives":[{"transcript":"second","words":[{"word":"second","startOffset":"7s","endOffset":"8.5s"}]}]}
	]}`
	lines, err := googleCloudSubtitles([]byte(response), 12)
	want := []subtitle{{From: 0, To: 1.123456789, Content: "First result"}, {From: 7, To: 8.5, Content: "second"}}
	if err != nil || !slices.Equal(lines, want) {
		t.Fatalf("lines=%v err=%v", lines, err)
	}
}

func TestGoogleCloudPointWords(t *testing.T) {
	const response = `{"results":[{"alternatives":[{"transcript":"I'd like to go!","words":[
		{"word":"I'd","startOffset":"0s","endOffset":"0s"},
		{"word":"like","startOffset":"0.1s","endOffset":"0.2s"},
		{"word":"to","startOffset":"0.2s","endOffset":"0.2s"},
		{"word":"go","startOffset":"1s","endOffset":"1s"}
	]}]}]}`
	lines, err := googleCloudSubtitles([]byte(response), 1)
	if err != nil || !slices.Equal(lines, []subtitle{{From: 0, To: 1, Content: "I'd like to go"}}) {
		t.Fatalf("point words were lost or became separate lines: %v, %v", lines, err)
	}
	const wordsOnly = `{"results":[{"alternatives":[{"words":[{"word":"speech","startOffset":"0s","endOffset":"1s"}]}]}]}`
	lines, err = googleCloudSubtitles([]byte(wordsOnly), 1)
	if err != nil || !slices.Equal(lines, []subtitle{{From: 0, To: 1, Content: "speech"}}) {
		t.Fatalf("optional transcript unexpectedly required: %v, %v", lines, err)
	}
}

func TestGoogleCloudPointWordAttachesToCloserSpan(t *testing.T) {
	const response = `{"results":[{"alternatives":[{"transcript":"first now second","words":[
		{"word":"first","startOffset":"0s","endOffset":"1s"},
		{"word":"now","startOffset":"50s","endOffset":"50s"},
		{"word":"second","startOffset":"50s","endOffset":"51s"}
	]}]}]}`
	lines, err := googleCloudSubtitles([]byte(response), 60)
	want := []subtitle{{From: 0, To: 1, Content: "first"}, {From: 50, To: 51, Content: "now second"}}
	if err != nil || !slices.Equal(lines, want) {
		t.Fatalf("point word crossed the silent gap: lines=%v err=%v", lines, err)
	}
}

func TestGoogleCloudRejectsUnusableResponses(t *testing.T) {
	for _, tc := range []struct{ name, body, reason string }{
		{"omitted results", `{}`, "asr_no_speech"},
		{"empty results", `{"results":[],"metadata":{"totalBilledDuration":"12s"}}`, "asr_no_speech"},
		{"API error", `{"error":{"message":"private message"}}`, "asr_api_error"},
		{"null body", `null`, "invalid_response"},
		{"wrong envelope", `{"text":"private message"}`, "invalid_response"},
		{"missing alternative", `{"results":[{"alternatives":[]}]}`, "invalid_response"},
		{"text only", `{"results":[{"alternatives":[{"transcript":"private message"}]}]}`, "invalid_response"},
		{"partially timed", `{"results":[{"alternatives":[{"transcript":"private message","words":[{"word":"private","startOffset":"0s","endOffset":"1s"}]}]}]}`, "invalid_response"},
		{"extra word", `{"results":[{"alternatives":[{"transcript":"","words":[{"word":"speech","startOffset":"0s","endOffset":"1s"}]}]}]}`, "invalid_response"},
		{"point words only", `{"results":[{"alternatives":[{"transcript":"speech","words":[{"word":"speech","startOffset":"0s","endOffset":"0s"}]}]}]}`, "invalid_response"},
		{"point out of order", `{"results":[{"alternatives":[{"words":[{"word":"speech","startOffset":"2s","endOffset":"3s"},{"word":"point","startOffset":"1s","endOffset":"1s"}]}]}]}`, "invalid_response"},
		{"point past window", `{"results":[{"alternatives":[{"words":[{"word":"speech","startOffset":"2s","endOffset":"3s"},{"word":"point","startOffset":"12.5s","endOffset":"12.5s"}]}]}]}`, "invalid_response"},
		{"missing start", `{"results":[{"alternatives":[{"words":[{"word":"speech","endOffset":"1s"}]}]}]}`, "invalid_response"},
		{"malformed offset", `{"results":[{"alternatives":[{"words":[{"word":"speech","startOffset":"5ms","endOffset":"1s"}]}]}]}`, "invalid_response"},
		{"negative offset", `{"results":[{"alternatives":[{"words":[{"word":"speech","startOffset":"-1s","endOffset":"1s"}]}]}]}`, "invalid_response"},
		{"past window", `{"results":[{"alternatives":[{"words":[{"word":"speech","startOffset":"0s","endOffset":"20s"}]}]}]}`, "invalid_response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := googleCloudSubtitles([]byte(tc.body), 12)
			f, ok := errors.AsType[*failure](err)
			if !ok || f.kind != tc.reason || strings.Contains(err.Error(), "private") {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}
