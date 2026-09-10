// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"encoding/json"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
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

type credential struct {
	cookie string
	seen   time.Time
}

type bilijump struct {
	conf      config
	log       *log.Entry
	cloud     cloudStatus
	api       biliAPIStatus
	apiGate   chan struct{}
	metadata  map[string]observedMetadata
	totals    totals
	mu        sync.Mutex
	entries   map[string]*entry
	cookies   map[string]credential
	queue     chan job
	running   bool
	stopped   bool
	persistMu sync.Mutex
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

func (p *bilijump) Wrap(flow plugin.Flow, next plugin.Handler) plugin.Handler {
	return func(e *plugin.Exchange) (*http.Response, error) {
		r := e.Request
		host := strings.ToLower(r.URL.Hostname())
		if host != "grpc.biliapi.net" && host != "app.bilibili.com" && host != "api.bilibili.com" && host != "www.bilibili.com" {
			return next(e)
		}
		source := ""
		if flow.Source.IsValid() {
			source = flow.Source.Addr().Unmap().String()
		} else if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			source = h
		}
		cookie := p.cookieFor(source, r)
		if r.Method == "GET" && host == "api.bilibili.com" && (r.URL.Path == "/x/player/wbi/v2" || r.URL.Path == "/x/player/v2") {
			// Observe the browser's successful, possibly WBI-signed metadata
			// response. Playback metadata itself never waits for recognition.
			response, err := next(e)
			if err == nil && response != nil && response.StatusCode == 200 {
				p.observePlayer(source, cookie, r, response)
			}
			return response, err
		}
		if r.Method != "POST" || host != "grpc.biliapi.net" && host != "app.bilibili.com" || !isGRPC(r.Header) {
			return next(e)
		}
		switch r.URL.Path {
		case viewProgressPath, viewUniteProgressPath:
			response, err := next(e)
			if err == nil {
				p.rewriteChronos(response, r.UserAgent())
			}
			return response, err
		case dmSegmentPath, dmViewPath, playViewPath, playUnitePath, mobileViewPath:
		default:
			return next(e)
		}
		deadline := time.Now().Add(p.conf.WaitTimeout)
		view, err := plugin.SnapshotBody(&r.Body, 64<<10, plugin.BodyMemory)
		defer view.Close()
		if err != nil {
			return next(e)
		}
		payload, err := decodeGRPC(view.Bytes(), r.Header)
		if err != nil {
			return next(e)
		}
		if r.URL.Path == mobileViewPath {
			response, err := next(e)
			if err == nil {
				p.observeMobileView(source, cookie, payload, response)
			}
			return response, err
		}
		if r.URL.Path == playViewPath || r.URL.Path == playUnitePath {
			if r.URL.Path == playUnitePath {
				payload, _ = bytesField(payload, 1)
			}
			v, ok := parseVideoIDs(payload)
			response, err := next(e)
			if ok {
				if err == nil {
					p.observePlayback(source, cookie, v, r.URL.Path, response)
				}
				p.enqueue(source, cookie, v)
			}
			return response, err
		}
		v, index, ok := parseDMRequest(payload, r.URL.Path == dmSegmentPath)
		if !ok {
			return next(e)
		}
		if r.URL.Path == dmViewPath {
			response, err := next(e)
			if err == nil && response != nil && response.StatusCode == 200 && isGRPC(response.Header) {
				view, err := plugin.SnapshotBody(&response.Body, maxBody, plugin.BodyMemory)
				defer view.Close()
				if err == nil && grpcSuccess(response) {
					if payload, err := decodeGRPC(view.Bytes(), response.Header); err == nil {
						if v.SubtitleURL = mobileSubtitleURL(payload); v.SubtitleURL != "" {
							p.enqueue(source, cookie, v)
						}
					}
				}
			}
			return response, err
		}
		state := p.enqueue(source, cookie, v)
		var progress *danmakuProgress
		if state != nil {
			state, progress = p.beginDanmaku(p.taskKey(source, cookie, v))
		}
		response, err := next(e)
		if err != nil || response == nil || response.StatusCode != 200 || !isGRPC(response.Header) || state == nil {
			return response, err
		}
		if wait := time.Until(deadline); p.conf.WaitTimeout > 0 && wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-state.done:
			case <-timer.C:
			case <-r.Context().Done():
			}
			timer.Stop()
		}
		if r.Context().Err() == nil {
			var snapshot taskStatus
			locked := false
			defer func() {
				if locked {
					progress.releaseMu.Unlock()
				}
			}()
			result := prepareDanmakuWhenReady(response, v.CID, index, func() []segment {
				if progress != nil {
					progress.releaseMu.Lock()
					locked = true
				}
				p.mu.Lock()
				defer p.mu.Unlock()
				active := state
				if progress != nil {
					active = progress.owner
				}
				snapshot = active.taskStatus
				if active.State == stateSuccess && r.Context().Err() == nil {
					return progress.pendingAds(active.ads, index)
				}
				return nil
			})
			if count := result.added; count > 0 {
				p.mu.Lock()
				p.totals.Injected += uint64(count)
				p.mu.Unlock()
				p.logTask(log.InfoLevel, "airborne cues added to danmaku", snapshot, log.Fields{"segment": index, "cues": count, "continuation_cues": result.continuations})
			}
			if r.Context().Err() == nil {
				p.recordDanmaku(progress, index, result)
			}
		}
		return response, nil
	}
}

