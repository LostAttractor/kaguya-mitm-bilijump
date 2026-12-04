// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package biliwire

import (
	"math"
	"slices"
	"unicode/utf8"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"google.golang.org/protobuf/encoding/protowire"
)

type nativeChapter struct {
	raw     []byte
	from    uint64
	to      uint64
	content []byte
}

type chapterOutput struct {
	raw  []byte
	omit []protowire.Number
	tail []byte
	size int
}

// AdvertisementChapters overlays ads on native chapters without modifying either input.
// False preserves payload; true means usable chapters, including an identical repeat.
func AdvertisementChapters(payload []byte, unite bool, ads []timeline.Segment, duration float64) ([]byte, bool) {
	if len(payload) > MaxBody || !timeline.ValidDuration(duration) || duration < 1 || len(ads) == 0 {
		return payload, false
	}
	if timeline.Validate(ads, duration) != nil {
		return payload, false
	}
	ads, _ = timeline.Normalize(slices.Clone(ads), duration)
	end := uint64(math.Floor(duration))
	for i := range ads {
		ads[i].Start = min(math.Floor(ads[i].Start), float64(end))
		ads[i].End = min(math.Ceil(ads[i].End), float64(end))
	}
	ads = slices.DeleteFunc(ads, func(ad timeline.Segment) bool { return ad.Start >= ad.End })
	if len(ads) == 0 {
		return payload, false
	}
	ads, _ = timeline.Normalize(ads, float64(end))

	body := payload
	var guide []byte
	pointField, permanentField := protowire.Number(4), protowire.Number(6)
	if unite {
		var valid bool
		guide, valid = chapterWrapper(payload, 1)
		if !valid {
			return payload, false
		}
		body, valid = chapterWrapper(guide, 2)
		if !valid {
			return payload, false
		}
		pointField, permanentField = 1, 3
	}
	permanent, _, valid := OptionalNumber(body, permanentField)
	if !valid || permanent > 1 {
		return payload, false
	}
	var native []nativeChapter
	if !Fields(body, func(number protowire.Number, kind protowire.Type, value []byte) {
		if number != pointField || !valid {
			return
		}
		if kind != protowire.BytesType || len(native) == timeline.MaxSegments {
			valid = false
			return
		}
		raw, _ := protowire.ConsumeBytes(value)
		point, ok := parseNativeChapter(raw, end)
		if !ok || len(native) > 0 && point.from < native[len(native)-1].to {
			valid = false
			return
		}
		native = append(native, point)
	}) || !valid {
		return payload, false
	}

	bounds := []uint64{0, end}
	for _, point := range native {
		bounds = append(bounds, point.from, point.to)
	}
	for _, ad := range ads {
		bounds = append(bounds, uint64(ad.Start), uint64(ad.End))
	}
	slices.Sort(bounds)
	bounds = slices.Compact(bounds)
	if len(bounds)-1 > timeline.MaxSegments {
		return payload, false
	}

	_, bodySize := chapterKeep(nil, body, pointField, permanentField)
	bodySize += protowire.SizeTag(permanentField) + 1
	var output []chapterOutput
	ni, ai := 0, 0
	for i := range len(bounds) - 1 {
		from, to := bounds[i], bounds[i+1]
		for ni < len(native) && native[ni].to <= from {
			ni++
		}
		for ai < len(ads) && uint64(ads[ai].End) <= from {
			ai++
		}
		var point *nativeChapter
		if ni < len(native) && native[ni].from <= from {
			point = &native[ni]
		}
		title, replaceTitle := "视频片段", point == nil
		if ai < len(ads) && uint64(ads[ai].Start) <= from {
			title, replaceTitle = "疑似广告", true
			if description := ads[ai].Description(); description != "" {
				title += "：" + description
			}
			if runes := []rune(title); len(runes) > timeline.MaxSummaryRunes {
				title = string(runes[:timeline.MaxSummaryRunes-1]) + "…"
			}
		}
		part := overlayChapter(point, from, to, title, replaceTitle)
		bodySize += protowire.SizeTag(pointField) + protowire.SizeBytes(part.size)
		if bodySize > MaxBody {
			return payload, false
		}
		output = append(output, part)
	}

	totalSize, guideSize := bodySize, 0
	if unite {
		_, guideSize = chapterKeep(nil, guide, 2)
		guideSize += protowire.SizeTag(2) + protowire.SizeBytes(bodySize)
		_, totalSize = chapterKeep(nil, payload, 1)
		totalSize += protowire.SizeTag(1) + protowire.SizeBytes(guideSize)
	}
	if totalSize > MaxBody {
		return payload, false
	}
	// Size the entire partition before copying any possibly repeated native metadata.
	out := make([]byte, 0, totalSize)
	if unite {
		out, _ = chapterKeep(out, payload, 1)
		out = protowire.AppendVarint(protowire.AppendTag(out, 1, protowire.BytesType), uint64(guideSize))
		out, _ = chapterKeep(out, guide, 2)
		out = protowire.AppendVarint(protowire.AppendTag(out, 2, protowire.BytesType), uint64(bodySize))
	}
	out, _ = chapterKeep(out, body, pointField, permanentField)
	for _, part := range output {
		out = protowire.AppendVarint(protowire.AppendTag(out, pointField, protowire.BytesType), uint64(part.size))
		out, _ = chapterKeep(out, part.raw, part.omit...)
		out = append(out, part.tail...)
	}
	return AppendNumber(out, permanentField, 1), true
}

