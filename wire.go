// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"github.com/daeuniverse/dae/pkg/membuffer"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/daeuniverse/dae/component/mitm/plugin"
	"google.golang.org/protobuf/encoding/protowire"
)

func ungzip(raw []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	out, err := io.ReadAll(io.LimitReader(r, maxBody+1))
	if err != nil || len(out) > maxBody {
		return nil, errors.New("invalid or oversized gzip message")
	}
	return out, nil
}

func decodeHTTP(raw []byte, h http.Header) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(h.Get("Content-Encoding"))) {
	case "", "identity":
		return raw, nil
	case "gzip":
		return ungzip(raw)
	default:
		return nil, errors.New("unsupported HTTP encoding")
	}
}

func isGRPC(h http.Header) bool {
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(h.Get("Content-Type"), ";")[0]))
	return contentType == "application/grpc" || contentType == "application/grpc+proto"
}

func decodeGRPC(raw []byte, h http.Header) ([]byte, error) {
	raw, err := decodeHTTP(raw, h)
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

// Retain unknown fields verbatim rather than round-tripping a partial schema.
func fields(raw []byte, visit func(protowire.Number, protowire.Type, []byte)) bool {
	for len(raw) > 0 {
		num, kind, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return false
		}
		raw = raw[n:]
		length := protowire.ConsumeFieldValue(num, kind, raw)
		if length < 0 {
			return false
		}
		visit(num, kind, raw[:length])
		raw = raw[length:]
	}
	return true
}

func bytesField(payload []byte, path ...protowire.Number) ([]byte, bool) {
	for _, number := range path {
		var found []byte
		if !fields(payload, func(num protowire.Number, kind protowire.Type, value []byte) {
			if num == number && kind == protowire.BytesType && found == nil {
				found, _ = protowire.ConsumeBytes(value)
			}
		}) || found == nil {
			return nil, false
		}
		payload = found
	}
	return payload, true
}

func parseVideoIDs(payload []byte) (video, bool) {
	var v video
	ok := fields(payload, func(num protowire.Number, kind protowire.Type, value []byte) {
		if kind == protowire.VarintType {
			n, _ := protowire.ConsumeVarint(value)
			if num == 1 {
				v.Aid = n
			} else if num == 2 {
				v.CID = n
			}
		}
	})
	return v, ok && v.Aid > 0 && v.Aid <= math.MaxInt64 && v.CID > 0 && v.CID <= math.MaxInt64
}

func parseDMRequest(payload []byte, requireSegment bool) (video, uint64, bool) {
	var v video
	var kind, index uint64
	ok := fields(payload, func(num protowire.Number, wireType protowire.Type, value []byte) {
		if wireType != protowire.VarintType {
			return
		}
		n, _ := protowire.ConsumeVarint(value)
		switch num {
		case 1:
			v.Aid = n
		case 2:
			v.CID = n
		case 3:
			kind = n
		case 4:
			index = n
		}
	})
	return v, index, ok && v.Aid > 0 && v.Aid <= math.MaxInt64 && v.CID > 0 && v.CID <= math.MaxInt64 && kind == 1 && (!requireSegment || index > 0 && index <= maxVideoSeconds/360)
}

func appendNumber(raw []byte, number protowire.Number, value uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(raw, number, protowire.VarintType), value)
}

func appendString(raw []byte, number protowire.Number, value string) []byte {
	return protowire.AppendString(protowire.AppendTag(raw, number, protowire.BytesType), value)
}

func airborne(cid uint64, start, end uint64) []byte {
	// The ID namespace is deterministic and independent of the segment number.
	id := uint64(900000000000000000) + start
	var elem []byte
	for _, field := range [][2]uint64{{1, id}, {2, start}, {3, 5}, {4, 50}, {5, 0xffffff}, {9, 11}, {13, 1310724}, {25, 1}, {26, cid}, {27, 1}} {
		elem = appendNumber(elem, protowire.Number(field[0]), field[1])
	}
	// The patched Chronos uses this exact text to trigger automatic seeking.
	elem = appendString(elem, 7, "空指部已就位")
	elem = appendString(elem, 10, "airborne:"+strconv.FormatUint(end, 10))
	elem = appendString(elem, 12, strconv.FormatUint(id, 10))
	return protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), elem)
}

func grpcSuccess(response *http.Response) bool {
	for _, h := range []http.Header{response.Header, response.Trailer} {
		if status := h.Get("Grpc-Status"); status != "" && status != "0" {
			return false
		}
	}
	return true
}

func injectResponse(response *http.Response, cid, index uint64, ads []segment) int {
	return prepareDanmaku(response, cid, index, ads).added
}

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

func prepareDanmaku(response *http.Response, cid, index uint64, ads []segment) danmakuResponse {
	return prepareDanmakuWhenReady(response, cid, index, func() []segment { return ads })
}

func prepareDanmakuWhenReady(response *http.Response, cid, index uint64, readyAds func() []segment) danmakuResponse {
	result := danmakuResponse{}
	if response == nil || response.StatusCode != 200 || !isGRPC(response.Header) || index == 0 || index > maxVideoSeconds/360 || !grpcSuccess(response) {
		return result
	}
	view, err := plugin.SnapshotBody(&response.Body, maxBody, plugin.BodyMemory)
	defer view.Close()
	if err != nil {
		return result
	}
	if !grpcSuccess(response) {
		return result
	}
	payload, err := decodeGRPC(view.Bytes(), response.Header)
	if err != nil {
		return result
	}
	// DmSegMobileReply.state=1 means danmaku is closed. Respect it and
	// preserve the original response instead of reporting an unusable cue.
	state, _, validState := optionalMetadataNumber(payload, 2)
	if !validState {
		return result
	}
	if state != 0 {
		result.valid, result.closed = true, true
		return result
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
		return danmakuResponse{}
	}
	result.valid = true
	var addition []byte
	var added []skipCue
	continuations := 0
	// Recognition can finish while the upstream body is being read. Consult
	// the result immediately before constructing cues, without adding a wait.
	for _, ad := range readyAds() {
		cue, ok := segmentCue(ad, index)
		if !ok || existing["airborne:"+strconv.FormatUint(cue.end, 10)] {
			continue
		}
		addition = append(addition, airborne(cid, cue.at, cue.end)...)
		added = append(added, cue)
		if ad.Start < float64((index-1)*360) {
			continuations++
		}
		existing["airborne:"+strconv.FormatUint(cue.end, 10)] = true
	}
	if len(addition) == 0 || len(payload)+len(addition)+5 > maxBody {
		return result
	}
	out := make([]byte, 5, 5+len(payload)+len(addition))
	binary.BigEndian.PutUint32(out[1:], uint32(len(payload)+len(addition)))
	out = append(out, payload...)
	out = append(out, addition...)
	output, err := membuffer.Copy(out, plugin.BodyMemory)
	if err != nil {
		return result
	}
	defer output.Close()
	plugin.SetResponseBody(response, output)
	response.Header.Del("Grpc-Encoding")
	response.Header.Set("Cache-Control", "private, no-store")
	result.added = len(added)
	result.continuations = continuations
	result.cues = append(result.cues, added...)
	return result
}
