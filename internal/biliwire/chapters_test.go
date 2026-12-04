// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package biliwire

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"google.golang.org/protobuf/encoding/protowire"
)

func chapterTestPoint(from, to uint64, title string) []byte {
	raw := AppendNumber(nil, 1, 2)
	if from != 0 {
		raw = AppendNumber(raw, 2, from)
	}
	raw = AppendNumber(raw, 3, to)
	raw = AppendString(raw, 4, title)
	raw = AppendString(raw, 5, "https://example.test/cover")
	// Unknown field 99 has deliberately noncanonical tag and value encodings.
	return append(raw, 0x98, 0x86, 0x00, 0x81, 0x00)
}

func chapterTestBytes(raw []byte, field protowire.Number, value []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(raw, field, protowire.BytesType), value)
}

func chapterTestWrap(unite bool, body []byte) []byte {
	if !unite {
		return body
	}
	guide := chapterTestBytes(AppendString(nil, 1, "danmaku metadata"), 2, body)
	guide = AppendNumber(guide, 8, 17)
	raw := chapterTestBytes(AppendString(nil, 2, "official Chronos"), 1, guide)
	return AppendString(raw, 7, "signature")
}

func chapterTestPayload(unite bool, points ...[]byte) []byte {
	pointField, permanentField := protowire.Number(4), protowire.Number(6)
	if unite {
		pointField, permanentField = 1, 3
	}
	body := AppendString(nil, 2, "unmodified metadata")
	for _, point := range points {
		body = chapterTestBytes(body, pointField, point)
	}
	body = AppendNumber(body, permanentField, 0)
	body = AppendString(body, 7, "signature")
	body = append(body, 0x98, 0x86, 0x00, 0x81, 0x00)
	body = protowire.AppendTag(body, 80, protowire.StartGroupType)
	body = AppendNumber(body, 1, 9)
	body = protowire.AppendTag(body, 80, protowire.EndGroupType)
	return chapterTestWrap(unite, body)
}

func chapterTestBody(t testing.TB, payload []byte, unite bool) []byte {
	t.Helper()
	if unite {
		var ok bool
		payload, ok = Bytes(payload, 1)
		if !ok {
			t.Fatal("missing VideoGuide")
		}
		payload, ok = Bytes(payload, 2)
		if !ok {
			t.Fatal("missing VideoViewPoint")
		}
	}
	return payload
}

func chapterTestPoints(t testing.TB, payload []byte, unite bool) [][]byte {
	t.Helper()
	body := chapterTestBody(t, payload, unite)
	field, flag := protowire.Number(4), protowire.Number(6)
	if unite {
		field, flag = 1, 3
	}
	if permanent, ok := Number(body, flag); !ok || permanent != 1 {
		t.Fatalf("permanence = %d, valid = %v", permanent, ok)
	}
	var points [][]byte
	if !Fields(body, func(number protowire.Number, kind protowire.Type, value []byte) {
		if number == field {
			if kind != protowire.BytesType {
				t.Fatal("wrong point wire type")
			}
			point, _ := protowire.ConsumeBytes(value)
			points = append(points, point)
		}
	}) {
		t.Fatal("malformed output")
	}
	return points
}

func chapterTestRetained(t testing.TB, raw []byte, omit ...protowire.Number) []byte {
	t.Helper()
	var out []byte
	for len(raw) > 0 {
		number, _, n := protowire.ConsumeField(raw)
		if n < 0 {
			t.Fatal("malformed fixture")
		}
		if !slices.Contains(omit, number) {
			out = append(out, raw[:n]...)
		}
		raw = raw[n:]
	}
	return out
}

func chapterTestPartition(t testing.TB, payload []byte, unite bool, bounds []uint64, titles []string) [][]byte {
	t.Helper()
	points := chapterTestPoints(t, payload, unite)
	if len(points) != len(titles) || len(bounds) != len(points)+1 {
		t.Fatalf("points = %d, want %d", len(points), len(titles))
	}
	for i, point := range points {
		kind, kindOK := Number(point, 1)
		from, _, fromOK := OptionalNumber(point, 2)
		to, toOK := Number(point, 3)
		title, titleOK := Bytes(point, 4)
		if !kindOK || !fromOK || !toOK || !titleOK || kind != 2 || from != bounds[i] || to != bounds[i+1] || string(title) != titles[i] {
			t.Fatalf("point %d = (%d, %d, %d, %q), want (2, %d, %d, %q)", i, kind, from, to, title, bounds[i], bounds[i+1], titles[i])
		}
	}
	return points
}

