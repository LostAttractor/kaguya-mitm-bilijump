// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

// The index starts after moov, skips a free box, and covers two whole fragments.
func fixtureSegmentIndex(version byte) ([]byte, int) {
	box := func(kind string, payload []byte) []byte {
		data := binary.BigEndian.AppendUint32(nil, uint32(8+len(payload)))
		data = append(data, kind...)
		return append(data, payload...)
	}
	fragment := append(box("moof", nil), box("mdat", []byte{1})...)
	data := box("moov", box("mvex", nil))
	body := []byte{version, 0, 0, 0}
	body = binary.BigEndian.AppendUint32(body, 1)
	body = binary.BigEndian.AppendUint32(body, 1000)
	if version == 0 {
		body = binary.BigEndian.AppendUint32(body, 1000)
		body = binary.BigEndian.AppendUint32(body, 8)
	} else {
		body = binary.BigEndian.AppendUint64(body, 1000)
		body = binary.BigEndian.AppendUint64(body, 8)
	}
	body = binary.BigEndian.AppendUint32(body, 2)
	for range 2 {
		body = binary.BigEndian.AppendUint32(body, uint32(len(fragment)))
		body = binary.BigEndian.AppendUint32(body, 1000)
		body = binary.BigEndian.AppendUint32(body, 0)
	}
	at := len(data) + 8
	data = append(data, box("sidx", body)...)
	data = append(data, box("free", nil)...)
	data = append(data, fragment...)
	return append(data, fragment...), at
}

