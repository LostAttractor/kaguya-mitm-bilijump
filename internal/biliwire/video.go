// SPDX-License-Identifier: AGPL-3.0-only

package biliwire

import (
	"math"

	"example.com/dae-mitm-bilijump/internal/timeline"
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

// ParseDMRequest validates a mobile danmaku request and its optional segment index.
func ParseDMRequest(payload []byte, requireSegment bool) (Video, uint64, bool) {
	var v Video
	var kind, index uint64
	ok := Fields(payload, func(num protowire.Number, wireType protowire.Type, value []byte) {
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
	return v, index, ok && v.Aid > 0 && v.Aid <= math.MaxInt64 && v.CID > 0 && v.CID <= math.MaxInt64 && kind == 1 && (!requireSegment || index > 0 && index <= timeline.MaxVideoSeconds/360)
}
