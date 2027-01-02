// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const AccountDeactivated = "account_deactivated"

// ErrAuthEvidence is a local storage failure. It says nothing about seat health.
var ErrAuthEvidence = errors.New("could not record Codex auth evidence")

// AuthEvidence contains only provider identifiers, never descriptions, response
// bodies or credentials. A 401 can reject a token without disabling the account.
type AuthEvidence struct {
	Status        int    `json:"http_status,omitempty"`
	RequestID     string `json:"request_id"`
	BodyRequestID string `json:"body_request_id,omitempty"`
	Code          string `json:"error_code"`
}

var providerIdentifier = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_:.-]{0,255}$`)

func identifier(value string, secrets ...string) string {
	if !providerIdentifier.MatchString(value) || strings.HasPrefix(value, "sk-") ||
		strings.HasPrefix(value, "eyJ") || RedactSecret(value, secrets...) != value {
		return ""
	}
	return value
}

// ReadAuthEvidenceBody discards incomplete bodies even when the prefix is
// valid JSON. Callers can still use the response status and safe header IDs.
func ReadAuthEvidenceBody(resp *http.Response, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(body)) > limit || (resp.ContentLength > 0 && int64(len(body)) != resp.ContentLength) {
		return nil, err
	}
	return body, nil
}

func readProviderResponse(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	const limit = 1 << 20
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, limit))
		return body, nil
	}
	body, err := ReadAuthEvidenceBody(resp, limit)
	if errors.Is(err, context.Canceled) {
		return nil, context.Canceled
	}
	return body, nil
}

func ParseAuthEvidence(resp *http.Response, body []byte, secrets ...string) AuthEvidence {
	e := AuthEvidence{Status: resp.StatusCode}
	for _, name := range []string{"X-Request-Id", "Request-Id", "OpenAI-Request-Id"} {
		if e.RequestID = identifier(resp.Header.Get(name), secrets...); e.RequestID != "" {
			break
		}
	}
	type fields struct {
		Type      string `json:"type"`
		Code      string `json:"code"`
		ErrorCode string `json:"error_code"`
		RequestID string `json:"request_id"`
	}
	var raw struct {
		fields
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &raw) != nil {
		return e
	}
	var nested fields
	var oauthCode string
	if len(raw.Error) > 0 && json.Unmarshal(raw.Error, &nested) != nil {
		_ = json.Unmarshal(raw.Error, &oauthCode)
	}
	bodyID := identifier(cmp.Or(raw.RequestID, nested.RequestID), secrets...)
	if e.RequestID == "" {
		e.RequestID = bodyID
	} else if bodyID != e.RequestID {
		e.BodyRequestID = bodyID
	}
	code := cmp.Or(nested.Code, nested.ErrorCode, raw.ErrorCode, raw.Code, oauthCode)
	// Legacy OAuth issuers can put a token rejection in error.type. A type
	// or descriptive message alone never establishes account deactivation.
	if code == "" && !strings.EqualFold(strings.TrimSpace(nested.Type), AccountDeactivated) && isPermanentOAuthCode(nested.Type) {
		code = nested.Type
	}
	e.Code = identifier(code, secrets...)
	return e
}

func (e AuthEvidence) Diagnosis() string {
	switch {
	case e.Code == AccountDeactivated:
		return AccountDeactivated
	case e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden:
		return "transient_auth_error"
	case e.Status >= 200 && e.Status < 300:
		return "healthy"
	case e.Status != 0 || e.Code != "":
		return "provider_error"
	default:
		return "unknown"
	}
}

type AuthEvent struct {
	AccountID string    `json:"account_id,omitempty"`
	Source    string    `json:"source"`
	At        time.Time `json:"at"`
	AuthEvidence
}

var authEventsMu sync.Mutex

func (s *Store) authEventsPath() string {
	return filepath.Join(s.SwitcherDir, "auth_events.jsonl")
}

// Serialize the evidence and removal intent before the account file changes.
// This history survives both account removal and clearing auth_status.json.
func (s *Store) RecordAuthEvent(event AuthEvent) error {
	unlock, err := lockFile(s.authEventsPath()+".lock", &authEventsMu)
	if err != nil {
		return err
	}
	defer unlock()
	f, err := os.OpenFile(s.authEventsPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(event)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// LatestAuthEvents returns historical observations, not an instruction to
// remove seats. Login failures before identity verification have no seat ID.
func (s *Store) LatestAuthEvents() (map[string]AuthEvent, error) {
	events := make(map[string]AuthEvent)
	f, err := os.Open(s.authEventsPath())
	if errors.Is(err, os.ErrNotExist) {
		return events, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var event AuthEvent
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return nil, err
		}
		if event.Source != "before_remove" {
			events[event.AccountID] = event
		}
	}
	return events, scanner.Err()
}

func (a StoredAccount) LastObservation(events map[string]AuthEvent) AuthEvent {
	e, ok := events[a.ID]
	if !ok || e.At.Before(a.CreatedAt) ||
		(a.LastRefresh != nil && e.At.Before(*a.LastRefresh)) ||
		(a.AuthStatusCheckedAt != nil && a.AuthStatusCheckedAt.After(e.At) &&
			(a.AuthStatus == AuthStatusValid || a.AuthStatus == AuthStatusQuotaExhausted)) {
		return AuthEvent{AccountID: a.ID, Source: "none"}
	}
	return e
}

// ProbeAuth issues one gated usage GET. It cannot rotate credentials, redeem
// credits, or change auth status, the active seat or the pool gate.
func (c *UsageClient) ProbeAuth(ctx context.Context, store *Store, acct StoredAccount) (AuthEvent, error) {
	now := c.now()
	if gate, status := store.OAuthGate(now); status == OAuthPoolStatusDisabled || !gate.AllowsSeat(acct, now) {
		return AuthEvent{}, ErrCodexOAuthDisabled
	}
	if acct.AuthMode != AuthModeChatGPT || strings.TrimSpace(acct.AuthData.AccessToken) == "" {
		return AuthEvent{}, ErrMissingTokens
	}
	_, status, err := c.requestUsage(ctx, nil, acct, now)
	event := AuthEvent{AccountID: acct.ID, Source: "probe", At: now.UTC(), AuthEvidence: AuthEvidence{Status: status}}
	if err != nil {
		var failure *usageFailure
		if !errors.As(err, &failure) {
			return AuthEvent{}, errors.New("no usable provider response")
		}
		event.AuthEvidence = failure.evidence
	}
	return event, store.RecordAuthEvent(event)
}

// Save is the public whole-pool replacement path. Internal token and selection
// writes keep the same roster. An explicit removal is never inferred from HTTP.
func (s *Store) logRemovals(current, next *AccountsStore) error {
	var events map[string]AuthEvent
	for _, acct := range current.Accounts {
		if acct.AuthMode != AuthModeChatGPT || next.ByID(acct.ID) != nil {
			continue
		}
		if events == nil {
			var err error
			events, err = s.LatestAuthEvents()
			if err != nil {
				return err
			}
		}
		event := acct.LastObservation(events)
		event.Source = "before_remove"
		event.At = time.Now().UTC()
		if err := s.RecordAuthEvent(event); err != nil {
			return err
		}
	}
	return nil
}