func TestAdvertisementChaptersNativePreservation(t *testing.T) {
	for _, unite := range []bool{false, true} {
		t.Run(fmt.Sprintf("unite=%v", unite), func(t *testing.T) {
			native := [][]byte{
				chapterTestPoint(2, 10, "开篇"), chapterTestPoint(10, 16, "中段"),
				chapterTestPoint(20, 24, "继续"), chapterTestPoint(26, 30, "结尾"),
			}
			payload := chapterTestPayload(unite, native...)
			backing := append(bytes.Clone(payload), bytes.Repeat([]byte{0xa5}, 32)...)
			before := bytes.Clone(backing)
			payload = backing[:len(payload)]
			ads := []timeline.Segment{{Start: 8.2, End: 22.2, ProductName: "品牌", Summary: "演示"}}
			originalAds := slices.Clone(ads)
			out, ok := AdvertisementChapters(payload, unite, ads, 30.8)
			if !ok {
				t.Fatal("valid native chapters rejected")
			}
			adTitle := "疑似广告：品牌 — 演示"
			points := chapterTestPartition(t, out, unite,
				[]uint64{0, 2, 8, 10, 16, 20, 23, 24, 26, 30},
				[]string{"视频片段", "开篇", adTitle, adTitle, adTitle, adTitle, "继续", "视频片段", "结尾"})
			for outputIndex, nativeIndex := range map[int]int{1: 0, 2: 0, 3: 1, 5: 2, 6: 2, 8: 3} {
				if !bytes.Equal(chapterTestRetained(t, points[outputIndex], 2, 3, 4), chapterTestRetained(t, native[nativeIndex], 2, 3, 4)) {
					t.Fatalf("point %d lost native cover or unknown fields", outputIndex)
				}
			}
			if !bytes.Equal(points[8], native[3]) {
				t.Fatal("untouched native chapter changed")
			}
			oldBody, newBody := chapterTestBody(t, payload, unite), chapterTestBody(t, out, unite)
			pointField, flag := protowire.Number(4), protowire.Number(6)
			if unite {
				pointField, flag = 1, 3
				if !bytes.Equal(chapterTestRetained(t, payload, 1), chapterTestRetained(t, out, 1)) {
					t.Fatal("Chronos, signature or unrelated reply fields changed")
				}
				oldGuide, _ := Bytes(payload, 1)
				newGuide, _ := Bytes(out, 1)
				if !bytes.Equal(chapterTestRetained(t, oldGuide, 2), chapterTestRetained(t, newGuide, 2)) {
					t.Fatal("VideoGuide danmaku metadata changed")
				}
			}
			if !bytes.Equal(chapterTestRetained(t, oldBody, pointField, flag), chapterTestRetained(t, newBody, pointField, flag)) {
				t.Fatal("unrelated raw fields changed")
			}
			if !bytes.Equal(before, backing) || !slices.Equal(originalAds, ads) {
				t.Fatal("caller-owned input changed")
			}
			again, ok := AdvertisementChapters(out, unite, ads, 30.8)
			if !ok || !bytes.Equal(out, again) {
				t.Fatal("repeated overlay is not byte-identical")
			}
		})
	}
}

func TestAdvertisementChaptersMissingWrappers(t *testing.T) {
	for _, unite := range []bool{false, true} {
		fixtures := [][]byte{nil, {}, AppendString(nil, 2, "Chronos")}
		if unite {
			fixtures = append(fixtures, chapterTestBytes(nil, 1, nil), chapterTestBytes(nil, 1, AppendString(nil, 1, "danmaku")))
		}
		for i, payload := range fixtures {
			t.Run(fmt.Sprintf("unite=%v/fixture=%d", unite, i), func(t *testing.T) {
				out, ok := AdvertisementChapters(payload, unite, []timeline.Segment{{Start: 2, End: 4}}, 10)
				if !ok {
					t.Fatal("valid empty message or absent optional wrapper rejected")
				}
				chapterTestPartition(t, out, unite, []uint64{0, 2, 4, 10}, []string{"视频片段", "疑似广告", "视频片段"})
				if !bytes.Equal(chapterTestRetained(t, payload, 1, 4, 6), chapterTestRetained(t, out, 1, 4, 6)) {
					t.Fatal("unrelated fields changed while inserting chapters")
				}
			})
		}
	}
}

