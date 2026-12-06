// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/component/plugin/codec"
)

type interceptedRequest struct {
	path    string
	client  clientPlayback
	video   biliwire.Video
	danmaku biliwire.DMRequest
	payload []byte
}

func readInterceptedRequest(request *plugin.Request) (interceptedRequest, *codec.Message) {
	r := request.Head
	host, path := strings.ToLower(r.URL.Hostname()), r.URL.Path
	if r.Method == "GET" && host == "api.bilibili.com" && (path == "/x/player/wbi/v2" || path == "/x/player/v2") {
		return interceptedRequest{path: path}, nil
	}
	if r.Method != "POST" || host != "grpc.biliapi.net" && host != "app.bilibili.com" || !biliwire.IsGRPC(r.Header) {
		return interceptedRequest{}, nil
	}
	switch path {
	case viewProgressPath, viewUniteProgressPath:
		if mode := playbackClient(r.UserAgent()); mode != clientChapters {
			return interceptedRequest{path: path, client: mode}, nil
		}
	case dmSegmentPath, dmViewPath, playViewPath, playUnitePath, mobileViewPath:
	default:
		return interceptedRequest{}, nil
	}
	view, err := request.Body().Snapshot(r.Context(), 64<<10)
	if err != nil {
		view.Close()
		return interceptedRequest{}, nil
	}
	message, err := biliwire.ReadMessage(r.Context(), view, r.Header)
	if err != nil {
		return interceptedRequest{}, nil
	}
	payload := message.Payload()
	info := interceptedRequest{path: path, payload: payload, client: playbackClient(r.UserAgent())}
	var ok bool
	switch path {
	case viewProgressPath, viewUniteProgressPath:
		info.video, ok = progressVideo(payload)
	case mobileViewPath:
		return info, message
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
	return info, message
}

func (p *bilijump) Wrap(flow plugin.Flow, next plugin.Handler) plugin.Handler {
	return func(e *plugin.Exchange) (*plugin.Response, error) {
		r := e.Request.Head
		host := strings.ToLower(r.URL.Hostname())
		if host != "grpc.biliapi.net" && host != "app.bilibili.com" && host != "api.bilibili.com" && host != "www.bilibili.com" {
			return next(e)
		}
		source := ""
		if flow.Source.IsValid() {
			source = flow.Source.Addr().Unmap().String()
		} else if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			if addr, err := netip.ParseAddr(h); err == nil {
				source = addr.Unmap().String()
			}
		}
		cookie := p.cookies.SelectFor(source, r)
		started := time.Now()
		info, message := readInterceptedRequest(e.Request)
		if message != nil {
			defer message.Close()
		}
		if info.path == dmSegmentPath {
			return p.serveDanmaku(e, next, source, cookie, info, started)
		}
		response, err := next(e)
		if info.path == playViewPath || info.path == playUnitePath {
			if err == nil {
				p.observePlayback(source, cookie, info.video, info.path, response)
			}
			p.observeVideo(source, cookie, info.video)
			return response, err
		}
		if err != nil {
			return response, err
		}
		switch info.path {
		case "/x/player/wbi/v2", "/x/player/v2":
			if response.Head.StatusCode == http.StatusOK {
				p.observePlayer(source, cookie, r, response)
			}
		case viewProgressPath, viewUniteProgressPath:
			switch info.client {
			case clientAirborne:
				p.rewriteChronos(response)
			case clientChapters:
				p.rewriteProgress(r, response, info, source, cookie, started)
			}
		case mobileViewPath:
			p.observeMobileView(source, cookie, info.payload, response)
		case dmViewPath:
			message, ok := biliwire.ReadResponse(response)
			if ok {
				defer message.Close()
				if info.video.SubtitleURL = mobileSubtitleURL(message.Payload()); info.video.SubtitleURL != "" {
					p.observeVideo(source, cookie, info.video)
				}
			}
		}
		return response, nil
	}
}
