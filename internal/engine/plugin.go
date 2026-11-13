// SPDX-License-Identifier: AGPL-3.0-only

// Package engine owns plugin state, recognition tasks and host lifecycle integration.
package engine

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"sync"

	"example.com/dae-mitm-bilijump/internal/session"
	"github.com/daeuniverse/dae/component/plugin"
	"github.com/daeuniverse/dae/pkg/config_parser"
	"github.com/daeuniverse/dae/pkg/membuffer"
	log "github.com/sirupsen/logrus"
)

var (
	_ plugin.HTTPPlugin = (*bilijump)(nil)
	_ plugin.Worker     = (*bilijump)(nil)
	_ io.Closer         = (*bilijump)(nil)
)

// Configure validates settings once and returns a factory for isolated instances.
func Configure(spec plugin.Spec) (plugin.Factory, error) {
	conf, err := parseConfig(spec.Config)
	if err != nil {
		return nil, err
	}
	if err := conf.validate(); err != nil {
		return nil, err
	}
	return func(ctx context.Context, services plugin.Services) (plugin.Plugin, error) {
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
		return newPlugin(ctx, local, services)
	}, nil
}

const (
	dmSegmentPath = "/bilibili.community.service.dm.v1.DM/DmSegMobile"
	dmViewPath    = "/bilibili.community.service.dm.v1.DM/DmView"
	playViewPath  = "/bilibili.app.playurl.v1.PlayURL/PlayView"
	playUnitePath = "/bilibili.app.playerunite.v1.Player/PlayViewUnite"
)

type bilijump struct {
	conf         config
	log          *log.Entry
	cloud        cloudStatus
	api          biliAPIStatus
	apiGate      chan struct{}
	metadata     map[string]observedMetadata
	transcripts  transcriptCache
	danmakuCache danmakuCache
	totals       totals
	mu           sync.Mutex
	entries      map[string]*entry
	cookies      *session.Cache
	budget       *membuffer.Budget
	queue        chan job
	stopped      bool
	results      *resultCacheLease
	// Protected by mu; only recent version/edition fallback warnings are kept.
	chronosWarnings []chronosWarning
}

func newPlugin(ctx context.Context, conf config, services plugin.Services) (*bilijump, error) {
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
		conf: conf, log: services.Logger, entries: make(map[string]*entry), queue: make(chan job, conf.QueueSize),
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

// Resources declares routing and capture without opening persistent state.
func Resources(context.Context, plugin.Spec, plugin.Services) (plugin.Resources, error) {
	return plugin.Resources{Plan: new(plan())}, nil
}

func (*bilijump) Plan() plugin.Plan { return plan() }

func plan() plugin.Plan {
	var scope plugin.Scope
	for _, host := range []string{"grpc.biliapi.net", "app.bilibili.com", "api.bilibili.com", "www.bilibili.com"} {
		scope = append(scope, plugin.HostRule{Host: host, Ports: []uint16{80, 443}})
	}
	plan := plugin.Plan{Scopes: []plugin.HTTPScope{{Scope: scope}}}
	// Keep the upstream sgmodule's prerequisite rejects. These alternate API
	// hosts are outside its MITM scope; allowing them bypasses the handlers.
	// Use ordinary exact-domain routing, including its DNS mapping semantics.
	for _, host := range []string{"api.biliapi.com", "app.biliapi.com", "api.biliapi.net", "app.biliapi.net"} {
		plan.EarlyRoutes = append(plan.EarlyRoutes, &config_parser.RoutingRule{
			AndFunctions: []*config_parser.Function{{Name: "domain", Params: []*config_parser.Param{{Key: "full", Val: host}}}},
			Outbound:     config_parser.Function{Name: "block"},
		})
	}
	return plan
}