func (p *bilijump) observePlayer(source, cookie string, r *http.Request, response *http.Response) {
	v := video{BVID: r.URL.Query().Get("bvid")}
	v.Aid, _ = strconv.ParseUint(r.URL.Query().Get("aid"), 10, 63)
	v.CID, _ = strconv.ParseUint(r.URL.Query().Get("cid"), 10, 63)
	if v.CID == 0 || v.Aid == 0 && (len(v.BVID) != 12 || !strings.HasPrefix(v.BVID, "BV")) {
		return
	}
	view, err := plugin.SnapshotBody(&response.Body, maxBody, plugin.BodyMemory)
	defer view.Close()
	if err != nil {
		return
	}
	raw, err := decodeHTTP(view.Bytes(), response.Header)
	if err != nil {
		return
	}
	var player playerMetadata
	if json.Unmarshal(raw, &player) != nil || !player.matchesVideo(v, true) {
		return
	}
	if v.Aid == 0 {
		v.Aid = player.Data.AID
	}
	v.SubtitleURL, err = player.subtitleURL(cookie)
	if err == nil {
		p.enqueue(source, cookie, v)
	}
}

func usableCookie(raw string) string {
	r := &http.Request{Header: http.Header{"Cookie": []string{raw}}}
	values := make(map[string]string)
	for _, c := range r.Cookies() {
		switch c.Name {
		case "SESSDATA", "bili_jct", "DedeUserID", "DedeUserID__ckMd5", "buvid3", "buvid4":
			values[c.Name] = c.Value
		}
	}
	var keys, out []string
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, (&http.Cookie{Name: k, Value: values[k]}).String())
	}
	return strings.Join(out, "; ")
}

func (p *bilijump) cookieFor(source string, r *http.Request) string {
	if !p.conf.CaptureCookie {
		return p.conf.Cookie
	}
	current := ""
	if raw := r.Header.Get("Cookie"); len(raw) <= 16384 {
		current = usableCookie(raw)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for key, c := range p.cookies {
		if now.Sub(c.seen) > time.Hour {
			delete(p.cookies, key)
		}
	}
	if current != "" {
		// Without a source identity a cookie is usable only for this request.
		if source != "" && !p.stopped {
			if len(p.cookies) >= 256 {
				oldest := ""
				for key, c := range p.cookies {
					if oldest == "" || c.seen.Before(p.cookies[oldest].seen) {
						oldest = key
					}
				}
				delete(p.cookies, oldest)
			}
			p.cookies[source] = credential{current, now}
		}
		return current
	}
	if c, ok := p.cookies[source]; source != "" && ok {
		return c.cookie
	}
	return p.conf.Cookie
}
