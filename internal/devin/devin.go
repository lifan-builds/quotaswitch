// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package devin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/usage"
)

const (
	DefaultCacheTTL     = 60 * time.Second
	DefaultProbeTimeout = 15 * time.Second
	DefaultAuthTimeout  = 10 * time.Second
	MaxSessionAge       = 2 * time.Minute
)

const (
	StateMissing     = "missing"
	StateLoggedOut   = "logged_out"
	StateUnavailable = "unavailable"
	StateStale       = "stale"
	StateExhausted   = "exhausted"
	StateUsable      = "usable"
)

var (
	ErrBinaryMissing  = errors.New("devin CLI not found")
	ErrLoggedOut      = errors.New("not logged in to Devin")
	ErrNoQuotaData    = errors.New("no subscription quota data available")
	ErrOverageOnly    = errors.New("account exposes extra usage balance without included subscription quota")
	ErrQuotaFetch     = errors.New("could not fetch Devin account usage")
	ErrPTYUnsupported = errors.New("PTY usage probe is unsupported on this platform")
)

// Provider fetches Devin authentication, plan, and included subscription quota
// strictly through supported Devin CLI interfaces.
type Provider interface {
	FetchStatus(ctx context.Context, includeUsage bool) Status
}

// Runner abstracts the supported Devin CLI invocations so unit tests remain
// fast, deterministic, and isolated from host state.
type Runner interface {
	FindBinary() (string, error)
	AuthStatus(ctx context.Context, binary string) (string, error)
	UsageOutput(ctx context.Context, binary string) (string, error)
}

// Status describes Devin CLI availability, login state, plan metadata, and
// verified remaining included subscription quota. Devin is metered separately
// and never pooled into Codex OAuth or API credit accounts.
type Status struct {
	Provider         string        `json:"provider"`
	State            string        `json:"state"`
	Installed        bool          `json:"installed"`
	Authenticated    bool          `json:"authenticated"`
	Usable           bool          `json:"usable"`
	AuthMethod       string        `json:"auth_method,omitempty"`
	Account          string        `json:"account,omitempty"`
	Email            string        `json:"email,omitempty"`
	Tier             string        `json:"tier,omitempty"`
	Plan             string        `json:"plan,omitempty"`
	Model            string        `json:"model,omitempty"`
	Enterprise       bool          `json:"enterprise,omitempty"`
	Daily            *usage.Window `json:"daily,omitempty"`
	Weekly           *usage.Window `json:"weekly,omitempty"`
	RemainingPercent *int          `json:"remaining_percent,omitempty"`
	ResetsAt         *time.Time    `json:"resets_at,omitempty"`
	ResetIn          string        `json:"reset_in,omitempty"`
	OverageBlocked   bool          `json:"overage_blocked,omitempty"`
	Stale            bool          `json:"stale,omitempty"`
	UsageError       string        `json:"usage_error,omitempty"`
	UpdatedAt        time.Time     `json:"updated_at"`
}

// SafeAlias returns a whitespace-free, email-free identifier suitable for
// machine-readable session receipts and logs.
func (s Status) SafeAlias() string {
	raw := strings.TrimSpace(s.Account)
	if at := strings.IndexByte(raw, '@'); at >= 0 {
		raw = raw[:at]
	}
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		}
	}
	cleaned := strings.Trim(b.String(), ".-_")
	if cleaned == "" {
		return "devin"
	}
	return cleaned
}

// WithFreshness re-evaluates whether a previously captured Status is still
// fresh enough to authorize a new automatic session launch at now.
func (s Status) WithFreshness(now time.Time, maxAge time.Duration) Status {
	out := s
	if out.Provider == "" {
		out.Provider = "devin"
	}
	if maxAge <= 0 {
		maxAge = MaxSessionAge
	}
	if out.State != StateUsable && out.State != StateExhausted {
		out.Usable = false
		return out
	}
	if out.UpdatedAt.IsZero() || out.UpdatedAt.After(now.Add(5*time.Second)) || now.Sub(out.UpdatedAt) > maxAge || out.Stale {
		out.Stale = true
		out.State = StateStale
		out.Usable = false
		if out.UsageError == "" {
			out.UsageError = "stale"
		}
		if out.Daily != nil {
			cp := *out.Daily
			out.Daily = &cp
		}
		if out.Weekly != nil {
			cp := *out.Weekly
			out.Weekly = &cp
		}
		return out
	}
	if out.RemainingPercent == nil || (out.Daily == nil && out.Weekly == nil) {
		out.State = StateUnavailable
		out.Usable = false
		if out.UsageError == "" {
			out.UsageError = "quota_unavailable"
		}
		return out
	}
	if *out.RemainingPercent <= 0 {
		out.State = StateExhausted
		out.Usable = false
		out.OverageBlocked = true
		if out.UsageError == "" {
			out.UsageError = "quota_exhausted"
		}
		return out
	}
	out.State = StateUsable
	out.Usable = true
	return out
}