func TestAdvertisementChaptersRoundingAndLabels(t *testing.T) {
	longTitle := "疑似广告：" + strings.Repeat("品", timeline.MaxSummaryRunes-6) + "…"
	tests := []struct {
		name     string
		ads      []timeline.Segment
		duration float64
		bounds   []uint64
		titles   []string
	}{
		{"entire video", []timeline.Segment{{Start: 0, End: 10.8}}, 10.8, []uint64{0, 10}, []string{"疑似广告"}},
		{"fractional", []timeline.Segment{{Start: 0.2, End: 0.3}}, 10.8, []uint64{0, 1, 10}, []string{"疑似广告", "视频片段"}},
		{"terminal", []timeline.Segment{{Start: 9.6, End: 10.8}}, 10.8, []uint64{0, 9, 10}, []string{"视频片段", "疑似广告"}},
		{"discard collapsed", []timeline.Segment{{Start: 10.1, End: 10.5}, {Start: 2.2, End: 3.1}}, 10.8, []uint64{0, 2, 4, 10}, []string{"视频片段", "疑似广告", "视频片段"}},
		{"round then merge", []timeline.Segment{{Start: 2.1, End: 2.2, Summary: "乙"}, {Start: 1.2, End: 1.3, Summary: "甲"}}, 10, []uint64{0, 1, 3, 10}, []string{"视频片段", "疑似广告：甲；乙", "视频片段"}},
		{"overlap", []timeline.Segment{{Start: 2, End: 4, Summary: "甲"}, {Start: 1, End: 3, Summary: "甲"}}, 10, []uint64{0, 1, 4, 10}, []string{"视频片段", "疑似广告：甲", "视频片段"}},
		{"blank metadata", []timeline.Segment{{Start: 1, End: 2, ProductName: " \t", Summary: "\x00\n"}}, 10, []uint64{0, 1, 2, 10}, []string{"视频片段", "疑似广告", "视频片段"}},
		{"bounded description", []timeline.Segment{{Start: 1, End: 2, ProductName: strings.Repeat("品", 160), Summary: strings.Repeat("广", 160)}}, 10, []uint64{0, 1, 2, 10}, []string{"视频片段", longTitle, "视频片段"}},
	}
	for _, tc := range tests {
		for _, unite := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/unite=%v", tc.name, unite), func(t *testing.T) {
				adsBefore := slices.Clone(tc.ads)
				out, ok := AdvertisementChapters(chapterTestPayload(unite), unite, tc.ads, tc.duration)
				if !ok {
					t.Fatal("valid ad rejected")
				}
				points := chapterTestPartition(t, out, unite, tc.bounds, tc.titles)
				for _, point := range points {
					title, _ := Bytes(point, 4)
					if utf8.RuneCount(title) > timeline.MaxSummaryRunes {
						t.Fatal("chapter label exceeded rune bound")
					}
				}
				if !slices.Equal(tc.ads, adsBefore) {
					t.Fatal("ads mutated by normalization")
				}
				again, ok := AdvertisementChapters(out, unite, tc.ads, tc.duration)
				if !ok || !bytes.Equal(out, again) {
					t.Fatal("repeated output differs")
				}
			})
		}
	}
}

func TestAdvertisementChaptersInvalidAdsAndDuration(t *testing.T) {
	validAd := []timeline.Segment{{Start: 1, End: 2}}
	tests := []struct {
		name     string
		ads      []timeline.Segment
		duration float64
	}{
		{"nil ads", nil, 10}, {"empty ads", []timeline.Segment{}, 10},
		{"zero duration", validAd, 0}, {"negative duration", validAd, -1},
		{"nan duration", validAd, math.NaN()}, {"infinite duration", validAd, math.Inf(1)},
		{"long duration", validAd, timeline.MaxVideoSeconds + 1},
		{"subsecond duration", []timeline.Segment{{Start: 0, End: 0.5}}, 0.5},
		{"collapsed interval", []timeline.Segment{{Start: 10.1, End: 10.5}}, 10.8},
		{"negative start", []timeline.Segment{{Start: -1, End: 2}}, 10},
		{"zero length", []timeline.Segment{{Start: 1, End: 1}}, 10},
		{"reversed", []timeline.Segment{{Start: 2, End: 1}}, 10},
		{"out of duration", []timeline.Segment{{Start: 1, End: 10.1}}, 10},
		{"nan start", []timeline.Segment{{Start: math.NaN(), End: 2}}, 10},
		{"nan end", []timeline.Segment{{Start: 1, End: math.NaN()}}, 10},
		{"infinite end", []timeline.Segment{{Start: 1, End: math.Inf(1)}}, 10},
	}
	for _, tc := range tests {
		for _, unite := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/unite=%v", tc.name, unite), func(t *testing.T) {
				payload := chapterTestPayload(unite)
				before := bytes.Clone(payload)
				out, ok := AdvertisementChapters(payload, unite, tc.ads, tc.duration)
				if ok || !bytes.Equal(out, before) || !bytes.Equal(payload, before) {
					t.Fatal("invalid input was not preserved")
				}
			})
		}
	}
}

