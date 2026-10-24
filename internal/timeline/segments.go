// SPDX-License-Identifier: AGPL-3.0-only

// Package timeline validates video intervals and computes millisecond skip cues.
package timeline

import (
	"cmp"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

const (
	MaxSegments     = 128
	MaxVideoSeconds = 24 * 60 * 60
)

// Segment is an advertisement interval in seconds on the original video timeline.
type Segment struct {
	Start float64 `json:"start_time"`
	End   float64 `json:"end_time"`
}

// Both model responses and persisted results require explicit timestamps.
// json.Number accepts numeric seconds and quoted numbers without turning a
// missing or null field into a valid zero-second start.
func (s *Segment) UnmarshalJSON(data []byte) error {
	var value struct {
		Start json.Number `json:"start_time"`
		End   json.Number `json:"end_time"`
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	start, startErr := value.Start.Float64()
	end, endErr := value.End.Float64()
	if startErr != nil || endErr != nil {
		return errors.New("advertisement timestamps must be numeric seconds")
	}
	*s = Segment{start, end}
	return nil
}

// Parse decodes a model response and normalizes its intervals to the video duration.
func Parse(content string, duration float64) ([]Segment, error) {
	content = strings.TrimSpace(content)
	if after, ok := strings.CutPrefix(content, "```json\n"); ok && strings.HasSuffix(after, "```") {
		content = strings.TrimSpace(strings.TrimSuffix(after, "```"))
	}
	var result struct {
		Ads []Segment `json:"ads"`
	}
	if json.Unmarshal([]byte(content), &result) != nil {
		return nil, errors.New("model did not return a valid ads array")
	}
	return Normalize(result.Ads, duration)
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
func Normalize(ads []Segment, duration float64) ([]Segment, error) {
	if err := Validate(ads, duration); err != nil {
		return nil, err
	}
	slices.SortFunc(ads, func(a, b Segment) int { return cmp.Compare(a.Start, b.Start) })
	merged := ads[:0]
	for _, ad := range ads {
		if n := len(merged); n > 0 && ad.Start <= merged[n-1].End {
			merged[n-1].End = max(merged[n-1].End, ad.End)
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
