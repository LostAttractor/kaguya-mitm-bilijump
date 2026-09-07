// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/daeuniverse/dae/component/mitm/plugin"
	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/protobuf/encoding/protowire"
)

func chronosFixture(md5 string) []byte {
	raw := appendString(nil, 1, md5)
	raw = appendString(raw, 2, "https://example.invalid/original.zip?secret=fixture")
	raw = appendString(raw, 3, "fixture-signature")
	// Unknown fields must survive byte-for-byte at both nesting levels.
	return appendNumber(raw, 99, 42)
}

func progressResponse(payload []byte) *http.Response {
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": {"application/grpc"}, "Grpc-Encoding": {"gzip"}, "Content-Encoding": {"gzip"}, "Etag": {"original"}},
		Trailer:    http.Header{"Grpc-Status": {"0"}, "Fixture-Trailer": {"keep"}},
		Body:       io.NopCloser(bytes.NewReader(zipped(frame(zipped(payload), true)))),
	}
}

func readProgress(t *testing.T, response *http.Response) []byte {
	t.Helper()
	raw, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	payload, err := decodeGRPC(raw, response.Header)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestViewProgressEnablesAutomaticSkipping(t *testing.T) {
	for _, host := range []string{"grpc.biliapi.net", "app.bilibili.com"} {
		for _, path := range []string{viewProgressPath, viewUniteProgressPath} {
			t.Run(host+path, func(t *testing.T) {
				p := newTestPlugin(t, testConfig(t))
				payload := nestedMessage(2, chronosFixture("45b564f5ba1fdd3746406937059addd8"))
				payload = append(payload, appendString(nil, 4, "original dm metadata")...)
				payload = appendNumber(payload, 99, 123)
				response := progressResponse(payload)
				// Response rewriting must not parse a different request schema or
				// enqueue recognition, even with workers stopped.
				rawRequest := []byte("opaque ViewProgress request")
				r, _ := http.NewRequestWithContext(context.Background(), "POST", "https://"+host+path, bytes.NewReader(rawRequest))
				r.Header.Set("Content-Type", "application/grpc")
				r.Header.Set("User-Agent", "bili-universal/fixture")
				next := func(e *plugin.Exchange) (*http.Response, error) {
					got, _ := io.ReadAll(e.Request.Body)
					e.Request.Body.Close()
					if !bytes.Equal(got, rawRequest) {
						t.Fatal("ViewProgress request was changed")
					}
					return response, nil
				}
				got, err := p.Wrap(plugin.Flow{}, next)(&plugin.Exchange{Request: r})
				if err != nil {
					t.Fatal(err)
				}
				updated := readProgress(t, got)
				wantChronos := appendString(nil, 1, chronosUniversal)
				wantChronos = appendString(wantChronos, 2, chronosBaseURL+chronosUniversal+".zip")
				wantChronos = appendNumber(wantChronos, 99, 42)
				want := nestedMessage(2, wantChronos)
				want = append(want, appendString(nil, 4, "original dm metadata")...)
				want = appendNumber(want, 99, 123)
				if !bytes.Equal(updated, want) {
					t.Fatalf("unexpected rewritten protobuf:\ngot  %x\nwant %x", updated, want)
				}
				if got.Header.Get("Content-Encoding") != "" || got.Header.Get("Grpc-Encoding") != "" || got.Header.Get("Etag") != "" || got.Header.Get("Cache-Control") != "private, no-store" || got.Trailer.Get("Grpc-Status") != "0" || got.Trailer.Get("Fixture-Trailer") != "keep" {
					t.Fatalf("lost framing or trailers: %+v %+v", got.Header, got.Trailer)
				}
				if len(p.entries) != 0 || len(p.queue) != 0 {
					t.Fatal("ViewProgress created a recognition task")
				}
			})
		}
	}
}

func TestChronosVersionSelection(t *testing.T) {
	for _, tc := range []struct{ md5, ua, want, fallback string }{
		{"45b564f5ba1fdd3746406937059addd8", "bili-hd", chronosUniversal, ""},
		{"c29bd8f2b64a8f57f49c3622c0f763db", "", "ecca73e42e160074e0caf4b3ddb54a52", ""},
		{"c218977c14e5dfdafd51edf3ae49ed02", "", chronosHD, ""},
		{"8232ffb6ee43b687b5fe5add5b3e97de", "", "feaca416bbc1174b8e935cf87ff8f0b5", ""},
		{"325e7073ffc6fb5263682fecdcd1058f", "", "932002070dc1b51241198a074d2279fc", ""},
		{"3a14beddd23328eaddfe9f0eb048d713", "", chronosInter, ""},
		{chronosHD, "bili-inter", chronosHD, ""},
		{strings.Repeat("a", 32), "bili-hd/fixture", chronosHD, "hd"},
		{strings.Repeat("b", 32), "bili-inter/fixture", chronosInter, "inter"},
		{strings.Repeat("c", 32), "", chronosUniversal, "universal"},
		{"e69d438bd71f425ec90b347b8ee720a5", "bili-universal", chronosUniversal, "universal"},
	} {
		t.Run(tc.md5+tc.ua, func(t *testing.T) {
			logger, hook := test.NewNullLogger()
			p := newTestPlugin(t, testConfig(t))
			p.log = log.NewEntry(logger)
			response := progressResponse(nestedMessage(2, chronosFixture(tc.md5)))
			p.rewriteChronos(response, tc.ua)
			payload := readProgress(t, response)
			md5, _ := bytesField(payload, 2, 1)
			file, _ := bytesField(payload, 2, 2)
			_, signed := bytesField(payload, 2, 3)
			if string(md5) != tc.want || string(file) != chronosBaseURL+tc.want+".zip" || signed {
				t.Fatalf("wrong resource: %s %s signed=%t", md5, file, signed)
			}
			entry := hook.LastEntry()
			if entry == nil || (entry.Level == log.WarnLevel) != (tc.fallback != "") || (tc.fallback != "" && entry.Data["edition"] != tc.fallback) {
				t.Fatalf("missing resource/fallback diagnostic: %+v", entry)
			}
			if strings.Contains(entry.Message, "secret") || strings.Contains(fmt.Sprint(entry.Data), "secret") {
				t.Fatal("logged the upstream resource URL")
			}
		})
	}
}

func TestChronosRepeatedFallbackStillRewrites(t *testing.T) {
	logger, hook := test.NewNullLogger()
	logger.SetLevel(log.DebugLevel)
	p := newTestPlugin(t, testConfig(t))
	p.log = log.NewEntry(logger)
	var workers sync.WaitGroup
	for i := 0; i < 32; i++ {
		workers.Go(func() {
			response := progressResponse(nestedMessage(2, chronosFixture("e69d438bd71f425ec90b347b8ee720a5")))
			p.rewriteChronos(response, "bili-universal")
			payload := readProgress(t, response)
			md5, _ := bytesField(payload, 2, 1)
			if string(md5) != chronosUniversal {
				t.Errorf("suppressed warning also suppressed rewriting: %s", md5)
			}
		})
	}
	workers.Wait()
	warnings, repeats := 0, 0
	for _, entry := range hook.AllEntries() {
		if entry.Data["compatibility"] != "unverified" || entry.Data["selection"] != "edition_fallback" {
			t.Fatalf("fallback was presented as verified compatibility: %+v", entry)
		}
		if entry.Level == log.WarnLevel {
			warnings++
		} else if entry.Level == log.DebugLevel {
			repeats++
		}
	}
	if warnings != 1 || repeats != 31 {
		t.Fatalf("repeated fallback diagnostics: warnings=%d debug=%d", warnings, repeats)
	}
	response := progressResponse(nestedMessage(2, chronosFixture("e69d438bd71f425ec90b347b8ee720a5")))
	p.rewriteChronos(response, "bili-hd")
	defer response.Body.Close()
	if entry := hook.LastEntry(); entry.Level != log.WarnLevel || entry.Data["edition"] != "hd" {
		t.Fatalf("distinct client edition lost warning: %+v", entry)
	}
}

func TestChronosFallbackPreservesOriginalResponse(t *testing.T) {
	md5 := "45b564f5ba1fdd3746406937059addd8"
	for _, name := range []string{"missing", "empty", "invalid-md5", "no-file", "truncated", "duplicate-chronos", "duplicate-md5", "wrong-sign-type", "wrong-chronos-type", "bad-status", "bad-trailer", "not-grpc", "unsupported-encoding", "multiple-frames", "oversize", "gzip-expansion", "already-patched"} {
		t.Run(name, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			chronos := chronosFixture(md5)
			switch name {
			case "empty":
				chronos = nil
			case "invalid-md5":
				chronos = chronosFixture("invalid")
			case "no-file":
				chronos = appendString(nil, 1, md5)
			case "truncated":
				chronos = append(chronos, 0xff)
			case "duplicate-md5":
				chronos = appendString(chronos, 1, md5)
			case "wrong-sign-type":
				chronos = appendNumber(chronos, 3, 1)
			case "already-patched":
				chronos = appendString(appendString(nil, 1, chronosHD), 2, chronosBaseURL+chronosHD+".zip")
			}
			payload := nestedMessage(2, chronos)
			switch name {
			case "missing":
				payload = appendNumber(nil, 99, 42)
			case "duplicate-chronos":
				payload = append(payload, nestedMessage(2, chronos)...)
			case "wrong-chronos-type":
				payload = appendNumber(payload, 2, 1)
			}
			response := progressResponse(payload)
			switch name {
			case "bad-status":
				response.StatusCode = 503
			case "bad-trailer":
				response.Trailer.Set("Grpc-Status", "7")
			case "not-grpc":
				response.Header.Set("Content-Type", "application/json")
			case "unsupported-encoding":
				response.Header.Set("Grpc-Encoding", "zstd")
			case "multiple-frames":
				response.Body = io.NopCloser(bytes.NewReader(zipped(append(frame(payload, false), frame(payload, false)...))))
			case "oversize":
				response.Body = io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{42}, maxBody+1)))
			case "gzip-expansion":
				response.Body = io.NopCloser(bytes.NewReader(zipped(bytes.Repeat([]byte{42}, maxBody+1))))
			}
			raw, _ := io.ReadAll(response.Body)
			response.Body.Close()
			response.Body = io.NopCloser(bytes.NewReader(raw))
			header, trailer := response.Header.Clone(), response.Trailer.Clone()
			p.rewriteChronos(response, "bili-universal")
			got, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || !bytes.Equal(got, raw) || !reflect.DeepEqual(response.Header, header) || !reflect.DeepEqual(response.Trailer, trailer) {
				t.Fatal("fallback changed body, headers or trailers")
			}
		})
	}
}

