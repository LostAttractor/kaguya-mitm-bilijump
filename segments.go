// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"
)

type segment struct {
	Start float64 `json:"start_time"`
	End   float64 `json:"end_time"`
}

// Both model responses and persisted results require explicit timestamps.
// json.Number accepts numeric seconds and quoted numbers without turning a
// missing or null field into a valid zero-second start.
func (s *segment) UnmarshalJSON(data []byte) error {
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
	*s = segment{start, end}
	return nil
}

func parseSegments(content string, duration float64) ([]segment, error) {
	content = strings.TrimSpace(content)
	if strings.HasPrefix(content, "```json\n") && strings.HasSuffix(content, "```") {
		content = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(content, "```json\n"), "```"))
	}
	var result struct {
		Ads []segment `json:"ads"`
	}
	if json.Unmarshal([]byte(content), &result) != nil {
		return nil, errors.New("model did not return a valid ads array")
	}
	return normalizeSegments(result.Ads, duration)
}

// normalizeSegments validates and merges the caller-owned slice in place.
func normalizeSegments(ads []segment, duration float64) ([]segment, error) {
	if ads == nil || len(ads) > maxSegments {
		return nil, errors.New("expected a bounded ads array")
	}
	for _, ad := range ads {
		if math.IsNaN(ad.Start) || math.IsNaN(ad.End) || math.IsInf(ad.Start, 0) || math.IsInf(ad.End, 0) || ad.Start < 0 || ad.End <= ad.Start || ad.End > duration {
			return nil, errors.New("invalid advertisement interval")
		}
	}
	sort.Slice(ads, func(i, j int) bool { return ads[i].Start < ads[j].Start })
	merged := ads[:0]
	for _, ad := range ads {
		if n := len(merged); n > 0 && ad.Start <= merged[n-1].End {
			merged[n-1].End = math.Max(merged[n-1].End, ad.End)
		} else {
			merged = append(merged, ad)
		}
	}
	return merged, nil
}
