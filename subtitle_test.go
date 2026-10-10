// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"net/http"
	"testing"
)

func TestNativeSubtitlesRequireExplicitTimestamps(t *testing.T) {
	for _, tc := range []struct {
		line string
		ok   bool
	}{
		{`{"from":0,"to":20,"content":"sponsor promotion"}`, true},
		{`{"to":20,"content":"sponsor promotion"}`, false},
		{`{"from":null,"to":20,"content":"sponsor promotion"}`, false},
		{`{"from":0,"content":"sponsor promotion"}`, false},
		{`{"from":0,"to":null,"content":"sponsor promotion"}`, false},
	} {
		t.Run(tc.line, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			task := &job{entry: &entry{AID: 100, subtitleURL: "https://aisubtitle.hdslb.com/fixture.json"}}
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return rawASRResponse(`{"body":[` + tc.line + `]}`), nil
			})}
			lines, err := p.readSubtitles(t.Context(), client, task, 720)
			if (err == nil) != tc.ok || tc.ok && (len(lines) != 1 || lines[0].From != 0 || lines[0].To != 20) {
				t.Fatalf("subtitle timing: lines=%+v err=%v", lines, err)
			}
		})
	}
}
