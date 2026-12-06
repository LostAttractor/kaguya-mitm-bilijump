// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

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

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/protobuf/encoding/protowire"
)

func chronosFixture(md5 string) []byte {
	raw := biliwire.AppendString(nil, 1, md5)
	raw = biliwire.AppendString(raw, 2, "https://example.invalid/original.zip?secret=fixture")
	raw = biliwire.AppendString(raw, 3, "fixture-signature")
	// Unknown fields must survive byte-for-byte at both nesting levels.
	return biliwire.AppendNumber(raw, 99, 42)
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
	payload, err := decodeFixture(t, raw, response.Header)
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
				payload = append(payload, biliwire.AppendString(nil, 4, "original dm metadata")...)
				payload = biliwire.AppendNumber(payload, 99, 123)
				response := progressResponse(payload)
				// Response rewriting must not parse a different request schema or
				// enqueue recognition, even with workers stopped.
				rawRequest := []byte("opaque ViewProgress request")
				r, _ := http.NewRequestWithContext(context.Background(), "POST", "https://"+host+path, bytes.NewReader(rawRequest))
				r.Header.Set("Content-Type", "application/grpc")
				r.Header.Set("User-Agent", "bili-universal/91600000")
				next := func(r *http.Request) (*http.Response, error) {
					got, _ := io.ReadAll(r.Body)
					r.Body.Close()
					if !bytes.Equal(got, rawRequest) {
						t.Fatal("ViewProgress request was changed")
					}
					return response, nil
				}
				got, err := callHTTP(t, p, plugin.Flow{}, r, next)
				if err != nil {
					t.Fatal(err)
				}
				updated := readProgress(t, got)
				wantChronos := biliwire.AppendString(nil, 1, chronosUniversal)
				wantChronos = biliwire.AppendString(wantChronos, 2, chronosBaseURL+chronosUniversal+".zip")
				wantChronos = biliwire.AppendNumber(wantChronos, 99, 42)
				want := nestedMessage(2, wantChronos)
				want = append(want, biliwire.AppendString(nil, 4, "original dm metadata")...)
				want = biliwire.AppendNumber(want, 99, 123)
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

func TestViewProgressPreservesUnknownChronos(t *testing.T) {
	for _, path := range []string{viewProgressPath, viewUniteProgressPath} {
		for _, ua := range []string{"", "bili-universal/fixture", "bili-hd/fixture", "bili-inter/fixture"} {
			t.Run(path+ua, func(t *testing.T) {
				p := newTestPlugin(t, testConfig(t))
				payload := nestedMessage(2, chronosFixture("af31f8279eeb6299c85e0c9131aa0881"))
				payload = append(payload, biliwire.AppendString(nil, 4, "original dm metadata")...)
				response := progressResponse(payload)
				raw, err := io.ReadAll(response.Body)
				response.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				response.Body = io.NopCloser(bytes.NewReader(raw))
				response.ContentLength = int64(len(raw))
				header, trailer := response.Header.Clone(), response.Trailer.Clone()
				rawRequest := []byte("opaque ViewProgress request")
				r, _ := http.NewRequestWithContext(t.Context(), "POST", "https://grpc.biliapi.net"+path, bytes.NewReader(rawRequest))
				r.Header.Set("Content-Type", "application/grpc")
				r.Header.Set("User-Agent", ua)
				got, err := callHTTP(t, p, plugin.Flow{}, r, func(r *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(r.Body)
					r.Body.Close()
					if err != nil || !bytes.Equal(body, rawRequest) {
						t.Fatal("ViewProgress request was changed")
					}
					return response, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(got.Body)
				got.Body.Close()
				if err != nil || !bytes.Equal(body, raw) || got.ContentLength != int64(len(raw)) || !reflect.DeepEqual(got.Header, header) || !reflect.DeepEqual(got.Trailer, trailer) {
					t.Fatal("unknown Chronos changed body, framing, headers or trailers")
				}
				if len(p.entries) != 0 || len(p.queue) != 0 {
					t.Fatal("ViewProgress created a recognition task")
				}
			})
		}
	}
}

func TestChronosVersionSelection(t *testing.T) {
	for _, tc := range []struct{ md5, want string }{
		{"45b564f5ba1fdd3746406937059addd8", chronosUniversal},
		{"c29bd8f2b64a8f57f49c3622c0f763db", "ecca73e42e160074e0caf4b3ddb54a52"},
		{"c218977c14e5dfdafd51edf3ae49ed02", chronosHD},
		{"8232ffb6ee43b687b5fe5add5b3e97de", "feaca416bbc1174b8e935cf87ff8f0b5"},
		{"325e7073ffc6fb5263682fecdcd1058f", "932002070dc1b51241198a074d2279fc"},
		{"3a14beddd23328eaddfe9f0eb048d713", chronosInter},
		{chronosHD, chronosHD},
		{strings.ToUpper("45b564f5ba1fdd3746406937059addd8"), chronosUniversal},
		{strings.ToUpper(chronosHD), chronosHD},
	} {
		t.Run(tc.md5, func(t *testing.T) {
			logger, hook := test.NewNullLogger()
			p := newTestPlugin(t, testConfig(t))
			p.log = log.NewEntry(logger)
			response := progressResponse(nestedMessage(2, chronosFixture(tc.md5)))
			controlled := plugin.NewHTTPResponse(response, p.budget)
			p.rewriteChronos(nil, nil, controlled)
			response = takeResponse(t, controlled)
			payload := readProgress(t, response)
			md5, _ := biliwire.BytesField(payload, 2, 1)
			file, _ := biliwire.BytesField(payload, 2, 2)
			_, signed := biliwire.BytesField(payload, 2, 3)
			if string(md5) != tc.want || string(file) != chronosBaseURL+tc.want+".zip" || signed {
				t.Fatalf("wrong resource: %s %s signed=%t", md5, file, signed)
			}
			entry := hook.LastEntry()
			if entry == nil || entry.Level != log.InfoLevel || entry.Data["selection"] != "version_map" {
				t.Fatalf("missing mapped resource diagnostic: %+v", entry)
			}
			if strings.Contains(entry.Message, "secret") || strings.Contains(fmt.Sprint(entry.Data), "secret") {
				t.Fatal("logged the upstream resource URL")
			}
		})
	}
}

func TestChronosUnknownVersionWarnings(t *testing.T) {
	logger, hook := test.NewNullLogger()
	logger.SetLevel(log.DebugLevel)
	p := newTestPlugin(t, testConfig(t))
	p.log = log.NewEntry(logger)
	const unknown = "af31f8279eeb6299c85e0c9131aa0881"
	var workers sync.WaitGroup
	for i := range 32 {
		workers.Go(func() {
			version := unknown
			if i%2 == 0 {
				version = strings.ToUpper(version)
			}
			original := nestedMessage(2, chronosFixture(version))
			controlled := plugin.NewHTTPResponse(progressResponse(original), p.budget)
			p.rewriteChronos(nil, nil, controlled)
			if payload := readProgress(t, takeResponse(t, controlled)); !bytes.Equal(payload, original) {
				t.Error("unknown resource was changed")
			}
		})
	}
	workers.Wait()
	warnings, repeats := 0, 0
	for _, entry := range hook.AllEntries() {
		if entry.Data["original_md5"] != unknown || entry.Data["compatibility"] != "unverified" || entry.Data["selection"] != "unknown_version" {
			t.Fatalf("incorrect unknown-version diagnostic: %+v", entry)
		}
		if strings.Contains(entry.Message+fmt.Sprint(entry.Data), "secret") || strings.Contains(fmt.Sprint(entry.Data), "fixture-signature") {
			t.Fatal("logged upstream resource credentials")
		}
		if entry.Level == log.WarnLevel {
			warnings++
		} else if entry.Level == log.DebugLevel {
			repeats++
		}
	}
	if warnings != 1 || repeats != 31 {
		t.Fatalf("repeated unknown-version diagnostics: warnings=%d debug=%d", warnings, repeats)
	}
	const other = "e69d438bd71f425ec90b347b8ee720a5"
	controlled := plugin.NewHTTPResponse(progressResponse(nestedMessage(2, chronosFixture(other))), p.budget)
	p.rewriteChronos(nil, nil, controlled)
	controlled.Close()
	if entry := hook.LastEntry(); entry.Level != log.WarnLevel || entry.Data["original_md5"] != other {
		t.Fatalf("distinct version lost warning: %+v", entry)
	}
	for i := range 64 {
		if !p.firstChronosWarning(fmt.Sprintf("%032x", i)) {
			t.Fatal("new version lost warning")
		}
	}
	if len(p.chronosWarnings) != 64 || p.firstChronosWarning(fmt.Sprintf("%032x", 63)) || !p.firstChronosWarning(unknown) {
		t.Fatal("unknown-version warnings were not bounded and deduplicated")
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
				chronos = biliwire.AppendString(nil, 1, md5)
			case "truncated":
				chronos = append(chronos, 0xff)
			case "duplicate-md5":
				chronos = biliwire.AppendString(chronos, 1, md5)
			case "wrong-sign-type":
				chronos = biliwire.AppendNumber(chronos, 3, 1)
			case "already-patched":
				chronos = biliwire.AppendString(biliwire.AppendString(nil, 1, chronosHD), 2, chronosBaseURL+chronosHD+".zip")
			}
			payload := nestedMessage(2, chronos)
			switch name {
			case "missing":
				payload = biliwire.AppendNumber(nil, 99, 42)
			case "duplicate-chronos":
				payload = append(payload, nestedMessage(2, chronos)...)
			case "wrong-chronos-type":
				payload = biliwire.AppendNumber(payload, 2, 1)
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
				response.Body = io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{42}, biliwire.MaxBody+1)))
			case "gzip-expansion":
				response.Body = io.NopCloser(bytes.NewReader(zipped(bytes.Repeat([]byte{42}, biliwire.MaxBody+1))))
			}
			raw, _ := io.ReadAll(response.Body)
			response.Body.Close()
			response.Body = io.NopCloser(bytes.NewReader(raw))
			header, trailer := response.Header.Clone(), response.Trailer.Clone()
			controlled := plugin.NewHTTPResponse(response, p.budget)
			p.rewriteChronos(nil, nil, controlled)
			response = takeResponse(t, controlled)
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
	controlled := plugin.NewHTTPResponse(response, testBodyMemory)
	if count := injectResponse(controlled, 200, 1, []timeline.Segment{{Start: 10, End: 20}}); count != 1 {
		t.Fatalf("injected %d cues", count)
	}
	response = takeResponse(t, controlled)
	payload := readProgress(t, response)
	found := false
	biliwire.Fields(payload, func(num protowire.Number, kind protowire.Type, value []byte) {
		if num != 1 || kind != protowire.BytesType {
			return
		}
		elem, _ := protowire.ConsumeBytes(value)
		action, _ := biliwire.BytesField(elem, 10)
		if string(action) != "airborne:20000" {
			return
		}
		found = true
		content, _ := biliwire.BytesField(elem, 7)
		// This is an executable marker in the pinned Chronos, not UI copy.
		if string(content) != "空指部已就位" {
			t.Fatalf("automatic seek marker lost: %s", content)
		}
		values := make(map[protowire.Number]uint64)
		biliwire.Fields(elem, func(n protowire.Number, k protowire.Type, v []byte) {
			if k == protowire.VarintType {
				values[n], _ = protowire.ConsumeVarint(v)
			}
		})
		for n, want := range map[protowire.Number]uint64{2: 12000, 3: 5, 4: 50, 13: 1310724, 25: 1, 26: 200, 27: 1} {
			if values[n] != want {
				t.Errorf("cue field %d = %d, want %d", n, values[n], want)
			}
		}
	})
	if !found {
		t.Fatal("missing airborne action")
	}
}
