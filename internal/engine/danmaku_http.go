// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"crypto/sha256"
	"io"
	"net/http"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"google.golang.org/protobuf/encoding/protowire"
)

func (p *bilijump) serveDanmaku(e *plugin.Exchange, next plugin.Handler, source, cookie string, info interceptedRequest, started time.Time) (*plugin.Response, error) {
	key := p.taskKey(source, cookie, info.video)
	position := recognitionPosition(info.danmaku)
	if e.Request.Head.Context().Err() != nil || position == noRecognitionPosition || p.enqueueKey(key, cookie, info.video, position) == nil {
		return next(e)
	}
	progress := p.beginDanmaku(key, info.client)
	if progress == nil {
		return next(e)
	}
	r := e.Request.Head
	var cacheKey [32]byte
	var response *plugin.Response
	if info.client != clientChapters || !p.chaptersDelivered(progress) {
		cacheKey = danmakuCacheKey(key, r, info.payload)
		response = p.cachedDanmakuResponse(e, info.danmaku, cacheKey)
	}
	if response == nil {
		var err error
		response, err = next(e)
		if err != nil {
			return response, err
		}
	} else {
		e.Request.Body().Close()
	}
	// Cached bytes contain only upstream comments. Both sources select cues
	// from the latest recognition result and share the same delivery record.
	if delivered, owner := p.processDanmaku(r, response, info, started, key, progress, cacheKey); delivered.Valid() {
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

func (p *bilijump) cachedDanmakuResponse(e *plugin.Exchange, request biliwire.DMRequest, key [32]byte) *plugin.Response {
	r := e.Request.Head
	window := request.Window()
	var view *membuffer.View
	p.mu.Lock()
	if request.PE == 0 {
		// A fresh table request starts a new snapshot of the upstream comments.
		p.danmakuCache.remove(key)
	} else if r.Context().Err() == nil {
		view = p.danmakuCache.get(key, window, time.Now())
	}
	p.mu.Unlock()
	if view == nil {
		return nil
	}
	defer view.Close()
	// Successful subdivision validated these immutable bytes before caching.
	payload, _ := biliwire.SliceDanmaku(view.Bytes(), window, nil)
	response := e.NewResponse(&http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/grpc"}},
		Trailer:    http.Header{"Grpc-Status": {"0"}},
		Body:       http.NoBody,
	})
	if !biliwire.WriteResponse(response, p.budget, payload) {
		_ = response.Close()
		return nil
	}
	return response
}