func TestAirborneAutomaticSkipContract(t *testing.T) {
	response := dmResponse()
	if count := injectResponse(response, 200, 1, []segment{{10, 20}}); count != 1 {
		t.Fatalf("injected %d cues", count)
	}
	payload := readProgress(t, response)
	found := false
	fields(payload, func(num protowire.Number, kind protowire.Type, value []byte) {
		if num != 1 || kind != protowire.BytesType {
			return
		}
		elem, _ := protowire.ConsumeBytes(value)
		action, _ := bytesField(elem, 10)
		if string(action) != "airborne:20000" {
			return
		}
		found = true
		content, _ := bytesField(elem, 7)
		// This is an executable marker in the pinned Chronos, not UI copy.
		if string(content) != "空指部已就位" {
			t.Fatalf("automatic seek marker lost: %s", content)
		}
		values := make(map[protowire.Number]uint64)
		fields(elem, func(n protowire.Number, k protowire.Type, v []byte) {
			if k == protowire.VarintType {
				values[n], _ = protowire.ConsumeVarint(v)
			}
		})
		for n, want := range map[protowire.Number]uint64{2: 12000, 3: 5, 13: 1310724, 25: 1, 26: 200, 27: 1} {
			if values[n] != want {
				t.Errorf("cue field %d = %d, want %d", n, values[n], want)
			}
		}
	})
	if !found {
		t.Fatal("missing airborne action")
	}
}
