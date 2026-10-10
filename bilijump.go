// SPDX-License-Identifier: AGPL-3.0-only

// Package bilijump detects sponsored segments in Bilibili videos through dae's
// native plugin API and adds mobile airborne cues in matching danmaku responses.
package bilijump

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"sync"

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

// Plugin exposes Bilijump to the dae plugin registry.
var Plugin = plugin.Definition{Configure: Configure, Commands: Commands}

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
		p := newPlugin(local, services.Logger, services.BodyMemory)
		if p.conf.CaptureCookie && p.conf.PersistCookie {
			p.cookies.storage = services.Storage
		}
		return p, nil
	}, nil
}

const (
	dmSegmentPath = "/bilibili.community.service.dm.v1.DM/DmSegMobile"
	dmViewPath    = "/bilibili.community.service.dm.v1.DM/DmView"
	playViewPath  = "/bilibili.app.playurl.v1.PlayURL/PlayView"
	playUnitePath = "/bilibili.app.playerunite.v1.Player/PlayViewUnite"
)

type bilijump struct {
	conf        config
	log         *log.Entry
	cloud       cloudStatus
	api         biliAPIStatus
	apiGate     chan struct{}
	metadata    map[string]observedMetadata
	transcripts transcriptCache
	totals      totals
	mu          sync.Mutex
	entries     map[string]*entry
	cookies     cookieCache
	budget      *membuffer.Budget
	queue       chan job
	stopped     bool
	persistMu   sync.Mutex
	// Protected by mu; only recent version/edition fallback warnings are kept.
	chronosWarnings []chronosWarning
}

func newPlugin(conf config, logger *log.Entry, budget *membuffer.Budget) *bilijump {
	p := &bilijump{
		conf: conf, log: logger, entries: make(map[string]*entry), queue: make(chan job, conf.QueueSize),
		cookies: cookieCache{capture: conf.CaptureCookie, configured: conf.Cookie, log: logger, sessions: make(map[string]credential)},
		budget:  budget,
	}
	p.apiGate = make(chan struct{}, 1)
	p.metadata = make(map[string]observedMetadata)
	p.cloud = cloudStatus{Enabled: conf.CloudCache, Writeback: conf.CloudCache && conf.CloudWriteback}
	p.loadCache()
	return p
}

// Close flushes credentials after the host stops workers and drains requests.
func (p *bilijump) Close() error {
	p.mu.Lock()
	p.stopped = true
	p.transcripts = transcriptCache{}
	p.mu.Unlock()
	p.cookies.close()
	return nil
}

func (p *bilijump) Plan() plugin.Plan {
	var scope plugin.Scope
	for _, host := range []string{"grpc.biliapi.net", "app.bilibili.com", "api.bilibili.com", "www.bilibili.com"} {
		scope = append(scope, plugin.HostRule{Host: host, Ports: []uint16{80, 443}})
	}
	plan := plugin.Plan{Scopes: []plugin.HTTPScope{{Scope: scope, PreserveRoute: true}}}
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