// Client queries Devin status using a Runner.
type Client struct {
	Runner Runner
	Now    func() time.Time
}

func NewClient(runner Runner) *Client {
	if runner == nil {
		runner = DefaultRunner{}
	}
	return &Client{Runner: runner, Now: time.Now}
}

func (c *Client) now() time.Time {
	if c != nil && c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

func (c *Client) FetchStatus(ctx context.Context, includeUsage bool) Status {
	now := c.now()
	base := Status{Provider: "devin", UpdatedAt: now}
	runner := c.Runner
	if runner == nil {
		runner = DefaultRunner{}
	}
	binary, err := runner.FindBinary()
	if err != nil || strings.TrimSpace(binary) == "" {
		base.State = StateMissing
		base.UsageError = "cli_missing"
		return base
	}
	base.Installed = true

	authCtx, authCancel := context.WithTimeout(ctx, DefaultAuthTimeout)
	authOut, authErr := runner.AuthStatus(authCtx, binary)
	authCancel()

	parsedAuth, err := ParseAuthStatus(authOut)
	if errors.Is(err, ErrLoggedOut) {
		base.State = StateLoggedOut
		base.UsageError = "logged_out"
		return base
	}
	if err != nil || authErr != nil {
		if errors.Is(authCtx.Err(), context.DeadlineExceeded) {
			base.State = StateUnavailable
			base.UsageError = "timeout"
			return base
		}
		base.State = StateUnavailable
		base.UsageError = "auth_unavailable"
		return base
	}

	base.Authenticated = parsedAuth.Authenticated
	base.AuthMethod = parsedAuth.AuthMethod
	base.Account = parsedAuth.Account
	base.Email = parsedAuth.Email
	base.Tier = parsedAuth.Tier
	base.Plan = parsedAuth.Plan
	base.Enterprise = parsedAuth.Enterprise

	if !includeUsage {
		// Never infer usable quota from login status, plan name, or model list.
		base.State = StateUnavailable
		base.UsageError = "usage_skipped"
		return base
	}

	probeCtx, probeCancel := context.WithTimeout(ctx, DefaultProbeTimeout)
	usageOut, usageErr := runner.UsageOutput(probeCtx, binary)
	probeCancel()

	parsedUsage, parseErr := ParseUsageOutput(usageOut, c.now())
	switch {
	case errors.Is(parseErr, ErrLoggedOut):
		base.Authenticated = false
		base.State = StateLoggedOut
		base.UsageError = "logged_out"
		return base
	case errors.Is(parseErr, ErrOverageOnly):
		base.State = StateUnavailable
		base.OverageBlocked = true
		base.UsageError = "overage_only"
		return base
	case errors.Is(parseErr, ErrNoQuotaData):
		base.State = StateUnavailable
		base.UsageError = "quota_unavailable"
		return base
	case parseErr != nil || usageErr != nil:
		base.State = StateUnavailable
		if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
			base.UsageError = "timeout"
		} else {
			base.UsageError = "quota_fetch_failed"
		}
		return base
	}

	base.Daily = parsedUsage.Daily
	base.Weekly = parsedUsage.Weekly
	base.RemainingPercent = parsedUsage.RemainingPercent
	base.ResetsAt = parsedUsage.ResetsAt
	base.ResetIn = parsedUsage.ResetIn
	base.UpdatedAt = c.now()

	if parsedUsage.RemainingPercent == nil {
		base.State = StateUnavailable
		base.UsageError = "quota_unavailable"
		return base
	}
	if *parsedUsage.RemainingPercent <= 0 {
		base.State = StateExhausted
		base.Usable = false
		base.OverageBlocked = true
		base.UsageError = "quota_exhausted"
		return base
	}
	base.State = StateUsable
	base.Usable = true
	return base
}

// Cache memoizes live Devin usage checks and marks retained readings stale if
// a subsequent live refresh fails.
type Cache struct {
	inner Provider
	ttl   time.Duration
	now   func() time.Time

	mu      sync.Mutex
	hasLast bool
	last    Status
}

func NewCache(inner Provider, ttl time.Duration) *Cache {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	return &Cache{inner: inner, ttl: ttl, now: time.Now}
}

