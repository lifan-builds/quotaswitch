// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/usage"
)

const (
	AuthStatusValid          = "valid"
	AuthStatusExpired        = "expired"
	AuthStatusInvalid        = "invalid"
	AuthStatusTransient      = "transient"
	AuthStatusQuotaExhausted = "quota_exhausted"

	defaultRateLimitBackoff = 30 * time.Second
	defaultTransientBackoff = 15 * time.Second
	maxTransientBackoff     = 5 * time.Minute
)

var ErrIdentityMismatch = errors.New("Codex OAuth account or workspace identity mismatch")

func authTokenFingerprint(refreshToken string) string {
	trimmed := strings.TrimSpace(refreshToken)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:16])
}

func transientBackoffDuration(failures int) time.Duration {
	if failures <= 1 {
		return defaultTransientBackoff
	}
	shift := failures - 1
	if shift > 6 {
		shift = 6
	}
	d := defaultTransientBackoff << shift
	if d > maxTransientBackoff {
		return maxTransientBackoff
	}
	return d
}

// AuthStatusForError maps a completed provider check error to a persistent
// OAuth auth state using the current wall clock.
func AuthStatusForError(err error) (status, reason string, retryAt *time.Time) {
	return AuthStatusForErrorAt(err, time.Now().UTC())
}

// AuthStatusForErrorAt maps a completed provider check error to a persistent
// OAuth auth state. Quota exhaustion stays healthy and is classified via
// AuthStatusForUsage instead.
func AuthStatusForErrorAt(err error, now time.Time) (status, reason string, retryAt *time.Time) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if err == nil {
		return AuthStatusValid, "OAuth healthy", nil
	}
	if errors.Is(err, ErrIdentityMismatch) {
		return AuthStatusInvalid, "recovery rejected: account or workspace identity mismatch", nil
	}
	var refreshErr *RefreshError
	if errors.As(err, &refreshErr) {
		if errors.Is(refreshErr, ErrRefreshRejected) {
			reason = "relogin required"
			detail := strings.TrimSpace(refreshErr.Code)
			if detail == "" {
				detail = strings.TrimSpace(refreshErr.Description)
			}
			if detail != "" {
				reason += ": " + detail
			} else if refreshErr.Status > 0 {
				reason += fmt.Sprintf(": HTTP %d", refreshErr.Status)
			}
			return AuthStatusInvalid, reason, nil
		}
		wait := refreshErr.RetryAfter
		if wait <= 0 {
			if refreshErr.Status == http.StatusTooManyRequests {
				wait = defaultRateLimitBackoff
			} else {
				wait = defaultTransientBackoff
			}
		}
		t := now.Add(wait).UTC()
		retryAt = &t
		if refreshErr.Status == http.StatusTooManyRequests {
			reason = fmt.Sprintf("rate limited (HTTP 429); retry after %s", t.Format(time.RFC3339))
		} else if refreshErr.Status > 0 {
			reason = fmt.Sprintf("refresh temporarily unavailable (HTTP %d); retry after %s", refreshErr.Status, t.Format(time.RFC3339))
		} else {
			reason = fmt.Sprintf("refresh temporarily unavailable; retry after %s", t.Format(time.RFC3339))
		}
		return AuthStatusTransient, reason, retryAt
	}
	if errors.Is(err, ErrRefreshUnavailable) {
		t := now.Add(defaultTransientBackoff).UTC()
		return AuthStatusTransient, fmt.Sprintf("refresh temporarily unavailable; retry after %s", t.Format(time.RFC3339)), &t
	}
	if errors.Is(err, ErrRefreshRejected) {
		return AuthStatusInvalid, "relogin required: refresh token rejected", nil
	}
	if errors.Is(err, ErrMissingTokens) || errors.Is(err, usage.ErrMissingAuth) {
		return AuthStatusInvalid, "relogin required: missing OAuth tokens", nil
	}
	var httpErr *usage.HTTPError
	if errors.As(err, &httpErr) {
		if httpErr.Status == http.StatusTooManyRequests {
			wait := httpErr.RetryAfter
			if wait <= 0 {
				wait = defaultRateLimitBackoff
			}
			t := now.Add(wait).UTC()
			return AuthStatusTransient, fmt.Sprintf("rate limited (HTTP 429); retry after %s", t.Format(time.RFC3339)), &t
		}
		if httpErr.Status >= 500 || httpErr.Status == http.StatusRequestTimeout {
			t := now.Add(defaultTransientBackoff).UTC()
			return AuthStatusTransient, fmt.Sprintf("provider HTTP %d; retry after %s", httpErr.Status, t.Format(time.RFC3339)), &t
		}
		if httpErr.Status == http.StatusUnauthorized {
			return AuthStatusInvalid, "relogin required: provider returned 401", nil
		}
		if httpErr.Status == http.StatusForbidden {
			return AuthStatusInvalid, "relogin required: provider returned 403", nil
		}
	}
	// Check transport / timeout errors before usage.ErrRefresh so a wrapped
	// network failure during refresh is never misclassified as invalid auth.
	var netErr net.Error
	if errors.As(err, &netErr) ||
		errors.Is(err, usage.ErrNetwork) ||
		errors.Is(err, usage.ErrTimeout) ||
		errors.Is(err, usage.ErrUnavailable) ||
		errors.Is(err, context.DeadlineExceeded) {
		t := now.Add(defaultTransientBackoff).UTC()
		return AuthStatusTransient, fmt.Sprintf("network/timeout error; retry after %s", t.Format(time.RFC3339)), &t
	}
	if errors.Is(err, usage.ErrAuth) || errors.Is(err, usage.ErrRefresh) {
		return AuthStatusInvalid, "relogin required: provider rejected credentials", nil
	}
	if errors.Is(err, usage.ErrForbidden) {
		return AuthStatusInvalid, "relogin required: provider returned 403", nil
	}
	return AuthStatusTransient, strings.TrimSpace(err.Error()), nil
}

