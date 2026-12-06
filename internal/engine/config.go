// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"cmp"
	"errors"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/session"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/config_parser"
)

type config struct {
	APIURL           string        `plugin:"api_url"`
	APIKey           string        `plugin:"api_key"`
	APIKeyEnv        string        `plugin:"api_key_env"`
	Model            string        `plugin:"model"`
	ASRProvider      string        `plugin:"asr_provider"`
	ASRAPIURL        string        `plugin:"asr_api_url"`
	ASRAPIKey        string        `plugin:"asr_api_key"`
	ASRAPIKeyEnv     string        `plugin:"asr_api_key_env"`
	ASRModel         string        `plugin:"asr_model"`
	ASRLanguage      string        `plugin:"asr_language"`
	ASRMaxAudioBytes int           `plugin:"asr_max_audio_bytes" default:"25165824"`
	Cookie           string        `plugin:"cookie"`
	CookieEnv        string        `plugin:"cookie_env"`
	CaptureCookie    bool          `plugin:"capture_cookie" default:"true"`
	PersistCookie    bool          `plugin:"persist_cookie" default:"true"`
	CloudCache       bool          `plugin:"cloud_cache" default:"true"`
	CloudWriteback   bool          `plugin:"cloud_writeback"`
	CloudAPIURL      string        `plugin:"cloud_api_url" default:"https://api.cloudflare.com/client/v4/accounts/34c49ed8e1d2bd41c330fb65de4c5890/d1/database/c1ad567a-2375-49b4-83e2-d1de52a0902f/query"`
	CloudAPIKey      string        `plugin:"cloud_api_key"`
	CloudAPIKeyEnv   string        `plugin:"cloud_api_key_env"`
	CloudTimeout     time.Duration `plugin:"cloud_timeout" default:"3s"`
	CacheFile        string        `plugin:"cache_file"`
	WaitTimeout      time.Duration `plugin:"wait_timeout"`
	TaskTimeout      time.Duration `plugin:"task_timeout" default:"120s"`
	CacheTTL         time.Duration `plugin:"cache_ttl" default:"24h"`
	RetryAfter       time.Duration `plugin:"retry_after" default:"1m"`
	Workers          int           `plugin:"workers" default:"2"`
	QueueSize        int           `plugin:"queue_size" default:"32"`
	CacheEntries     int           `plugin:"cache_entries" default:"512"`

	ASRGoogleCredentialsEnv string `plugin:"asr_google_credentials_env"`
	googleCredentials       *googleCredentials
}

func parseConfig(section *config_parser.Section) (config, error) {
	var c config
	err := plugin.DecodeSettings(section, &c)
	return c, err
}

func (c *config) validate() error {
	for _, secret := range []struct {
		value *string
		env   string
	}{{&c.APIKey, c.APIKeyEnv}, {&c.Cookie, c.CookieEnv}, {&c.CloudAPIKey, c.CloudAPIKeyEnv}, {&c.ASRAPIKey, c.ASRAPIKeyEnv}} {
		if secret.env != "" {
			if *secret.value != "" {
				return errors.New("configure a secret value or its environment variable, not both")
			}
			*secret.value = os.Getenv(secret.env)
			if *secret.value == "" {
				return errors.New("configured bilijump secret environment variable is empty")
			}
		}
		if len(*secret.value) > 16384 || strings.ContainsAny(*secret.value, "\r\n") {
			return errors.New("invalid bilijump credential")
		}
	}
	if c.CloudCache {
		if parseAPIEndpoint(c.CloudAPIURL) == nil {
			return errors.New("cloud_api_url must be a complete HTTP(S) D1 query endpoint")
		}
		if c.CloudAPIKey == "" && c.CloudAPIURL == defaultCloudAPIURL {
			c.CloudAPIKey = defaultCloudAPIKey
		}
	}
	if !c.CloudCache || c.APIURL != "" || c.Model != "" || c.APIKey != "" {
		if parseAPIEndpoint(c.APIURL) == nil {
			return errors.New("api_url must be a complete HTTP(S) chat completions endpoint")
		}
		if strings.TrimSpace(c.Model) == "" || len(c.Model) > 256 {
			return errors.New("model is required and must be at most 256 bytes")
		}
	}
	if c.CloudWriteback && !c.CloudCache {
		return errors.New("cloud_writeback requires cloud_cache")
	}
	if err := c.validateASR(); err != nil {
		return err
	}
	if c.CloudTimeout <= 0 || c.CloudTimeout > 30*time.Second {
		return errors.New("cloud_timeout must be positive and at most 30s")
	}
	if c.Workers < 1 || c.Workers > 16 || c.QueueSize < 1 || c.QueueSize > 1024 || c.CacheEntries < c.Workers+c.QueueSize || c.CacheEntries > 8192 {
		return errors.New("require workers 1..16, queue_size 1..1024, and cache_entries workers+queue_size..8192")
	}
	if c.TaskTimeout <= 0 || c.TaskTimeout > 10*time.Minute || c.WaitTimeout < 0 || c.WaitTimeout > c.TaskTimeout || c.CacheTTL <= 0 || c.CacheTTL > 30*24*time.Hour || c.RetryAfter < time.Second || c.RetryAfter > c.CacheTTL {
		return errors.New("invalid bilijump timeout or cache lifetime")
	}
	if c.Cookie != "" {
		c.Cookie = session.Sanitize(c.Cookie)
		if c.Cookie == "" {
			return errors.New("cookie contains no supported Bilibili credentials")
		}
	}
	return nil
}

func parseAPIEndpoint(endpoint string) *url.URL {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Fragment != "" {
		return nil
	}
	return u
}

const cloudflareWhisper = "@cf/openai/whisper"

