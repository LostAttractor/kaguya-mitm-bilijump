// SPDX-License-Identifier: AGPL-3.0-only

package timeline

import (
	"testing"
)

func TestModelIntervalsAreValidatedAndMerged(t *testing.T) {
	for _, content := range []string{
		`{}`, `{"ads":null}`, `{"ads":[{}]}`, `{"ads":[{"start_time":-1,"end_time":20}]}`,
		`{"ads":[{"start_time":20,"end_time":10}]}`, `{"ads":[{"start_time":10,"end_time":101}]}`,
		`{"ads":[{"start_time":"NaN","end_time":20}]}`, `{"ads":[{"start_time":10,"end_time":"Inf"}]}`,
		`{"ads":[]} trailing text`,
	} {
		if _, err := Parse(content, 100); err == nil {
			t.Errorf("accepted invalid result %s", content)
		}
	}
	ads, err := Parse("```json\n"+`{"ads":[{"start_time":"15","end_time":"25"},{"start_time":10,"end_time":20}]}`+"\n```", 100)
	if err != nil || len(ads) != 1 || ads[0] != (Segment{10, 25}) {
		t.Fatalf("interval normalization failed: %v %v", ads, err)
	}
	ads, err = Parse(`{"ads":[]}`, 100)
	if err != nil || ads == nil || len(ads) != 0 {
		t.Fatal("explicit no-ad result was not retained")
	}
}
