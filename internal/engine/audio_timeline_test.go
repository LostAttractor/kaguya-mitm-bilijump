// SPDX-License-Identifier: AGPL-3.0-only

package engine

import (
	"bytes"
	"encoding/binary"
	"encoding/json/v2"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"example.com/dae-mitm-bilijump/internal/timeline"
	"github.com/daeuniverse/dae/pkg/membuffer"
)

func fixtureAudioClock(t *testing.T, rate int, duration float64, clock, flags string) []byte {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("real timestamp integration test requires ffmpeg")
	}
	path := filepath.Join(t.TempDir(), "clock.m4a")
	cmd := exec.CommandContext(t.Context(), ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", fmt.Sprintf("aevalsrc=0.3*sin(2*PI*(440+440*(floor(t/3)-4*floor(t/12)))*t):s=%d:d=%g", rate, duration),
		"-af", "asetpts="+clock, "-ac", "2", "-c:a", "aac", "-threads", "1", "-movflags", flags, path)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate timestamp fixture: %v: %s", err, output)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Decode sequentially on the media clock, without the production seek/crop path.
func referenceAudioClock(t *testing.T, data []byte) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-copyts",
		"-i", "pipe:0", "-af", "aresample=16000:async=1:first_pts=0:min_comp=0:min_hard_comp=0",
		"-ac", "1", "-ar", "16000", "-f", "s16le", "pipe:1")
	cmd.Stdin = bytes.NewReader(data)
	pcm, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return pcm
}

func TestSliceAudioMediaClock(t *testing.T) {
	for _, tc := range []struct {
		name, clock string
		duration    float64
	}{
		{"packet_duration_1023", "PTS*1023/1024", 12},
		{"accumulated_timestamp_drift", "PTS*1023/1024", 120},
		{"positive_origin", "PTS+0.25/TB", 12},
		{"negative_origin", "PTS-0.25/TB", 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := fixtureAudioClock(t, 48000, tc.duration, tc.clock, "+faststart")
			reference := referenceAudioClock(t, data)
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			p.budget = membuffer.NewBudget(64 << 20)
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) { return serveAudioRange(r, data), nil })}
			windows := []timeline.Segment{{End: 0.1}, {Start: 0.0125, End: 1.1}, {Start: 2.875, End: 3.125}, {Start: 5.8, End: 6.2}, {Start: 8.8, End: 9.2}, {Start: 10.1, End: 11.2}}
			if tc.duration > 12 {
				windows = append(windows, timeline.Segment{Start: 110.8, End: 111.2}, timeline.Segment{Start: 116.8, End: 117.2})
			}
			for _, window := range windows {
				view, err := p.sliceAudio(t.Context(), client, "https://audio.bilivideo.com/fixture", window)
				if err != nil {
					t.Fatalf("window %+v: %v", window, err)
				}
				assertSliceWAV(t, view.Bytes(), window.End-window.Start, 0)
				at := int(math.Round(window.Start*audioSampleRate)) * 2
				got := view.Bytes()[44:]
				want := reference[at : at+len(got)]
				crossing := func(pcm []byte, i int) bool {
					return int16(binary.LittleEndian.Uint16(pcm[2*(i-1):])) <= 0 && int16(binary.LittleEndian.Uint16(pcm[2*i:])) > 0
				}
				// Fractional AAC seeks may change resampling phase by less than a sample.
				// Match waveform timestamps in both directions, including tone transitions.
				for _, pair := range []struct{ actual, expected []byte }{{got, want}, {want, got}} {
					for i := 2; i < len(got)/2-2; i++ {
						if crossing(pair.actual, i) && !crossing(pair.expected, i-1) && !crossing(pair.expected, i) && !crossing(pair.expected, i+1) {
							t.Errorf("window %+v moved a media-clock marker at sample %d", window, i)
							break
						}
					}
				}
				view.Close()
			}
			if p.budget.Status().Used != 0 {
				t.Fatal("timestamp slicing leaked memory")
			}
		})
	}
}

const indexedAudioLayout = "+empty_moov+frag_every_frame+default_base_moof+global_sidx+skip_trailer"