const cloudflareWhisperTurbo = "@cf/openai/whisper-large-v3-turbo"

var googleRecognizerPath = regexp.MustCompile(`^/v2/projects/[A-Za-z0-9.:-]+/locations/[a-z0-9-]+/recognizers/[a-z0-9_-]+:recognize$`)
var googleLanguageCode = regexp.MustCompile(`^[A-Za-z]{2,8}(-[A-Za-z0-9]{1,8})*$`)

func (c *config) validateASR() error {
	if c.ASRGoogleCredentialsEnv != "" {
		if c.ASRProvider != "google_cloud" || c.ASRAPIKey != "" || c.ASRAPIKeyEnv != "" {
			return errors.New("asr_google_credentials_env requires google_cloud and is mutually exclusive with asr_api_key and asr_api_key_env")
		}
		credentials, err := parseGoogleCredentials(os.Getenv(c.ASRGoogleCredentialsEnv))
		if err != nil {
			return err
		}
		c.googleCredentials = credentials
	}
	if c.ASRLanguage != "" && c.ASRProvider != "google_cloud" {
		return errors.New("asr_language is only supported by google_cloud")
	}
	switch c.ASRProvider {
	case "":
		if c.ASRAPIURL != "" || c.ASRAPIKey != "" || c.ASRModel != "" {
			return errors.New("asr_provider is required when configuring transcription")
		}
		return nil
	case "openai":
		c.ASRAPIURL = cmp.Or(c.ASRAPIURL, "https://api.openai.com/v1/audio/transcriptions")
		c.ASRModel = cmp.Or(c.ASRModel, "whisper-1")
	case "gemini":
		c.ASRAPIURL = cmp.Or(c.ASRAPIURL, "https://generativelanguage.googleapis.com/v1beta/interactions")
		c.ASRModel = cmp.Or(c.ASRModel, "gemini-3.5-transcribe")
		if c.ASRAPIKey == "" {
			return errors.New("gemini transcription requires asr_api_key or asr_api_key_env")
		}
	case "google_cloud":
		c.ASRModel = cmp.Or(c.ASRModel, "chirp_3")
		c.ASRLanguage = cmp.Or(c.ASRLanguage, "auto")
		if len(c.ASRLanguage) > 63 || !googleLanguageCode.MatchString(c.ASRLanguage) {
			return errors.New("google_cloud asr_language must be auto or a single language code")
		}
		if c.googleCredentials == nil && c.ASRAPIKey == "" {
			return errors.New("google_cloud transcription requires asr_google_credentials_env or an OAuth access token in asr_api_key or asr_api_key_env")
		}
	case "cloudflare":
		c.ASRModel = cmp.Or(c.ASRModel, cloudflareWhisperTurbo)
		if c.ASRModel != cloudflareWhisper && c.ASRModel != cloudflareWhisperTurbo {
			return errors.New("cloudflare asr_model must be @cf/openai/whisper or @cf/openai/whisper-large-v3-turbo")
		}
		if c.ASRAPIKey == "" {
			return errors.New("cloudflare transcription requires asr_api_key or asr_api_key_env")
		}
	default:
		return errors.New("asr_provider must be openai, cloudflare, gemini or google_cloud, or omitted to disable transcription")
	}
	if c.APIURL == "" || c.Model == "" {
		return errors.New("transcription requires api_url and model for advertisement recognition")
	}
	u := parseAPIEndpoint(c.ASRAPIURL)
	if u == nil {
		return errors.New("asr_api_url must be an HTTP(S) transcription endpoint")
	}
	if (c.ASRProvider == "google_cloud" || c.ASRProvider == "gemini") && u.Scheme != "https" {
		return errors.New("Google transcription requires an HTTPS asr_api_url")
	}
	switch c.ASRProvider {
	case "google_cloud":
		if u.RawQuery != "" || u.ForceQuery || !googleRecognizerPath.MatchString(u.EscapedPath()) {
			return errors.New("google_cloud asr_api_url must end in /v2/projects/PROJECT/locations/LOCATION/recognizers/RECOGNIZER:recognize without a query")
		}
	case "cloudflare":
		if u.RawQuery != "" || u.ForceQuery || !strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/ai/run") {
			return errors.New("cloudflare asr_api_url must end in /ai/run without a query")
		}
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
	fields := []string{"asr-segment-wav", c.ASRProvider, c.ASRAPIURL, c.ASRAPIKey, c.ASRModel, strconv.Itoa(c.ASRMaxAudioBytes)}
	if c.ASRLanguage != "" {
		fields = append(fields, c.ASRLanguage)
	}
	if c.googleCredentials != nil {
		fields = append(fields, "google-oauth", c.googleCredentials.cacheID)
	}
	return strings.Join(fields, "\x00") + "\x00"
}

// Public shared-cache client configuration distributed with the browser extension:
// https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/BilibiliAiSkip/background.js#L359
// The default token is used only for the exact upstream endpoint. Custom
// endpoints receive only explicitly configured credentials.
const (
	defaultCloudAPIURL = "https://api.cloudflare.com/client/v4/accounts/34c49ed8e1d2bd41c330fb65de4c5890/d1/database/c1ad567a-2375-49b4-83e2-d1de52a0902f/query"
	defaultCloudAPIKey = "Dmlpe9TkvsvBCE0N-FkqeRkN5ANCyHTnUSnAtGCH"
)

func (c config) cloudNamespace() string {
	if !c.CloudCache {
		return ""
	}
	// A different endpoint/credential must not reuse a previous cache's results.
	return strings.Join([]string{"cloud-v1", c.CloudAPIURL, c.CloudAPIKey, ""}, "\x00")
}
