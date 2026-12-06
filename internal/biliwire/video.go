// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package biliwire

import (
	"math"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"google.golang.org/protobuf/encoding/protowire"
)

// Video identifies one Bilibili page and any subtitle URL observed for it.
type Video struct {
	Aid, CID    uint64
	BVID        string
	SubtitleURL string
}

// ParseVideoIDs reads the AID and CID from a mobile playback request.
func ParseVideoIDs(payload []byte) (Video, bool) {
	var v Video
	ok := Fields(payload, func(num protowire.Number, kind protowire.Type, value []byte) {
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

// DMRequest describes the interval requested by the client. Live
// DmSegMobile requests use millisecond PS/PE in pull modes 1 and 2. An omitted
// end (including an iOS playback-position hint in PS), or mode 0, selects a
// six-minute segment by index.
type DMRequest struct {
	Index    uint64
	PS       uint64
	PE       uint64
	PullMode uint64
}

func (r DMRequest) Window() timeline.Window {
	switch r.PullMode {
	case 0:
		return timeline.SegmentWindow(r.Index)
	case 1, 2:
		if r.PE == 0 {
			return timeline.SegmentWindow(r.Index)
		}
		return timeline.Window{Start: r.PS, End: r.PE}
	default:
		return timeline.Window{}
	}
}

// ParseDMRequest validates identifiers and segmentation fields. A range-based
// request may omit segment_index; do not turn it into a fabricated wire index.
func ParseDMRequest(payload []byte, requireSegment bool) (Video, DMRequest, bool) {
	var v Video
	var request DMRequest
	var kind uint64
	var seen [9]bool
	valid := true
	ok := Fields(payload, func(num protowire.Number, wireType protowire.Type, value []byte) {
		switch num {
		case 1, 2, 3:
		case 4, 6, 7, 8:
			if !requireSegment {
				return
			}
		default:
			return
		}
		if seen[num] || wireType != protowire.VarintType {
			valid = false
			return
		}
		seen[num] = true
		n, used := protowire.ConsumeVarint(value)
		if used < 0 {
			valid = false
			return
		}
		switch num {
		case 1:
			v.Aid = n
		case 2:
			v.CID = n
		case 3:
			kind = n
		case 4:
			request.Index = n
		case 6:
			request.PS = n
		case 7:
			request.PE = n
		case 8:
			request.PullMode = n
		}
	})
	identifiersOK := ok && valid && v.Aid > 0 && v.Aid <= math.MaxInt64 && v.CID > 0 && v.CID <= math.MaxInt64 && kind == 1
	if !requireSegment {
		return v, request, identifiersOK
	}
	rangeOK := request.PS < request.PE && request.PE <= timeline.MaxVideoSeconds*1000
	indexOK := request.Index > 0 && request.Index <= timeline.MaxVideoSeconds/timeline.SegmentSeconds
	segOK := request.PullMode <= 2 &&
		(request.PE == 0 && request.PS <= timeline.MaxVideoSeconds*1000 || rangeOK) &&
		(indexOK || request.Index == 0 && rangeOK) &&
		request.Window().Valid()
	return v, request, identifiersOK && segOK
}
