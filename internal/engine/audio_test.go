// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestAudioURLAndTrackSelection(t *testing.T) {
	for _, endpoint := range []string{
		"https://127.0.0.1/audio", "https://bilivideo.com.evil.test/audio", "https://evil.test/audio",
		"https://user:secret@audio.bilivideo.com/audio", "https://audio.bilivideo.com:8080/audio",
		"https://audio.bilivideo.com/audio#fragment", "file:///audio", "http://audio.bilivideo.com:80/audio",
	} {
		if _, ok := allowedAudio(endpoint); ok {
			t.Errorf("accepted unsupported audio URL %s", endpoint)
		}
	}
	if got, ok := allowedAudio("http://audio.bilivideo.cn/audio?token=signed"); !ok || got != "https://audio.bilivideo.cn/audio?token=signed" {
		t.Fatal("did not upgrade Bilibili audio to HTTPS")
	}
	tracks := []audioTrack{
		{ID: 30280, BaseURL: "https://audio.bilivideo.com/high", Bandwidth: 192000},
		{ID: 30216, BaseURL: "https://unsupported.test/low", BackupV2: []string{"//audio.bilivideo.cn/low"}, Bandwidth: 64000},
		{ID: 30250, BaseURL: "https://audio.bilivideo.com/dolby", Codecs: "ec-3", Bandwidth: 1000},
	}
	if got := selectAudio(tracks); got != "https://audio.bilivideo.cn/low" {
		t.Fatalf("incorrect audio track: %s", got)
	}
	wantCandidates := []string{"https://audio.bilivideo.cn/low", "https://audio.bilivideo.com/high"}
	if got := selectAudioCandidates(tracks); !reflect.DeepEqual(got, wantCandidates) {
		t.Fatalf("candidates=%v want=%v", got, wantCandidates)
	}
}

func TestPlaybackObservedAudioAndBackupFallback(t *testing.T) {
	audioBytes := fixtureM4A(t, 12)
	makeDashItem := func(id, bw uint64, base string, backups ...string) []byte {
		var raw []byte
		raw = biliwire.AppendNumber(raw, 1, id)
		raw = biliwire.AppendString(raw, 2, base)
		for _, b := range backups {
			raw = biliwire.AppendString(raw, 3, b)
		}
		raw = biliwire.AppendNumber(raw, 4, bw)
		return raw
	}
	vod := biliwire.AppendNumber(nil, 3, 12000)
	vod = protowire.AppendBytes(protowire.AppendTag(vod, 6, protowire.BytesType), makeDashItem(30280, 192000, "https://high.bilivideo.com/high.m4s"))
	vod = protowire.AppendBytes(protowire.AppendTag(vod, 6, protowire.BytesType), makeDashItem(30216, 64000, "https://bad.bilivideo.com/low.m4s", "https://good.bilivideo.cn/low.m4s"))
	reply := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), vod)

	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	video := biliwire.Video{Aid: 100, CID: 200}
	reqPayload := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType),
		biliwire.AppendNumber(biliwire.AppendNumber(nil, 1, video.Aid), 2, video.CID))
	playReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://grpc.biliapi.net"+playUnitePath, bytes.NewReader(frame(reqPayload, false)))
	if err != nil {
		t.Fatal(err)
	}
	playReq.Header.Set("Content-Type", "application/grpc")
	callMobile(t, p, playReq, func(r *http.Request) (*http.Response, error) {
		r.Body.Close()
		return progressResponse(reply), nil
	}).Body.Close()

	key := p.taskKey("192.0.2.1", "", video)
	task := &job{key: key, video: video, entry: &entry{AID: video.Aid, CID: video.CID}}
	got := p.observedAudioURLs(task)
	want := []string{"https://bad.bilivideo.com/low.m4s", "https://good.bilivideo.cn/low.m4s", "https://high.bilivideo.com/high.m4s"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("observed audio URLs=%v want=%v", got, want)
	}

	var playurlCalls, badCalls, goodCalls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Hostname() {
		case "api.bilibili.com":
			playurlCalls.Add(1)
			return &http.Response{StatusCode: http.StatusPreconditionFailed, Header: make(http.Header), Body: http.NoBody}, nil
		case "bad.bilivideo.com":
			badCalls.Add(1)
			return &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header), Body: http.NoBody}, nil
		case "good.bilivideo.cn":
			goodCalls.Add(1)
			return serveAudioRange(r, audioBytes), nil
		case "asr.test":
			return rawASRResponse(`{"text":"hello","segments":[{"start":0,"end":3,"text":"hello"}]}`), nil
		default:
			t.Fatalf("unexpected request host: %s", r.URL.String())
			return nil, nil
		}
	})}
	lines, err := p.transcribeAudio(t.Context(), client, task, 12, timeline.Segment{Start: 0, End: 3}, nil)
	if err != nil {
		t.Fatalf("transcribeAudio failed despite backup mirror: %v", err)
	}
	if len(lines) != 1 || playurlCalls.Load() != 0 || badCalls.Load() == 0 || goodCalls.Load() == 0 {
		t.Fatalf("unexpected calls: lines=%d playurl=%d bad=%d good=%d", len(lines), playurlCalls.Load(), badCalls.Load(), goodCalls.Load())
	}
}

