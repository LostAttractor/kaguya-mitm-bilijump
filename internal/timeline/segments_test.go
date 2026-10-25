// SPDX-License-Identifier: AGPL-3.0-only

package timeline

import (
	"encoding/json"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSummaryDecodeIsOptionalAndCleaned(t *testing.T) {
	long := strings.Repeat("广", MaxSummaryRunes+40)
	for _, test := range []struct{ field, want string }{
		{``, ""}, {`,"ad_content":null`, ""}, {`,"ad_content":7`, ""}, {`,"ad_content":{"a":1}`, ""},
		{`,"ad_content":["x"]`, ""}, {`,"ad_content":"  某品牌\n\t口播\u0000\u0007 推广  "`, "某品牌 口播 推广"},
		{`,"ad_content":"A；B；A； C ；"`, "A；B；C"},
		{`,"ad_content":"` + long + `"`, strings.Repeat("广", MaxSummaryRunes)},
	} {
		var ad Segment
		err := json.Unmarshal([]byte(`{"start_time":1,"end_time":"2"`+test.field+`}`), &ad)
		if err != nil || ad.Start != 1 || ad.End != 2 || ad.Summary != test.want {
			t.Errorf("%s decoded as %+v, %v; want summary %q", test.field, ad, err, test.want)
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
	for _, ad := range []Segment{{Start: 1, End: 2}, {Start: 1, End: 2, Summary: "口播"}} {
		data, _ := json.Marshal(ad)
		var decoded Segment
		if json.Unmarshal(data, &decoded) != nil || decoded != ad || strings.Contains(string(data), "ad_content") != (ad.Summary != "") {
			t.Errorf("round trip changed %+v via %s: %+v", ad, data, decoded)
		}
	}
}

func TestNormalizeMergesSummariesWithoutLoss(t *testing.T) {
	ads, err := Normalize([]Segment{
		{Start: 30, End: 40, Summary: "相邻"}, {Start: 10, End: 20, Summary: "重复"}, {Start: 15, End: 30, Summary: " 重复 "},
		{Start: 12, End: 18}, {Start: 50, End: 60, Summary: "独立"}, {Start: 70, End: 80},
	}, 100)
	want := []Segment{{Start: 10, End: 40, Summary: "重复；相邻"}, {Start: 50, End: 60, Summary: "独立"}, {Start: 70, End: 80}}
	if err != nil || !slices.Equal(ads, want) {
		t.Fatalf("merged summaries = %+v, %v; want %+v", ads, err, want)
	}

	// 上限按完整片段保留, 不会把单个片段截成半条。
	var many []Segment
	for i := range 30 {
		many = append(many, Segment{Start: float64(i), End: float64(i + 1), Summary: strings.Repeat(string(rune('a'+i%26)), 10)})
	}
	ads, err = Normalize(many, 100)
	if err != nil || len(ads) != 1 || utf8.RuneCountInString(ads[0].Summary) > MaxSummaryRunes ||
		!strings.HasPrefix(ads[0].Summary, "aaaaaaaaaa；bbbbbbbbbb；") || strings.HasSuffix(ads[0].Summary, "；") {
		t.Fatalf("capped summary = %+v, %v", ads, err)
	}
}

func TestNormalizeSummaryIsIndependentOfInputOrderAndStableOnRepeat(t *testing.T) {
	input := []Segment{
		{Start: 10, End: 20, Summary: "乙"}, {Start: 10, End: 20, Summary: "甲"}, {Start: 10, End: 25, Summary: "甲"},
		{Start: 18, End: 30, Summary: "丙；乙"}, {Start: 40, End: 50, Summary: "丁"},
	}
	expected, err := Normalize(slices.Clone(input), 100)
	if err != nil || len(expected) != 2 || expected[0].Summary != "乙；甲；丙" {
		t.Fatalf("expected summary 乙；甲；丙, got %+v, %v", expected, err)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 100 {
		shuffled := slices.Clone(input)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		if got, err := Normalize(shuffled, 100); err != nil || !slices.Equal(got, expected) {
			t.Fatalf("input order changed result: %+v, %v; want %+v", got, err, expected)
		}
	}
	// 已合并的结果自我叠加再合并, 摘要不会重复增长。
	ads := expected
	for range 8 {
		ads, err = Normalize(append(slices.Clone(ads), ads...), 100)
		if err != nil || !slices.Equal(ads, expected) {
			t.Fatalf("repeated normalization changed result: %+v, %v", ads, err)
		}
	}
}