func (c *Cache) SetTTL(ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	c.mu.Lock()
	c.ttl = ttl
	c.mu.Unlock()
}

func (c *Cache) SetNow(now func() time.Time) {
	c.mu.Lock()
	c.now = now
	c.mu.Unlock()
}

func (c *Cache) currentTime() time.Time {
	if c.now != nil {
		return c.now().UTC()
	}
	return time.Now().UTC()
}

func (c *Cache) FetchStatus(ctx context.Context, includeUsage bool) Status {
	if c.inner == nil {
		return Status{Provider: "devin", State: StateMissing, UsageError: "cli_missing", UpdatedAt: c.currentTime()}
	}
	if !includeUsage {
		return c.inner.FetchStatus(ctx, false)
	}
	now := c.currentTime()
	c.mu.Lock()
	ttl := c.ttl
	if c.hasLast && !c.last.Stale && (c.last.State == StateUsable || c.last.State == StateExhausted) && !c.last.UpdatedAt.After(now) && now.Sub(c.last.UpdatedAt) <= ttl {
		cached := cloneStatus(c.last)
		c.mu.Unlock()
		return cached
	}
	var prev *Status
	if c.hasLast && (c.last.Daily != nil || c.last.Weekly != nil) {
		cp := cloneStatus(c.last)
		prev = &cp
	}
	c.mu.Unlock()

	fresh := c.inner.FetchStatus(ctx, true)
	c.mu.Lock()
	defer c.mu.Unlock()

	switch fresh.State {
	case StateUsable, StateExhausted:
		c.last = cloneStatus(fresh)
		c.hasLast = true
		return fresh
	case StateMissing, StateLoggedOut:
		c.hasLast = false
		c.last = Status{}
		return fresh
	default:
		// Retain last known window readings only on transient fetch/timeout failures,
		// explicitly marking the result stale and non-usable so it never authorizes spend.
		if prev != nil && (fresh.UsageError == "timeout" || fresh.UsageError == "quota_fetch_failed") {
			stale := cloneStatus(*prev)
			stale.State = StateStale
			stale.Stale = true
			stale.Usable = false
			stale.UsageError = "stale"
			return stale
		}
		return fresh
	}
}

func cloneStatus(in Status) Status {
	out := in
	if in.Daily != nil {
		d := *in.Daily
		if in.Daily.ResetsAt != nil {
			t := *in.Daily.ResetsAt
			d.ResetsAt = &t
		}
		out.Daily = &d
	}
	if in.Weekly != nil {
		w := *in.Weekly
		if in.Weekly.ResetsAt != nil {
			t := *in.Weekly.ResetsAt
			w.ResetsAt = &t
		}
		out.Weekly = &w
	}
	if in.RemainingPercent != nil {
		v := *in.RemainingPercent
		out.RemainingPercent = &v
	}
	if in.ResetsAt != nil {
		t := *in.ResetsAt
		out.ResetsAt = &t
	}
	return out
}

// DefaultRunner invokes the local `devin` CLI binary using supported flags only.
type DefaultRunner struct {
	BinaryPath string
}

func (r DefaultRunner) FindBinary() (string, error) {
	if strings.TrimSpace(r.BinaryPath) != "" {
		info, err := os.Stat(r.BinaryPath)
		if err != nil || info.IsDir() {
			return "", ErrBinaryMissing
		}
		return r.BinaryPath, nil
	}
	if found, err := exec.LookPath("devin"); err == nil && found != "" {
		return found, nil
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidate := filepath.Join(home, ".local", "bin", "devin")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", ErrBinaryMissing
}

func (r DefaultRunner) AuthStatus(ctx context.Context, binary string) (string, error) {
	xdgDir, cleanup, err := isolatedDevinConfigDir()
	if err != nil {
		return "", err
	}
	defer cleanup()

	cmd := exec.CommandContext(ctx, binary, "auth", "status", "--process-model", "in-process")
	cmd.Env = devinProbeEnv(xdgDir)
	out, runErr := cmd.CombinedOutput()
	return string(out), runErr
}

func isolatedDevinConfigDir() (string, func(), error) {
	dir, err := os.MkdirTemp("", "quotaswitch-devin-cfg-*")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	devinCfgDir := filepath.Join(dir, "devin")
	if err := os.MkdirAll(devinCfgDir, 0o700); err != nil {
		cleanup()
		return "", nil, err
	}
	const minimalCfg = `{"version":1,"shell":{"setup_complete":true},"show_hints":false,"attribution":false}`
	if err := os.WriteFile(filepath.Join(devinCfgDir, "config.json"), []byte(minimalCfg), 0o600); err != nil {
		cleanup()
		return "", nil, err
	}
	return dir, cleanup, nil
}

func devinProbeEnv(xdgConfigHome string) []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+3)
	for _, kv := range base {
		switch {
		case strings.HasPrefix(kv, "XDG_CONFIG_HOME="),
			strings.HasPrefix(kv, "NO_COLOR="),
			strings.HasPrefix(kv, "TERM="):
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"XDG_CONFIG_HOME="+xdgConfigHome,
		"NO_COLOR=1",
		"TERM=xterm-256color",
	)
}

