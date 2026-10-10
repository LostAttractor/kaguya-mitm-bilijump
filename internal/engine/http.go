// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"net"
	"net/http"
	"strings"
	"time"

	"example.com/dae-mitm-bilijump/internal/biliwire"
	"example.com/dae-mitm-bilijump/internal/timeline"
	"github.com/daeuniverse/dae/component/plugin"
	"github.com/daeuniverse/dae/pkg/membuffer"
	log "github.com/sirupsen/logrus"
)

type interceptedRequest struct {
	path    string
	video   biliwire.Video
	index   uint64
	payload []byte
}

// Classify and decode before forwarding, keeping the snapshot alive through
// response observation. Unrecognized requests only contribute Cookie capture.
func readInterceptedRequest(r *http.Request, budget *membuffer.Budget) (interceptedRequest, *membuffer.View) {
	host, path := strings.ToLower(r.URL.Hostname()), r.URL.Path
	if r.Method == "GET" && host == "api.bilibili.com" && (path == "/x/player/wbi/v2" || path == "/x/player/v2") {
		return interceptedRequest{path: path}, nil
	}
	if r.Method != "POST" || host != "grpc.biliapi.net" && host != "app.bilibili.com" || !biliwire.IsGRPC(r.Header) {
		return interceptedRequest{}, nil
	}
	switch path {
	case viewProgressPath, viewUniteProgressPath:
		return interceptedRequest{path: path}, nil
	case dmSegmentPath, dmViewPath, playViewPath, playUnitePath, mobileViewPath:
	default:
		return interceptedRequest{}, nil
	}
	view, err := plugin.SnapshotBody(&r.Body, 64<<10, budget)
	if err != nil {
		return interceptedRequest{}, view
	}
	payload, err := biliwire.DecodeGRPC(view.Bytes(), r.Header)
	if err != nil {
		return interceptedRequest{}, view
	}
	info := interceptedRequest{path: path, payload: payload}
	var ok bool
	switch path {
	case mobileViewPath:
		return info, view
	case playUnitePath:
		payload, _ = biliwire.BytesField(payload, 1)
		fallthrough
	case playViewPath:
		info.video, ok = biliwire.ParseVideoIDs(payload)
	default:
		info.video, info.index, ok = biliwire.ParseDMRequest(payload, path == dmSegmentPath)
	}
	if !ok {
		info.path = ""
	}
	return info, view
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
		cookie := p.cookies.SelectFor(source, r)
		deadline := time.Now().Add(p.conf.WaitTimeout)
		info, view := readInterceptedRequest(r, p.budget)
		defer view.Close()
		var state *entry
		var progress *danmakuProgress
		if info.path == dmSegmentPath {
			if state = p.enqueue(source, cookie, info.video); state != nil {
				state, progress = p.beginDanmaku(p.taskKey(source, cookie, info.video))
			}
		}
		response, err := next(e)
		if info.path == playViewPath || info.path == playUnitePath {
			if err == nil {
				p.observePlayback(source, cookie, info.video, info.path, response)
			}
			p.enqueue(source, cookie, info.video)
			return response, err
		}
		if err != nil {
			return response, err
		}
		switch info.path {
		case "/x/player/wbi/v2", "/x/player/v2":
			if response.StatusCode == http.StatusOK {
				p.observePlayer(source, cookie, r, response)
			}
		case viewProgressPath, viewUniteProgressPath:
			p.rewriteChronos(response, r.UserAgent())
		case mobileViewPath:
			p.observeMobileView(source, cookie, info.payload, response)
		case dmViewPath:
			payload, snapshot, ok := biliwire.ReadResponse(response, p.budget)
			defer snapshot.Close()
			if ok {
				if info.video.SubtitleURL = mobileSubtitleURL(payload); info.video.SubtitleURL != "" {
					p.enqueue(source, cookie, info.video)
				}
			}
		case dmSegmentPath:
			if state != nil {
				p.processDanmaku(r, response, info.video.CID, info.index, deadline, state, progress)
			}
		}
		return response, nil
	}
}

func (p *bilijump) processDanmaku(r *http.Request, response *http.Response, cid, index uint64, deadline time.Time, state *entry, progress *danmakuProgress) {
	if r.Context().Err() != nil {
		return
	}
	payload, view, ok := biliwire.ReadResponse(response, p.budget)
	defer view.Close()
	if !ok {
		return
	}
	message := biliwire.ParseDanmaku(payload, index)
	if message == nil {
		return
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
	progress.releaseMu.Lock()
	defer progress.releaseMu.Unlock()
	p.mu.Lock()
	active := progress.owner
	snapshot := active.taskStatus
	var ads []timeline.Segment
	if active.State == stateSuccess && r.Context().Err() == nil {
		ads = progress.pendingAds(active.ads, index)
	}
	p.mu.Unlock()
	result := message.Inject(response, cid, index, ads, p.budget)
	if result.Added > 0 {
		p.mu.Lock()
		p.totals.Injected += uint64(result.Added)
		p.mu.Unlock()
		p.logTask(log.InfoLevel, "airborne cues added to danmaku", snapshot, log.Fields{"segment": index, "cues": result.Added, "continuation_cues": result.Continuations})
	}
	if r.Context().Err() == nil {
		p.recordDanmaku(progress, index, result)
	}
}
