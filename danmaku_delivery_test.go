// SPDX-License-Identifier: AGPL-3.0-only
package bilijump

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/netip"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/daeuniverse/dae/component/mitm/plugin"
	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
)

func cacheDanmakuAds(t *testing.T, p *bilijump, source, cookie string, cid uint64, ads []segment) *entry {
	t.Helper()
	e := p.enqueue(source, cookie, video{Aid: 100, CID: cid})
	if e == nil {
		t.Fatal("missing task")
	}
	p.mu.Lock()
	e.State, e.ads = stateSuccess, ads
	e.FinishedAt, e.expires = time.Now(), time.Now().Add(time.Hour)
	close(e.done)
	p.mu.Unlock()
	return e
}

func TestDanmakuSuppressesOnlyLaterCuesForSameAd(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ads     []segment
		indices []uint64
		want    [][]skipCue
	}{
		{"original retries", []segment{{300, 420}}, []uint64{1, 2, 1, 2}, [][]skipCue{{{302000, 420000}}, nil, {{302000, 420000}}, nil}},
		{"earliest continuation retries", []segment{{300, 800}}, []uint64{2, 3, 2, 1, 2, 3}, [][]skipCue{{{360000, 800000}}, nil, {{360000, 800000}}, {{302000, 800000}}, nil, nil}},
		{"independent ads", []segment{{300, 390}, {400, 450}}, []uint64{1, 2, 2}, [][]skipCue{{{302000, 390000}}, {{402000, 450000}}, {{402000, 450000}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			cacheDanmakuAds(t, p, "192.0.2.1", "", 200, tc.ads)
			original := dmResponse()
			raw, _ := io.ReadAll(original.Body)
			original.Body.Close()
			var total uint64
			for i, index := range tc.indices {
				response := callMobile(t, p, dmRequest(context.Background(), 200, index), nil)
				if len(tc.want[i]) == 0 {
					view, err := plugin.SnapshotBody(&response.Body, maxBody, plugin.BodyMemory)
					defer view.Close()
					if err != nil || !bytes.Equal(view.Bytes(), raw) || !reflect.DeepEqual(response.Header, original.Header) || !reflect.DeepEqual(response.Trailer, original.Trailer) {
						t.Fatal("suppression changed the upstream response")
					}
				}
				if cues := readCues(t, response); !reflect.DeepEqual(cues, tc.want[i]) {
					t.Fatalf("request %d segment %d: cues=%v want=%v", i, index, cues, tc.want[i])
				}
				total += uint64(len(tc.want[i]))
			}
			if got := p.Report().(report).Totals.Injected; got != total {
				t.Fatalf("counted suppressed cues: %d want %d", got, total)
			}
		})
	}
}