func chapterWrapper(raw []byte, number protowire.Number) ([]byte, bool) {
	value, found, valid := Field(raw, number, protowire.BytesType)
	if !valid || !found {
		return nil, valid
	}
	value, _ = protowire.ConsumeBytes(value)
	return value, true
}

func parseNativeChapter(raw []byte, duration uint64) (nativeChapter, bool) {
	kind, kindOK := Number(raw, 1)
	from, _, fromOK := OptionalNumber(raw, 2)
	to, toOK := Number(raw, 3)
	content, contentOK := chapterWrapper(raw, 4)
	cover, coverOK := chapterWrapper(raw, 5)
	valid := kindOK && kind == 2 && fromOK && toOK && from < to && to <= duration &&
		contentOK && coverOK && utf8.Valid(content) && utf8.Valid(cover)
	return nativeChapter{raw: raw, from: from, to: to, content: content}, valid
}

func overlayChapter(point *nativeChapter, from, to uint64, title string, replaceTitle bool) chapterOutput {
	var out chapterOutput
	if point != nil {
		out.raw = point.raw
	} else {
		out.tail = AppendNumber(out.tail, 1, 2)
	}
	if point == nil || point.from != from || point.to != to {
		out.omit = append(out.omit, 2, 3)
		if from != 0 {
			out.tail = AppendNumber(out.tail, 2, from)
		}
		out.tail = AppendNumber(out.tail, 3, to)
	}
	if replaceTitle && (point == nil || string(point.content) != title) {
		out.omit = append(out.omit, 4)
		out.tail = AppendString(out.tail, 4, title)
	}
	_, out.size = chapterKeep(nil, out.raw, out.omit...)
	out.size += len(out.tail)
	return out
}

// chapterKeep handles only already-validated messages; nil out measures without copying.
func chapterKeep(out, raw []byte, omit ...protowire.Number) ([]byte, int) {
	kept := 0
	for len(raw) > 0 {
		number, kind, tagSize := protowire.ConsumeTag(raw)
		size := tagSize + protowire.ConsumeFieldValue(number, kind, raw[tagSize:])
		if !slices.Contains(omit, number) {
			kept += size
			if out != nil {
				out = append(out, raw[:size]...)
			}
		}
		raw = raw[size:]
	}
	return out, kept
}
