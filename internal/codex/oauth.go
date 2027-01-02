// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultIssuer   = "https://auth.openai.com"
	DefaultClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
	DefaultAuthPort = 1455
)

type OAuthConfig struct {
	Issuer     string
	ClientID   string
	HTTPClient *http.Client
}

var ErrRefreshRejected = errors.New("Codex token refresh rejected")
var ErrRefreshUnavailable = errors.New("Codex token refresh unavailable")

type RefreshError struct {
	Evidence    *AuthEvidence
	Code        string
	Description string
	Status      int
	RetryAfter  time.Duration
	Cause       error
}

func (e *RefreshError) Error() string {
	detail := strings.TrimSpace(e.Code)
	if detail == "" {
		detail = strings.TrimSpace(e.Description)
	}
	if detail != "" {
		return fmt.Sprintf("%v: %s (HTTP %d)", e.Cause, detail, e.Status)
	}
	return fmt.Sprintf("%v (HTTP %d)", e.Cause, e.Status)
}

func (e *RefreshError) Unwrap() error { return e.Cause }

func (e *RefreshError) Permanent() bool {
	if e == nil {
		return false
	}
	return isPermanentOAuthCode(e.Code)
}

func isPermanentOAuthCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case AccountDeactivated, "invalid_grant",
		"refresh_token_reused",
		"refresh_token_expired",
		"refresh_token_invalidated",
		"token_revoked",
		"invalid_token",
		"unauthorized_client",
		"invalid_client",
		"access_denied",
		"post_refresh_unauthorized":
		return true
	default:
		return false
	}
}

func oauthFailure(resp *http.Response, body []byte, secrets ...string) *RefreshError {
	e := ParseAuthEvidence(resp, body, secrets...)
	cause := ErrRefreshRejected
	if e.Status >= 500 || e.Status == http.StatusTooManyRequests || e.Status == http.StatusRequestTimeout {
		cause = ErrRefreshUnavailable
	}
	return &RefreshError{Code: e.Code, Status: e.Status, Evidence: &e, RetryAfter: refreshRetryAfter(resp, time.Now()), Cause: cause}
}

func refreshRetryAfter(resp *http.Response, now time.Time) time.Duration {
	if resp == nil {
		return 0
	}
	return parseRetryAfterHeader(resp.Header.Get("Retry-After"), now)
}

