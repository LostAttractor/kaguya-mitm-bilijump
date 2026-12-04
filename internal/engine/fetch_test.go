// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

type failingBody struct {
	err    error
	closed bool
}

type deadlineBody struct{ ctx context.Context }

func (b deadlineBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (deadlineBody) Close() error { return nil }

func (b *failingBody) Read([]byte) (int, error) { return 0, b.err }

func (b *failingBody) Close() error {
	b.closed = true
	return nil
}

func TestResponseReadFailuresRemainRetriable(t *testing.T) {
	for _, api := range []string{"json", "transcription", "audio"} {
		for _, cause := range []error{context.DeadlineExceeded, errors.New("connection reset at private-token")} {
			t.Run(api+"/"+cause.Error(), func(t *testing.T) {
				body := &failingBody{err: cause}
				client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					if api == "audio" {
						return &http.Response{StatusCode: http.StatusPartialContent, Header: http.Header{"Content-Range": {"bytes 0-0/8"}}, ContentLength: 1, Body: body}, nil
					}
					return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
				})}
				p := newTestPlugin(t, asrTestConfig(t, "openai"))
				var err error
				switch api {
				case "json":
					var result map[string]any
					err = fetchJSON(t.Context(), client, "GET", "https://model.test/", "", "", nil, &result)
				case "transcription":
					_, err = transcribeFixture(t, p, t.Context(), client)
				case "audio":
					_, err = p.audioSource(client, "https://audio.bilivideo.com/fixture.m4a").fetch(t.Context(), 0, 0)
				}
				if err == nil || !body.closed {
					t.Fatalf("read failure or body close lost: err=%v closed=%v", err, body.closed)
				}
				failure, ok := errors.AsType[*failure](requestFailure(api, err, ""))
				want := "request_error"
				if errors.Is(cause, context.DeadlineExceeded) {
					want = "timeout"
				}
				if !ok || !failure.retryable || failure.kind != want || strings.Contains(failure.message, "private-token") {
					t.Fatalf("unexpected read-failure classification: %+v", failure)
				}
			})
		}
	}
}