func TestSliceAudioVerifiedTailSilence(t *testing.T) {
	for _, tc := range []struct {
		name, flags, clock string
		rate               int
		end                float64
	}{
		{"movie_44100", "+faststart", "PTS", 44100, 8},
		{"movie_48000", "+faststart", "PTS", 48000, 8},
		{"sidx_44100", indexedAudioLayout, "PTS", 44100, 9},
		{"sidx_48000", indexedAudioLayout, "PTS", 48000, 9},
		{"sidx_nonzero_origin", indexedAudioLayout, "PTS+0.25/TB", 48000, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := exec.LookPath("ffprobe"); err != nil {
				t.Skip("verified EOF test requires ffprobe")
			}
			data := fixtureAudioClock(t, tc.rate, 7.99, tc.clock, tc.flags)
			reference := referenceAudioClock(t, data)
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			p.budget = membuffer.NewBudget(64 << 20)
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) { return serveAudioRange(r, data), nil })}
			for _, window := range []timeline.Segment{{End: tc.end}, {Start: 7, End: tc.end}} {
				view, err := p.sliceAudio(t.Context(), client, "https://audio.bilivideo.com/fixture", window)
				if err != nil {
					t.Fatal(err)
				}
				assertSliceWAV(t, view.Bytes(), window.End-window.Start, 0)
				at := int(window.Start*audioSampleRate) * 2
				prefix := reference[at:]
				pcm := view.Bytes()[44:]
				if !bytes.Equal(pcm[:len(prefix)], prefix) || !bytes.Equal(pcm[len(prefix):], make([]byte, len(pcm)-len(prefix))) {
					t.Error("verified EOF changed audio or did not append silence")
				}
				view.Close()
			}
			if p.budget.Status().Used != 0 {
				t.Fatal("EOF verification leaked memory")
			}
		})
	}
}

func TestSliceAudioRequiresVerifiedEndpoint(t *testing.T) {
	data := fixtureAudioClock(t, 48000, 7.99, "PTS", "+faststart")
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, probe string }{
		{"missing ffprobe", ""},
		{"failed ffprobe", "exit 1"},
		{"invalid metadata", "printf '%s' 'private-probe-output'"},
		{"unreached endpoint", `printf '%s' '{"streams":[{"start_pts":0,"duration_ts":384000,"time_base":"1/48000","nb_frames":"376"}]}'`},
		{"unknown sample table", `printf '%s' '{"streams":[{"start_pts":0,"duration_ts":383520,"time_base":"1/48000"}]}'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Symlink(ffmpeg, filepath.Join(dir, "ffmpeg")); err != nil {
				t.Fatal(err)
			}
			if tc.probe != "" {
				if err := os.WriteFile(filepath.Join(dir, "ffprobe"), []byte("#!/bin/sh\n"+tc.probe+"\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", dir)
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			p.budget = membuffer.NewBudget(64 << 20)
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) { return serveAudioRange(r, data), nil })}
			view, err := p.sliceAudio(t.Context(), client, "https://audio.bilivideo.com/fixture?private-token", timeline.Segment{End: 1})
			view.Close()
			if err != nil {
				t.Fatalf("complete window unnecessarily required ffprobe: %v", err)
			}
			view, err = p.sliceAudio(t.Context(), client, "https://audio.bilivideo.com/fixture?private-token", timeline.Segment{End: 8})
			view.Close()
			if err == nil || strings.Contains(err.Error(), "private") || p.budget.Status().Used != 0 {
				t.Fatalf("unverified EOF succeeded or exposed data: %v, memory=%+v", err, p.budget.Status())
			}
		})
	}
}

func TestSliceAudioRejectsTruncatedEOF(t *testing.T) {
	for _, tc := range []struct{ name, flags string }{
		{"movie", "+faststart"},
		{"unindexed_fragments", "+empty_moov+frag_every_frame+default_base_moof"},
		{"indexed_fragments", indexedAudioLayout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := fixtureAudioClock(t, 48000, 8, "PTS", tc.flags)
			if tc.flags != "+faststart" {
				var last int
				for at := 0; at+8 <= len(data); {
					size := int(binary.BigEndian.Uint32(data[at:]))
					if size < 8 || size > len(data)-at {
						t.Fatal("unexpected fixture box")
					}
					if string(data[at+4:at+8]) == "moof" {
						last = at
					}
					at += size
				}
				if last == 0 {
					t.Fatal("fixture has no fragments")
				}
				data = data[:last]
			} else {
				if _, err := exec.LookPath("ffprobe"); err != nil {
					t.Skip("packet-boundary truncation test requires ffprobe")
				}
				cmd := exec.CommandContext(t.Context(), "ffprobe", "-v", "error", "-show_packets", "-show_entries", "packet=pos", "-of", "json", "-i", "pipe:0")
				cmd.Stdin = bytes.NewReader(data)
				raw, err := cmd.Output()
				var info struct {
					Packets []struct {
						Pos string `json:"pos"`
					} `json:"packets"`
				}
				if err != nil || json.Unmarshal(raw, &info) != nil || len(info.Packets) < 3 {
					t.Fatal("could not locate fixture packets")
				}
				end, err := strconv.Atoi(info.Packets[len(info.Packets)-3].Pos)
				if err != nil {
					t.Fatal(err)
				}
				data = data[:end]
			}
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			p.budget = membuffer.NewBudget(64 << 20)
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) { return serveAudioRange(r, data), nil })}
			view, err := p.sliceAudio(t.Context(), client, "https://audio.bilivideo.com/fixture", timeline.Segment{End: 9})
			view.Close()
			if err == nil || p.budget.Status().Used != 0 {
				t.Fatalf("truncated media became successful coverage: %v, memory=%+v", err, p.budget.Status())
			}
		})
	}
}
