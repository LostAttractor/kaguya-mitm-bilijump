// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const googleUserCredentialFixture = `{"type":"authorized_user","client_id":"client.apps.googleusercontent.com","client_secret":"client-secret","refresh_token":"refresh-1","token_uri":"https://untrusted.test/token"}`

func TestGoogleOAuthIdentity(t *testing.T) {
	first, err := parseGoogleCredentials(googleUserCredentialFixture)
	if err != nil {
		t.Fatal(err)
	}
	withToken := strings.TrimSuffix(googleUserCredentialFixture, "}") + `,"access_token":"short-lived","expiry":"1970-01-01T00:00:00Z"}`
	same, err := parseGoogleCredentials(withToken)
	if err != nil || same.cacheID != first.cacheID {
		t.Fatalf("transient token changed OAuth identity: %v", err)
	}
	other, err := parseGoogleCredentials(strings.Replace(googleUserCredentialFixture, "refresh-1", "refresh-2", 1))
	if err != nil || other.cacheID == first.cacheID {
		t.Fatalf("different refresh credentials share an identity: %v", err)
	}
	for _, invalid := range []string{
		`{"type":"external_account","credential_source":"secret-leak"}`,
		`{"type":"authorized_user","client_id":"secret-leak"}`,
		`{"type":"service_account","client_email":"secret-leak","private_key":"invalid"}`,
		`{"type":"service_account","type":"authorized_user","refresh_token":"secret-leak"}`,
	} {
		credentials, err := parseGoogleCredentials(invalid)
		if credentials != nil || err == nil || strings.Contains(err.Error(), "secret-leak") {
			t.Fatal("invalid credentials were accepted or leaked in an error")
		}
	}
}

func googleServiceCredentialFixture(t *testing.T) (string, *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]string{
		"type": "service_account", "client_email": "fixture@project.iam.gserviceaccount.com", "private_key_id": "test-key",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), "token_uri": "https://untrusted.test/token",
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw), &key.PublicKey
}

func googleOAuthPlugin(t *testing.T, credentials string) *bilijump {
	t.Helper()
	c := asrTestConfig(t, "google_cloud")
	c.ASRAPIKey = ""
	c.ASRGoogleCredentialsEnv = "BILIJUMP_GOOGLE_CREDENTIALS_TEST"
	t.Setenv(c.ASRGoogleCredentialsEnv, credentials)
	return newTestPlugin(t, c)
}

func TestGoogleOAuthASR(t *testing.T) {
	service, publicKey := googleServiceCredentialFixture(t)
	for _, tc := range []struct{ mode, credentials string }{{"user", googleUserCredentialFixture}, {"service account", service}} {
		t.Run(tc.mode, func(t *testing.T) {
			p := googleOAuthPlugin(t, tc.credentials)
			var refreshes atomic.Int32
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				if req.URL.String() == p.conf.ASRAPIURL {
					if req.Header.Get("Authorization") != "Bearer refreshed-token" || req.Header.Get("x-goog-user-project") != "fixture" {
						t.Error("recognize did not use the refreshed credential and quota project")
					}
					return rawASRResponse(`{"results":[{"alternatives":[{"words":[{"word":"hi","startOffset":"0s","endOffset":"1s"}]}]}]}`), nil
				}
				i := refreshes.Add(1)
				if req.URL.String() != googleOAuthTokenURL || req.Method != http.MethodPost || req.Header.Get("Authorization") != "" || req.Header.Get("x-goog-user-project") != "" {
					t.Error("unexpected OAuth exchange destination, method or headers")
				}
				if err := req.ParseForm(); err != nil {
					t.Errorf("invalid token request form: %v", err)
				}
				if tc.mode == "user" {
					refresh := "refresh-1"
					if i > 1 {
						refresh = "refresh-rotated"
					}
					if req.Form.Get("grant_type") != "refresh_token" || req.Form.Get("refresh_token") != refresh || req.Form.Get("client_id") != "client.apps.googleusercontent.com" || req.Form.Get("client_secret") != "client-secret" {
						t.Error("invalid authorized_user refresh request")
					}
				} else if req.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" || !validGoogleFixtureAssertion(req.Form.Get("assertion"), publicKey) {
					t.Error("invalid service_account JWT assertion")
				}
				return rawASRResponse(`{"access_token":"refreshed-token","refresh_token":"refresh-rotated","token_type":"Bearer","expires_in":3600}`), nil
			})}
			var workers sync.WaitGroup
			for range 5 {
				workers.Go(func() {
					if token, err := p.googleAccessToken(t.Context(), client); err != nil || token != "refreshed-token" {
						t.Errorf("concurrent token fetch failed: %v", err)
					}
				})
			}
			workers.Wait()
			if refreshes.Load() != 1 {
				t.Fatal("concurrent callers did not share one token refresh")
			}
			p.googleOAuth.token.expiry = time.Now().Add(-time.Second)
			lines, err := transcribeFixture(t, p, t.Context(), client)
			if err != nil || len(lines) != 1 || lines[0].Content != "hi" || refreshes.Load() != 2 {
				t.Fatalf("expired credential did not refresh before recognition: lines=%v, refreshes=%d, err=%v", lines, refreshes.Load(), err)
			}
		})
	}
}

