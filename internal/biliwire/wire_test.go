// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package biliwire

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"io"
	"net/http"
	"reflect"
	"testing"

	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

func decodeFixture(t testing.TB, raw []byte, h http.Header) ([]byte, error) {
	t.Helper()
	budget := membuffer.NewBudget(32 << 20)
	defer func() {
		if budget.Status().Used != 0 {
			t.Errorf("fixture retained codec memory: %+v", budget.Status())
		}
	}()
	view, err := membuffer.Copy(raw, budget)
	if err != nil {
		return nil, err
	}
	message, err := ReadMessage(t.Context(), view, h)
	if err != nil {
		return nil, err
	}
	defer message.Close()
	return bytes.Clone(message.Payload()), nil
}

func TestMissingGRPCEncodingStillValidatesFrames(t *testing.T) {
	valid := zipped([]byte{8, 1})
	for _, tc := range []struct {
		name     string
		raw      []byte
		encoding string
		ok       bool
	}{
		{"missing", frame(valid, true), "", true},
		{"explicit gzip", frame(valid, true), "gzip", true},
		{"explicit other codec", frame(valid, true), "zstd", false},
		{"explicit identity", frame(valid, true), "identity", false},
		{"identity ignores unknown encoding", frame([]byte{8, 1}, false), "zstd", true},
		{"truncated header", []byte{0, 0, 0}, "", false},
		{"truncated payload", frame([]byte{8, 1}, false)[:6], "", false},
		{"invalid gzip", frame([]byte{8, 1}, true), "", false},
		{"truncated gzip", frame(valid[:len(valid)-1], true), "", false},
		{"invalid flag", append([]byte{2}, frame(valid, true)[1:]...), "", false},
		{"multiple frames", append(frame(valid, true), frame(nil, false)...), "", false},
		{"decompression limit", frame(zipped(bytes.Repeat([]byte{0}, MaxBody+1)), true), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decoded, err := decodeFixture(t, tc.raw, http.Header{"Grpc-Encoding": {tc.encoding}})
			if (err == nil) != tc.ok || tc.ok && !bytes.Equal(decoded, []byte{8, 1}) {
				t.Fatalf("decoded=%x err=%v, want success=%v", decoded, err, tc.ok)
			}
		})
	}
}

func TestReadResponseUnaryBudgetAndReplay(t *testing.T) {
	payload := AppendString(nil, 99, "preserved")
	for _, tc := range []struct {
		name   string
		raw    []byte
		header http.Header
		budget int64
		ok     bool
		denied bool
	}{
		{name: "identity 1MiB", raw: frame(payload, false), budget: 1 << 20, ok: true},
		{name: "empty message", raw: frame(nil, false), budget: 1 << 20, ok: true},
		{name: "HTTP gzip", raw: zipped(frame(payload, false)), header: http.Header{"Content-Encoding": {"gzip"}}, ok: true},
		{name: "gRPC gzip missing encoding", raw: frame(zipped(payload), true), ok: true},
		{name: "nested gzip", raw: zipped(frame(zipped(payload), true)), header: http.Header{"Content-Encoding": {"gzip"}, "Grpc-Encoding": {"gzip"}}, ok: true},
		{name: "HTTP workspace denied", raw: zipped(frame(payload, false)), header: http.Header{"Content-Encoding": {"gzip"}}, budget: 1 << 20, denied: true},
		{name: "gRPC workspace denied", raw: frame(zipped(payload), true), budget: 1 << 20, denied: true},
		{name: "snapshot denied", raw: frame(payload, false), budget: 1, denied: true},
		{name: "multiple messages", raw: append(frame(payload, false), frame(nil, false)...)},
		{name: "compressed multiple messages", raw: zipped(append(frame(payload, false), frame(payload, false)...)), header: http.Header{"Content-Encoding": {"gzip"}}},
		{name: "truncated message", raw: frame(payload, false)[:6]},
		{name: "truncated HTTP gzip", raw: zipped(frame(payload, false))[:12], header: http.Header{"Content-Encoding": {"gzip"}}},
		{name: "unknown HTTP encoding", raw: frame(payload, false), header: http.Header{"Content-Encoding": {"br"}}},
		{name: "multiple HTTP encoding fields", raw: frame(payload, false), header: http.Header{"Content-Encoding": {"identity", "gzip"}}},
		{name: "explicit gRPC identity", raw: frame(zipped(payload), true), header: http.Header{"Grpc-Encoding": {"identity"}}},
		{name: "explicit gRPC zstd", raw: frame(zipped(payload), true), header: http.Header{"Grpc-Encoding": {"zstd"}}},
		{name: "flag zero ignores encoding", raw: frame(payload, false), header: http.Header{"Grpc-Encoding": {"zstd"}}, ok: true},
		{name: "nonzero header status", raw: frame(payload, false), header: http.Header{"Grpc-Status": {"13"}}},
		{name: "duplicate error status", raw: frame(payload, false), header: http.Header{"Grpc-Status": {"0", "13"}}},
		{name: "HTTP expansion limit", raw: zipped(bytes.Repeat([]byte{0}, MaxBody+1)), header: http.Header{"Content-Encoding": {"gzip"}}},
		{name: "gRPC expansion limit", raw: frame(zipped(bytes.Repeat([]byte{0}, MaxBody+1)), true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limit := tc.budget
			if limit == 0 {
				limit = 32 << 20
			}
			budget := membuffer.NewBudget(limit)
			header := tc.header.Clone()
			if header == nil {
				header = make(http.Header)
			}
			header.Set("Content-Type", "application/grpc")
			header.Set("Etag", "original")
			response := plugin.NewHTTPResponse(&http.Response{StatusCode: 200, Header: header.Clone(), Body: io.NopCloser(bytes.NewReader(tc.raw))}, budget)
			defer response.Close()
			if err := response.SetDelivery(plugin.DeliveryStreaming); err != nil {
				t.Fatal(err)
			}
			message, ok := ReadResponse(response)
			defer message.Close()
			if ok != tc.ok || (message != nil) != ok {
				t.Fatalf("unary accepted=%v want=%v", ok, tc.ok)
			}
			if tc.denied && budget.Status().Denied == 0 {
				t.Fatal("expected shared budget admission failure")
			}
			wire, delivery, err := plugin.TakeHTTPResponse(response)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(wire.Body)
			wire.Body.Close()
			if err != nil || !bytes.Equal(got, tc.raw) || !reflect.DeepEqual(wire.Header, header) || delivery != plugin.DeliveryStreaming {
				t.Fatalf("snapshot changed representation: %v", err)
			}
			if message != nil {
				want := payload
				if tc.name == "empty message" {
					want = nil
				}
				if !bytes.Equal(message.Payload(), want) || budget.Status().Used == 0 {
					t.Fatal("message lost its independent payload ownership")
				}
				message.Close()
			}
			if budget.Status().Used != 0 {
				t.Fatalf("codec retained memory: %+v", budget.Status())
			}
		})
	}
}

func frame(payload []byte, compressed bool) []byte {
	out := make([]byte, 5)
	if compressed {
		out[0] = 1
	}
	binary.BigEndian.PutUint32(out[1:], uint32(len(payload)))
	return append(out, payload...)
}

func zipped(raw []byte) []byte {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, _ = w.Write(raw)
	_ = w.Close()
	return b.Bytes()
}
