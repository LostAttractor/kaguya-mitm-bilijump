// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"net/http"
)

func prepareDanmaku(response *http.Response, cid, index uint64, ads []segment) danmakuResponse {
	if index == 0 || index > maxVideoSeconds/360 {
		return danmakuResponse{}
	}
	payload, view, ok := readGRPCResponse(response, testBodyMemory)
	defer view.Close()
	if !ok {
		return danmakuResponse{}
	}
	message := parseDanmaku(payload, index)
	if message == nil {
		return danmakuResponse{}
	}
	return message.inject(response, cid, index, ads, testBodyMemory)
}

func injectResponse(response *http.Response, cid, index uint64, ads []segment) int {
	return prepareDanmaku(response, cid, index, ads).added
}
