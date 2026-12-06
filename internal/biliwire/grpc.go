// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

// Package biliwire reads and rewrites Bilibili messages while preserving unrelated wire data.
package biliwire

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/component/plugin/codec"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

func ReadResponse(response *plugin.HTTPResponse) (*codec.Message, bool) {
	if response == nil || response.Head.StatusCode != http.StatusOK || !IsGRPC(response.Head.Header) {
		return nil, false
	}
	ctx := responseContext(response)
	view, err := response.Body().Snapshot(ctx, MaxBody)
	if err != nil {
		view.Close()
		return nil, false
	}
	message, err := ReadMessage(ctx, view, response.Head.Header)
	if err != nil {
		return nil, false
	}
	if !grpcSuccess(response.Head) {
		message.Close()
		return nil, false
	}
	return message, true
}

func WriteResponse(response *plugin.HTTPResponse, budget *membuffer.Budget, payload ...[]byte) bool {
	c, err := newCodec(responseContext(response), budget)
	if err != nil {
		return false
	}
	output, err := c.GRPCFrame(payload...)
	if err != nil {
		return false
	}
	defer output.Close()
	if err := response.Body().Replace(output); err != nil {
		return false
	}
	response.Head.Header.Del("Grpc-Encoding")
	response.Head.Header.Set("Cache-Control", "private, no-store")
	return true
}

const MaxBody = 4 << 20

func newCodec(ctx context.Context, budget *membuffer.Budget) (*codec.Codec, error) {
	return codec.New(ctx, budget, codec.Limits{Wire: MaxBody, Decoded: MaxBody})
}

func responseContext(response *plugin.HTTPResponse) context.Context {
	if response.Head.Request != nil {
		return response.Head.Request.Context()
	}
	return context.Background()
}

func DecodeHTTP(ctx context.Context, view *membuffer.View, h http.Header) (*membuffer.View, error) {
	encoding := strings.ToLower(strings.TrimSpace(strings.Join(h.Values("Content-Encoding"), ",")))
	switch encoding {
	case "", "identity", "gzip":
	default:
		view.Close()
		return nil, errors.New("unsupported HTTP encoding")
	}
	c, err := newCodec(ctx, view.Budget())
	if err != nil {
		view.Close()
		return nil, err
	}
	return c.HTTPView(view, encoding)
}

func ReadMessage(ctx context.Context, view *membuffer.View, h http.Header) (*codec.Message, error) {
	decoded, err := DecodeHTTP(ctx, view, h)
	if err != nil {
		return nil, err
	}
	defer decoded.Close()
	c, err := newCodec(ctx, decoded.Budget())
	if err != nil {
		return nil, err
	}
	encoding := strings.TrimSpace(h.Get("Grpc-Encoding"))
	if encoding == "" {
		encoding = "gzip"
	}
	source := decoded.Open()
	decoder, err := c.GRPCDecoder(source, encoding)
	if err != nil {
		source.Close()
		return nil, err
	}
	defer decoder.Close()
	message, err := decoder.Next()
	if err != nil {
		return nil, err
	}
	extra, err := decoder.Next()
	if extra != nil {
		extra.Close()
	}
	if err != io.EOF || extra != nil {
		message.Close()
		if err == nil || err == io.EOF {
			err = errors.New("expected one complete unary gRPC message")
		}
		return nil, err
	}
	return message, nil
}

// IsGRPC identifies supported protobuf gRPC content types.
func IsGRPC(h http.Header) bool {
	contentType, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	return contentType == "application/grpc" || contentType == "application/grpc+proto"
}

func grpcSuccess(response *http.Response) bool {
	for _, h := range []http.Header{response.Header, response.Trailer} {
		for _, status := range h.Values("Grpc-Status") {
			if status != "" && status != "0" {
				return false
			}
		}
	}
	return true
}
