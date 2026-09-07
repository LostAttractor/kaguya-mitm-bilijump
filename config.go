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

	"github.com/daeuniverse/dae/component/mitm/plugin"
	"github.com/daeuniverse/dae/pkg/config_parser"
)

type config struct {
	APIURL        string
	APIKey        string
	APIKeyEnv     string
	Model         string
	Cookie        string
	CookieEnv     string
	CaptureCookie bool
	CacheFile     string
	WaitTimeout   time.Duration
	TaskTimeout   time.Duration
	CacheTTL      time.Duration
	RetryAfter    time.Duration
	Workers       int
	QueueSize     int
	CacheEntries  int
}

func parseConfig(section *config_parser.Section) (config, error) {
	c := config{CaptureCookie: true, TaskTimeout: 120 * time.Second, CacheTTL: 24 * time.Hour, RetryAfter: time.Minute, Workers: 2, QueueSize: 32, CacheEntries: 512}
	err := plugin.DecodeSettings(section, map[string]any{
		"api_url": &c.APIURL, "api_key": &c.APIKey, "api_key_env": &c.APIKeyEnv, "model": &c.Model,
		"cookie": &c.Cookie, "cookie_env": &c.CookieEnv, "capture_cookie": &c.CaptureCookie,
		"cache_file": &c.CacheFile, "wait_timeout": &c.WaitTimeout, "task_timeout": &c.TaskTimeout,
		"cache_ttl": &c.CacheTTL, "retry_after": &c.RetryAfter, "workers": &c.Workers,
		"queue_size": &c.QueueSize, "cache_entries": &c.CacheEntries,
	})
	return c, err
}

func (c *config) validate() error {
	for _, secret := range []struct {
		value *string
		env   string
	}{{&c.APIKey, c.APIKeyEnv}, {&c.Cookie, c.CookieEnv}} {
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
	u, err := url.Parse(c.APIURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Fragment != "" {
		return errors.New("api_url must be a complete HTTP(S) chat completions endpoint")
	}
	if strings.TrimSpace(c.Model) == "" || len(c.Model) > 256 {
		return errors.New("model is required and must be at most 256 bytes")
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
