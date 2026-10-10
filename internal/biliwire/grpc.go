// SPDX-License-Identifier: AGPL-3.0-only

// Package biliwire reads and rewrites Bilibili messages while preserving unrelated wire data.
package biliwire

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/daeuniverse/dae/component/plugin"
	"github.com/daeuniverse/dae/pkg/membuffer"
)

// ReadResponse snapshots a successful unary gRPC response without consuming it.
// The caller must close the returned view after it finishes using the payload.
func ReadResponse(response *http.Response, budget *membuffer.Budget) ([]byte, *membuffer.View, bool) {
	if response == nil || response.StatusCode != 200 || !IsGRPC(response.Header) || !grpcSuccess(response) {
		return nil, nil, false
	}
	view, err := plugin.SnapshotBody(&response.Body, MaxBody, budget)
	if err != nil || !grpcSuccess(response) {
		view.Close()
		return nil, nil, false
	}
	payload, err := DecodeGRPC(view.Bytes(), response.Header)
	if err != nil {
		view.Close()
		return nil, nil, false
	}
	return payload, view, true
}

// WriteResponse frames validated payload fragments and charges the shared body budget.
func WriteResponse(response *http.Response, budget *membuffer.Budget, payload ...[]byte) bool {
	size := 5
	for _, part := range payload {
		size += len(part)
	}
	if size > MaxBody {
		return false
	}
	// Framing is assembled once; the immutable view owns its budget until sent.
	out := make([]byte, 5, size)
	binary.BigEndian.PutUint32(out[1:], uint32(size-5))
	for _, part := range payload {
		out = append(out, part...)
	}
	output, err := membuffer.Copy(out, budget)
	if err != nil {
		return false
	}
	defer output.Close()
	plugin.SetResponseBody(response, output)
	response.Header.Del("Grpc-Encoding")
	response.Header.Set("Cache-Control", "private, no-store")
	return true
}

// MaxBody bounds intercepted messages and decoded response bodies.
const MaxBody = 4 << 20

func ungzip(raw []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	out, err := io.ReadAll(io.LimitReader(r, MaxBody+1))
	if err != nil || len(out) > MaxBody {
		return nil, errors.New("invalid or oversized gzip message")
	}
	return out, nil
}

// DecodeHTTP accepts identity or bounded gzip encoding.
func DecodeHTTP(raw []byte, h http.Header) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(h.Get("Content-Encoding"))) {
	case "", "identity":
		return raw, nil
	case "gzip":
		return ungzip(raw)
	default:
		return nil, errors.New("unsupported HTTP encoding")
	}
}

// IsGRPC identifies supported protobuf gRPC content types.
func IsGRPC(h http.Header) bool {
	contentType, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	return contentType == "application/grpc" || contentType == "application/grpc+proto"
}

// DecodeGRPC requires exactly one complete unary message, optionally gzip compressed.
func DecodeGRPC(raw []byte, h http.Header) ([]byte, error) {
	raw, err := DecodeHTTP(raw, h)
	if err != nil {
		return nil, err
	}
	if len(raw) < 5 || len(raw)-5 != int(binary.BigEndian.Uint32(raw[1:5])) {
		return nil, errors.New("expected one complete unary gRPC message")
	}
	switch raw[0] {
	case 0:
		return raw[5:], nil
	case 1:
		// Bilibili's framed gzip payloads can omit Grpc-Encoding; the Surge
		// script decodes these using the frame flag. The gzip reader validates
		// the stream and bounds expansion. Never override an explicit codec.
		switch strings.ToLower(strings.TrimSpace(h.Get("Grpc-Encoding"))) {
		case "", "gzip":
			return ungzip(raw[5:])
		}
	}
	return nil, errors.New("unsupported gRPC encoding")
}

func grpcSuccess(response *http.Response) bool {
	for _, h := range []http.Header{response.Header, response.Trailer} {
		if status := h.Get("Grpc-Status"); status != "" && status != "0" {
			return false
		}
	}
	return true
}
