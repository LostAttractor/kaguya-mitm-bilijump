// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

func TestSubtitleSelectionAcrossJSONAndMobile(t *testing.T) {
	for _, tc := range []struct {
		name, original, want string
		tracks               []subtitleTrack
	}{
		{"invalid first URL", "", "second", []subtitleTrack{{URL: "https://invalid.example/track"}, {URL: "//aisubtitle.hdslb.com/second"}}},
		{"original before translation", "zh-CN", "original", []subtitleTrack{
			{URL: "//aisubtitle.hdslb.com/translation", Language: "en", Type: 1, AIType: 1},
			{URL: "//aisubtitle.hdslb.com/original", Language: "ai-zh-CN", Type: 1},
		}},
		{"CC before AI in original language", "zh-CN", "cc", []subtitleTrack{
			{URL: "//aisubtitle.hdslb.com/ai", Language: "ai-zh-CN", Type: 1},
			{URL: "//aisubtitle.hdslb.com/cc", Language: "zh-CN"},
		}},
		{"original language before other CC", "en", "original", []subtitleTrack{
			{URL: "//aisubtitle.hdslb.com/other", Language: "zh-CN"},
			{URL: "//aisubtitle.hdslb.com/original", Language: "ai-en", Type: 1},
		}},
		{"translation only", "zh-CN", "translation", []subtitleTrack{{URL: "//aisubtitle.hdslb.com/translation", Language: "en", Type: 1, AIType: 1}}},
		{"stable server order", "", "first", []subtitleTrack{{URL: "//aisubtitle.hdslb.com/first"}, {URL: "//aisubtitle.hdslb.com/second"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var player playerMetadata
			raw, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]any{"subtitle": map[string]any{"lan": tc.original, "subtitles": tc.tracks}}})
			if err := json.Unmarshal(raw, &player); err != nil {
				t.Fatal(err)
			}
			want := "https://aisubtitle.hdslb.com/" + tc.want
			if got, err := player.subtitleURL(""); err != nil || got != want {
				t.Fatalf("JSON selection=%q err=%v, want %q", got, err, want)
			}
			info := biliwire.AppendString(nil, 1, tc.original)
			for _, track := range tc.tracks {
				item := biliwire.AppendString(biliwire.AppendString(nil, 3, track.Language), 5, track.URL)
				item = biliwire.AppendNumber(biliwire.AppendNumber(item, 7, track.Type), 9, track.AIType)
				info = append(info, nestedMessage(3, item)...)
			}
			if got := mobileSubtitleURL(nestedMessage(3, info)); got != want {
				t.Fatalf("gRPC selection=%q, want %q", got, want)
			}
		})
	}
}

