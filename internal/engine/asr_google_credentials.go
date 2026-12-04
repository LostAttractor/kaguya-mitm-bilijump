// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"cmp"
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/jwt"
)

const (
	googleOAuthTokenURL = "https://oauth2.googleapis.com/token"
	googleOAuthScope    = "https://www.googleapis.com/auth/cloud-platform"
)

type googleCredentials struct {
	cacheID                              string
	clientID, clientSecret, refreshToken string
	serviceAccount                       *jwt.Config
}

func parseGoogleCredentials(raw string) (*googleCredentials, error) {
	var input struct {
		Type         string `json:"type"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		RefreshToken string `json:"refresh_token"`
		ClientEmail  string `json:"client_email"`
		PrivateKeyID string `json:"private_key_id"`
		PrivateKey   string `json:"private_key"`
	}
	if len(raw) > 16<<10 || json.Unmarshal([]byte(raw), &input) != nil {
		return nil, errors.New("invalid Google OAuth credential JSON")
	}
	var credentials googleCredentials
	var identity []string
	switch input.Type {
	case "authorized_user":
		if input.ClientID == "" || input.ClientSecret == "" || input.RefreshToken == "" {
			return nil, errors.New("Google authorized_user credential requires client_id, client_secret and refresh_token")
		}
		credentials.clientID, credentials.clientSecret, credentials.refreshToken = input.ClientID, input.ClientSecret, input.RefreshToken
		identity = []string{input.Type, input.ClientID, input.RefreshToken}
	case "service_account":
		block, _ := pem.Decode([]byte(input.PrivateKey))
		if block == nil || strings.TrimSpace(input.ClientEmail) == "" {
			return nil, errors.New("Google service_account credential requires client_email and an RSA private key")
		}
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			key, _ = x509.ParsePKCS1PrivateKey(block.Bytes)
		}
		privateKey, ok := key.(*rsa.PrivateKey)
		if !ok || privateKey == nil || privateKey.N.BitLen() < 2048 {
			return nil, errors.New("Google service_account credential requires a valid RSA private key of at least 2048 bits")
		}
		credentials.serviceAccount = &jwt.Config{
			Email: input.ClientEmail, PrivateKey: block.Bytes, PrivateKeyID: input.PrivateKeyID,
			TokenURL: googleOAuthTokenURL, Scopes: []string{googleOAuthScope},
		}
		identity = []string{input.Type, input.ClientEmail, hex.EncodeToString(x509.MarshalPKCS1PublicKey(&privateKey.PublicKey))}
	default:
		return nil, errors.New("Google OAuth credential type must be authorized_user or service_account")
	}
	material, err := json.Marshal(identity)
	if err != nil {
		return nil, errors.New("invalid Google OAuth credential identity")
	}
	digest := sha256.Sum256(material)
	credentials.cacheID = hex.EncodeToString(digest[:])
	return &credentials, nil
}

type googleOAuthState struct {
	mu      sync.Mutex
	token   googleOAuthToken
	pending *googleOAuthRefresh
}

type googleOAuthToken struct {
	accessToken, refreshToken string
	expiry                    time.Time
}

type googleOAuthRefresh struct {
	done        chan struct{}
	accessToken string
	err         error
	interrupted bool
}

func (p *bilijump) googleAccessToken(ctx context.Context, client *http.Client) (string, error) {
	state, credentials := &p.googleOAuth, p.conf.googleCredentials
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		state.mu.Lock()
		if state.token.expiry.After(time.Now().Add(30 * time.Second)) {
			token := state.token.accessToken
			state.mu.Unlock()
			return token, nil
		}
		if pending := state.pending; pending != nil {
			state.mu.Unlock()
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-pending.done:
				if pending.interrupted {
					continue
				}
				return pending.accessToken, pending.err
			}
		}
		pending := &googleOAuthRefresh{done: make(chan struct{})}
		state.pending = pending
		refreshToken := cmp.Or(state.token.refreshToken, credentials.refreshToken)
		state.mu.Unlock()

		token, err := credentials.refresh(ctx, client, refreshToken)
		state.mu.Lock()
		if err == nil {
			state.token = token
		}
		pending.accessToken, pending.err = token.accessToken, err
		pending.interrupted = err != nil && ctx.Err() != nil
		state.pending = nil
		close(pending.done)
		state.mu.Unlock()
		return token.accessToken, err
	}
}

func (c *googleCredentials) refresh(ctx context.Context, client *http.Client, refreshToken string) (googleOAuthToken, error) {
	if client.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, client.Timeout)
		defer cancel()
	}
	transport := &googleOAuthTransport{ctx: ctx, base: cmp.Or(client.Transport, http.DefaultTransport)}
	isolated := *client
	isolated.Transport = transport
	isolated.Timeout = 0
	isolated.Jar = nil
	isolated.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &isolated)
	var source oauth2.TokenSource
	if c.serviceAccount != nil {
		source = c.serviceAccount.TokenSource(ctx)
	} else {
		config := oauth2.Config{
			ClientID: c.clientID, ClientSecret: c.clientSecret,
			Endpoint: oauth2.Endpoint{TokenURL: googleOAuthTokenURL, AuthStyle: oauth2.AuthStyleInParams},
		}
		source = config.TokenSource(ctx, &oauth2.Token{RefreshToken: refreshToken})
	}
	token, err := source.Token()
	if err != nil {
		if ctx.Err() != nil {
			return googleOAuthToken{}, ctx.Err()
		}
		if remote, ok := errors.AsType[*oauth2.RetrieveError](err); ok && remote.Response != nil && remote.Response.StatusCode >= 300 {
			return googleOAuthToken{}, httpStatusError(remote.Response.StatusCode)
		}
		return googleOAuthToken{}, transportFailure(ctx, cmp.Or(transport.err, err), "Google OAuth token exchange failed")
	}
	if token.AccessToken == "" || strings.ContainsAny(token.AccessToken, "\r\n\t ") || !strings.EqualFold(token.Type(), "Bearer") || !time.Now().Before(token.Expiry) {
		return googleOAuthToken{}, &failure{kind: "invalid_response", message: "invalid Google OAuth token response"}
	}
	return googleOAuthToken{token.AccessToken, cmp.Or(token.RefreshToken, refreshToken), token.Expiry}, nil
}

type googleOAuthTransport struct {
	ctx  context.Context
	base http.RoundTripper
	err  error
}

func (t *googleOAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// The JWT token source's PostForm does not attach the context or preserve the transport error.
	resp, err := t.base.RoundTrip(req.WithContext(t.ctx))
	t.err = err
	return resp, err
}