func TestAudioEndRequiresProbeBeforeReadingIndex(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	data, _ := fixtureSegmentIndex(1)
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	p.budget = membuffer.NewBudget(1 << 20)
	client := audioRangeClient(data)
	source := p.audioSource(client, "https://audio.bilivideo.com/fixture")
	view, err := source.fetch(t.Context(), 0, 0)
	view.Close()
	if err != nil {
		t.Fatal(err)
	}
	requests := source.requests
	_, err = p.audioEnd(t.Context(), source, "http://127.0.0.1/fixture")
	if detail, ok := errors.AsType[*failure](err); !ok || detail.kind != "audio_unavailable" {
		t.Fatalf("missing ffprobe: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := p.audioEnd(ctx, source, "http://127.0.0.1/fixture"); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
	if source.requests != requests || p.budget.Status().Used != 0 {
		t.Fatalf("unavailable probe read media or retained memory: requests=%d budget=%+v", source.requests, p.budget.Status())
	}
}

func TestAudioSegmentIndexBounds(t *testing.T) {
	for _, version := range []byte{0, 1} {
		header := 24 + 8*int(version)
		for _, change := range []string{"valid", "version", "flags", "track", "timescale", "reserved", "empty count", "count mismatch", "empty reference", "empty duration", "hierarchical", "range overflow", "offset overflow", "time overflow", "prefix only", "truncated", "split box", "unbounded box", "multiple indexes"} {
			t.Run(fmt.Sprintf("v%d/%s", version, change), func(t *testing.T) {
				data, at := fixtureSegmentIndex(version)
				switch change {
				case "version":
					data[at] = 2
				case "flags":
					data[at+1] = 1
				case "track":
					binary.BigEndian.PutUint32(data[at+4:], 0)
				case "timescale":
					binary.BigEndian.PutUint32(data[at+8:], 0)
				case "reserved":
					data[at+header-4] = 1
				case "empty count":
					binary.BigEndian.PutUint16(data[at+header-2:], 0)
				case "count mismatch":
					binary.BigEndian.PutUint16(data[at+header-2:], 3)
				case "empty reference":
					binary.BigEndian.PutUint32(data[at+header:], 0)
				case "empty duration":
					binary.BigEndian.PutUint32(data[at+header+4:], 0)
				case "hierarchical":
					binary.BigEndian.PutUint32(data[at+header:], 1<<31|17)
				case "range overflow":
					binary.BigEndian.PutUint32(data[at+header:], math.MaxInt32)
				case "offset overflow":
					if version == 0 {
						binary.BigEndian.PutUint32(data[at+16:], math.MaxUint32)
					} else {
						binary.BigEndian.PutUint64(data[at+20:], math.MaxUint64)
					}
				case "time overflow":
					binary.BigEndian.PutUint32(data[at+8:], 1)
					if version == 0 {
						binary.BigEndian.PutUint32(data[at+12:], math.MaxUint32)
					} else {
						binary.BigEndian.PutUint64(data[at+12:], math.MaxUint64)
					}
				case "prefix only":
					data = append(data, 0, 0, 0, 8, 'f', 'r', 'e', 'e')
				case "truncated":
					data = data[:len(data)-17]
				case "split box":
					binary.BigEndian.PutUint32(data[at+header:], 16)
					binary.BigEndian.PutUint32(data[at+header+12:], 18)
				case "unbounded box":
					binary.BigEndian.PutUint32(data[at+header+24+8+8:], 0)
				case "multiple indexes":
					data = append(append(bytes.Clone(data[:16]), data[16:at+header+24]...), data[16:]...)
				}
				p := newTestPlugin(t, asrTestConfig(t, "openai"))
				p.budget = membuffer.NewBudget(1 << 20)
				client := audioRangeClient(data)
				source := p.audioSource(client, "https://audio.bilivideo.com/fixture")
				view, err := source.fetch(t.Context(), 0, 0)
				view.Close()
				if err != nil {
					t.Fatal(err)
				}
				index, err := source.movieIndex(t.Context())
				if change == "valid" {
					if err != nil || index == nil || *index != (audioSegmentIndex{track: 1, end: 3 * audioSampleRate}) {
						t.Fatalf("valid offset or presentation time changed: %+v %v", index, err)
					}
				} else if err == nil {
					t.Fatal("incomplete or invalid segment index was accepted")
				}
				if p.budget.Status().Used != 0 {
					t.Fatal("segment index inspection leaked memory")
				}
			})
		}
	}
}

func TestAudioSegmentIndexBindsSelectedTrack(t *testing.T) {
	for _, id := range []string{"1", "0x1", "0x2", "", "private-probe-id"} {
		t.Run(id, func(t *testing.T) {
			dir := t.TempDir()
			script := fmt.Sprintf("#!/bin/sh\nprintf '%%s' '{\"streams\":[{\"id\":%q}]}'\n", id)
			if err := os.WriteFile(filepath.Join(dir, "ffprobe"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir)
			data, _ := fixtureSegmentIndex(1)
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			p.budget = membuffer.NewBudget(1 << 20)
			client := audioRangeClient(data)
			source := p.audioSource(client, "https://audio.bilivideo.com/fixture?private-token")
			view, err := source.fetch(t.Context(), 0, 0)
			view.Close()
			if err != nil {
				t.Fatal(err)
			}
			end, err := p.audioEnd(t.Context(), source, "http://127.0.0.1/fixture")
			if id == "1" || id == "0x1" {
				if err != nil || end != 3*audioSampleRate {
					t.Fatalf("selected track did not use its declared endpoint: %d %v", end, err)
				}
			} else if err == nil || strings.Contains(err.Error(), "private") {
				t.Fatalf("unrelated index was accepted or metadata leaked: %v", err)
			}
			if p.budget.Status().Used != 0 {
				t.Fatal("track verification leaked memory")
			}
		})
	}
}

func TestAudioEndRejectsUntrustedContainerLayout(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"missing movie", []byte{0, 0, 0, 8, 'f', 'r', 'e', 'e'}},
		{"short header", []byte("broken")},
		{"undersized box", []byte{0, 0, 0, 7, 'm', 'o', 'o', 'v'}},
		{"oversized box", []byte{255, 255, 255, 255, 'm', 'o', 'o', 'v'}},
		{"short extended size", []byte{0, 0, 0, 1, 'm', 'o', 'o', 'v'}},
		{"overflowing extended size", []byte{0, 0, 0, 1, 'm', 'o', 'o', 'v', 255, 255, 255, 255, 255, 255, 255, 255}},
		{"invalid child", []byte{0, 0, 0, 16, 'm', 'o', 'o', 'v', 0, 0, 0, 7, 't', 'r', 'a', 'k'}},
		{"fragmented movie", []byte{0, 0, 0, 16, 'm', 'o', 'o', 'v', 0, 0, 0, 8, 'm', 'v', 'e', 'x'}},
		{"fragment after movie", []byte{0, 0, 0, 8, 'm', 'o', 'o', 'v', 0, 0, 0, 8, 'm', 'o', 'o', 'f'}},
		{"bounded header walk", bytes.Repeat([]byte{0, 0, 0, 8, 'f', 'r', 'e', 'e'}, audioRangeRequests+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPlugin(t, asrTestConfig(t, "openai"))
			p.budget = membuffer.NewBudget(1 << 20)
			client := audioRangeClient(tc.data)
			source := p.audioSource(client, "https://audio.bilivideo.com/fixture")
			view, err := source.fetch(t.Context(), 0, 0)
			view.Close()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := source.movieIndex(t.Context()); err == nil {
				t.Fatal("untrusted layout was accepted as a declared endpoint")
			}
			if source.requests > audioRangeRequests || p.budget.Status().Used != 0 {
				t.Fatalf("container inspection exceeded its budget: requests=%d memory=%+v", source.requests, p.budget.Status())
			}
		})
	}
}

func TestAudioSegmentIndexManyFragmentsStaysBounded(t *testing.T) {
	const count = 600
	box := func(kind string, payload []byte) []byte {
		data := binary.BigEndian.AppendUint32(nil, uint32(8+len(payload)))
		data = append(data, kind...)
		return append(data, payload...)
	}
	fragment := append(box("moof", nil), box("mdat", []byte{1})...)
	data := box("moov", box("mvex", nil))
	body := []byte{0, 0, 0, 0}
	body = binary.BigEndian.AppendUint32(body, 1)
	body = binary.BigEndian.AppendUint32(body, 1000)
	body = binary.BigEndian.AppendUint32(body, 0)
	body = binary.BigEndian.AppendUint32(body, 0)
	body = binary.BigEndian.AppendUint32(body, count)
	for range count {
		body = binary.BigEndian.AppendUint32(body, uint32(len(fragment)))
		body = binary.BigEndian.AppendUint32(body, 2000)
		body = binary.BigEndian.AppendUint32(body, 0)
	}
	data = append(data, box("sidx", body)...)
	for range count {
		data = append(data, fragment...)
	}
	p := newTestPlugin(t, asrTestConfig(t, "openai"))
	p.budget = membuffer.NewBudget(1 << 20)
	source := p.audioSource(audioRangeClient(data), "https://audio.bilivideo.com/fixture")
	view, err := source.fetch(t.Context(), 0, 0)
	view.Close()
	if err != nil {
		t.Fatal(err)
	}
	index, err := source.movieIndex(t.Context())
	if err != nil || index == nil || *index != (audioSegmentIndex{track: 1, end: count * 2 * audioSampleRate}) {
		t.Fatalf("600-fragment sidx failed: index=%+v err=%v", index, err)
	}
	if source.requests > 20 || p.budget.Status().Used != 0 {
		t.Fatalf("600-fragment sidx issued too many requests or leaked memory: requests=%d budget=%+v", source.requests, p.budget.Status())
	}
}
