// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

// Package timeline validates video intervals and computes millisecond skip cues.
package timeline

import (
	"cmp"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	MaxSegments     = 128
	MaxVideoSeconds = 24 * 60 * 60
	// MaxSummaryRunes bounds each product name or description.
	MaxSummaryRunes = 160
	// summarySeparator 连接合并区间的不同摘要片段。
	summarySeparator = "；"
)

// Segment is an advertisement interval in seconds on the original video timeline.
type Segment struct {
	Start       float64 `json:"start_time"`
	End         float64 `json:"end_time"`
	ProductName string  `json:"product_name,omitempty"`
	Summary     string  `json:"ad_content,omitempty"`
}

// Description combines optional product and summary text for display.
func (s Segment) Description() string {
	if s.ProductName == "" {
		return s.Summary
	}
	if s.Summary == "" {
		return s.ProductName
	}
	return s.ProductName + " — " + s.Summary
}

// Both model responses and persisted results require explicit timestamps.
// json.Number accepts numeric seconds and quoted numbers without turning a
// missing or null field into a valid zero-second start.
// Missing or malformed optional descriptions do not invalidate good intervals.
func (s *Segment) UnmarshalJSON(data []byte) error {
	var value struct {
		Start       json.Number     `json:"start_time"`
		End         json.Number     `json:"end_time"`
		ProductName json.RawMessage `json:"product_name"`
		Summary     json.RawMessage `json:"ad_content"`
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	start, startErr := value.Start.Float64()
	end, endErr := value.End.Float64()
	if startErr != nil || endErr != nil {
		return errors.New("advertisement timestamps must be numeric seconds")
	}
	var productName, summary string
	_ = json.Unmarshal(value.ProductName, &productName)
	_ = json.Unmarshal(value.Summary, &summary)
	*s = Segment{Start: start, End: end, ProductName: joinSummary(productName), Summary: joinSummary(summary)}
	return nil
}

// joinSummary 规整并合并摘要: 空白折叠、去除控制字符, 按中文分号拆成片段后按首次出现去重。
// 总长超过上限时丢弃后续片段, 超长的单个片段截断, 所以对已合并的摘要重复调用结果不变。
func joinSummary(texts ...string) string {
	var parts []string
	for _, text := range texts {
		text = strings.Map(func(r rune) rune {
			switch {
			case unicode.IsSpace(r):
				return ' '
			case unicode.IsControl(r):
				return -1
			}
			return r
		}, text)
		for part := range strings.SplitSeq(text, summarySeparator) {
			part = strings.Join(strings.Fields(part), " ")
			if runes := []rune(part); len(runes) > MaxSummaryRunes {
				part = strings.TrimSpace(string(runes[:MaxSummaryRunes]))
			}
			if part == "" || slices.Contains(parts, part) {
				continue
			}
			if utf8.RuneCountInString(strings.Join(append(parts, part), summarySeparator)) > MaxSummaryRunes {
				return strings.Join(parts, summarySeparator)
			}
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, summarySeparator)
}

// Validate checks intervals without modifying the slice. Unknown durations use
// the supported maximum; known durations reject rather than truncate intervals.
func Validate(ads []Segment, duration float64) error {
	if ads == nil || len(ads) > MaxSegments {
		return errors.New("expected a bounded ads array")
	}
	if !ValidDuration(duration) {
		duration = MaxVideoSeconds
	}
	for _, ad := range ads {
		if !(ad.Start >= 0 && ad.End > ad.Start && ad.End <= duration) {
			return errors.New("invalid advertisement interval")
		}
	}
	return nil
}

// Normalize validates and merges the caller-owned slice in place.
// 排序键覆盖全部字段, 输入排列不同也得到相同的区间与摘要顺序。
func Normalize(ads []Segment, duration float64) ([]Segment, error) {
	if err := Validate(ads, duration); err != nil {
		return nil, err
	}
	for i := range ads {
		ads[i].ProductName = joinSummary(ads[i].ProductName)
		ads[i].Summary = joinSummary(ads[i].Summary)
	}
	slices.SortFunc(ads, func(a, b Segment) int {
		return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(a.End, b.End), strings.Compare(a.Summary, b.Summary), strings.Compare(a.ProductName, b.ProductName))
	})
	merged := ads[:0]
	for _, ad := range ads {
		if n := len(merged); n > 0 && ad.Start <= merged[n-1].End {
			merged[n-1].End = max(merged[n-1].End, ad.End)
			merged[n-1].ProductName = joinSummary(merged[n-1].ProductName, ad.ProductName)
			merged[n-1].Summary = joinSummary(merged[n-1].Summary, ad.Summary)
		} else {
			merged = append(merged, ad)
		}
	}
	return merged, nil
}

// ValidDuration accepts finite, positive durations within the supported video length.
func ValidDuration(n float64) bool {
	return n > 0 && n <= MaxVideoSeconds
}
