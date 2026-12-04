// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import "github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"

// Only globally valid intervals provide evidence that new metadata can help.
type durationRequirement struct {
	failedDuration  float64
	minimumDuration float64
}

func (r *durationRequirement) satisfied(duration float64) bool {
	return r != nil && timeline.ValidDuration(duration) && duration != r.failedDuration &&
		(shortVideo(duration) || duration >= r.minimumDuration)
}

func validateAdvertisementDuration(ads []timeline.Segment, duration float64) error {
	if timeline.Validate(ads, duration) == nil {
		return nil
	}
	if timeline.Validate(ads, timeline.MaxVideoSeconds) != nil {
		return &failure{kind: "invalid_response", message: "invalid advertisement intervals"}
	}
	var minimumDuration float64
	for _, ad := range ads {
		minimumDuration = max(minimumDuration, ad.End)
	}
	return &failure{
		kind:    "invalid_response",
		message: "advertisement intervals do not fit the current video duration",
		duration: &durationRequirement{
			failedDuration: duration, minimumDuration: minimumDuration,
		},
	}
}