type AuthInfo struct {
	Authenticated bool
	AuthMethod    string
	Account       string
	Email         string
	Tier          string
	Plan          string
	Enterprise    bool
}

var loggedInViaRe = regexp.MustCompile(`(?i)logged in(?:\s*\(via\s+([^)]+)\))?`)

// ParseAuthStatus parses `devin auth status` text output while discarding any
// credential file paths or internal identifiers.
func ParseAuthStatus(raw string) (AuthInfo, error) {
	cleaned := StripANSI(raw)
	lower := strings.ToLower(cleaned)
	if strings.Contains(lower, "not logged in") ||
		strings.Contains(lower, "not authenticated") ||
		strings.Contains(lower, "no credentials stored") ||
		strings.Contains(lower, "run `devin auth login`") ||
		strings.Contains(lower, "run auth login") {
		return AuthInfo{}, ErrLoggedOut
	}
	var info AuthInfo
	if m := loggedInViaRe.FindStringSubmatch(cleaned); m != nil {
		info.Authenticated = true
		via := strings.ToLower(strings.TrimSpace(m[1]))
		if via == "" {
			via = "devin"
		}
		info.AuthMethod = sanitizeShortField(via)
	}
	if !info.Authenticated {
		return AuthInfo{}, fmt.Errorf("unrecognized devin auth status output")
	}

	section := ""
	for _, line := range strings.Split(cleaned, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") && strings.HasSuffix(trimmed, ":") {
			section = strings.ToLower(strings.TrimSuffix(trimmed, ":"))
			continue
		}
		key, val, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		val = strings.TrimSpace(val)
		if val == "" {
			continue
		}
		switch section {
		case "user":
			switch key {
			case "name":
				info.Account = sanitizeShortField(val)
			case "email":
				if strings.Contains(val, "@") && !strings.ContainsAny(val, " \t") {
					info.Email = sanitizeShortField(val)
				}
			}
		case "account":
			switch key {
			case "tier":
				info.Tier = sanitizeShortField(val)
			case "plan":
				info.Plan = sanitizeShortField(val)
			case "enterprise":
				info.Enterprise = strings.EqualFold(val, "yes") || strings.EqualFold(val, "true")
			}
		}
	}
	if info.Plan == "" && info.Tier != "" {
		info.Plan = strings.TrimSpace(strings.TrimPrefix(info.Tier, "Devin "))
	}
	return info, nil
}