func validGoogleFixtureAssertion(assertion string, key *rsa.PublicKey) bool {
	signed, signature, ok := strings.CutLast(assertion, ".")
	if !ok {
		return false
	}
	_, payload, ok := strings.Cut(signed, ".")
	if !ok {
		return false
	}
	claims, err := base64.RawURLEncoding.DecodeString(payload)
	var got struct {
		Issuer   string `json:"iss"`
		Audience string `json:"aud"`
		Scope    string `json:"scope"`
	}
	if err != nil || json.Unmarshal(claims, &got) != nil || got.Issuer != "fixture@project.iam.gserviceaccount.com" || got.Audience != googleOAuthTokenURL || got.Scope != googleOAuthScope {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(signature)
	digest := sha256.Sum256([]byte(signed))
	return err == nil && rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig) == nil
}

func TestGoogleOAuthCanceledRefreshDoesNotPoisonLaterTask(t *testing.T) {
	service, _ := googleServiceCredentialFixture(t)
	for _, tc := range []struct{ mode, credentials string }{{"user", googleUserCredentialFixture}, {"service account", service}} {
		t.Run(tc.mode, func(t *testing.T) {
			p := googleOAuthPlugin(t, tc.credentials)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				calls++
				if calls == 1 {
					cancel()
					if req.Context().Err() == nil {
						t.Error("OAuth request was not bound to the task context")
					}
					return nil, context.Canceled
				}
				return rawASRResponse(`{"access_token":"fresh","token_type":"Bearer","expires_in":3600}`), nil
			})}
			if _, err := p.googleAccessToken(ctx, client); !errors.Is(err, context.Canceled) {
				t.Fatalf("OAuth exchange did not surface task cancellation: %v", err)
			}
			if token, err := p.googleAccessToken(t.Context(), client); err != nil || token != "fresh" || calls != 2 {
				t.Fatalf("prior cancellation poisoned refresh: calls=%d, err=%v", calls, err)
			}
		})
	}
}

func TestGoogleOAuthExchangeFailure(t *testing.T) {
	service, _ := googleServiceCredentialFixture(t)
	for _, tc := range []struct{ mode, credentials string }{{"user", googleUserCredentialFixture}, {"service account", service}} {
		t.Run(tc.mode, func(t *testing.T) {
			p := googleOAuthPlugin(t, tc.credentials)
			for _, tc := range []struct {
				name string
				code int
				kind string
			}{{"transport timeout", 0, "timeout"}, {"redirect", 307, "http_error"}, {"forbidden", 403, "asr_auth"}, {"rate limited", 429, "rate_limited"}, {"no expiry", 200, "invalid_response"}} {
				t.Run(tc.name, func(t *testing.T) {
					client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						defer req.Body.Close()
						if req.URL.String() != googleOAuthTokenURL {
							t.Fatal("refresh followed redirect to an untrusted host")
						}
						if tc.code == 0 {
							return nil, context.DeadlineExceeded
						}
						resp := rawASRResponse(`{"access_token":"secret-leak","token_type":"Bearer"}`)
						resp.StatusCode = tc.code
						if tc.code == 307 {
							resp.Header.Set("Location", "https://untrusted.test/steal")
						}
						return resp, nil
					})}
					_, err := p.googleAccessToken(t.Context(), client)
					if err == nil || strings.Contains(err.Error(), "secret-leak") {
						t.Fatal("exchange failure was lost or leaked secret content")
					}
					detail, ok := errors.AsType[*failure](requestFailure("transcription", err, ""))
					if !ok || detail.kind != tc.kind {
						t.Fatalf("exchange failure misclassified: %v", err)
					}
					if detail.kind == "asr_auth" && !strings.Contains(taskRecoveryHint(taskStatus{Reason: detail.kind, TranscriptSource: "google_cloud"}), "asr_google_credentials_env") {
						t.Fatal("authentication hint omitted the Google Cloud credentials setting")
					}
				})
			}
		})
	}
}
