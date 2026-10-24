// SPDX-License-Identifier: AGPL-3.0-only

package timeline

import (
	"math"
	"slices"
	"testing"
)

func TestValidateUsesCurrentDurationWithoutChangingIntervals(t *testing.T) {
	ads := []Segment{{290, 600}, {10, 30}, {20, 40}}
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
	if err != nil || !slices.Equal(merged, []Segment{{10, 40}, {290, 600}}) {
		t.Fatalf("normalization lost merging: %v, %v", merged, err)
	}
}

func TestValidateRejectsMalformedIntervalsWithUnknownDuration(t *testing.T) {
	for _, ads := range [][]Segment{
		nil,
		make([]Segment, MaxSegments+1),
		{{-1, 10}},
		{{10, 10}},
		{{20, 10}},
		{{math.NaN(), 10}},
		{{0, math.NaN()}},
		{{0, math.Inf(1)}},
		{{0, MaxVideoSeconds + 1}},
	} {
		if err := Validate(ads, 0); err == nil {
			t.Errorf("accepted invalid result %v", ads)
		}
	}
	for _, ads := range [][]Segment{{}, {{0, MaxVideoSeconds}}} {
		if err := Validate(ads, 0); err != nil {
			t.Errorf("rejected valid result %v: %v", ads, err)
		}
	}
}
