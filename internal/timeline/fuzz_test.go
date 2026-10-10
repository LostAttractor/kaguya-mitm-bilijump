// SPDX-License-Identifier: AGPL-3.0-only

package timeline

import (
	"testing"
)

func FuzzAdvertisementTimeline(f *testing.F) {
	for _, content := range []string{
		`{"ads":[]}`, `{"ads":[{"start_time":0,"end_time":1}]}`,
		`{"ads":[{"start_time":"10","end_time":"20"},{"start_time":15,"end_time":30}]}`,
		`{"ads":[{"start_time":null,"end_time":20}]}`,
	} {
		f.Add(content)
	}
	f.Fuzz(func(t *testing.T, content string) {
		if len(content) > 4<<20 {
			t.Skip()
		}
		ads, err := Parse(content, MaxVideoSeconds)
		if err != nil {
			return
		}
		if ads == nil || len(ads) > MaxSegments {
			t.Fatal("successful result must contain a bounded ads array")
		}
		previous := -1.0
		for _, ad := range ads {
			if !(ad.Start >= 0 && ad.Start > previous && ad.End > ad.Start && ad.End <= MaxVideoSeconds) {
				t.Fatalf("result is not a sorted, merged video timeline: %+v", ads)
			}
			previous = ad.End
		}
	})
}
