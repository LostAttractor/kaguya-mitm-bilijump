// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestReportCountsOnlyLiveWorkWithoutCredentials(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	p.conf.APIKey = "private-key"
	p.cookies["client"] = credential{cookie: "SESSDATA=private-cookie"}
	future := time.Now().Add(time.Hour)
	p.entries = map[string]*entry{
		"pending-video": {},
		"cached-video":  {finished: true, success: true, expires: future},
		"retry-video":   {finished: true, expires: future},
		"old-video":     {finished: true, success: true, expires: time.Now().Add(-time.Second)},
	}
	p.queue <- job{}
	wire, err := json.Marshal(p.Report())
	if err != nil {
		t.Fatal(err)
	}
	if string(wire) != `{"queued":1,"pending":1,"cached":1,"retry":1}` || strings.Contains(string(wire), "private") {
		t.Fatalf("unexpected public workload report: %s", wire)
	}
}
