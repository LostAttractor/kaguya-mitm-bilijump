// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"encoding/binary"
	"net/http"

	"github.com/daeuniverse/dae/component/plugin"
	"github.com/daeuniverse/dae/pkg/membuffer"
)

func readGRPCResponse(response *http.Response, budget *membuffer.Budget) ([]byte, *membuffer.View, bool) {
	if response == nil || response.StatusCode != 200 || !isGRPC(response.Header) || !grpcSuccess(response) {
		return nil, nil, false
	}
	view, err := plugin.SnapshotBody(&response.Body, maxBody, budget)
	if err != nil || !grpcSuccess(response) {
		view.Close()
		return nil, nil, false
	}
	payload, err := decodeGRPC(view.Bytes(), response.Header)
	if err != nil {
		view.Close()
		return nil, nil, false
	}
	return payload, view, true
}

// Validated payload fragments are framed and charged to the shared body budget.
func writeGRPCResponse(response *http.Response, budget *membuffer.Budget, payload ...[]byte) bool {
	size := 5
	for _, part := range payload {
		size += len(part)
	}
	if size > maxBody {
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