// AuthStatusForUsage classifies a verified provider quota response. Healthy
// OAuth seats at 0% quota are reported as quota_exhausted, never invalid.
func AuthStatusForUsage(snap QuotaSnapshot) (status, reason string) {
	if snap.Exhausted() || snap.IncludedLimitReached ||
		(snap.FiveHour != nil && snap.FiveHour.RemainingPercent <= 0) ||
		(snap.Weekly != nil && snap.Weekly.RemainingPercent <= 0) {
		if !snap.UnlimitedCredits && !snap.hasPositiveCreditBalance() {
			return AuthStatusQuotaExhausted, "OAuth healthy; quota exhausted"
		}
	}
	return AuthStatusValid, "OAuth healthy"
}

// BaselineAuthStatus computes the visible OAuth auth state for a stored
// account without making a network request.
func BaselineAuthStatus(acct StoredAccount, now time.Time) (status, reason string, checkedAt, retryAt *time.Time) {
	if acct.AuthMode != AuthModeChatGPT {
		return "", "", nil, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	hasRefresh := strings.TrimSpace(acct.AuthData.RefreshToken) != ""
	needsRefresh := NeedsRefresh(acct.AuthData.IDToken, acct.AuthData.AccessToken, now)

	if acct.AuthStatusMatchesCurrentToken() {
		if (acct.AuthStatus == AuthStatusValid || acct.AuthStatus == AuthStatusQuotaExhausted) && needsRefresh {
			if !hasRefresh {
				return AuthStatusInvalid, "relogin required: missing refresh token", acct.AuthStatusCheckedAt, nil
			}
			return AuthStatusExpired, "access token expired; refreshable", acct.AuthStatusCheckedAt, nil
		}
		return acct.AuthStatus, acct.AuthStatusReason, acct.AuthStatusCheckedAt, acct.AuthStatusRetryAt
	}

	if !hasRefresh {
		if strings.TrimSpace(acct.AuthData.AccessToken) == "" || TokenExpiresWithin(acct.AuthData.AccessToken, now, 0) {
			return AuthStatusInvalid, "relogin required: missing refresh token", nil, nil
		}
		return AuthStatusInvalid, "relogin required: missing refresh token", nil, nil
	}
	if needsRefresh {
		return AuthStatusExpired, "access token expired; refreshable", nil, nil
	}
	return AuthStatusValid, "OAuth credentials present", nil, nil
}