func TestAdvertisementChaptersInvalidWire(t *testing.T) {
	point := chapterTestPoint(0, 5, "native")
	for _, unite := range []bool{false, true} {
		pointField, flag := protowire.Number(4), protowire.Number(6)
		if unite {
			pointField, flag = 1, 3
		}
		tests := map[string][]byte{
			"malformed reply":       {0x80},
			"oversized reply":       bytes.Repeat([]byte{0}, MaxBody+1),
			"wrong point wire type": chapterTestWrap(unite, AppendNumber(nil, pointField, 1)),
			"wrong permanence type": chapterTestWrap(unite, AppendString(nil, flag, "true")),
			"duplicate permanence":  chapterTestWrap(unite, AppendNumber(AppendNumber(nil, flag, 0), flag, 0)),
			"invalid permanence":    chapterTestWrap(unite, AppendNumber(nil, flag, 2)),
			"overlap":               chapterTestPayload(unite, point, chapterTestPoint(4, 8, "overlap")),
			"unordered":             chapterTestPayload(unite, chapterTestPoint(7, 9, "later"), point),
		}
		badPoints := map[string][]byte{
			"malformed point": {0x80}, "empty point": nil,
			"unsupported type":   AppendNumber(chapterTestRetained(t, point, 1), 1, 1),
			"missing type":       chapterTestRetained(t, point, 1),
			"missing end":        chapterTestRetained(t, point, 3),
			"empty interval":     chapterTestPoint(5, 5, "empty"),
			"reversed interval":  chapterTestPoint(5, 4, "reversed"),
			"negative from":      chapterTestPoint(math.MaxUint64, 5, "negative"),
			"outside duration":   chapterTestPoint(0, 11, "outside"),
			"invalid UTF8 title": AppendString(chapterTestRetained(t, point, 4), 4, "\xff"),
			"invalid UTF8 cover": AppendString(chapterTestRetained(t, point, 5), 5, "\xff"),
		}
		for _, field := range []protowire.Number{1, 2, 3, 4, 5} {
			base := point
			if field == 2 {
				base = AppendNumber(bytes.Clone(point), 2, 0)
			}
			if field <= 3 {
				badPoints[fmt.Sprintf("duplicate field %d", field)] = AppendNumber(bytes.Clone(base), field, 0)
				badPoints[fmt.Sprintf("wrong field %d type", field)] = AppendString(chapterTestRetained(t, base, field), field, "0")
			} else {
				badPoints[fmt.Sprintf("duplicate field %d", field)] = AppendString(bytes.Clone(base), field, "")
				badPoints[fmt.Sprintf("wrong field %d type", field)] = AppendNumber(chapterTestRetained(t, base, field), field, 0)
			}
		}
		for name, bad := range badPoints {
			tests[name] = chapterTestPayload(unite, bad)
		}
		if unite {
			tests["wrong guide type"] = AppendNumber(nil, 1, 0)
			tests["duplicate guide"] = chapterTestBytes(chapterTestBytes(nil, 1, nil), 1, nil)
			tests["malformed guide"] = chapterTestBytes(nil, 1, []byte{0x80})
			tests["wrong view point type"] = chapterTestBytes(nil, 1, AppendNumber(nil, 2, 0))
			tests["duplicate view point"] = chapterTestBytes(nil, 1, chapterTestBytes(chapterTestBytes(nil, 2, nil), 2, nil))
			tests["malformed view point"] = chapterTestWrap(true, []byte{0x80})
		}
		for name, payload := range tests {
			t.Run(fmt.Sprintf("%s/unite=%v", name, unite), func(t *testing.T) {
				before := bytes.Clone(payload)
				out, ok := AdvertisementChapters(payload, unite, []timeline.Segment{{Start: 2, End: 3}}, 10)
				if ok || !bytes.Equal(out, before) || !bytes.Equal(payload, before) {
					t.Fatal("invalid wire input changed")
				}
			})
		}
	}
}