func sanitizeShortField(v string) string {
	v = strings.TrimSpace(v)
	var b strings.Builder
	for _, r := range v {
		if r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	s := b.String()
	if len(s) > 120 {
		s = s[:120]
	}
	return s
}

type ParsedUsage struct {
	Daily            *usage.Window
	Weekly           *usage.Window
	RemainingPercent *int
	ResetsAt         *time.Time
	ResetIn          string
}

var (
	ansiEscapeRe  = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[()][0-9A-Za-z]`)
	usageWindowRe = regexp.MustCompile(`(?i)^\s*(Weekly|Daily)\b[^\n]*?(\d{1,3})%\s*(used|remaining)(?:[^\n]*?\bresets?\s+(?:in\s+)?([^\n]+))?$`)
	relTokenRe    = regexp.MustCompile(`(?i)(\d+)\s*([wdhms])`)
)

func StripANSI(raw string) string {
	noEsc := ansiEscapeRe.ReplaceAllString(raw, " ")
	noEsc = strings.ReplaceAll(noEsc, "\r\n", "\n")
	noEsc = strings.ReplaceAll(noEsc, "\r", "\n")
	return noEsc
}

// ParseUsageOutput extracts verified subscription quota windows from Devin CLI
// `/usage` output. It never infers quota from startup banners, plan labels, or
// model availability.
func ParseUsageOutput(raw string, now time.Time) (ParsedUsage, error) {
	cleaned := StripANSI(raw)
	// Isolate text emitted after `/usage` is submitted so startup banners cannot
	// mask a `/usage` fetch error, while keeping the full `/usage` block intact.
	body := cleaned
	if idx := strings.Index(cleaned, "/usage"); idx >= 0 {
		body = cleaned[idx+len("/usage"):]
	}
	lower := strings.ToLower(body)
	if strings.Contains(lower, "not logged in") || strings.Contains(lower, "run /login to authenticate") {
		return ParsedUsage{}, ErrLoggedOut
	}
	if strings.Contains(lower, "failed to fetch account usage") || strings.Contains(lower, "timed out fetching account usage") {
		return ParsedUsage{}, ErrQuotaFetch
	}
	hasNoQuota := strings.Contains(lower, "no quota data available")
	hasExtraBalance := strings.Contains(lower, "extra usage balance")

	var out ParsedUsage
	var bindingPct *int
	var bindingReset *time.Time
	var bindingResetIn string

	for _, line := range strings.Split(body, "\n") {
		norm := strings.Join(strings.Fields(line), " ")
		if norm == "" {
			continue
		}
		m := usageWindowRe.FindStringSubmatch(norm)
		if m == nil {
			continue
		}
		kind := strings.ToLower(m[1])
		pctVal, err := strconv.Atoi(m[2])
		if err != nil {
			continue
		}
		mode := strings.ToLower(m[3])
		remaining := pctVal
		if mode == "used" {
			remaining = 100 - pctVal
		}
		if remaining < 0 {
			remaining = 0
		}
		if remaining > 100 {
			remaining = 100
		}
		resetsAt, resetIn := ParseResetTime(m[4], now)
		win := &usage.Window{
			RemainingPercent: remaining,
			ResetsAt:         resetsAt,
			Group:            "Devin " + strings.ToUpper(kind[:1]) + kind[1:],
		}
		switch kind {
		case "daily":
			out.Daily = win
		case "weekly":
			out.Weekly = win
		}
		if bindingPct == nil || remaining < *bindingPct || (remaining == *bindingPct && bindingReset == nil && resetsAt != nil) {
			v := remaining
			bindingPct = &v
			bindingReset = resetsAt
			bindingResetIn = resetIn
		}
	}

	if bindingPct == nil {
		if hasExtraBalance {
			return ParsedUsage{}, ErrOverageOnly
		}
		if hasNoQuota {
			return ParsedUsage{}, ErrNoQuotaData
		}
		return ParsedUsage{}, ErrQuotaFetch
	}

	out.RemainingPercent = bindingPct
	out.ResetsAt = bindingReset
	out.ResetIn = bindingResetIn
	return out, nil
}

// ParseResetTime parses relative Devin CLI reset descriptions (e.g. "5d 7h",
// "14h 30m", "<1m") or ISO/local timestamps into a UTC reset instant.
func ParseResetTime(raw string, now time.Time) (*time.Time, string) {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.Trim(trimmed, "·()[]")
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" {
		return nil, ""
	}
	// Strip trailing session noise if present on the same line.
	for _, cut := range []string{" No usage yet", " This session", " Extra usage", " Billing cycle", " ⏺"} {
		if idx := strings.Index(trimmed, cut); idx >= 0 {
			trimmed = strings.TrimSpace(trimmed[:idx])
		}
	}
	if strings.HasPrefix(trimmed, "<1m") || strings.EqualFold(trimmed, "soon") || strings.EqualFold(trimmed, "now") {
		t := now.UTC().Add(time.Minute).Truncate(time.Minute)
		return &t, "<1m"
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			u := parsed.UTC()
			return &u, trimmed
		}
	}
	matches := relTokenRe.FindAllStringSubmatch(trimmed, -1)
	if len(matches) == 0 {
		return nil, ""
	}
	var total time.Duration
	var parts []string
	for _, m := range matches {
		n, err := strconv.Atoi(m[1])
		if err != nil || n < 0 {
			continue
		}
		unit := strings.ToLower(m[2])
		switch unit {
		case "w":
			total += time.Duration(n) * 7 * 24 * time.Hour
		case "d":
			total += time.Duration(n) * 24 * time.Hour
		case "h":
			total += time.Duration(n) * time.Hour
		case "m":
			total += time.Duration(n) * time.Minute
		case "s":
			total += time.Duration(n) * time.Second
		}
		parts = append(parts, fmt.Sprintf("%d%s", n, unit))
	}
	if len(parts) == 0 {
		return nil, ""
	}
	t := now.UTC().Add(total).Truncate(time.Minute)
	return &t, strings.Join(parts, " ")
}
