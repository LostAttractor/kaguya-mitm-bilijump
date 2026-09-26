// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/daeuniverse/dae/pkg/membuffer"
	"google.golang.org/protobuf/encoding/protowire"
)

type skipCue struct{ at, end uint64 }

type danmakuResponse struct {
	valid, closed bool
	added         int
	continuations int
	cues          []skipCue
}

// A continuation cue belongs at the boundary of each overlapping segment.
// Keep the usual short delay for the original cue, bounded by this segment.
func segmentCue(ad segment, index uint64) (skipCue, bool) {
	if index == 0 || index > maxVideoSeconds/360 || !validDuration(ad.End) || math.IsNaN(ad.Start) || ad.Start < 0 || ad.End <= ad.Start {
		return skipCue{}, false
	}
	boundary, limit := float64((index-1)*360), float64(index*360)
	if ad.End <= boundary || ad.Start >= limit {
		return skipCue{}, false
	}
	start := boundary
	if ad.Start >= boundary {
		start = ad.Start + math.Min(2, (math.Min(ad.End, limit)-ad.Start)/2)
	}
	cue := skipCue{uint64(math.Floor(start * 1000)), uint64(math.Floor(ad.End * 1000))}
	return cue, cue.end > cue.at && cue.at >= (index-1)*360000 && cue.at < index*360000
}

// A decoded response is immutable until cue selection. Network reads finish
// before the caller acquires its per-video release lock.
type danmakuMessage struct {
	payload  []byte
	existing map[string]bool
	result   danmakuResponse
}

func parseDanmaku(payload []byte, index uint64) *danmakuMessage {
	result := danmakuResponse{}
	// DmSegMobileReply.state=1 means danmaku is closed. Respect it and
	// preserve the original response instead of reporting an unusable cue.
	state, _, validState := optionalMetadataNumber(payload, 2)
	if !validState {
		return nil
	}
	if state != 0 {
		result.valid, result.closed = true, true
		return &danmakuMessage{result: result}
	}
	existing := make(map[string]bool)
	valid := true
	if !fields(payload, func(num protowire.Number, kind protowire.Type, value []byte) {
		if num != 1 || kind != protowire.BytesType {
			return
		}
		elem, _ := protowire.ConsumeBytes(value)
		possibleCue := false
		if !fields(elem, func(num protowire.Number, kind protowire.Type, value []byte) {
			if num == 10 && kind == protowire.BytesType {
				action, _ := protowire.ConsumeString(value)
				existing[action] = true
				possibleCue = possibleCue || strings.HasPrefix(action, "airborne:")
			}
		}) {
			valid = false
		}
		if !possibleCue {
			return
		}
		// Also recognize cues inserted by another module before our result was
		// ready. Bound retained metadata independently of the response size.
		at, _, atOK := optionalMetadataNumber(elem, 2)
		action, actionOK := metadataBytes(elem, 10)
		content, _ := metadataBytes(elem, 7)
		if atOK && actionOK && string(content) == "空指部已就位" && strings.HasPrefix(string(action), "airborne:") {
			end, err := strconv.ParseUint(strings.TrimPrefix(string(action), "airborne:"), 10, 64)
			if err == nil && end > at && end <= maxVideoSeconds*1000 && at >= (index-1)*360000 && at < index*360000 && len(result.cues) < maxSegments {
				result.cues = append(result.cues, skipCue{at, end})
			}
		}
	}) || !valid {
		return nil
	}
	result.valid = true
	return &danmakuMessage{payload: payload, existing: existing, result: result}
}

func (m *danmakuMessage) inject(response *http.Response, cid, index uint64, ads []segment, budget *membuffer.Budget) danmakuResponse {
	result := m.result
	if result.closed {
		return result
	}
	var addition []byte
	var added []skipCue
	continuations := 0
	// Recognition can finish while the upstream body is being read. Consult
	// the result immediately before constructing cues, without adding a wait.
	for _, ad := range ads {
		cue, ok := segmentCue(ad, index)
		if !ok || m.existing["airborne:"+strconv.FormatUint(cue.end, 10)] {
			continue
		}
		addition = append(addition, airborne(cid, cue.at, cue.end)...)
		added = append(added, cue)
		if ad.Start < float64((index-1)*360) {
			continuations++
		}
		m.existing["airborne:"+strconv.FormatUint(cue.end, 10)] = true
	}
	if len(addition) == 0 {
		return result
	}
	if !writeGRPCResponse(response, budget, m.payload, addition) {
		return result
	}
	result.added = len(added)
	result.continuations = continuations
	result.cues = append(result.cues, added...)
	return result
}
