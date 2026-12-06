// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

type trailerAtEOF struct {
	io.ReadCloser
	response *http.Response
}

func (b trailerAtEOF) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.response.Trailer = http.Header{"Grpc-Status": {"13"}}
	}
	return n, err
}

type errorAtEOF struct {
	io.ReadCloser
	err error
}

func (b errorAtEOF) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		err = b.err
	}
	return n, err
}

func TestGRPCUnaryFailurePreservesResponse(t *testing.T) {
	for _, kind := range []string{"danmaku", "playback", "mobile-view", "chronos"} {
		for _, failure := range []string{"late-trailer", "multiple-frames", "HTTP-budget", "gRPC-budget", "source-error"} {
			t.Run(kind+"/"+failure, func(t *testing.T) {
				p := newTestPlugin(t, testConfig(t))
				p.budget = membuffer.NewBudget(16 << 20)
				payload := []byte{}
				switch kind {
				case "playback":
					payload = nestedMessage(1, biliwire.AppendNumber(nil, 3, 720000))
				case "mobile-view":
					payload = viewMetadataFixture(100)
				case "chronos":
					payload = nestedMessage(2, biliwire.AppendString(biliwire.AppendString(nil, 1, "45b564f5ba1fdd3746406937059addd8"), 2, "https://example.com/resource.zip"))
				}
				raw := frame(zipped(payload), true)
				if failure == "multiple-frames" {
					raw = append(raw, frame(payload, false)...)
				}
				header := http.Header{"Content-Type": {"application/grpc"}, "Grpc-Encoding": {"gzip"}, "Etag": {"original"}}
				if failure != "gRPC-budget" {
					raw = zipped(raw)
					header.Set("Content-Encoding", "gzip")
				}
				if failure == "HTTP-budget" || failure == "gRPC-budget" {
					p.budget = membuffer.NewBudget(1 << 20)
				}
				response := &http.Response{StatusCode: 200, Header: header.Clone(), Trailer: http.Header{"Grpc-Status": {"0"}}, Body: io.NopCloser(bytes.NewReader(raw))}
				var wantErr error
				if failure == "late-trailer" {
					response.Body = trailerAtEOF{response.Body, response}
				}
				if failure == "source-error" {
					wantErr = errors.New("upstream EOF failure")
					response.Body = errorAtEOF{response.Body, wantErr}
				}
				controlled := plugin.NewHTTPResponse(response, p.budget)
				defer controlled.Close()
				if err := controlled.SetDelivery(plugin.DeliveryStreaming); err != nil {
					t.Fatal(err)
				}
				switch kind {
				case "danmaku":
					if result := prepareDanmaku(controlled, 200, 1, []timeline.Segment{{Start: 10, End: 20}}); result.Window.Valid() || result.Added != 0 {
						t.Fatal("failed unary response became a successful danmaku response")
					}
				case "playback":
					p.observePlayback("client", "", biliwire.Video{Aid: 100, CID: 200}, playViewPath, controlled)
				case "mobile-view":
					p.observeMobileView("client", "", biliwire.AppendNumber(nil, 1, 100), controlled)
				case "chronos":
					p.rewriteChronos(nil, nil, controlled)
				}
				if len(p.metadata) != 0 || len(p.entries) != 0 || len(p.queue) != 0 {
					t.Fatal("failed unary response created business state")
				}
				wire, delivery, err := plugin.TakeHTTPResponse(controlled)
				if err != nil {
					t.Fatal(err)
				}
				got, err := io.ReadAll(wire.Body)
				wire.Body.Close()
				wantTrailer := "0"
				if failure == "late-trailer" {
					wantTrailer = "13"
				}
				if !errors.Is(err, wantErr) || !bytes.Equal(got, raw) || wire.Trailer.Get("Grpc-Status") != wantTrailer || !reflect.DeepEqual(wire.Header, header) || delivery != plugin.DeliveryStreaming {
					t.Fatalf("failed upstream response changed: err=%v trailer=%v", err, wire.Trailer)
				}
				if (failure == "HTTP-budget" || failure == "gRPC-budget") && p.budget.Status().Denied == 0 {
					t.Fatal("compressed scratch was not charged to the shared budget")
				}
				if p.budget.Status().Used != 0 {
					t.Fatalf("failed unary response retained memory: %+v", p.budget.Status())
				}
			})
		}
	}
}

func TestSubtitleRecoveryDoesNotRepeatWebLookup(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	entered, release := make(chan struct{}), make(chan struct{})
	var web, models atomic.Int32
	client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
		models.Add(1)
		return modelResponse(`{"ads":[]}`), nil
	}, nil)
	original := client.Transport
	client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/x/web-interface/view" && web.Add(1) > 1 {
			return &http.Response{StatusCode: 412, Header: make(http.Header), Body: http.NoBody}, nil
		}
		if r.URL.Query().Get("auth_key") == "old" {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return &http.Response{StatusCode: 403, Header: make(http.Header), Body: http.NoBody}, nil
		}
		return original.RoundTrip(r)
	})
	startWorker(t, p, client)
	v := biliwire.Video{Aid: 100, CID: 200, SubtitleURL: "https://aisubtitle.hdslb.com/fixture.json?auth_key=old"}
	state := p.enqueue("client", "", v)
	await(t, entered)
	v.SubtitleURL = "https://aisubtitle.hdslb.com/fixture.json?auth_key=new"
	p.enqueue("client", "", v)
	close(release)
	await(t, state.done)
	if state.State != stateSuccess || web.Load() != 1 || models.Load() != 1 {
		t.Fatalf("subtitle recovery: state=%s web=%d model=%d", state.State, web.Load(), models.Load())
	}
}
