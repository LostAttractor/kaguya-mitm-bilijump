// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
)

const maxBody = 4 << 20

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
	contentType, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	contentType = strings.ToLower(strings.TrimSpace(contentType))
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

func metadataField(raw []byte, number protowire.Number, expected protowire.Type) ([]byte, bool, bool) {
	var value []byte
	found, valid := false, true
	parsed := fields(raw, func(n protowire.Number, kind protowire.Type, b []byte) {
		if n != number {
			return
		}
		if found || kind != expected {
			valid = false
		}
		found, value = true, b
	})
	return value, found, parsed && valid
}

func optionalMetadataNumber(raw []byte, number protowire.Number) (uint64, bool, bool) {
	value, found, valid := metadataField(raw, number, protowire.VarintType)
	if !valid || !found {
		return 0, found, valid
	}
	n, used := protowire.ConsumeVarint(value)
	return n, true, used >= 0
}

func metadataNumber(raw []byte, number protowire.Number) (uint64, bool) {
	n, found, valid := optionalMetadataNumber(raw, number)
	return n, found && valid
}

func metadataBytes(raw []byte, number protowire.Number) ([]byte, bool) {
	value, found, valid := metadataField(raw, number, protowire.BytesType)
	if !valid || !found {
		return nil, false
	}
	value, used := protowire.ConsumeBytes(value)
	return value, used >= 0
}

// Replacements contain complete encoded fields; nil removes a field. Preserve
// every other field byte-for-byte, including its original tag encoding. Reject
// duplicate or wrongly typed target fields rather than misreading message merges.
func replaceBytesFields(raw []byte, replacements map[protowire.Number][]byte) ([]byte, bool) {
	out := make([]byte, 0, len(raw))
	seen := make(map[protowire.Number]bool)
	for len(raw) > 0 {
		num, kind, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return nil, false
		}
		size := protowire.ConsumeFieldValue(num, kind, raw[n:])
		if size < 0 {
			return nil, false
		}
		if replacement, ok := replacements[num]; ok {
			if kind != protowire.BytesType || seen[num] {
				return nil, false
			}
			seen[num] = true
			out = append(out, replacement...)
		} else {
			out = append(out, raw[:n+size]...)
		}
		raw = raw[n+size:]
	}
	return out, true
}
