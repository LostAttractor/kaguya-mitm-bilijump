// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya/component/plugin"
	"google.golang.org/protobuf/encoding/protowire"
)

func nestedMessage(number protowire.Number, payload []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, number, protowire.BytesType), payload)
}

func observeMobileSubtitle(t *testing.T, p *bilijump) {
	t.Helper()
	request := dmRequest(context.Background(), 200, 1)
	request.URL.Path = dmViewPath
	payload := biliwire.AppendNumber(biliwire.AppendNumber(biliwire.AppendNumber(nil, 1, 100), 2, 200), 3, 1)
	payload = biliwire.AppendString(payload, 4, "spmid") // Field 4 is not a segment index.
	request.Body = io.NopCloser(bytes.NewReader(frame(zipped(payload), true)))
	url := biliwire.AppendString(nil, 5, "https://aisubtitle.hdslb.com/fixture.json")
	raw := frame(nestedMessage(3, nestedMessage(3, url)), false)
	response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}}, Trailer: http.Header{"Grpc-Status": {"0"}}, Body: io.NopCloser(bytes.NewReader(raw))}
	next := func(r *http.Request) (*http.Response, error) {
		got, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if !bytes.Equal(got, frame(zipped(payload), true)) {
			t.Error("DmView request changed")
		}
		return response, nil
	}
	got, err := callHTTP(t, p, plugin.Flow{Source: netip.MustParseAddrPort("192.0.2.1:1234")}, request, next)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(got.Body)
	got.Body.Close()
	if !bytes.Equal(body, raw) {
		t.Fatal("DmView response changed")
	}
}

func TestMobilePlaybackObservationAndSubtitleUpgrade(t *testing.T) {
	for _, path := range []string{playViewPath, playUnitePath} {
		t.Run(path, func(t *testing.T) {
			conf := testConfig(t)
			p := newTestPlugin(t, conf)
			payload := biliwire.AppendNumber(biliwire.AppendNumber(nil, 1, 100), 2, 200)
			if path == playUnitePath {
				payload = nestedMessage(1, payload)
			}
			r, _ := http.NewRequest("POST", "https://grpc.biliapi.net"+path, bytes.NewReader(frame(payload, false)))
			r.Header.Set("Content-Type", "application/grpc")
			next := func(r *http.Request) (*http.Response, error) {
				io.Copy(io.Discard, r.Body)
				r.Body.Close()
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: http.NoBody}, nil
			}
			response := callMobile(t, p, r, next)
			response.Body.Close()
			key := p.taskKey("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
			if observed := p.entries[key]; len(p.queue) != 0 || observed == nil || observed.State != stateObserved {
				t.Fatal("playback request must wait for a danmaku request before paid recognition")
			}
			observeMobileSubtitle(t, p)
			if observed := p.entries[key]; len(p.queue) != 0 || observed.State != stateObserved || observed.subtitleURL == "" {
				t.Fatal("DmView failed to retain subtitle metadata without recognition")
			}
			startWorker(t, p, fixtureClient(t, func(*http.Request) (*http.Response, error) {
				return modelResponse(`{"ads":[{"start_time":10,"end_time":20}]}`), nil
			}, func(r *http.Request) {
				if r.URL.Path == "/x/player/wbi/v2" {
					t.Error("ignored the App's subtitle metadata")
				}
			}))
			callMobile(t, p, dmRequest(context.Background(), 200, 1), nil).Body.Close() // Starts recognition.
			state := p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
			await(t, state.done)
			if state.State != stateSuccess || !hasCue(t, callMobile(t, p, dmRequest(context.Background(), 200, 1), nil)) {
				t.Fatal("danmaku-started recognition did not supply the first mobile segment")
			}
		})
	}
}

func TestObservedSubtitleRescuesAnonymousPrefetch(t *testing.T) {
	for _, when := range []string{"in-flight", "after-failure"} {
		t.Run(when, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			entered, release := make(chan struct{}), make(chan struct{})
			var modelCalls atomic.Int32
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
				modelCalls.Add(1)
				return modelResponse(`{"ads":[]}`), nil
			}, nil)
			transport := client.Transport
			client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/x/player/wbi/v2" {
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					return jsonResponse(map[string]any{"code": -101}), nil
				}
				return transport.RoundTrip(r)
			})
			startWorker(t, p, client)
			state := p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
			await(t, entered)
			if when == "after-failure" {
				close(release)
				await(t, state.done)
				if state.State == stateSuccess || !state.needsSubtitle() {
					t.Fatal("anonymous lookup did not fail as expected")
				}
			}
			observeMobileSubtitle(t, p)
			if when == "in-flight" {
				close(release)
			}
			state = p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
			await(t, state.done)
			if state.State != stateSuccess || modelCalls.Load() != 1 {
				t.Fatal("new App metadata did not recover without duplicate model calls")
			}
		})
	}
}
