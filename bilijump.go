// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"sync"
	"time"

	"github.com/daeuniverse/dae/component/mitm/plugin"
	"github.com/daeuniverse/dae/pkg/config_parser"
	log "github.com/sirupsen/logrus"
)

const (
	dmSegmentPath = "/bilibili.community.service.dm.v1.DM/DmSegMobile"
	dmViewPath    = "/bilibili.community.service.dm.v1.DM/DmView"
	playViewPath  = "/bilibili.app.playurl.v1.PlayURL/PlayView"
	playUnitePath = "/bilibili.app.playerunite.v1.Player/PlayViewUnite"
)

type entry struct {
	taskStatus
	done          chan struct{}
	ads           []segment // Immutable after completion.
	expires       time.Time
	used          time.Time
	subtitleURL   string
	needsSubtitle bool
	needsMetadata bool
	duration      float64
	danmaku       *danmakuProgress
}

func (e *entry) finished() bool { return e.State != stateQueued && e.State != stateRunning }

type job struct {
	video    video
	cookie   string
	entry    *entry
	tokens   *int64
	metadata *observedMetadata
}

type bilijump struct {
	conf        config
	log         *log.Entry
	cloud       cloudStatus
	api         biliAPIStatus
	apiGate     chan struct{}
	metadata    map[string]observedMetadata
	totals      totals
	mu          sync.Mutex
	entries     map[string]*entry
	cookies     map[string]credential
	cookieStats cookieStatus
	queue       chan job
	running     bool
	stopped     bool
	persistMu   sync.Mutex
	// Protected by mu; only recent version/edition fallback warnings are kept.
	chronosWarnings []chronosWarning
}

func newPlugin(conf config, logger *log.Entry) (*bilijump, error) {
	if err := conf.validate(); err != nil {
		return nil, err
	}
	p := &bilijump{conf: conf, log: logger, entries: make(map[string]*entry), cookies: make(map[string]credential), queue: make(chan job, conf.QueueSize)}
	p.apiGate = make(chan struct{}, 1)
	p.metadata = make(map[string]observedMetadata)
	p.cloud = cloudStatus{Enabled: conf.CloudCache, Writeback: conf.CloudCache && conf.CloudWriteback}
	p.loadCache()
	return p, nil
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
