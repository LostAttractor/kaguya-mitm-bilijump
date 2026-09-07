// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCacheRequiresExplicitValidIntervals(t *testing.T) {
	for _, test := range []struct {
		name, ads string
		want      []segment
	}{
		{name: "missing start", ads: `[{"end_time":20}]`},
		{name: "null start", ads: `[{"start_time":null,"end_time":20}]`},
		{name: "missing end", ads: `[{"start_time":10}]`},
		{name: "negative", ads: `[{"start_time":-1,"end_time":20}]`},
		{name: "too long", ads: `[{"start_time":10,"end_time":86401}]`},
		{name: "null ads", ads: `null`},
		{name: "explicit zero", ads: `[{"start_time":0,"end_time":20}]`, want: []segment{{0, 20}}},
		{name: "no advertisements", ads: `[]`, want: []segment{}},
		{name: "merge", ads: `[{"start_time":15,"end_time":25},{"start_time":10,"end_time":20}]`, want: []segment{{10, 25}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			conf := testConfig(t)
			conf.CacheFile = filepath.Join(t.TempDir(), "cache.json")
			key := strings.Repeat("a", 64)
			raw := fmt.Sprintf(`{%q:{"ads":%s,"expires":%q}}`, key, test.ads, time.Now().Add(time.Hour).Format(time.RFC3339Nano))
			if err := os.WriteFile(conf.CacheFile, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			p := newTestPlugin(t, conf)
			state := p.entries[key]
			if test.want == nil {
				if state != nil {
					t.Fatalf("invalid cached intervals became a successful result: %+v", state.ads)
				}
				return
			}
			if state == nil || !state.finished() || state.State != stateSuccess || state.Ads != len(test.want) || !reflect.DeepEqual(state.ads, test.want) {
				t.Fatalf("cached intervals = %+v, want %v", state, test.want)
			}
		})
	}
}
