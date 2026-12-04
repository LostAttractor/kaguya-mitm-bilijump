// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
)

func TestCacheRequiresExplicitValidIntervals(t *testing.T) {
	for _, test := range []struct {
		name, ads string
		want      []timeline.Segment
	}{
		{name: "missing start", ads: `[{"end_time":20}]`},
		{name: "null start", ads: `[{"start_time":null,"end_time":20}]`},
		{name: "missing end", ads: `[{"start_time":10}]`},
		{name: "negative", ads: `[{"start_time":-1,"end_time":20}]`},
		{name: "too long", ads: `[{"start_time":10,"end_time":86401}]`},
		{name: "null ads", ads: `null`},
		{name: "explicit zero", ads: `[{"start_time":0,"end_time":20}]`, want: []timeline.Segment{{Start: 0, End: 20}}},
		{name: "summary", ads: `[{"start_time":10,"end_time":20,"ad_content":" 推广某款耳机 "}]`, want: []timeline.Segment{{Start: 10, End: 20, Summary: "推广某款耳机"}}},
		{name: "invalid summary is ignored", ads: `[{"start_time":10,"end_time":20,"ad_content":7}]`, want: []timeline.Segment{{Start: 10, End: 20}}},
		{name: "no advertisements", ads: `[]`, want: []timeline.Segment{}},
		{name: "merge", ads: `[{"start_time":15,"end_time":25},{"start_time":10,"end_time":20}]`, want: []timeline.Segment{{Start: 10, End: 25}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			conf := testConfig(t)
			conf.CacheFile = filepath.Join(t.TempDir(), "cache.json")
			key := strings.Repeat("a", 64)
			raw := fmt.Sprintf(`{%q:{"ads":%s,"completed_at":%q,"expires":%q}}`, key, test.ads, time.Now().Format(time.RFC3339Nano), time.Now().Add(time.Hour).Format(time.RFC3339Nano))
			if err := os.WriteFile(conf.CacheFile, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			p := newTestPlugin(t, conf)
			if p.results.state.loaded {
				t.Fatal("construction read mutable result state")
			}
			p.results.load()
			ref := p.results.lookup(key, time.Now())
			if test.want == nil {
				if ref != nil {
					t.Fatalf("invalid cached intervals became a successful result: %+v", ref.Result().Ads)
				}
				return
			}
			if ref == nil || !reflect.DeepEqual(ref.Result().Ads, test.want) {
				t.Fatalf("cached result = %+v, want intervals %v", ref, test.want)
			}
		})
	}
}
