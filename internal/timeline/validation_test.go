// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package timeline

import (
	"math"
	"slices"
	"testing"
)

func TestValidateUsesCurrentDurationWithoutChangingIntervals(t *testing.T) {
	ads := []Segment{{Start: 290, End: 600}, {Start: 10, End: 30}, {Start: 20, End: 40}}
	original := slices.Clone(ads)
	for _, duration := range []float64{720, 0, math.NaN(), 300, 600} {
		err := Validate(ads, duration)
		if (err != nil) != (duration == 300) {
			t.Errorf("Validate(%v, %g) = %v", ads, duration, err)
		}
		if !slices.Equal(ads, original) {
			t.Fatal("read-only validation modified shared intervals")
		}
	}
	if _, err := Normalize(ads, 300); err == nil || !slices.Equal(ads, original) {
		t.Fatal("normalization must reject invalid intervals before mutating them")
	}
	merged, err := Normalize(ads, 720)
	if err != nil || !slices.Equal(merged, []Segment{{Start: 10, End: 40}, {Start: 290, End: 600}}) {
		t.Fatalf("normalization lost merging: %v, %v", merged, err)
	}
}

func TestValidateRejectsMalformedIntervalsWithUnknownDuration(t *testing.T) {
	for _, ads := range [][]Segment{
		nil,
		make([]Segment, MaxSegments+1),
		{{Start: -1, End: 10}},
		{{Start: 10, End: 10}},
		{{Start: 20, End: 10}},
		{{Start: math.NaN(), End: 10}},
		{{Start: 0, End: math.NaN()}},
		{{Start: 0, End: math.Inf(1)}},
		{{Start: 0, End: MaxVideoSeconds + 1}},
	} {
		if err := Validate(ads, 0); err == nil {
			t.Errorf("accepted invalid result %v", ads)
		}
	}
	for _, ads := range [][]Segment{{}, {{Start: 0, End: MaxVideoSeconds}}} {
		if err := Validate(ads, 0); err != nil {
			t.Errorf("rejected valid result %v: %v", ads, err)
		}
	}
}
