// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func TestCodexDiagnose(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		status                                    int
		header, body, diagnosis, code, id, bodyID string
	}{
		{"deactivated", 401, "Req-A_1", `{"error":{"code":"account_deactivated","message":"secret message","request_id":"body-ID"}}`, "account_deactivated", "account_deactivated", "Req-A_1", "body-ID"},
		{"flat", 403, "", `{"error_code":"account_deactivated","request_id":"REQ-2"}`, "account_deactivated", "account_deactivated", "REQ-2", ""},
		{"ambiguous", 401, "req.3", `{"error":{"code":"invalid_token","message":"account_deactivated secret message"}}`, "transient_auth_error", "invalid_token", "req.3", ""},
		{"forbidden", 403, "", `{"message":"account_deactivated","request_id":"r4"}`, "transient_auth_error", "", "r4", ""},
		{"no evidence", 401, "", "account_deactivated secret message", "transient_auth_error", "", "", ""},
		{"secret fields", 403, "access-secret", `{"error_code":"refresh-secret","request_id":"Bearer secret"}`, "transient_auth_error", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, false)
			store := codex.NewStore(env.storeDir, filepath.Join(env.dir, "codex"))
			active := "acct1"
			if err := store.Save(&codex.AccountsStore{ActiveAccountID: &active, Accounts: []codex.StoredAccount{
				{ID: active, Name: "A", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "access-secret", RefreshToken: "refresh-secret"}},
			}}); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(store.AccountsPath())
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != "GET" || r.URL.Path != "/usage" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("X-Request-Id", tc.header)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			run := func(args ...string) string {
				t.Helper()
				app, out, stderr := env.app("")
				app.CodexStore = store
				app.CodexUsage = codex.NewUsageClient()
				app.CodexUsage.UsageURL = server.URL + "/usage"
				app.CodexUsage.OAuth.Issuer = server.URL
				if exit := app.Run(append([]string{"codex", "diagnose"}, args...)); exit != 0 {
					t.Fatalf("exit %d %s %s", exit, stderr, out)
				}
				return out.String()
			}
			if got := run("A"); !strings.Contains(got, "unknown") {
				t.Fatal(got)
			}
			raw := run("--probe", "A", "--json")
			var result struct {
				Data struct {
					Observations []struct {
						codex.AuthEvent
						Diagnosis string `json:"diagnosis"`
					} `json:"observations"`
				}
			}
			if err := json.Unmarshal([]byte(raw), &result); err != nil || len(result.Data.Observations) != 1 {
				t.Fatal(raw)
			}
			row := result.Data.Observations[0]
			if row.Diagnosis != tc.diagnosis || row.Code != tc.code || row.RequestID != tc.id || row.BodyRequestID != tc.bodyID || row.Status != tc.status {
				t.Fatal(raw)
			}
			text := run()
			if calls.Load() != 1 || !strings.Contains(text, tc.diagnosis) || !strings.Contains(text, "request_id="+tc.id+" error_code="+tc.code) {
				t.Fatalf("calls %d, %s", calls.Load(), text)
			}
			after, err := os.ReadFile(store.AccountsPath())
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("diagnosis changed the pool")
			}
			log, err := os.ReadFile(filepath.Join(store.SwitcherDir, "auth_events.jsonl"))
			if err != nil || strings.Contains(string(log)+raw+text, "secret") {
				t.Fatal("missing log or leaked a secret")
			}
		})
	}
}

func TestCodexLoginFailureUnassigned(t *testing.T) {
	env := newTestEnv(t, false)
	store := codex.NewStore(env.storeDir, filepath.Join(env.dir, "codex"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Request-Id", "Req-login")
		w.WriteHeader(403)
		_, _ = io.WriteString(w, `{"error":"access_denied","error_description":"account_deactivated secret"}`)
	}))
	defer server.Close()
	app, _, stderr := env.app("")
	app.CodexStore = store
	app.CodexUsage = codex.NewUsageClient()
	app.CodexUsage.OAuth.Issuer = server.URL
	app.Out = &codexLoginOutput{t: t}
	if app.Run([]string{"login", "codex", "--no-browser"}) == 0 || !strings.Contains(stderr.String(), "request_id=Req-login error_code=access_denied") || strings.Contains(stderr.String(), "secret") {
		t.Fatal(stderr.String())
	}
	events, err := store.LatestAuthEvents()
	if err != nil || len(events) != 1 || events[""].Diagnosis() != "transient_auth_error" {
		t.Fatal(err, events)
	}
	if _, err := os.Stat(store.AccountsPath()); !os.IsNotExist(err) {
		t.Fatal("failed login wrote accounts")
	}
}
