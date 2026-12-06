// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

// Package engine owns plugin state, recognition tasks and host lifecycle integration.
package engine

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"sync"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/session"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	log "github.com/sirupsen/logrus"
)

// Configure validates settings once and returns a static configuration for isolated instances.
func Configure(spec plugin.Spec) (plugin.Configured, error) {
	conf, err := parseConfig(spec.Config)
	if err != nil {
		return plugin.Configured{}, err
	}
	if err := conf.validate(); err != nil {
		return plugin.Configured{}, err
	}
	return plugin.Static(plugin.StaticOptions{
		Config: conf,
		Plan:   plan(),
		Build: func(ctx context.Context, services plugin.RuntimeServices) (*plugin.Instance, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if services.BodyMemory == nil {
				return nil, errors.New("body memory budget is required")
			}
			local := conf
			if local.CacheFile != "" && !filepath.IsAbs(local.CacheFile) {
				local.CacheFile = filepath.Join(services.BaseDir, local.CacheFile)
			}
			p, err := newPlugin(ctx, local, services)
			if err != nil {
				return nil, err
			}
			return p.instance(), nil
		},
	}), nil
}

const (
	dmSegmentPath = "/bilibili.community.service.dm.v1.DM/DmSegMobile"
	dmViewPath    = "/bilibili.community.service.dm.v1.DM/DmView"
	playViewPath  = "/bilibili.app.playurl.v1.PlayURL/PlayView"
	playUnitePath = "/bilibili.app.playerunite.v1.Player/PlayViewUnite"
)

type bilijump struct {
	conf                      config
	log                       *log.Entry
	outcomes                  *plugin.OutcomeRecorder
	httpClient                *http.Client
	googleOAuth               googleOAuthState
	cloud                     cloudStatus
	cloudConsecutiveReadFails int
	api                       biliAPIStatus
	apiGate                   chan struct{}
	metadata                  map[string]observedMetadata
	transcripts               transcriptCache
	danmakuCache              danmakuCache
	totals                    totals
	mu                        sync.Mutex
	entries                   map[string]*entry
	cookies                   *session.Cache
	invalidCookie             bool
	budget                    *membuffer.Budget
	queue                     chan job
	stopped                   bool
	results                   *resultCacheLease
	// Protected by mu; only recent unknown-version warnings are kept.
	chronosWarnings []string

	progressCloud map[string]*progressCloudLookup
}

func (p *bilijump) instance() *plugin.Instance {
	return &plugin.Instance{
		HTTP:   p.handleHTTP,
		Worker: p.Run,
		Report: p.Report,
		Health: p.Health,
		Close:  p.Close,
		State:  p,
	}
}

func newPlugin(ctx context.Context, conf config, services plugin.RuntimeServices) (*bilijump, error) {
	storage := services.Storage
	if !conf.CaptureCookie || !conf.PersistCookie {
		storage = nil
	}
	cookies, err := session.New(ctx, conf.CaptureCookie, conf.Cookie, storage, services.SharedStates, services.Logger)
	if err != nil {
		return nil, err
	}
	results, err := openResultCache(ctx, conf.CacheFile, services.SharedStates, services.Logger, conf.CacheEntries, conf.CacheTTL)
	if err != nil {
		cookies.Close()
		return nil, err
	}
	p := &bilijump{
		conf: conf, log: services.Logger, outcomes: services.Outcomes, httpClient: services.HTTPClient, entries: make(map[string]*entry), queue: make(chan job, conf.QueueSize),
		cookies: cookies, results: results, budget: services.BodyMemory,
	}
	p.apiGate = make(chan struct{}, 1)
	p.metadata = make(map[string]observedMetadata)
	p.cloud = cloudStatus{Enabled: conf.CloudCache, Writeback: conf.CloudCache && conf.CloudWriteback}
	return p, nil
}

// Close releases state leases after the host stops workers and drains requests.
func (p *bilijump) Close() error {
	p.mu.Lock()
	p.stopped = true
	p.transcripts = transcriptCache{}
	p.danmakuCache.clear()
	p.mu.Unlock()
	var states sync.WaitGroup
	states.Go(p.cookies.Close)
	states.Go(func() { _ = p.results.Close() })
	states.Wait()
	return nil
}

func plan() plugin.Plan {
	var scope plugin.Scope
	for _, host := range []string{"grpc.biliapi.net", "app.bilibili.com", "api.bilibili.com", "www.bilibili.com"} {
		scope = append(scope, plugin.HostRule{Host: host, Ports: []uint16{80, 443}})
	}
	plan := plugin.Plan{HTTP: []plugin.HTTPScope{{Scope: scope}}}
	// Keep the upstream sgmodule's prerequisite rejects. These alternate API
	// hosts are outside its MITM scope; allowing them bypasses the handlers.
	// Use ordinary exact-domain routing, including its DNS mapping semantics.
	for _, host := range []string{"api.biliapi.com", "app.biliapi.com", "api.biliapi.net", "app.biliapi.net"} {
		plan.EarlyRoutes = append(plan.EarlyRoutes, plugin.DomainRule("block", "full:"+host))
	}
	return plan
}
