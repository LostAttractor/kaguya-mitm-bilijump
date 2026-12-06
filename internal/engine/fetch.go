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

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
)

// Each request gets freshly constructed headers. Neither intercepted cookies
// nor a client's authorization metadata can reach the model or subtitle CDN.
func fetchJSON(ctx context.Context, client *http.Client, method, endpoint, cookie, token string, body []byte, out any) error {
	var payload io.Reader
	if body != nil {
		payload = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, payload)
	if err != nil {
		return errors.New("invalid request URL")
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Accept", "application/json")
	if req.URL.Hostname() == "api.bilibili.com" {
		req.Header.Set("Referer", "https://www.bilibili.com/")
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return transportFailure(ctx, err, "HTTP request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return httpStatusError(resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, biliwire.MaxBody+1))
	if len(data) > biliwire.MaxBody {
		return &failure{kind: "invalid_response", message: "oversized JSON response"}
	}
	if err != nil {
		return transportFailure(ctx, err, "HTTP response read failed")
	}
	if json.Unmarshal(data, out) != nil {
		return &failure{kind: "invalid_response", message: "invalid JSON response"}
	}
	return nil
}

// Preserve deadlines for retry classification, including client-level timeouts.
// Transport errors may contain signed URLs or credentials; expose only the
// caller's fixed description for other network failures.
func transportFailure(ctx context.Context, err error, message string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return errors.New(message)
}
