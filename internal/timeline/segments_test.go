// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package timeline

import (
	"encoding/json"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestAdDescriptionsDecodeIsOptionalAndCleaned(t *testing.T) {
	long := strings.Repeat("广", MaxSummaryRunes+40)
	for _, field := range []string{"product_name", "ad_content"} {
		for _, test := range []struct{ value, want string }{
			{``, ""}, {`null`, ""}, {`7`, ""}, {`{"a":1}`, ""}, {`["x"]`, ""},
			{`"  某品牌\n\t口播\u0000\u0007 推广  "`, "某品牌 口播 推广"},
			{`"A；B；A； C ；"`, "A；B；C"},
			{`"` + long + `"`, strings.Repeat("广", MaxSummaryRunes)},
		} {
			content := `{"start_time":1,"end_time":"2"`
			if test.value != "" {
				content += `,"` + field + `":` + test.value
			}
			content += `}`
			want := Segment{Start: 1, End: 2}
			if field == "product_name" {
				want.ProductName = test.want
			} else {
				want.Summary = test.want
			}
			var ad Segment
			if err := json.Unmarshal([]byte(content), &ad); err != nil || ad != want {
				t.Errorf("%s decoded as %+v, %v; want %+v", content, ad, err, want)
			}
		}
	}
	for _, content := range []string{
		`{"end_time":2,"ad_content":"x"}`, `{"start_time":null,"end_time":2,"ad_content":"x"}`,
		`{"start_time":1,"ad_content":"x"}`, `{"start_time":1,"end_time":null,"ad_content":"x"}`,
	} {
		if json.Unmarshal([]byte(content), new(Segment)) == nil {
			t.Errorf("accepted missing timestamp in %s", content)
		}
	}
	for _, ad := range []Segment{
		{Start: 1, End: 2}, {Start: 1, End: 2, ProductName: "耳机"},
		{Start: 1, End: 2, Summary: "口播"}, {Start: 1, End: 2, ProductName: "耳机", Summary: "口播"},
	} {
		data, _ := json.Marshal(ad)
		var decoded Segment
		if json.Unmarshal(data, &decoded) != nil || decoded != ad ||
			strings.Contains(string(data), "product_name") != (ad.ProductName != "") || strings.Contains(string(data), "ad_content") != (ad.Summary != "") {
			t.Errorf("round trip changed %+v via %s: %+v", ad, data, decoded)
		}
	}
}

func TestNormalizeMergesSummariesWithoutLoss(t *testing.T) {
	ads, err := Normalize([]Segment{
		{Start: 30, End: 40, ProductName: "乙", Summary: "相邻"}, {Start: 10, End: 20, ProductName: "甲", Summary: "重复"},
		{Start: 15, End: 30, ProductName: " 甲 ", Summary: " 重复 "}, {Start: 12, End: 18},
		{Start: 50, End: 60, ProductName: "丙", Summary: "独立"}, {Start: 70, End: 80, ProductName: "丁"},
	}, 100)
	want := []Segment{{Start: 10, End: 40, ProductName: "甲；乙", Summary: "重复；相邻"}, {Start: 50, End: 60, ProductName: "丙", Summary: "独立"}, {Start: 70, End: 80, ProductName: "丁"}}
	if err != nil || !slices.Equal(ads, want) {
		t.Fatalf("merged descriptions = %+v, %v; want %+v", ads, err, want)
	}

	// Keep complete fragments when the merged description reaches its limit.
	var many []Segment
	for i := range 30 {
		text := strings.Repeat(string(rune('a'+i%26)), 10)
		many = append(many, Segment{Start: float64(i), End: float64(i + 1), ProductName: text, Summary: text})
	}
	ads, err = Normalize(many, 100)
	if err != nil || len(ads) != 1 || ads[0].ProductName != ads[0].Summary || utf8.RuneCountInString(ads[0].Summary) > MaxSummaryRunes ||
		!strings.HasPrefix(ads[0].Summary, "aaaaaaaaaa；bbbbbbbbbb；") || strings.HasSuffix(ads[0].Summary, "；") {
		t.Fatalf("capped descriptions = %+v, %v", ads, err)
	}
}

func TestNormalizeSummaryIsIndependentOfInputOrderAndStableOnRepeat(t *testing.T) {
	input := []Segment{
		{Start: 10, End: 20, ProductName: "乙品牌", Summary: "乙"}, {Start: 10, End: 20, ProductName: "B", Summary: "甲"},
		{Start: 10, End: 20, ProductName: "A", Summary: "甲"}, {Start: 10, End: 25, ProductName: "B", Summary: "甲"},
		{Start: 18, End: 30, ProductName: "C；A", Summary: "丙；乙"}, {Start: 40, End: 50, ProductName: "D", Summary: "丁"},
	}
	expected, err := Normalize(slices.Clone(input), 100)
	if err != nil || len(expected) != 2 || expected[0].Summary != "乙；甲；丙" || expected[0].ProductName != "乙品牌；A；B；C" {
		t.Fatalf("unexpected merged descriptions: %+v, %v", expected, err)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 100 {
		shuffled := slices.Clone(input)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		if got, err := Normalize(shuffled, 100); err != nil || !slices.Equal(got, expected) {
			t.Fatalf("input order changed result: %+v, %v; want %+v", got, err, expected)
		}
	}
	// Repeated merging must not grow the product names or descriptions.
	ads := expected
	for range 8 {
		ads, err = Normalize(append(slices.Clone(ads), ads...), 100)
		if err != nil || !slices.Equal(ads, expected) {
			t.Fatalf("repeated normalization changed result: %+v, %v", ads, err)
		}
	}
}