func parseRetryAfterHeader(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if d := when.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

var errCrossOriginRedirect = errors.New("refusing cross-origin redirect from OAuth token endpoint")

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func rejectCrossOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > 0 && !sameOrigin(via[0].URL, req.URL) {
		return errCrossOriginRedirect
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

func oauthTokenHTTPClient(base *http.Client) *http.Client {
	var client http.Client
	if base != nil {
		client = *base
	}
	if client.Timeout == 0 {
		client.Timeout = 30 * time.Second
	}
	baseCheck := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 && !sameOrigin(via[0].URL, req.URL) {
			return errCrossOriginRedirect
		}
		if baseCheck != nil {
			return baseCheck(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &client
}

func DefaultOAuthConfig() OAuthConfig {
	return OAuthConfig{
		Issuer:     DefaultIssuer,
		ClientID:   DefaultClientID,
		HTTPClient: &http.Client{Timeout: 30 * time.Second, CheckRedirect: rejectCrossOriginRedirect},
	}
}

func NeedsRefresh(idToken, accessToken string, now time.Time) bool {
	if strings.TrimSpace(accessToken) == "" {
		return true
	}
	if accessClaims := ParseIDTokenClaims(accessToken); accessClaims.ExpiresAt != nil {
		return !accessClaims.ExpiresAt.After(now.Add(60 * time.Second))
	}
	if strings.TrimSpace(idToken) != "" && TokenExpiresWithin(idToken, now, 60*time.Second) {
		return true
	}
	return false
}

func RefreshTokens(ctx context.Context, cfg OAuthConfig, refreshToken string) (TokenData, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return TokenData{}, errors.New("missing Codex refresh token")
	}
	issuer := strings.TrimRight(cfg.Issuer, "/")
	if issuer == "" {
		issuer = DefaultIssuer
	}
	clientID := cfg.ClientID
	if clientID == "" {
		clientID = DefaultClientID
	}
	client := oauthTokenHTTPClient(cfg.HTTPClient)

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", clientID)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, issuer+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return TokenData{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return TokenData{}, err
	}
	body, err := readProviderResponse(resp)
	if err != nil {
		return TokenData{}, err
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return TokenData{}, oauthFailure(resp, body, refreshToken)
	}

	var payload struct {
		IDToken      string `json:"id_token"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return TokenData{}, fmt.Errorf("invalid Codex token refresh JSON: %w", err)
	}
	if strings.TrimSpace(payload.AccessToken) == "" {
		return TokenData{}, errors.New("Codex token refresh returned empty access_token")
	}
	newRefresh := payload.RefreshToken
	if strings.TrimSpace(newRefresh) == "" {
		newRefresh = refreshToken
	}
	claims := ParseIDTokenClaims(payload.IDToken)
	var acctIDPtr *string
	if claims.ChatGPTAccountID != "" {
		v := claims.ChatGPTAccountID
		acctIDPtr = &v
	}
	return TokenData{
		IDToken:      payload.IDToken,
		AccessToken:  payload.AccessToken,
		RefreshToken: newRefresh,
		AccountID:    acctIDPtr,
	}, nil
}

type PKCESession struct {
	AuthorizeURL string
	RedirectURI  string
	Wait         func(ctx context.Context) (TokenData, error)
	Close        func() error
}

func StartPKCELogin(cfg OAuthConfig) (*PKCESession, error) {
	issuer := strings.TrimRight(cfg.Issuer, "/")
	if issuer == "" {
		issuer = DefaultIssuer
	}
	clientID := cfg.ClientID
	if clientID == "" {
		clientID = DefaultClientID
	}
	client := oauthTokenHTTPClient(cfg.HTTPClient)

	verifier, challenge, err := generatePKCE()
	if err != nil {
		return nil, err
	}
	state, err := randomURLSafe(24)
	if err != nil {
		return nil, err
	}

	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", DefaultAuthPort))
	if err != nil {
		listener, err = net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listeners := []net.Listener{listener}
	if v6, err := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", port)); err == nil {
		listeners = append(listeners, v6)
	}
	redirectURI := fmt.Sprintf("http://localhost:%d/auth/callback", port)

	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", "openid profile email offline_access")
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("id_token_add_organizations", "true")
	q.Set("codex_cli_simplified_flow", "true")
	q.Set("state", state)
	q.Set("originator", "codex_cli_rs")
	authURL := issuer + "/oauth/authorize?" + q.Encode()

	type callbackResult struct {
		code string
		err  error
	}
	resCh := make(chan callbackResult, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/auth/callback", func(w http.ResponseWriter, r *http.Request) {
		gotState := r.URL.Query().Get("state")
		if gotState != state {
			// A stale or unsolicited callback with missing or mismatched state
			// must not terminate the active listener before the real redirect arrives.
			http.Error(w, "Invalid OAuth state; waiting for matching login callback", http.StatusBadRequest)
			return
		}
		if errParam := strings.TrimSpace(r.URL.Query().Get("error")); errParam != "" {
			http.Error(w, "OAuth authorization failed", http.StatusBadRequest)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			e := AuthEvidence{Code: identifier(errParam, state), RequestID: identifier(r.URL.Query().Get("request_id"), state)}
			select {
			case resCh <- callbackResult{err: &RefreshError{Code: e.Code, Cause: ErrRefreshRejected, Evidence: &e}}:
			default:
			}
			return
		}
		code := strings.TrimSpace(r.URL.Query().Get("code"))
		if code == "" {
			http.Error(w, "Missing authorization code", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body><h2>Codex sign-in complete</h2><p>You can close this tab and return to your terminal.</p></body></html>")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case resCh <- callbackResult{code: code}:
		default:
		}
	})

	srv := &http.Server{Handler: mux}
	for _, ln := range listeners {
		l := ln
		go func() {
			_ = srv.Serve(l)
		}()
	}

	shutdownServer := func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			_ = srv.Close()
		}
	}

	return &PKCESession{
		AuthorizeURL: authURL,
		RedirectURI:  redirectURI,
		Close: func() error {
			return srv.Close()
		},
		Wait: func(ctx context.Context) (TokenData, error) {
			defer shutdownServer()
			select {
			case <-ctx.Done():
				return TokenData{}, ctx.Err()
			case cb := <-resCh:
				if cb.err != nil {
					return TokenData{}, cb.err
				}
				return exchangeAuthorizationCode(ctx, client, issuer, clientID, redirectURI, verifier, cb.code)
			}
		},
	}, nil
}

func exchangeAuthorizationCode(ctx context.Context, client *http.Client, issuer, clientID, redirectURI, verifier, code string) (TokenData, error) {
	httpClient := oauthTokenHTTPClient(client)
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", clientID)
	form.Set("code_verifier", verifier)
	encodedForm := form.Encode()

	for attempt := 0; attempt < 2; attempt++ {
		exCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		req, err := http.NewRequestWithContext(exCtx, http.MethodPost, issuer+"/oauth/token", strings.NewReader(encodedForm))
		if err != nil {
			cancel()
			return TokenData{}, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")

		resp, err := httpClient.Do(req)
		if err != nil {
			cancel()
			return TokenData{}, err
		}
		body, err := readProviderResponse(resp)
		cancel()
		if err != nil {
			return TokenData{}, err
		}

		if resp.StatusCode == http.StatusTooManyRequests && attempt == 0 {
			wait := refreshRetryAfter(resp, time.Now())
			if wait <= 0 {
				wait = 2 * time.Second
			}
			if wait > 15*time.Second {
				wait = 15 * time.Second
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return TokenData{}, ctx.Err()
			case <-timer.C:
				continue
			}
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return TokenData{}, oauthFailure(resp, body, code, verifier)
		}

		var payload struct {
			IDToken      string `json:"id_token"`
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			return TokenData{}, fmt.Errorf("invalid Codex token response: %w", err)
		}
		if strings.TrimSpace(payload.AccessToken) == "" || strings.TrimSpace(payload.RefreshToken) == "" {
			return TokenData{}, errors.New("Codex token response missing access or refresh token")
		}
		claims := ParseIDTokenClaims(payload.IDToken)
		var acctIDPtr *string
		if claims.ChatGPTAccountID != "" {
			v := claims.ChatGPTAccountID
			acctIDPtr = &v
		}
		return TokenData{
			IDToken:      payload.IDToken,
			AccessToken:  payload.AccessToken,
			RefreshToken: payload.RefreshToken,
			AccountID:    acctIDPtr,
		}, nil
	}
	return TokenData{}, &RefreshError{Status: http.StatusTooManyRequests, Cause: ErrRefreshUnavailable}
}

func generatePKCE() (string, string, error) {
	verifier, err := randomURLSafe(48)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func randomURLSafe(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
