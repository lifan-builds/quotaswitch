// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"errors"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
)

func decodeReportIssueData(t *testing.T, raw []byte) reportIssueResult {
	t.Helper()
	var env struct {
		SchemaVersion int               `json:"schema_version"`
		Command       string            `json:"command"`
		Data          reportIssueResult `json:"data"`
		Error         *ErrorDoc         `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode envelope: %v\nraw=%s", err, raw)
	}
	if env.SchemaVersion != 1 || env.Command != "report-issue" || env.Error != nil {
		t.Fatalf("unexpected envelope: %+v", env)
	}
	return env.Data
}

func TestReportIssueSchemaValidation(t *testing.T) {
	env := newTestEnv(t, false)

	validCategories := []string{"bug", "wrong_behavior", "missing_feature", "compatibility", "docs", "other"}
	for _, cat := range validCategories {
		t.Run("valid-category-"+cat, func(t *testing.T) {
			app, out, errOut := env.app("")
			code := app.Run([]string{
				"report-issue",
				"--category", cat,
				"--title", "Valid issue title",
				"--description", "This is a valid description with enough characters.",
				"--json",
			})
			if code != 0 || errOut.Len() != 0 {
				t.Fatalf("exit=%d stderr=%q stdout=%q", code, errOut, out)
			}
			res := decodeReportIssueData(t, out.Bytes())
			if res.Status != "draft_ready" || res.Category != cat {
				t.Fatalf("unexpected result: %+v", res)
			}
		})
	}

	t.Run("exact-bounds-pass", func(t *testing.T) {
		app, out, errOut := env.app("")
		code := app.Run([]string{
			"report-issue",
			"--category", "bug",
			"--title", strings.Repeat("a", 3),
			"--description", strings.Repeat("b", 10),
			"--tool-name", "gateway",
			"--json",
		})
		if code != 0 || errOut.Len() != 0 {
			t.Fatalf("min bounds failed: exit=%d stderr=%q stdout=%q", code, errOut, out)
		}

		app, out, errOut = env.app("")
		code = app.Run([]string{
			"report-issue",
			"--category", "bug",
			"--title", strings.Repeat("t", 160),
			"--description", strings.Repeat("d", 4000),
			"--json",
		})
		if code != 0 || errOut.Len() != 0 {
			t.Fatalf("max bounds failed: exit=%d stderr=%q stdout=%q", code, errOut, out)
		}
	})

	invalidCases := []struct {
		name        string
		args        []string
		wantMessage string
	}{
		{
			name:        "missing-category",
			args:        []string{"report-issue", "--title", "Valid title", "--description", "Valid description text", "--json"},
			wantMessage: "--category must be one of",
		},
		{
			name:        "invalid-category",
			args:        []string{"report-issue", "--category", "feature", "--title", "Valid title", "--description", "Valid description text", "--json"},
			wantMessage: "--category must be one of",
		},
		{
			name:        "title-too-short",
			args:        []string{"report-issue", "--category", "bug", "--title", "ab", "--description", "Valid description text", "--json"},
			wantMessage: "--title must be 3..160",
		},
		{
			name:        "title-too-long",
			args:        []string{"report-issue", "--category", "bug", "--title", strings.Repeat("a", 161), "--description", "Valid description text", "--json"},
			wantMessage: "--title must be 3..160",
		},
		{
			name:        "title-multiline-lf",
			args:        []string{"report-issue", "--category", "bug", "--title", "Line one\nLine two", "--description", "Valid description text", "--json"},
			wantMessage: "--title must be single-line",
		},
		{
			name:        "title-multiline-cr",
			args:        []string{"report-issue", "--category", "bug", "--title", "Line one\rLine two", "--description", "Valid description text", "--json"},
			wantMessage: "--title must be single-line",
		},
		{
			name:        "description-too-short",
			args:        []string{"report-issue", "--category", "bug", "--title", "Valid title", "--description", "too short", "--json"},
			wantMessage: "--description must be 10..4000",
		},
		{
			name:        "description-too-long",
			args:        []string{"report-issue", "--category", "bug", "--title", "Valid title", "--description", strings.Repeat("d", 4001), "--json"},
			wantMessage: "--description must be 10..4000",
		},
		{
			name:        "tool-name-multiline",
			args:        []string{"report-issue", "--category", "bug", "--title", "Valid title", "--description", "Valid description text", "--tool-name", "a\nb", "--json"},
			wantMessage: "--tool-name must be single-line",
		},
		{
			name:        "extra-positional-arg",
			args:        []string{"report-issue", "--category", "bug", "--title", "Valid title", "--description", "Valid description text", "extra", "--json"},
			wantMessage: "takes no positional arguments",
		},
		{
			name: "payload-exceeds-16kib-multibyte",
			args: []string{
				"report-issue",
				"--category", "bug",
				"--title", strings.Repeat("\U0001f680", 160), // 640 bytes
				"--description", strings.Repeat("\U0001f680", 4000), // 16000 bytes => 16640 > 16384
				"--json",
			},
			wantMessage: "16 KiB",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			app, out, _ := env.app("")
			code := app.Run(tc.args)
			if code != 2 {
				t.Fatalf("exit=%d, want 2; stdout=%s", code, out)
			}
			envelope := decodeTestEnvelope(t, out)
			if envelope.Error == nil || !strings.Contains(envelope.Error.Message, tc.wantMessage) {
				t.Fatalf("error=%+v, want substring %q", envelope.Error, tc.wantMessage)
			}
		})
	}

	t.Run("assembled-body-with-diagnostics-exceeds-16kib", func(t *testing.T) {
		app, out, _ := env.app("")
		app.CollectDiagnostics = func() (string, error) {
			return strings.Repeat("diag-line\n", 1700), nil // 17000 bytes
		}
		code := app.Run([]string{
			"report-issue",
			"--category", "bug",
			"--title", "Valid title",
			"--description", "Valid description text for size cap test",
			"--include-diagnostics",
			"--json",
		})
		if code != 2 {
			t.Fatalf("exit=%d, want 2; stdout=%s", code, out)
		}
		envelope := decodeTestEnvelope(t, out)
		if envelope.Error == nil || !strings.Contains(envelope.Error.Message, "16 KiB") {
			t.Fatalf("error=%+v, want 16 KiB cap error", envelope.Error)
		}
	})
}

func TestReportIssueBoundarySanitizerRejectsAllClasses(t *testing.T) {
	env := newTestEnv(t, false)

	// Populate both Antigravity registry and Codex store with known account IDs.
	store := registry.NewStore(env.storeDir)
	if err := store.Save(&registry.Registry{
		Version: registry.Version,
		Active:  "acct_regcustom99",
		Accounts: []registry.Account{{
			ID:          "acct_regcustom99",
			Email:       "stored.owner@example.org",
			Subject:     "google-sub-9876543210",
			Fingerprint: "fp-abcdef012345",
			AddedAt:     testNow,
		}},
	}); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-store"), filepath.Join(env.dir, "codex-auth.json"))
	wsID := "ws-codex-registry-id-42"
	codexEmail := "codex.owner@example.net"
	if err := codexStore.Save(&codex.AccountsStore{
		Version: 1,
		Accounts: []codex.StoredAccount{{
			ID:       "codex-seat-custom-id-77",
			Name:     "seat1",
			Email:    &codexEmail,
			AuthMode: codex.AuthModeChatGPT,
			AuthData: codex.AuthData{
				Type:      codex.AuthModeChatGPT,
				AccountID: &wsID,
			},
			CreatedAt: time.Now(),
		}},
	}); err != nil {
		t.Fatalf("save codex store: %v", err)
	}

	// Build synthetic secrets dynamically so repo secret scanning does not flag test source.
	privKey := "-----BEGIN " + "RSA PRIVATE KEY-----"
	bearerHeader := "Authorization: " + "Bearer secretTokenValue123456"
	cookieHeader := "Cookie: " + "session_id=abc123def456; theme=dark"
	openaiKey := "sk-" + strings.Repeat("x", 24)
	ghClassicPAT := "ghp_" + strings.Repeat("a", 36)
	ghFinePAT := "github_" + "pat_" + strings.Repeat("b", 32)
	awsKey := "AKIA" + "1234567890ABCDEF"
	jwtToken := "eyJ" + "hbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
	googleAccessToken := "ya29." + strings.Repeat("q", 28)
	googleRefreshToken := "1//" + "0" + strings.Repeat("r", 28)
	oauthKV := "refresh_token=" + "tok_abcdef1234567890"
	emailVal := "leak.user@example.com"
	uuidVal := "550e8400-e29b-41d4-a716-446655440000"
	staticAcctID := "acct_abcdef1234"
	registrySub := "google-sub-9876543210"
	codexSeatID := "codex-seat-custom-id-77"
	codexWsID := "ws-codex-registry-id-42"
	phoneUS := "+1-415-555-0199"
	phoneLocal := "(415) 555-0199"
	phoneCN := "+86 138 0013 8000"
	cardVisa := "4111-" + "1111-1111-1111"
	cardAmex := "3782" + "82246310005"
	macHome := "/Users/alice/Project/quotaswitch"
	linuxHome := "/home/bob/.config/quotaswitch"

	cases := []struct {
		name   string
		secret string
		field  string // "title", "description", or "tool-name"
	}{
		{"private-key", privKey, "description"},
		{"authorization-bearer", bearerHeader, "description"},
		{"cookie-header", cookieHeader, "description"},
		{"openai-sk-key", openaiKey, "description"},
		{"github-classic-pat", ghClassicPAT, "description"},
		{"github-fine-grained-pat", ghFinePAT, "description"},
		{"aws-akia-key", awsKey, "description"},
		{"jwt-token", jwtToken, "description"},
		{"google-oauth-access", googleAccessToken, "description"},
		{"google-oauth-refresh", googleRefreshToken, "description"},
		{"oauth-kv-token", oauthKV, "description"},
		{"email-address", emailVal, "description"},
		{"uuid", uuidVal, "description"},
		{"static-account-id", staticAcctID, "description"},
		{"registry-subject-id", registrySub, "description"},
		{"codex-seat-id", codexSeatID, "description"},
		{"codex-workspace-id", codexWsID, "description"},
		{"phone-us", phoneUS, "description"},
		{"phone-local", phoneLocal, "description"},
		{"phone-cn", phoneCN, "description"},
		{"payment-card-visa", cardVisa, "description"},
		{"payment-card-amex", cardAmex, "description"},
		{"home-path-macos", macHome, "description"},
		{"home-path-linux", linuxHome, "description"},
		{"secret-in-title", emailVal, "title"},
		{"secret-in-tool-name", macHome, "tool-name"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, out, _ := env.app("")
			app.CodexStore = codexStore
			ghCalled := false
			app.GHExec = func(args []string) (string, string, int, error) {
				ghCalled = true
				return "", "", 0, nil
			}

			title := "Clean issue title"
			desc := "Clean description with enough length"
			tool := "gateway"
			switch tc.field {
			case "title":
				title = "Leak " + tc.secret
			case "description":
				desc = "Repro log contains " + tc.secret + " when failing"
			case "tool-name":
				tool = tc.secret
			}

			code := app.Run([]string{
				"report-issue",
				"--category", "bug",
				"--title", title,
				"--description", desc,
				"--tool-name", tool,
				"--confirm",
				"--json",
			})
			if code == 0 {
				t.Fatalf("expected non-zero rejection for %s, got exit 0 stdout=%s", tc.name, out)
			}
			if ghCalled {
				t.Fatalf("gh must never be invoked when boundary rejects %s", tc.name)
			}
			envelope := decodeTestEnvelope(t, out)
			if envelope.Error == nil || envelope.Error.Code != "sensitive_data_rejected" {
				t.Fatalf("expected sensitive_data_rejected, got %+v", envelope.Error)
			}
			if strings.Contains(envelope.Error.Message, tc.secret) {
				t.Fatalf("error message echoed sensitive value %q: %s", tc.secret, envelope.Error.Message)
			}
		})
	}

	t.Run("benign-technical-values-not-rejected", func(t *testing.T) {
		app, out, errOut := env.app("")
		app.CodexStore = codexStore
		code := app.Run([]string{
			"report-issue",
			"--category", "bug",
			"--title", "Gateway returns 502 on 127.0.0.1:18455 in v0.5.7",
			"--description", "Observed on 2026-12-24 after 30000ms timeout with exit code 113 on ~/Library/LaunchAgents/com.lfan.quotaswitch-gateway.plist.",
			"--tool-name", "gateway",
			"--json",
		})
		if code != 0 || errOut.Len() != 0 {
			t.Fatalf("benign input falsely rejected: exit=%d stdout=%s stderr=%s", code, out, errOut)
		}
	})
}

func TestReportIssueIncludeDiagnosticsRedaction(t *testing.T) {
	env := newTestEnv(t, false)
	store := registry.NewStore(env.storeDir)
	if err := store.Save(&registry.Registry{
		Version: registry.Version,
		Active:  "acct_diagsecret1",
		Accounts: []registry.Account{{
			ID:      "acct_diagsecret1",
			Email:   "diag.owner@example.com",
			Subject: "sub-diag-12345678",
			AddedAt: testNow,
		}},
	}); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	apiKey := "sk-" + strings.Repeat("k", 24)
	oauthTok := "ya29." + strings.Repeat("m", 24)
	jwtTok := "eyJ" + "hbGciOiJIUzI1NiJ9.eyJzdWIiOiJkaWFnIn0.signature12345"
	uuidVal := "123e4567-e89b-12d3-a456-426614174000"

	app, out, errOut := env.app("")
	app.CollectDiagnostics = func() (string, error) {
		return strings.Join([]string{
			"version: 0.5.7",
			"platform: darwin/arm64 (go1.24)",
			"service com.lfan.quotaswitch-autoswitch (autoswitch): state=running running=true pid=1234 plist=/Users/alice/Library/LaunchAgents/com.lfan.quotaswitch-autoswitch.plist",
			"service com.lfan.quotaswitch-gateway (gateway): state=running running=true pid=5678 plist=/home/bob/.config/quotaswitch/gateway.plist",
			"leaked email: diag.owner@example.com other@example.org",
			"leaked ids: acct_diagsecret1 sub-diag-12345678 " + uuidVal,
			"leaked secrets: " + apiKey + " " + oauthTok + " " + jwtTok,
		}, "\n"), nil
	}

	code := app.Run([]string{
		"report-issue",
		"--category", "compatibility",
		"--title", "Service diagnostics check",
		"--description", "Verify diagnostics redaction replaces home dirs and strips identifiers.",
		"--include-diagnostics",
		"--json",
	})
	if code != 0 || errOut.Len() != 0 {
		t.Fatalf("exit=%d stderr=%q stdout=%q", code, errOut, out)
	}
	res := decodeReportIssueData(t, out.Bytes())
	if res.Status != "draft_ready" {
		t.Fatalf("status=%q, want draft_ready", res.Status)
	}
	if !strings.Contains(res.Diagnostics, "version: 0.5.7") ||
		!strings.Contains(res.Diagnostics, "darwin/arm64") ||
		!strings.Contains(res.Diagnostics, "com.lfan.quotaswitch-autoswitch") ||
		!strings.Contains(res.Diagnostics, "~/Library/LaunchAgents/com.lfan.quotaswitch-autoswitch.plist") ||
		!strings.Contains(res.Diagnostics, "~/.config/quotaswitch/gateway.plist") {
		t.Fatalf("diagnostics missing expected sanitized fields:\n%s", res.Diagnostics)
	}
	for _, forbidden := range []string{
		"/Users/alice",
		"/home/bob",
		"diag.owner@example.com",
		"other@example.org",
		"acct_diagsecret1",
		"sub-diag-12345678",
		uuidVal,
		apiKey,
		oauthTok,
		jwtTok,
	} {
		if strings.Contains(res.Diagnostics, forbidden) || strings.Contains(res.Body, forbidden) || strings.Contains(res.GitHubIssueURL, forbidden) {
			t.Fatalf("redacted output still contained %q:\ndiag=%s\nbody=%s", forbidden, res.Diagnostics, res.Body)
		}
	}
}

func TestReportIssueConfirmFalseDraftReady(t *testing.T) {
	env := newTestEnv(t, false)
	app, out, errOut := env.app("")
	ghCalled := false
	app.GHExec = func(args []string) (string, string, int, error) {
		ghCalled = true
		return "", "", 0, nil
	}

	code := app.Run([]string{
		"report-issue",
		"--category", "bug",
		"--title", "smoke",
		"--description", "verify sanitized draft output",
		"--tool-name", "rotate",
		"--json",
	})
	if code != 0 || errOut.Len() != 0 {
		t.Fatalf("exit=%d stderr=%q stdout=%q", code, errOut, out)
	}
	if ghCalled {
		t.Fatal("gh must not be called when --confirm is false")
	}
	res := decodeReportIssueData(t, out.Bytes())
	if res.Status != "draft_ready" || res.Confirmed || res.Repo != reportIssueRepo {
		t.Fatalf("unexpected draft result: %+v", res)
	}
	if !strings.HasPrefix(res.GitHubIssueURL, reportIssueNewURL+"?") {
		t.Fatalf("unexpected githubIssueUrl: %q", res.GitHubIssueURL)
	}
	parsed, err := url.Parse(res.GitHubIssueURL)
	if err != nil {
		t.Fatalf("parse githubIssueUrl: %v", err)
	}
	if parsed.Query().Get("title") != "smoke" {
		t.Fatalf("url title=%q, want smoke", parsed.Query().Get("title"))
	}
	if !strings.Contains(parsed.Query().Get("body"), "verify sanitized draft output") ||
		!strings.Contains(parsed.Query().Get("body"), "**Tool:** rotate") {
		t.Fatalf("unexpected url body: %q", parsed.Query().Get("body"))
	}
}

func TestReportIssueConfirmTrueWithMockedGH(t *testing.T) {
	env := newTestEnv(t, false)

	t.Run("authenticated-submits-via-gh", func(t *testing.T) {
		app, out, errOut := env.app("")
		var calls [][]string
		app.GHExec = func(args []string) (string, string, int, error) {
			cp := append([]string(nil), args...)
			calls = append(calls, cp)
			if len(args) >= 2 && args[0] == "auth" && args[1] == "status" {
				return "Logged in to github.com", "", 0, nil
			}
			if len(args) >= 2 && args[0] == "issue" && args[1] == "create" {
				return "https://github.com/lifan-builds/quotaswitch/issues/999\n", "", 0, nil
			}
			return "", "unexpected call", 1, errors.New("unexpected")
		}

		code := app.Run([]string{
			"report-issue",
			"--category", "missing_feature",
			"--title", "Add dry-run summary",
			"--description", "Please include a compact dry-run summary in JSON output.",
			"--confirm",
			"--json",
		})
		if code != 0 || errOut.Len() != 0 {
			t.Fatalf("exit=%d stderr=%q stdout=%q", code, errOut, out)
		}
		if len(calls) != 2 {
			t.Fatalf("expected 2 gh calls, got %d: %v", len(calls), calls)
		}
		createArgs := strings.Join(calls[1], " ")
		if !strings.Contains(createArgs, "--repo lifan-builds/quotaswitch") ||
			!strings.Contains(createArgs, "--title Add dry-run summary") {
			t.Fatalf("unexpected gh issue create args: %v", calls[1])
		}
		res := decodeReportIssueData(t, out.Bytes())
		if res.Status != "submitted" || !res.Confirmed || res.CreatedIssueURL != "https://github.com/lifan-builds/quotaswitch/issues/999" {
			t.Fatalf("unexpected submitted result: %+v", res)
		}
	})

	t.Run("gh-unavailable-falls-back-to-url", func(t *testing.T) {
		app, out, errOut := env.app("")
		app.GHExec = func(args []string) (string, string, int, error) {
			return "", "", 127, exec.ErrNotFound
		}
		code := app.Run([]string{
			"report-issue",
			"--category", "docs",
			"--title", "Clarify rotate flags",
			"--description", "Clarify how --group interacts with --provider in docs.",
			"--confirm",
			"--json",
		})
		if code != 0 || errOut.Len() != 0 {
			t.Fatalf("exit=%d stderr=%q stdout=%q", code, errOut, out)
		}
		res := decodeReportIssueData(t, out.Bytes())
		if res.Status != "gh_unavailable" || !strings.HasPrefix(res.GitHubIssueURL, reportIssueNewURL+"?") {
			t.Fatalf("unexpected gh_unavailable result: %+v", res)
		}
	})

	t.Run("gh-unauthenticated-falls-back-to-url", func(t *testing.T) {
		app, out, errOut := env.app("")
		createCalled := false
		app.GHExec = func(args []string) (string, string, int, error) {
			if len(args) >= 2 && args[0] == "auth" && args[1] == "status" {
				return "", "You are not logged into any GitHub hosts.", 1, errors.New("exit status 1")
			}
			createCalled = true
			return "", "", 1, errors.New("should not call create")
		}
		code := app.Run([]string{
			"report-issue",
			"--category", "wrong_behavior",
			"--title", "Unexpected exit code",
			"--description", "Describe the unexpected exit code observed on status.",
			"--confirm",
			"--json",
		})
		if code != 0 || errOut.Len() != 0 {
			t.Fatalf("exit=%d stderr=%q stdout=%q", code, errOut, out)
		}
		if createCalled {
			t.Fatal("gh issue create must not be called when gh is unauthenticated")
		}
		res := decodeReportIssueData(t, out.Bytes())
		if res.Status != "gh_unauthenticated" || !strings.HasPrefix(res.GitHubIssueURL, reportIssueNewURL+"?") {
			t.Fatalf("unexpected gh_unauthenticated result: %+v", res)
		}
	})

	t.Run("gh-create-failure-fails-fast", func(t *testing.T) {
		app, out, _ := env.app("")
		app.GHExec = func(args []string) (string, string, int, error) {
			if len(args) >= 2 && args[0] == "auth" && args[1] == "status" {
				return "Logged in", "", 0, nil
			}
			return "", "HTTP 500: server error", 1, errors.New("exit status 1")
		}
		code := app.Run([]string{
			"report-issue",
			"--category", "bug",
			"--title", "Submit failure test",
			"--description", "Ensure gh create failure propagates non-zero exit.",
			"--confirm",
			"--json",
		})
		if code == 0 {
			t.Fatalf("expected non-zero on gh issue create error, stdout=%s", out)
		}
		envelope := decodeTestEnvelope(t, out)
		if envelope.Error == nil || envelope.Error.Code != "gh_submit_failed" {
			t.Fatalf("unexpected error: %+v", envelope.Error)
		}
	})
}

func TestReportIssuePlainTextAndHelp(t *testing.T) {
	env := newTestEnv(t, false)
	app, out, errOut := env.app("")
	if code := app.Run([]string{"report-issue", "--help"}); code != 0 || errOut.Len() != 0 || !strings.Contains(out.String(), "--include-diagnostics") {
		t.Fatalf("help failed: exit=%d stdout=%q stderr=%q", code, out, errOut)
	}

	app, out, errOut = env.app("")
	code := app.Run([]string{
		"report-issue",
		"--category", "other",
		"--title", "Plain text smoke",
		"--description", "Verify plain text draft output renders cleanly.",
	})
	if code != 0 || errOut.Len() != 0 {
		t.Fatalf("plain text failed: exit=%d stdout=%q stderr=%q", code, out, errOut)
	}
	if !strings.Contains(out.String(), "Status: draft_ready") ||
		!strings.Contains(out.String(), reportIssueNewURL) {
		t.Fatalf("unexpected plain output:\n%s", out.String())
	}
}
