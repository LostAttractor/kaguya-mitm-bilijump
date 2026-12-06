// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package biliwire

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	// Only this exact text triggers automatic seeking in the pinned Chronos.
	AutomaticCueText     = "空指部已就位"
	AdvertisementCueText = "该视频可能为广告视频，点击跳过"
	ManualCueText        = "疑似广告片段，点击跳过"
	landingNoticeIDBase  = uint64(910000000000000000)
	chapterNoticeIDBase  = uint64(920000000000000000)
)

// DanmakuResult describes cues present in the response, without claiming client playback.
type DanmakuResult struct {
	Closed        bool
	Rewritten     bool // Includes notice-only and partition-only rewrites.
	Window        timeline.Window
	Added         int
	Continuations int
	Cues          []timeline.Cue
}

// DanmakuMessage retains a decoded response until cue selection. The caller keeps
// its payload alive and serializes Inject with delivery tracking for the same video.
type DanmakuMessage struct {
	payload  []byte
	existing map[string]bool
	result   DanmakuResult
	original *DanmakuResult
}

// ParseDanmaku reads cues and closed-state metadata for a validated interval.
// It returns nil for malformed protobuf and borrows payload until Inject returns.
func ParseDanmaku(payload []byte, window timeline.Window) *DanmakuMessage {
	result := DanmakuResult{Window: window}
	// DmSegMobileReply.state=1 means danmaku is closed. Respect it and
	// preserve the original response instead of reporting an unusable cue.
	state, _, validState := OptionalNumber(payload, 2)
	if !validState {
		return nil
	}
	if state != 0 {
		result.Closed = true
		return &DanmakuMessage{result: result}
	}
	existing := make(map[string]bool)
	valid := true
	if !Fields(payload, func(num protowire.Number, kind protowire.Type, value []byte) {
		if num != 1 || kind != protowire.BytesType {
			return
		}
		elem, _ := protowire.ConsumeBytes(value)
		possibleCue := false
		if !Fields(elem, func(num protowire.Number, kind protowire.Type, value []byte) {
			if num == 12 && kind == protowire.BytesType {
				id, _ := protowire.ConsumeString(value)
				if number, err := strconv.ParseUint(id, 10, 64); err == nil {
					if number >= landingNoticeIDBase && number <= landingNoticeIDBase+timeline.MaxVideoSeconds*1000 {
						existing["notice:"+id] = true
					} else if number >= chapterNoticeIDBase && number <= chapterNoticeIDBase+timeline.MaxVideoSeconds*1000 {
						existing["chapter:"+id] = true
					}
				}
			}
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
		at, _, atOK := OptionalNumber(elem, 2)
		action, actionOK := Bytes(elem, 10)
		content, _ := Bytes(elem, 7)
		ownedCue := string(content) == AutomaticCueText || string(content) == AdvertisementCueText || string(content) == ManualCueText
		if atOK && actionOK && ownedCue && strings.HasPrefix(string(action), "airborne:") {
			end, err := strconv.ParseUint(strings.TrimPrefix(string(action), "airborne:"), 10, 64)
			if err == nil && end > at && end <= timeline.MaxVideoSeconds*1000 && at >= window.Start && at < window.End && len(result.Cues) < timeline.MaxSegments {
				result.Cues = append(result.Cues, timeline.Cue{At: at, End: end})
			}
		}
	}) || !valid {
		return nil
	}
	return &DanmakuMessage{payload: payload, existing: existing, result: result}
}

func (m *DanmakuMessage) Window() timeline.Window { return m.result.Window }

func (m *DanmakuMessage) OriginalResult() DanmakuResult {
	if m.original != nil {
		return *m.original
	}
	return m.result
}

// Inject adds pending cues and landing descriptions, retaining original fields.
func (m *DanmakuMessage) Inject(response *plugin.Response, cid uint64, pending, ads []timeline.Segment, content string, budget *membuffer.Budget) DanmakuResult {
	result := m.result
	if result.Closed {
		return result
	}
	var addition []byte
	var added []timeline.Cue
	continuations := 0
	// Recognition can finish while the upstream body is being read. Consult
	// the result immediately before constructing cues, without adding a wait.
	for _, ad := range pending {
		cue, ok := result.Window.Cue(ad)
		if !ok || m.existing["airborne:"+strconv.FormatUint(cue.End, 10)] {
			continue
		}
		cueContent := content
		if cue.At > timeline.OriginalCue(ad).At {
			continuations++
			if cueContent == AutomaticCueText {
				cueContent = ManualCueText
			}
		}
		addition = append(addition, Airborne(cid, cue.At, cue.End, cueContent)...)
		added = append(added, cue)
		m.existing["airborne:"+strconv.FormatUint(cue.End, 10)] = true
	}
	cueBytes := len(addition)
	for _, ad := range ads {
		end := uint64(ad.End * 1000)
		key := "notice:" + strconv.FormatUint(landingNoticeIDBase+end, 10)
		if end < result.Window.Start || end >= result.Window.End || m.existing[key] {
			continue
		}
		addition = append(addition, landingNotice(ad, end)...)
		m.existing[key] = true
	}
	if len(addition) == 0 && m.original == nil {
		return result
	}
	written := WriteResponse(response, budget, m.payload, addition)
	if !written && len(addition) > cueBytes && (cueBytes > 0 || m.original != nil) {
		// Optional descriptions must not prevent useful cues or subdivision.
		written = WriteResponse(response, budget, m.payload, addition[:cueBytes])
	}
	if !written {
		return m.OriginalResult()
	}
	result.Rewritten = true
	result.Added = len(added)
	result.Continuations = continuations
	result.Cues = append(result.Cues, added...)
	return result
}

// InjectReminders adds plain text reminder danmaku (no airborne action) for
// chapter-mode clients when ViewProgress missed a late recognition result.
func (m *DanmakuMessage) InjectReminders(response *plugin.Response, pending []timeline.Segment, budget *membuffer.Budget) DanmakuResult {
	result := m.result
	if result.Closed {
		return result
	}
	var addition []byte
	var added []timeline.Cue
	for _, ad := range pending {
		cue, ok := result.Window.Cue(ad)
		if !ok {
			continue
		}
		key := "chapter:" + strconv.FormatUint(chapterNoticeIDBase+cue.At, 10)
		if m.existing[key] {
			continue
		}
		addition = append(addition, chapterNotice(ad, cue.At)...)
		added = append(added, cue)
		m.existing[key] = true
	}
	if len(addition) == 0 && m.original == nil {
		return result
	}
	if !WriteResponse(response, budget, m.payload, addition) {
		return m.OriginalResult()
	}
	result.Rewritten = true
	result.Cues = append(result.Cues, added...)
	return result
}

func chapterNotice(ad timeline.Segment, at uint64) []byte {
	text := fmt.Sprintf("疑似广告 %s–%s", formatNoticeTime(ad.Start), formatNoticeTime(ad.End))
	if desc := ad.Description(); desc != "" {
		text += "：" + desc
	}
	if runes := []rune(text); len(runes) > timeline.MaxSummaryRunes {
		text = string(runes[:timeline.MaxSummaryRunes-1]) + "…"
	}
	id := chapterNoticeIDBase + at
	var elem []byte
	for _, field := range [][2]uint64{{1, id}, {2, at}, {3, 5}, {4, 25}, {5, 0xffffff}} {
		elem = AppendNumber(elem, protowire.Number(field[0]), field[1])
	}
	elem = AppendString(elem, 7, text)
	elem = AppendString(elem, 12, strconv.FormatUint(id, 10))
	return protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), elem)
}