func TestObservedPlayerValidatesIdentityAndAPIEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		observed       bool
	}{
		{"valid", `{"code":0,"data":{"aid":100,"cid":200,"subtitle":{"subtitles":[{"subtitle_url":"https://bad.example/a"},{"subtitle_url":"//aisubtitle.hdslb.com/good"}]}}}`, true},
		{"wrong AID", `{"code":0,"data":{"aid":101,"cid":200,"subtitle":{"subtitles":[{"subtitle_url":"//aisubtitle.hdslb.com/good"}]}}}`, false},
		{"wrong CID", `{"code":0,"data":{"aid":100,"cid":201,"subtitle":{"subtitles":[{"subtitle_url":"//aisubtitle.hdslb.com/good"}]}}}`, false},
		{"wrong BVID", `{"code":0,"data":{"aid":100,"bvid":"BV17x411w7KC","cid":200,"subtitle":{"subtitles":[{"subtitle_url":"//aisubtitle.hdslb.com/good"}]}}}`, false},
		{"missing code", `{"data":{"aid":100,"cid":200,"subtitle":{"subtitles":[{"subtitle_url":"//aisubtitle.hdslb.com/good"}]}}}`, false},
		{"verification", `{"code":0,"data":{"aid":100,"cid":200,"v_voucher":"private-voucher","subtitle":{"subtitles":[{"subtitle_url":"//aisubtitle.hdslb.com/good"}]}}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, query := range []string{"aid=100&cid=200", "bvid=" + bvidForAid(100) + "&cid=200"} {
				p := newTestPlugin(t, testConfig(t))
				r, _ := http.NewRequest("GET", "https://api.bilibili.com/x/player/wbi/v2?"+query, nil)
				raw := zipped([]byte(tc.response))
				response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Encoding": {"gzip"}}, Body: io.NopCloser(bytes.NewReader(raw))}
				controlled := plugin.NewHTTPResponse(response, p.budget)
				p.observePlayer(r.Context(), "client", "", r, controlled)
				response = takeResponse(t, controlled)
				if len(p.queue) != 0 || (len(p.entries) == 1) != tc.observed {
					t.Fatalf("queue=%d entries=%d, want observed=%v without recognition", len(p.queue), len(p.entries), tc.observed)
				}
				for _, state := range p.entries {
					if state.State != stateObserved || state.subtitleURL != "https://aisubtitle.hdslb.com/good" {
						t.Fatalf("observation did not retain the valid track: %+v", state)
					}
				}
				got, _ := io.ReadAll(response.Body)
				response.Body.Close()
				if !bytes.Equal(got, raw) || response.Header.Get("Content-Encoding") != "gzip" {
					t.Fatal("observing player metadata changed the original response")
				}
			}
		})
	}
}

func TestObservedPlayerHTTPBudgetReplay(t *testing.T) {
	for _, tc := range []struct {
		name, encoding string
		budget         int64
		observed       bool
		denied         bool
	}{
		{"identity", "", 1 << 20, true, false},
		{"gzip", "gzip", 4 << 20, true, false},
		{"gzip workspace denied", "gzip", 1 << 20, false, true},
		{"unsupported", "br", 4 << 20, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			p.budget = membuffer.NewBudget(tc.budget)
			raw := []byte(`{"code":0,"data":{"aid":100,"cid":200,"subtitle":{"subtitles":[{"subtitle_url":"//aisubtitle.hdslb.com/good"}]}}}`)
			if tc.encoding == "gzip" {
				raw = zipped(raw)
			}
			r, _ := http.NewRequestWithContext(t.Context(), "GET", "https://api.bilibili.com/x/player/wbi/v2?aid=100&cid=200", nil)
			response := plugin.NewHTTPResponse(&http.Response{StatusCode: 200, Header: http.Header{"Content-Encoding": {tc.encoding}, "Etag": {"original"}}, Body: io.NopCloser(bytes.NewReader(raw))}, p.budget)
			defer response.Close()
			if err := response.SetDelivery(plugin.DeliveryStreaming); err != nil {
				t.Fatal(err)
			}
			p.observePlayer(r.Context(), "client", "", r, response)
			wire, delivery, err := plugin.TakeHTTPResponse(response)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(wire.Body)
			wire.Body.Close()
			if err != nil || !bytes.Equal(got, raw) || wire.Header.Get("Content-Encoding") != tc.encoding || wire.Header.Get("Etag") != "original" || delivery != plugin.DeliveryStreaming {
				t.Fatalf("HTTP observation changed representation: %v", err)
			}
			if (len(p.entries) == 1) != tc.observed || len(p.queue) != 0 || p.budget.Status().Used != 0 || tc.denied && p.budget.Status().Denied == 0 {
				t.Fatalf("HTTP observation ownership/admission: entries=%d budget=%+v", len(p.entries), p.budget.Status())
			}
		})
	}
}

func TestMobileSubtitleSkipsMalformedFirstTrack(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	r := dmRequest(context.Background(), 200, 1)
	r.URL.Path = dmViewPath
	r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(frame(biliwire.AppendNumber(biliwire.AppendNumber(biliwire.AppendNumber(nil, 1, 100), 2, 200), 3, 1), false)))
	bad := biliwire.AppendString(biliwire.AppendString(nil, 5, "//aisubtitle.hdslb.com/bad"), 5, "//aisubtitle.hdslb.com/duplicate")
	good := biliwire.AppendString(nil, 5, "//aisubtitle.hdslb.com/good")
	payload := nestedMessage(3, append(nestedMessage(3, bad), nestedMessage(3, good)...))
	raw := frame(zipped(payload), true)
	response := callMobile(t, p, r, func(r *http.Request) (*http.Response, error) {
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}, "Grpc-Encoding": {"gzip"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})
	got, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if !bytes.Equal(got, raw) || len(p.queue) != 0 {
		t.Fatal("mobile repeated subtitle selection changed the response or queued recognition")
	}
	observed := p.entries[p.taskKey("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})]
	if observed == nil || observed.State != stateObserved || observed.subtitleURL != "https://aisubtitle.hdslb.com/good" {
		t.Fatalf("selected ambiguous track or lost the valid one: %+v", observed)
	}
	state := p.enqueue("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200})
	if len(p.queue) != 1 || state.subtitleURL != "https://aisubtitle.hdslb.com/good" {
		t.Fatalf("explicit recognition lost the observed track: %s", state.subtitleURL)
	}
}

func TestVerificationVoucherIsRejectionAndTriggersSharedCooldown(t *testing.T) {
	for _, stage := range []string{"video_metadata", "subtitle_metadata"} {
		t.Run(stage, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			var calls atomic.Int32
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return jsonResponse(map[string]any{"code": 0, "data": map[string]any{"v_voucher": "private-voucher"}}), nil
			})}
			var out biliAPIResponse = &videoMetadataResponse{}
			if stage == "subtitle_metadata" {
				out = &playerMetadata{}
			}
			err := p.fetchBiliJSON(t.Context(), client, stage, "https://api.bilibili.com/fixture", "", out)
			detail, ok := errors.AsType[*failure](err)
			if !ok || detail.kind != "verification_required" || !detail.retryable || !strings.Contains(err.Error(), "verification (v_voucher)") || strings.Contains(err.Error(), "private-voucher") {
				t.Fatalf("wrong challenge diagnostic: %v", err)
			}
			if hint := taskRecoveryHint(taskStatus{Stage: stage, Reason: detail.kind, Error: err.Error()}); !strings.Contains(hint, "verification prompt") {
				t.Fatalf("challenge lacks a useful recovery hint: %s", hint)
			}
			err = p.fetchBiliJSON(t.Context(), client, stage, "https://api.bilibili.com/fixture", "", out)
			if detail, ok := errors.AsType[*failure](err); !ok || detail.kind != "bilibili_cooldown" || calls.Load() != 1 {
				t.Fatalf("challenge did not suppress further API requests: %v", err)
			}
			s := p.Report().(report)
			raw, _ := json.Marshal(s)
			if s.BilibiliAPI.Rejected != 1 || s.BilibiliAPI.Suppressed != 1 || bytes.Contains(raw, []byte("private-voucher")) {
				t.Fatalf("incorrect or sensitive status: %s", raw)
			}
		})
	}
}

func TestBackgroundSubtitleRejectsMismatchedVideo(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
		t.Error("model called with another video's subtitles")
		return modelResponse(`{"ads":[]}`), nil
	}, func(r *http.Request) {
		if r.URL.Hostname() == "aisubtitle.hdslb.com" {
			t.Error("downloaded another video's subtitles")
		}
	})
	original := client.Transport
	client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/x/player/wbi/v2" {
			return jsonResponse(map[string]any{"code": 0, "data": map[string]any{"aid": 100, "cid": 201, "subtitle": map[string]any{"subtitles": []subtitleTrack{{URL: "//aisubtitle.hdslb.com/fixture.json"}}}}}), nil
		}
		return original.RoundTrip(r)
	})
	startWorker(t, p, client)
	state := p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 200})
	await(t, state.done)
	if state.State != stateFailed || state.Reason != "invalid_response" || !strings.Contains(state.Error, "identifiers do not match") {
		t.Fatalf("mismatched subtitle response was accepted: %+v", state.taskStatus)
	}
}

func TestDanmakuClosedResponseIsPreserved(t *testing.T) {
	for _, state := range [][]byte{
		biliwire.AppendNumber(nil, 2, 1),
		biliwire.AppendString(nil, 2, "wrong-type"),
		biliwire.AppendNumber(biliwire.AppendNumber(nil, 2, 1), 2, 0),
	} {
		payload := append(state, nestedMessage(99, []byte("unknown field"))...)
		raw := frame(zipped(payload), true)
		response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/grpc"}, "Grpc-Encoding": {"gzip"}, "Etag": {"original"}}, Body: io.NopCloser(bytes.NewReader(raw))}
		controlled := plugin.NewHTTPResponse(response, testBodyMemory)
		if count := injectResponse(controlled, 200, 1, []timeline.Segment{{Start: 10, End: 20}}); count != 0 {
			t.Fatal("injected into a closed or ambiguous danmaku response")
		}
		response = takeResponse(t, controlled)
		got, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if !bytes.Equal(got, raw) || response.Header.Get("Etag") != "original" || response.Header.Get("Grpc-Encoding") != "gzip" {
			t.Fatal("closed response was modified")
		}
	}
}

func TestFreshSubtitleURLRecoversDownloadFailure(t *testing.T) {
	for _, tc := range []struct {
		when       string
		background bool
	}{
		{"in-flight", false}, {"after-failure", false},
		{"in-flight", true}, {"after-failure", true},
	} {
		origin := "observed/"
		if tc.background {
			origin = "background/"
		}
		t.Run(origin+tc.when, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			v := biliwire.Video{Aid: 100, CID: 200, SubtitleURL: "https://aisubtitle.hdslb.com/fixture.json?auth_key=old"}
			oldURL := v.SubtitleURL
			entered, release := make(chan struct{}), make(chan struct{})
			var modelCalls, oldCalls atomic.Int32
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
				modelCalls.Add(1)
				return modelResponse(`{"ads":[]}`), nil
			}, nil)
			original := client.Transport
			client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if tc.background && r.URL.Path == "/x/player/wbi/v2" {
					return jsonResponse(map[string]any{"code": 0, "data": map[string]any{"aid": 100, "cid": 200, "subtitle": map[string]any{"subtitles": []subtitleTrack{{URL: oldURL}}}}}), nil
				}
				if r.URL.Query().Get("auth_key") == "old" {
					oldCalls.Add(1)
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
			if tc.background {
				v.SubtitleURL = ""
			}
			state := p.enqueue("client", "", v)
			await(t, entered)
			v.SubtitleURL = oldURL
			if tc.when == "after-failure" {
				close(release)
				await(t, state.done)
				if state.State != stateFailed || !state.needsSubtitle() || p.enqueue("client", "", v) != state {
					t.Fatal("unchanged failed subtitle URL must not immediately retry")
				}
			}
			v.SubtitleURL = "https://aisubtitle.hdslb.com/fixture.json?auth_key=fresh"
			state = p.enqueue("client", "", v)
			if tc.when == "in-flight" {
				close(release)
			}
			await(t, state.done)
			if state.State != stateSuccess || modelCalls.Load() != 1 || oldCalls.Load() != 1 {
				t.Fatalf("fresh subtitle did not recover once: %+v", state.taskStatus)
			}
			v.SubtitleURL = "https://aisubtitle.hdslb.com/fixture.json?auth_key=another"
			if p.enqueue("client", "", v) != state {
				t.Fatal("fresh subtitle URL restarted a successful model result")
			}
		})
	}
}

func TestExpiredSubtitleRetryRediscoversRejectedURL(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) { return modelResponse(`{"ads":[]}`), nil }, nil)
			base := client.Transport
			var old, lookups int
			client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/expired":
					old++
					if old == 1 || status != http.StatusServiceUnavailable {
						return &http.Response{StatusCode: status, Body: http.NoBody}, nil
					}
				case "/x/player/wbi/v2":
					lookups++
				}
				return base.RoundTrip(r)
			})
			v := biliwire.Video{Aid: 100, CID: 200, SubtitleURL: "https://aisubtitle.hdslb.com/expired"}
			first := p.enqueue("client", "", v)
			p.runTask(t.Context(), client, <-p.queue)
			v.SubtitleURL = ""
			if first.Stage != "subtitle_download" || p.enqueue("client", "", v) != first || len(p.queue) != 0 {
				t.Fatal("download failure bypassed its negative cache")
			}
			first.expires = time.Now().Add(-time.Second)
			next := p.enqueue("client", "", v)
			if next == first || len(p.queue) != 1 {
				t.Fatal("expired failure did not admit a retry")
			}
			p.runTask(t.Context(), client, <-p.queue)
			wantOld, wantLookups := 1, 1
			if status == http.StatusServiceUnavailable {
				wantOld, wantLookups = 2, 0
			}
			if next.State != stateSuccess || old != wantOld || lookups != wantLookups {
				t.Fatalf("retry state=%s, old downloads=%d, metadata lookups=%d", next.State, old, lookups)
			}
		})
	}
}

func TestBVOnlySubtitleConsumedByAVDanmaku(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	bvid := bvidForAid(100)
	r, _ := http.NewRequestWithContext(t.Context(), "GET", "https://api.bilibili.com/x/player/v2?bvid="+bvid+"&cid=200", nil)
	callMobile(t, p, r, func(*http.Request) (*http.Response, error) {
		return jsonResponse(json.RawMessage(`{"code":0,"data":{"bvid":"` + bvid + `","cid":200,"subtitle":{"subtitles":[{"subtitle_url":"//aisubtitle.hdslb.com/observed"}]}}}`)), nil
	}).Body.Close()
	if len(p.entries) != 1 || len(p.queue) != 0 {
		t.Fatal("player response did not passively capture the track")
	}
	callMobile(t, p, dmRequest(t.Context(), 200, 1), nil).Body.Close()
	if len(p.queue) != 1 || len(p.entries) != 1 {
		t.Fatal("danmaku did not admit a single task for the observed video")
	}
	task := <-p.queue
	if task.key != p.taskKey("192.0.2.1", "", biliwire.Video{BVID: bvid, CID: 200}) || task.entry.AID != 100 {
		t.Fatal("BV and AV requests do not share the numeric identity")
	}
	var observed int
	client := fixtureClient(t, func(*http.Request) (*http.Response, error) { return modelResponse(`{"ads":[]}`), nil }, func(r *http.Request) {
		if r.URL.Path == "/x/player/wbi/v2" {
			t.Error("AV task queried metadata for an already observed subtitle")
		}
		if r.URL.Path == "/observed" {
			observed++
		}
	})
	p.runTask(t.Context(), client, task)
	if task.entry.State != stateSuccess || observed != 1 {
		t.Fatalf("observed track not consumed: state=%s downloads=%d", task.entry.State, observed)
	}
}

func TestDocumentedIDsAreNotTruncatedTo32Bits(t *testing.T) {
	// The archived VideoVod schema says int32, while observed mobile CIDs are
	// already larger. Retain 64-bit IDs rather than generating from that type.
	v, ok := biliwire.ParseVideoIDs(biliwire.AppendNumber(biliwire.AppendNumber(nil, 1, 111298867365120), 2, 41073378100))
	if !ok || v.Aid != 111298867365120 || v.CID != 41073378100 {
		t.Fatalf("64-bit identifiers truncated: %+v", v)
	}
}

func TestModelFailureIsNotRetriedByFreshSubtitle(t *testing.T) {
	p := newTestPlugin(t, testConfig(t))
	var calls atomic.Int32
	startWorker(t, p, fixtureClient(t, func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: 401, Header: make(http.Header), Body: http.NoBody}, nil
	}, nil))
	v := biliwire.Video{Aid: 100, CID: 200, SubtitleURL: "https://aisubtitle.hdslb.com/fixture.json?auth_key=old"}
	state := p.enqueue("client", "", v)
	await(t, state.done)
	v.SubtitleURL = "https://aisubtitle.hdslb.com/fixture.json?auth_key=fresh"
	if p.enqueue("client", "", v) != state || calls.Load() != 1 || state.needsSubtitle() || !time.Now().Before(state.expires) {
		t.Fatal("new subtitle retried an unrelated model failure")
	}
}