func TestASROnlyFallsBackForUnavailableSubtitles(t *testing.T) {
	for _, tc := range []struct {
		name, response, want     string
		status                   int
		enabled, fallback, model bool
	}{
		{"subtitles available", "", stateSuccess, 200, true, false, true},
		{"disabled", `{"code":0,"data":{"need_login_subtitle":false,"subtitle":{"subtitles":[]}}}`, stateNoSubtitle, 200, false, false, false},
		{"missing login", `{"code":-101}`, stateFailed, 200, true, true, false},
		{"ambiguous subtitles", `{"code":0,"data":{"subtitle":{"subtitles":[]}}}`, stateFailed, 200, true, true, false},
		{"rejected", `{}`, stateRetryWait, 412, true, false, false},
		{"malformed", `{"code":0,"data":{"need_login_subtitle":false,"subtitle":{}}}`, stateFailed, 200, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testConfig(t)
			if tc.enabled {
				c = asrTestConfig(t, "openai")
			}
			p := newTestPlugin(t, c)
			var audio, model atomic.Int32
			client := fixtureClient(t, func(*http.Request) (*http.Response, error) {
				model.Add(1)
				return modelResponse(`{"ads":[]}`), nil
			}, nil)
			original := client.Transport
			client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/x/player/wbi/v2" && tc.response != "" {
					response := rawASRResponse(tc.response)
					response.StatusCode = tc.status
					return response, nil
				}
				if r.URL.Path == "/x/player/wbi/playurl" {
					audio.Add(1)
					// Audio unavailable must never become a successful no-ad result.
					return rawASRResponse(`{"code":0,"data":{"dash":{"audio":[]}}}`), nil
				}
				return original.RoundTrip(r)
			})
			startWorker(t, p, client)
			state := p.enqueue("client", "SESSDATA=secret-session", biliwire.Video{Aid: 100, CID: 200})
			await(t, state.done)
			if state.State != tc.want || (audio.Load() > 0) != tc.fallback || (model.Load() > 0) != tc.model {
				t.Fatalf("unexpected fallback: status=%+v audio=%d model=%d", state.taskStatus, audio.Load(), model.Load())
			}
		})
	}
}

func TestAudioMetadataRejectsWrongVideoAndPreview(t *testing.T) {
	fixture := audioMetadataFixture()
	raw, err := io.ReadAll(fixture.Body)
	fixture.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	timelength := fmt.Sprintf(`"timelength":%d`, fixtureDuration*1000)
	// Every case keeps a usable audio track. Otherwise a later "no audio"
	// failure would hide broken identifier, preview or duration validation.
	for _, tc := range []struct {
		name, from, to string
		ok             bool
	}{
		{"missing code", `"code":0,`, "", false},
		{"wrong AID", `"aid":100`, `"aid":101`, false},
		{"wrong CID", `"cid":200`, `"cid":201`, false},
		{"preview", `"dash":`, `"is_preview":1,"dash":`, false},
		{"wrong duration", timelength, `"timelength":30000`, false},
		{"zero duration", timelength, `"timelength":0`, false},
		{"negative duration", timelength, `"timelength":-1`, false},
		{"valid", timelength, timelength, true},
		{"omitted duration", timelength + ",", ``, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := strings.Replace(string(raw), tc.from, tc.to, 1)
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			task := &job{video: biliwire.Video{Aid: 100, CID: 200}, entry: &entry{AID: 100, CID: 200}}
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return rawASRResponse(response), nil })}
			if _, err := p.audioURL(t.Context(), client, task, fixtureDuration); (err == nil) != tc.ok {
				t.Errorf("metadata validation: err=%v want success=%t", err, tc.ok)
			}
		})
	}
}
