// SPDX-License-Identifier: AGPL-3.0-only

// Package bilijump is a reference native MITM plugin. It recognizes sponsored
// segments from subtitles in background workers and adds mobile airborne cues.
package bilijump

import (
	"errors"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/daeuniverse/dae/component/plugin"
	"github.com/daeuniverse/dae/pkg/config_parser"
)

type config struct {
	APIURL           string
	APIKey           string
	APIKeyEnv        string
	Model            string
	ASRProvider      string
	ASRAPIURL        string
	ASRAPIKey        string
	ASRAPIKeyEnv     string
	ASRModel         string
	ASRMaxAudioBytes int
	Cookie           string
	CookieEnv        string
	CaptureCookie    bool
	PersistCookie    bool
	CloudCache       bool
	CloudWriteback   bool
	CloudAPIURL      string
	CloudAPIKey      string
	CloudAPIKeyEnv   string
	CloudTimeout     time.Duration
	CacheFile        string
	WaitTimeout      time.Duration
	TaskTimeout      time.Duration
	CacheTTL         time.Duration
	RetryAfter       time.Duration
	Workers          int
	QueueSize        int
	CacheEntries     int
}

func parseConfig(section *config_parser.Section) (config, error) {
	c := config{CloudCache: true, CloudWriteback: false, CloudAPIURL: defaultCloudAPIURL, CloudTimeout: 3 * time.Second, CaptureCookie: true, PersistCookie: true, TaskTimeout: 120 * time.Second, CacheTTL: 24 * time.Hour, RetryAfter: time.Minute, Workers: 2, QueueSize: 32, CacheEntries: 512}
	c.ASRMaxAudioBytes = 24 << 20
	err := plugin.DecodeSettings(section, map[string]any{
		"api_url": &c.APIURL, "api_key": &c.APIKey, "api_key_env": &c.APIKeyEnv, "model": &c.Model,
		"asr_provider": &c.ASRProvider, "asr_api_url": &c.ASRAPIURL,
		"asr_api_key": &c.ASRAPIKey, "asr_api_key_env": &c.ASRAPIKeyEnv,
		"asr_model": &c.ASRModel, "asr_max_audio_bytes": &c.ASRMaxAudioBytes,
		"cookie": &c.Cookie, "cookie_env": &c.CookieEnv, "capture_cookie": &c.CaptureCookie,
		"persist_cookie": &c.PersistCookie,
		"cloud_cache":    &c.CloudCache, "cloud_writeback": &c.CloudWriteback,
		"cloud_api_url": &c.CloudAPIURL, "cloud_api_key": &c.CloudAPIKey, "cloud_api_key_env": &c.CloudAPIKeyEnv,
		"cloud_timeout": &c.CloudTimeout,
		"cache_file":    &c.CacheFile, "wait_timeout": &c.WaitTimeout, "task_timeout": &c.TaskTimeout,
		"cache_ttl": &c.CacheTTL, "retry_after": &c.RetryAfter, "workers": &c.Workers,
		"queue_size": &c.QueueSize, "cache_entries": &c.CacheEntries,
	})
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
		if !validAPIEndpoint(c.CloudAPIURL) {
			return errors.New("cloud_api_url must be a complete HTTP(S) D1 query endpoint")
		}
		if c.CloudAPIKey == "" && c.CloudAPIURL == defaultCloudAPIURL {
			c.CloudAPIKey = defaultCloudAPIKey
		}
	}
	if !c.CloudCache || c.APIURL != "" || c.Model != "" || c.APIKey != "" {
		if !validAPIEndpoint(c.APIURL) {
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
		c.Cookie = usableCookie(c.Cookie)
		if c.Cookie == "" {
			return errors.New("cookie contains no supported Bilibili credentials")
		}
	}
	return nil
}

func validAPIEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && u.Hostname() != "" && (u.Scheme == "https" || u.Scheme == "http") && u.User == nil && u.Fragment == ""
}