func TestDanmakuCueSuppressionContextAndExpiry(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	for _, tc := range []struct {
		source, cookie string
		cid            uint64
	}{
		{"192.0.2.1", "SESSDATA=one", 200},
		{"192.0.2.2", "SESSDATA=one", 200},
		{"192.0.2.1", "SESSDATA=two", 200},
		{"192.0.2.1", "SESSDATA=one", 201},
	} {
		cacheDanmakuAds(t, p, tc.source, tc.cookie, tc.cid, []segment{{300, 420}})
	}
	request := func(source, cookie string, cid, index uint64) []skipCue {
		r := dmRequest(context.Background(), cid, index)
		r.Header.Set("Cookie", cookie)
		response, err := p.Wrap(plugin.Flow{Source: netip.MustParseAddrPort(source + ":1234")}, func(e *plugin.Exchange) (*http.Response, error) {
			e.Request.Body.Close()
			return dmResponse(), nil
		})(&plugin.Exchange{Request: r})
		if err != nil {
			t.Fatal(err)
		}
		return readCues(t, response)
	}
	if cues := request("192.0.2.1", "SESSDATA=one", 200, 1); len(cues) != 1 {
		t.Fatal("missing original cue")
	}
	for _, tc := range []struct {
		source, cookie string
		cid            uint64
		want           []skipCue
	}{
		{"192.0.2.2", "SESSDATA=one", 200, []skipCue{{360000, 420000}}},
		{"192.0.2.1", "SESSDATA=two", 200, []skipCue{{360000, 420000}}},
		{"192.0.2.1", "SESSDATA=one", 201, []skipCue{{360000, 420000}}},
		{"192.0.2.1", "SESSDATA=one", 200, nil},
	} {
		if cues := request(tc.source, tc.cookie, tc.cid, 2); !reflect.DeepEqual(cues, tc.want) {
			t.Fatalf("suppression leaked between contexts: %v want %v", cues, tc.want)
		}
	}
	p.mu.Lock()
	p.entries[p.taskKey("192.0.2.1", "SESSDATA=one", video{Aid: 100, CID: 200})].danmaku.seen = time.Now().Add(-danmakuIdleTTL - time.Second)
	p.mu.Unlock()
	if cues := request("192.0.2.1", "SESSDATA=one", 200, 2); !reflect.DeepEqual(cues, []skipCue{{360000, 420000}}) {
		t.Fatal("expired observation suppressed recovery")
	}
}

type danmakuReleaseHook struct {
	entered, release chan struct{}
}

func (*danmakuReleaseHook) Levels() []log.Level { return []log.Level{log.InfoLevel} }
func (hook *danmakuReleaseHook) Fire(event *log.Entry) error {
	if event.Message == "airborne cues added to danmaku" && event.Data["segment"] == uint64(1) {
		close(hook.entered)
		<-hook.release
	}
	return nil
}

func TestDanmakuConcurrentCueSelectionAndRecording(t *testing.T) {
	for _, cancelOriginal := range []bool{false, true} {
		t.Run(map[bool]string{false: "returned", true: "canceled before release"}[cancelOriginal], func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			e := cacheDanmakuAds(t, p, "192.0.2.1", "", 200, []segment{{300, 420}})
			progress := beginDanmakuForTest(t, p, e)
			logger, _ := test.NewNullLogger()
			hook := &danmakuReleaseHook{entered: make(chan struct{}), release: make(chan struct{})}
			logger.AddHook(hook)
			p.log = log.NewEntry(logger)
			var once sync.Once
			release := func() { once.Do(func() { close(hook.release) }) }
			t.Cleanup(release)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			first, second := make(chan *http.Response, 1), make(chan *http.Response, 1)
			go func() { first <- callMobile(t, p, dmRequest(ctx, 200, 1), nil) }()
			await(t, hook.entered)
			// The earlier response has selected its cue but has not recorded it.
			// Selection by another handler must remain serialized until recording.
			if progress.releaseMu.TryLock() {
				progress.releaseMu.Unlock()
				t.Fatal("cue selection was unlocked before recording")
			}
			read := make(chan struct{})
			go func() {
				second <- callMobile(t, p, dmRequest(context.Background(), 200, 2), func(e *plugin.Exchange) (*http.Response, error) {
					e.Request.Body.Close()
					response := dmResponse()
					response.Body = &beforeReadBody{ReadCloser: response.Body, before: func() { close(read) }}
					return response, nil
				})
			}()
			await(t, read) // Body reads remain independent of cue serialization.
			if cancelOriginal {
				cancel()
			}
			release()
			for i, done := range []chan *http.Response{first, second} {
				select {
				case response := <-done:
					cues := readCues(t, response)
					if i == 1 {
						var want []skipCue
						if cancelOriginal {
							want = []skipCue{{360000, 420000}}
						}
						if !reflect.DeepEqual(cues, want) {
							t.Fatalf("concurrent continuation=%v want=%v", cues, want)
						}
					}
				case <-time.After(3 * time.Second):
					t.Fatal("response blocked")
				}
			}
		})
	}
}