func TestAdvertisementChaptersPointLimits(t *testing.T) {
	for _, unite := range []bool{false, true} {
		t.Run(fmt.Sprintf("unite=%v", unite), func(t *testing.T) {
			var native [][]byte
			var ads []timeline.Segment
			for i := range timeline.MaxSegments + 1 {
				native = append(native, chapterTestPoint(uint64(2*i), uint64(2*i+2), "native"))
				ads = append(ads, timeline.Segment{Start: float64(i), End: float64(i + 1)})
			}
			tests := []struct {
				name   string
				points [][]byte
				ads    []timeline.Segment
				valid  bool
			}{
				{"native limit", native[:timeline.MaxSegments], []timeline.Segment{{Start: 0, End: 256}}, true},
				{"native overflow", native, []timeline.Segment{{Start: 0, End: 1}}, false},
				{"output overflow", native[:timeline.MaxSegments], []timeline.Segment{{Start: 0, End: 1}}, false},
				{"ad limit", nil, ads[:timeline.MaxSegments], true},
				{"ad overflow before normalization", nil, ads, false},
			}
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					duration := float64(256)
					if len(tc.points) > timeline.MaxSegments {
						duration = 258
					}
					payload := chapterTestPayload(unite, tc.points...)
					out, ok := AdvertisementChapters(payload, unite, tc.ads, duration)
					if ok != tc.valid || !ok && !bytes.Equal(out, payload) {
						t.Fatalf("valid = %v, want %v", ok, tc.valid)
					}
					if ok && len(chapterTestPoints(t, out, unite)) > timeline.MaxSegments {
						t.Fatal("too many output chapters")
					}
				})
			}
		})
	}
}

func TestAdvertisementChaptersByteLimits(t *testing.T) {
	for _, unite := range []bool{false, true} {
		t.Run(fmt.Sprintf("unite=%v", unite), func(t *testing.T) {
			ads := []timeline.Segment{{Start: 2, End: 3}}
			base := chapterTestPayload(unite)
			small, ok := AdvertisementChapters(base, unite, ads, 10)
			if !ok {
				t.Fatal("small fixture rejected")
			}
			padding := MaxBody - len(small) - protowire.SizeTag(100) - protowire.SizeVarint(MaxBody)
			for _, extra := range []int{0, 1} {
				payload := chapterTestBytes(bytes.Clone(base), 100, bytes.Repeat([]byte{'x'}, padding+extra))
				out, ok := AdvertisementChapters(payload, unite, ads, 10)
				if extra == 0 {
					if !ok || len(out) != MaxBody {
						t.Fatalf("exact byte limit: valid=%v bytes=%d", ok, len(out))
					}
				} else if ok || !bytes.Equal(out, payload) {
					t.Fatal("constructed output exceeded byte limit")
				}
			}
			// One 3 MiB metadata field would become 9 MiB if all three spans were copied.
			large := chapterTestBytes(chapterTestPoint(0, 10, "native"), 100, bytes.Repeat([]byte{'x'}, 3<<20))
			payload := chapterTestPayload(unite, large)
			out, ok := AdvertisementChapters(payload, unite, ads, 10)
			if ok || !bytes.Equal(out, payload) {
				t.Fatal("duplicated native metadata exceeded byte limit")
			}
		})
	}
}

func FuzzAdvertisementChapters(f *testing.F) {
	for _, unite := range []bool{false, true} {
		f.Add(chapterTestPayload(unite, chapterTestPoint(0, 10, "native")), unite)
		f.Add([]byte{}, unite)
		f.Add([]byte{0x80}, unite)
	}
	f.Fuzz(func(t *testing.T, payload []byte, unite bool) {
		before := bytes.Clone(payload)
		ads := []timeline.Segment{{Start: 2.2, End: 3.8, Summary: "产品"}}
		out, ok := AdvertisementChapters(payload, unite, ads, 10)
		if !bytes.Equal(payload, before) {
			t.Fatal("input mutated")
		}
		if !ok {
			if !bytes.Equal(out, payload) {
				t.Fatal("invalid input not preserved")
			}
			return
		}
		if len(out) > MaxBody {
			t.Fatal("output exceeds body limit")
		}
		points := chapterTestPoints(t, out, unite)
		if len(points) == 0 || len(points) > timeline.MaxSegments {
			t.Fatal("invalid output point count")
		}
		var previous uint64
		for _, point := range points {
			from, _, valid := OptionalNumber(point, 2)
			to, found := Number(point, 3)
			if !valid || !found || from != previous || to <= from || to > 10 {
				t.Fatal("output does not partition the video")
			}
			previous = to
		}
		if previous != 10 {
			t.Fatal("missing video endpoint")
		}
		again, ok := AdvertisementChapters(out, unite, ads, 10)
		if !ok || !bytes.Equal(out, again) {
			t.Fatal("repeat is not idempotent")
		}
	})
}
