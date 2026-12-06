// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package biliwire

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

func BenchmarkUnaryCodec(b *testing.B) {
	payload := AppendString(nil, 99, strings.Repeat("x", 64<<10))
	for _, compressed := range []bool{false, true} {
		b.Run(map[bool]string{false: "identity", true: "gzip"}[compressed], func(b *testing.B) {
			wire := frame(payload, false)
			if compressed {
				wire = frame(zipped(payload), true)
			}
			budget := membuffer.NewBudget(16 << 20)
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			for b.Loop() {
				response := plugin.NewHTTPResponse(&http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/grpc"}, "Grpc-Encoding": {"gzip"}},
					Body:       io.NopCloser(bytes.NewReader(wire)),
				}, budget)
				message, ok := ReadResponse(response)
				if !ok {
					b.Fatal("unary read failed")
				}
				if !WriteResponse(response, budget, message.Payload()) {
					b.Fatal("unary write failed")
				}
				message.Close()
				out, _, err := plugin.TakeHTTPResponse(response)
				if err != nil {
					b.Fatal(err)
				}
				n, err := io.Copy(io.Discard, out.Body)
				_ = out.Body.Close()
				if err != nil || n != int64(len(payload)+5) {
					b.Fatal(n, err)
				}
			}
			if budget.Status().Used != 0 {
				b.Fatal(budget.Status())
			}
			b.ReportMetric(float64(budget.Status().Peak), "budget-peak-B")
		})
	}
}