func formatNoticeTime(seconds float64) string {
	s := max(0, int64(seconds+0.5))
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%02d:%02d", s/60, s%60)
}

func landingNotice(ad timeline.Segment, at uint64) []byte {
	text := ad.Description()
	if text == "" {
		return nil
	}
	text = "广告内容：" + text
	if runes := []rune(text); len(runes) > timeline.MaxSummaryRunes {
		text = string(runes[:timeline.MaxSummaryRunes-1]) + "…"
	}
	id := landingNoticeIDBase + at
	var elem []byte
	for _, field := range [][2]uint64{{1, id}, {2, at}, {3, 1}, {4, 25}, {5, 0xffffff}} {
		elem = AppendNumber(elem, protowire.Number(field[0]), field[1])
	}
	elem = AppendString(elem, 7, text)
	elem = AppendString(elem, 12, strconv.FormatUint(id, 10))
	return protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), elem)
}

// Airborne encodes a mobile cue using millisecond timestamps and the Chronos text contract.
func Airborne(cid uint64, start, end uint64, content string) []byte {
	// The ID namespace is deterministic and independent of the segment number.
	id := uint64(900000000000000000) + start
	var elem []byte
	for _, field := range [][2]uint64{{1, id}, {2, start}, {3, 5}, {4, 50}, {5, 0xffffff}, {9, 11}, {13, 1310724}, {25, 1}, {26, cid}, {27, 1}} {
		elem = AppendNumber(elem, protowire.Number(field[0]), field[1])
	}
	// 所有 airborne 动作都可点击；Chronos 按内容选择自动跳转，手动提示不能使用自动标记。
	elem = AppendString(elem, 7, content)
	elem = AppendString(elem, 10, "airborne:"+strconv.FormatUint(end, 10))
	elem = AppendString(elem, 12, strconv.FormatUint(id, 10))
	return protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), elem)
}
