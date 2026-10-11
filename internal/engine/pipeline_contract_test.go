// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"bytes"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"example.com/dae-mitm-bilijump/internal/biliwire"
	"example.com/dae-mitm-bilijump/internal/timeline"
)

type trailerAtEOF struct {
	io.ReadCloser
	trailer http.Header
}

func (b trailerAtEOF) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.trailer.Set("Grpc-Status", "13")
	}
	return n, err
}

func TestGRPCTrailerFailureAfterBodyRead(t *testing.T) {
	for _, kind := range []string{"danmaku", "playback", "chronos"} {
		t.Run(kind, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			payload := []byte{}
			switch kind {
			case "playback":
				payload = nestedMessage(1, biliwire.AppendNumber(nil, 3, 720000))
			case "chronos":
				payload = nestedMessage(2, biliwire.AppendString(biliwire.AppendString(nil, 1, "45b564f5ba1fdd3746406937059addd8"), 2, "https://example.com/resource.zip"))
			}
			raw := frame(payload, false)
			response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}}, Trailer: make(http.Header)}
			response.Body = trailerAtEOF{io.NopCloser(bytes.NewReader(raw)), response.Trailer}
			switch kind {
			case "danmaku":
				if result := prepareDanmaku(response, 200, 1, []timeline.Segment{{Start: 10, End: 20}}); result.Window.Valid() || result.Added != 0 {
					t.Fatal("error arriving in trailers became a successful danmaku response")
				}
			case "playback":
				p.observePlayback("client", "", biliwire.Video{Aid: 100, CID: 200}, playViewPath, response)
				if len(p.metadata) != 0 {
					t.Fatal("failed playback response populated metadata")
				}
			case "chronos":
				p.rewriteChronos(response, "bili")
			}
			got, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || !bytes.Equal(got, raw) || response.Trailer.Get("Grpc-Status") != "13" {
				t.Fatal("failed upstream response was changed")
			}
		})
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
