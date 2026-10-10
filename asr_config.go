// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"cmp"
	"errors"
	"net/url"
	"strconv"
	"strings"
)

const cloudflareWhisper = "@cf/openai/whisper"
const cloudflareWhisperTurbo = "@cf/openai/whisper-large-v3-turbo"

func (c *config) validateASR() error {
	switch c.ASRProvider {
	case "":
		if c.ASRAPIURL != "" || c.ASRAPIKey != "" || c.ASRModel != "" {
			return errors.New("asr_provider is required when configuring transcription")
		}
		return nil
	case "openai":
		c.ASRAPIURL = cmp.Or(c.ASRAPIURL, "https://api.openai.com/v1/audio/transcriptions")
		c.ASRModel = cmp.Or(c.ASRModel, "whisper-1")
	case "cloudflare":
		c.ASRModel = cmp.Or(c.ASRModel, cloudflareWhisperTurbo)
		if c.ASRModel != cloudflareWhisper && c.ASRModel != cloudflareWhisperTurbo {
			return errors.New("cloudflare asr_model must be @cf/openai/whisper or @cf/openai/whisper-large-v3-turbo")
		}
		if c.ASRAPIKey == "" {
			return errors.New("cloudflare transcription requires asr_api_key or asr_api_key_env")
		}
		u, err := url.Parse(c.ASRAPIURL)
		if err != nil || u.RawQuery != "" || !strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/ai/run") {
			return errors.New("cloudflare asr_api_url must end in /ai/run without a query")
		}
	default:
		return errors.New("asr_provider must be openai or cloudflare, or omitted to disable transcription")
	}
	if c.APIURL == "" || c.Model == "" {
		return errors.New("transcription requires api_url and model for advertisement recognition")
	}
	if !validAPIEndpoint(c.ASRAPIURL) {
		return errors.New("asr_api_url must be an HTTP(S) transcription endpoint")
	}
	if strings.TrimSpace(c.ASRModel) == "" || len(c.ASRModel) > 256 || strings.ContainsAny(c.ASRModel, "\r\n") {
		return errors.New("asr_model must be nonempty and at most 256 bytes")
	}
	if c.ASRMaxAudioBytes < 1 || c.ASRMaxAudioBytes > 25<<20 {
		return errors.New("asr_max_audio_bytes must be between 1 and 26214400")
	}
	return nil
}

func (c config) asrNamespace() string {
	if c.ASRProvider == "" {
		return ""
	}
	return strings.Join([]string{"asr-v1", c.ASRProvider, c.ASRAPIURL, c.ASRAPIKey, c.ASRModel, strconv.Itoa(c.ASRMaxAudioBytes), ""}, "\x00")
}
