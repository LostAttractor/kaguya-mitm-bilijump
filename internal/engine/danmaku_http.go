// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"google.golang.org/protobuf/encoding/protowire"
)

func (p *bilijump) serveDanmaku(ctx context.Context, e *plugin.HTTPExchange, next plugin.HTTPHandler, source, cookie string, info interceptedRequest, started time.Time) (*plugin.HTTPResponse, error) {
	tr := e.Trace()
	key := p.taskKey(source, cookie, info.video)
	position := recognitionPosition(info.danmaku)
	if ctx.Err() != nil || position == noRecognitionPosition || p.enqueueKey(key, cookie, info.video, position) == nil {
		p.recordTrace(tr, "", "", "pass", "skip:invalid_or_unavailable")
		return next(ctx, e)
	}
	progress := p.beginDanmaku(key, info.client)
	if progress == nil {
		p.recordTrace(tr, "", "", "pass", "skip:no_progress")
		return next(ctx, e)
	}
	r := e.Request.Head
	var cacheKey [32]byte
	var response *plugin.HTTPResponse
	cached := false
	if !p.chaptersDelivered(progress) {
		cacheKey = danmakuCacheKey(key, r, info.payload)
		response = p.cachedDanmakuResponse(ctx, e, info.danmaku, cacheKey)
	}
	if response == nil {
		var err error
		response, err = next(ctx, e)
		if err != nil {
			return response, err
		}
	} else {
		cached = true
		e.Request.Body().Close()
		p.recordTrace(tr, "danmaku", "cache_hit", "cache_hit", "hit:danmaku_cache")
		tr.Event("danmaku_cache_hit")
		tr.SetAttr("danmaku_source", "cache")
	}
	// Cached bytes contain only upstream comments. Both sources select cues
	// from the latest recognition result and share the same delivery record.
	if delivered, owner := p.processDanmaku(ctx, e.Logger(), tr, response, info, started, key, progress, cacheKey, cached); delivered.Valid() {
		p.advanceRecognition(key, cookie, info.video, owner, delivered)
	}
	return response, nil
}

// Preserve request options and credentials in the identity. Only the requested
// interval, transport encodings, deadlines and tracing IDs may vary on a hit.
func danmakuCacheKey(contextKey string, r *http.Request, payload []byte) [32]byte {
	hash := sha256.New()
	io.WriteString(hash, contextKey+"\n"+r.URL.String()+"\n"+r.Host+"\n")
	header := r.Header.Clone()
	for _, name := range []string{"Content-Length", "Content-Encoding", "Accept-Encoding", "Grpc-Encoding", "Grpc-Accept-Encoding", "Grpc-Timeout", "Te", "X-Bili-Trace-Id", "Traceparent", "Tracestate"} {
		header.Del(name)
	}
	header.Write(hash)
	io.WriteString(hash, "\n")
	r.Trailer.Write(hash)
	io.WriteString(hash, "\n")
	biliwire.Fields(payload, func(num protowire.Number, kind protowire.Type, value []byte) {
		if num != 4 && num != 6 && num != 7 {
			hash.Write(protowire.AppendTag(nil, num, kind))
			hash.Write(value)
		}
	})
	return [32]byte(hash.Sum(nil))
}

func (p *bilijump) cachedDanmakuResponse(ctx context.Context, e *plugin.HTTPExchange, request biliwire.DMRequest, key [32]byte) *plugin.HTTPResponse {
	window := request.Window()
	var view *membuffer.View
	p.mu.Lock()
	if request.PE == 0 {
		// A fresh table request starts a new snapshot of the upstream comments.
		p.danmakuCache.remove(key)
	} else if ctx.Err() == nil {
		view = p.danmakuCache.get(key, window, time.Now())
	}
	p.mu.Unlock()
	if view == nil {
		return nil
	}
	defer view.Close()
	// Successful subdivision validated these immutable bytes before caching.
	payload, _ := biliwire.SliceDanmaku(view.Bytes(), window, nil)
	response, err := e.Respond(http.StatusOK, http.Header{"Content-Type": {"application/grpc"}}, nil)
	if err != nil {
		return nil
	}
	if err := response.SetTrailers(http.Header{"Grpc-Status": {"0"}}); err != nil {
		_ = response.Close()
		return nil
	}
	if !biliwire.WriteResponse(response, p.budget, payload) {
		_ = response.Close()
		return nil
	}
	return response
}
