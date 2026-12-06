// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"context"
	"net/http"
	"strconv"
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

func readInterceptedRequest(ctx context.Context, request *plugin.HTTPRequest) (interceptedRequest, *codec.Message, string) {
	r := request.Head
	host, path := strings.ToLower(r.URL.Hostname()), r.URL.Path
	if host == "www.bilibili.com" {
		return interceptedRequest{}, nil, "skip:cookie_only"
	}
	if r.Method == http.MethodGet && host == "api.bilibili.com" && (path == "/x/player/wbi/v2" || path == "/x/player/v2") {
		return interceptedRequest{path: path}, nil, ""
	}
	if r.Method != http.MethodPost || host != "grpc.biliapi.net" && host != "app.bilibili.com" {
		return interceptedRequest{}, nil, "skip:unmatched_endpoint"
	}
	if !biliwire.IsGRPC(r.Header) {
		return interceptedRequest{}, nil, "skip:non_grpc"
	}
	switch path {
	case viewProgressPath, viewUniteProgressPath:
		if mode := playbackClient(r.UserAgent()); mode != clientChapters {
			return interceptedRequest{path: path, client: mode}, nil, ""
		}
	case dmSegmentPath, dmViewPath, playViewPath, playUnitePath, mobileViewPath:
	default:
		return interceptedRequest{}, nil, "skip:unmatched_endpoint"
	}
	view, err := request.Body().Snapshot(ctx, 64<<10)
	if err != nil {
		view.Close()
		return interceptedRequest{}, nil, "skip:request_unavailable"
	}
	message, err := biliwire.ReadMessage(ctx, view, r.Header)
	if err != nil {
		return interceptedRequest{}, nil, "skip:invalid_grpc_request"
	}
	payload := message.Payload()
	info := interceptedRequest{path: path, payload: payload, client: playbackClient(r.UserAgent())}
	var ok bool
	switch path {
	case viewProgressPath, viewUniteProgressPath, playViewPath:
		info.video, ok = biliwire.ParseVideoIDs(payload)
	case mobileViewPath:
		return info, message, ""
	case playUnitePath:
		payload, _ = biliwire.BytesField(payload, 1)
		info.video, ok = biliwire.ParseVideoIDs(payload)
	default:
		info.video, info.danmaku, ok = biliwire.ParseDMRequest(payload, path == dmSegmentPath)
	}
	if !ok {
		info.path = ""
		return info, message, "skip:invalid_request_ids"
	}
	return info, message, ""
}

func (p *bilijump) recordTrace(tr *plugin.TraceRecorder, op, metricOutcome, traceOutcome, reason string) {
	if op != "" {
		p.outcomes.Record(op, metricOutcome)
	}
	tr.SetReason(reason)
	tr.SetOutcome(traceOutcome)
}

func (p *bilijump) recordRollback(tr *plugin.TraceRecorder, op string) {
	p.recordTrace(tr, op, "rollback", "rollback", "rollback:validation_race")
	tr.Event("rollback", plugin.TraceAttr{Key: "reason", Value: "validation_race"})
}

func (p *bilijump) handleHTTP(ctx context.Context, e *plugin.HTTPExchange, next plugin.HTTPHandler) (*plugin.HTTPResponse, error) {
	r := e.Request.Head
	tr := e.Trace()
	host := strings.ToLower(r.URL.Hostname())
	if host != "grpc.biliapi.net" && host != "app.bilibili.com" && host != "api.bilibili.com" && host != "www.bilibili.com" {
		tr.SetRule(r.URL.Path)
		p.recordTrace(tr, "", "", "pass", "skip:unmatched_host")
		return next(ctx, e)
	}
	source := e.ClientID()
	cookie := p.cookies.SelectFor(source, r)
	started := time.Now()
	info, message, skipReason := readInterceptedRequest(ctx, e.Request)
	if message != nil {
		defer message.Close()
	}
	if info.path == "" {
		tr.SetRule(r.URL.Path)
		p.recordTrace(tr, "", "", "pass", skipReason)
		return next(ctx, e)
	}
	tr.SetRule(info.path)
	if tr.Enabled() {
		if info.path != "/x/player/wbi/v2" && info.path != "/x/player/v2" {
			tr.SetAttr("client_edition", info.client.String())
		}
		if info.video.Aid != 0 {
			tr.SetAttr("bvid", bvidForAid(info.video.Aid))
		}
		if info.video.CID != 0 {
			tr.SetAttr("cid", strconv.FormatUint(info.video.CID, 10))
		}
	}
	if info.path == dmSegmentPath {
		return p.serveDanmaku(ctx, e, next, source, cookie, info, started)
	}
	response, err := next(ctx, e)
	if info.path == playViewPath || info.path == playUnitePath {
		if err == nil {
			if p.observePlayback(source, cookie, info.video, info.path, response) {
				p.recordTrace(tr, "observe", "playback", "observed", "observe:playback")
			} else {
				p.recordTrace(tr, "", "", "pass", "pass:playback_unobserved")
			}
		}
		p.observeVideo(source, cookie, info.video)
		return response, err
	}
	if err != nil {
		return response, err
	}
	switch info.path {
	case "/x/player/wbi/v2", "/x/player/v2":
		if response.Head.StatusCode == http.StatusOK && p.observePlayer(ctx, source, cookie, r, response) {
			p.recordTrace(tr, "observe", "player_subtitle", "observed", "observe:player_subtitle")
		} else {
			p.recordTrace(tr, "", "", "pass", "pass:no_subtitle")
		}
	case viewProgressPath, viewUniteProgressPath:
		switch info.client {
		case clientAirborne:
			p.rewriteChronos(e.Logger(), tr, response)
		case clientChapters:
			p.rewriteProgress(ctx, e.Logger(), tr, response, info, source, cookie, started)
		default:
			p.recordTrace(tr, "view_progress", "pass", "pass", "skip:unknown_client")
		}
	case mobileViewPath:
		if p.observeMobileView(source, cookie, info.payload, response) {
			p.recordTrace(tr, "observe", "mobile_view", "observed", "observe:mobile_view")
		} else {
			p.recordTrace(tr, "", "", "pass", "pass:view_unobserved")
		}
	case dmViewPath:
		message, ok := biliwire.ReadResponse(response)
		if !ok {
			p.recordTrace(tr, "", "", "pass", "pass:dm_view_unreadable")
			break
		}
		defer message.Close()
		if info.video.SubtitleURL = mobileSubtitleURL(message.Payload()); info.video.SubtitleURL != "" {
			p.observeVideo(source, cookie, info.video)
			p.recordTrace(tr, "observe", "dm_view_subtitle", "observed", "observe:dm_view_subtitle")
		} else {
			p.recordTrace(tr, "", "", "pass", "pass:no_subtitle")
		}
	}
	return response, nil
}
