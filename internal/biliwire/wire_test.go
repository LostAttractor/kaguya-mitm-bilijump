// SPDX-License-Identifier: AGPL-3.0-only

package biliwire

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"net/http"
	"testing"
)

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
		{"invalid gzip", frame([]byte{8, 1}, true), "", false},
		{"truncated gzip", frame(valid[:len(valid)-1], true), "", false},
		{"invalid flag", append([]byte{2}, frame(valid, true)[1:]...), "", false},
		{"multiple frames", append(frame(valid, true), frame(nil, false)...), "", false},
		{"decompression limit", frame(zipped(bytes.Repeat([]byte{0}, MaxBody+1)), true), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decoded, err := DecodeGRPC(tc.raw, http.Header{"Grpc-Encoding": {tc.encoding}})
			if (err == nil) != tc.ok || tc.ok && !bytes.Equal(decoded, []byte{8, 1}) {
				t.Fatalf("decoded=%x err=%v, want success=%v", decoded, err, tc.ok)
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
