// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"net"
	"net/http"
	"strings"
	"time"

	"example.com/dae-mitm-bilijump/internal/biliwire"
	"github.com/daeuniverse/dae/component/plugin"
	"github.com/daeuniverse/dae/pkg/membuffer"
)

type interceptedRequest struct {
	path    string
	video   biliwire.Video
	danmaku biliwire.DMRequest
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
		info.video, info.danmaku, ok = biliwire.ParseDMRequest(payload, path == dmSegmentPath)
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
		started := time.Now()
		info, view := readInterceptedRequest(r, p.budget)
		defer view.Close()
		var progress *danmakuProgress
		var cacheKey [32]byte
		if info.path == dmSegmentPath {
			if p.enqueue(source, cookie, info.video) != nil {
				key := p.taskKey(source, cookie, info.video)
				progress = p.beginDanmaku(key)
				cacheKey = danmakuCacheKey(key, r, info.payload)
				if progress != nil {
					if response := p.cachedDanmakuResponse(r, info.danmaku, cacheKey); response != nil {
						r.Body.Close()
						p.processDanmaku(r, response, info.video.CID, info.danmaku, started, progress, cacheKey)
						return response, nil
					}
				}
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
			if progress != nil {
				p.processDanmaku(r, response, info.video.CID, info.danmaku, started, progress, cacheKey)
			}
		}
		return response, nil
	}
}
