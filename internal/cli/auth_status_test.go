// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func TestCodexAuthStatusVisibilityInListDashAndJSON(t *testing.T) {
	env := newTestEnv(t, true)
	store := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))

	wsValid := "ws-valid"
	wsExhausted := "ws-exh"
	wsExpired := "ws-exp"
	wsInvalid := "ws-inv"
	wsTransient := "ws-rl"

	tokValid := makeCodexIDTokenAt(t, "valid@example.com", "sub-v", wsValid, "team", testNow.Add(2*time.Hour))
	tokExhausted := makeCodexIDTokenAt(t, "exhausted@example.com", "sub-e", wsExhausted, "team", testNow.Add(2*time.Hour))
	tokExpired := makeCodexIDTokenAt(t, "expired@example.com", "sub-x", wsExpired, "team", testNow.Add(-time.Hour))
	tokHealed := makeCodexIDTokenAt(t, "expired@example.com", "sub-x", wsExpired, "team", testNow.Add(2*time.Hour))
	tokInvalid := makeCodexIDTokenAt(t, "invalid@example.com", "sub-i", wsInvalid, "team", testNow.Add(-time.Hour))
	tokTransient := makeCodexIDTokenAt(t, "transient@example.com", "sub-t", wsTransient, "team", testNow.Add(-time.Hour))

	seed := func(idTok, ref, ws, alias string, active bool) {
		w := ws
		if _, _, err := store.UpsertTokens(codex.TokenData{
			IDToken: idTok, AccessToken: idTok, RefreshToken: ref, AccountID: &w,
		}, alias, active, testNow); err != nil {
			t.Fatal(err)
		}
	}
	seed(tokValid, "ref-valid", wsValid, "SeatValid", true)
	seed(tokExhausted, "ref-exh", wsExhausted, "SeatExhausted", false)
	seed(tokExpired, "ref-exp", wsExpired, "SeatExpired", false)
	seed(tokInvalid, "ref-inv", wsInvalid, "SeatInvalid", false)
	seed(tokTransient, "ref-rl", wsTransient, "SeatRateLimited", false)

	// Also add an API key account to verify mixed tables never shift columns.
	data, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	apiKey := "sk-mixed-table"
	data.Accounts = append(data.Accounts, codex.StoredAccount{
		ID:        "api-mixed",
		Name:      "MixedAPIKey",
		AuthMode:  codex.AuthModeAPIKey,
		AuthData:  codex.AuthData{Type: codex.AuthModeAPIKey, Key: &apiKey},
		CreatedAt: testNow,
	})
	if err := store.Save(data); err != nil {
		t.Fatal(err)
	}

	// 1. Offline `--no-usage` shows expired baseline for expired seats without HTTP calls.
	appOffline, offOut, offErr := env.app("")
	appOffline.CodexStore = store
	appOffline.Width = 160
	if code := appOffline.Run([]string{"--json", "account", "list", "--provider", "codex", "--no-usage"}); code != 0 {
		t.Fatalf("codex list --no-usage --json failed: %d %s", code, offErr.String())
	}
	var offEnv struct {
		Data struct {
			Accounts []accountRow `json:"accounts"`
		} `json:"data"`
	}
	if err := json.Unmarshal(offOut.Bytes(), &offEnv); err != nil {
		t.Fatalf("decode offline JSON: %v\n%s", err, offOut.String())
	}
	byAlias := map[string]accountRow{}
	for _, r := range offEnv.Data.Accounts {
		byAlias[r.Alias] = r
	}
	if byAlias["SeatExpired"].AuthStatus != codex.AuthStatusExpired {
		t.Fatalf("offline SeatExpired auth_status = %q, want expired", byAlias["SeatExpired"].AuthStatus)
	}
	if byAlias["MixedAPIKey"].AuthStatus != "" {
		t.Fatalf("API key row unexpectedly got OAuth auth_status = %q", byAlias["MixedAPIKey"].AuthStatus)
	}

	// 2. Live check against isolated fake provider:
	//    - SeatValid -> valid (80%/90%)
	//    - SeatExhausted -> quota_exhausted (0%/40%, OAuth healthy)
	//    - SeatExpired -> auto-heals via refresh -> valid (70%/85%)
	//    - SeatInvalid -> refresh_token_reused -> invalid
	//    - SeatRateLimited -> 429 Retry-After: 120 -> transient with retry_at
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			switch r.FormValue("refresh_token") {
			case "ref-exp":
				_ = json.NewEncoder(w).Encode(map[string]string{
					"id_token": tokHealed, "access_token": tokHealed, "refresh_token": "ref-exp-2",
				})
			case "ref-inv":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"code":"refresh_token_reused","message":"revoked"}}`)
			case "ref-rl":
				w.Header().Set("Retry-After", "120")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":"rate_limit_exceeded"}`)
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		case "/usage":
			switch r.Header.Get("chatgpt-account-id") {
			case wsValid:
				fmt.Fprint(w, `{"plan_type":"team","rate_limit":{"primary_window":{"used_percent":20,"limit_window_seconds":18000},"secondary_window":{"used_percent":10,"limit_window_seconds":604800}}}`)
			case wsExhausted:
				fmt.Fprint(w, `{"plan_type":"team","rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":18000},"secondary_window":{"used_percent":60,"limit_window_seconds":604800}}}`)
			case wsExpired:
				fmt.Fprint(w, `{"plan_type":"team","rate_limit":{"primary_window":{"used_percent":30,"limit_window_seconds":18000},"secondary_window":{"used_percent":15,"limit_window_seconds":604800}}}`)
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = srv.URL + "/usage"
	codexUsage.OAuth.Issuer = srv.URL
	codexUsage.Now = func() time.Time { return testNow }

	// Plain `codex list`
	appList, listOut, listErr := env.app("")
	appList.CodexStore = store
	appList.CodexUsage = codexUsage
	appList.Width = 160
	if code := appList.Run([]string{"account", "list", "--provider", "codex"}); code != 0 {
		t.Fatalf("codex list failed: %d %s", code, listErr.String())
	}
	listText := listOut.String()
	for _, want := range []string{
		"STATUS",
		"SeatValid",
		"SeatExhausted", "quota_exhausted",
		"SeatExpired",
		"SeatInvalid", "invalid", "refresh_token_reused",
		"SeatRateLimited", "transient", "HTTP 429",
		"MixedAPIKey", "api_key",
	} {
		if !strings.Contains(listText, want) {
			t.Errorf("codex list missing %q:\n%s", want, listText)
		}
	}

	// JSON `codex list --json`
	appJSON, jsonOut, jsonErr := env.app("")
	appJSON.CodexStore = store
	appJSON.CodexUsage = codexUsage
	if code := appJSON.Run([]string{"--json", "account", "list", "--provider", "codex"}); code != 0 {
		t.Fatalf("codex list --json failed: %d %s", code, jsonErr.String())
	}
	var liveEnv struct {
		Data struct {
			Accounts []accountRow `json:"accounts"`
		} `json:"data"`
	}
	if err := json.Unmarshal(jsonOut.Bytes(), &liveEnv); err != nil {
		t.Fatalf("decode live JSON: %v\n%s", err, jsonOut.String())
	}
	liveByAlias := map[string]accountRow{}
	for _, r := range liveEnv.Data.Accounts {
		liveByAlias[r.Alias] = r
	}
	if got := liveByAlias["SeatValid"]; got.AuthStatus != codex.AuthStatusValid || got.AuthCheckedAt == nil {
		t.Fatalf("SeatValid JSON = %+v", got)
	}
	if got := liveByAlias["SeatExhausted"]; got.AuthStatus != codex.AuthStatusQuotaExhausted || !strings.Contains(got.AuthReason, "OAuth healthy") {
		t.Fatalf("SeatExhausted JSON = %+v", got)
	}
	if got := liveByAlias["SeatExpired"]; got.AuthStatus != codex.AuthStatusValid || got.Expired {
		t.Fatalf("SeatExpired should have auto-healed to valid + non-expired, got %+v", got)
	}
	if got := liveByAlias["SeatInvalid"]; got.AuthStatus != codex.AuthStatusInvalid || !strings.Contains(got.AuthReason, "refresh_token_reused") || got.AuthCheckedAt == nil {
		t.Fatalf("SeatInvalid JSON = %+v", got)
	}
	if got := liveByAlias["SeatRateLimited"]; got.AuthStatus != codex.AuthStatusTransient || got.AuthRetryAt == nil || !got.AuthRetryAt.After(testNow) {
		t.Fatalf("SeatRateLimited JSON = %+v", got)
	}

	// `dash` plain text and `dash --json`
	closedAddr := closedGatewayAddr(t)
	appDash, dashOut, dashErr := env.app("")
	appDash.CodexStore = store
	appDash.CodexUsage = codexUsage
	appDash.GatewaySettingsPath = filepath.Join(env.dir, "settings.json")
	appDash.GatewayListenAddr = closedAddr
	appDash.Width = 160
	if code := appDash.Run([]string{"quota"}); code != 0 {
		t.Fatalf("dash failed: %d %s", code, dashErr.String())
	}
	dashText := dashOut.String()
	for _, want := range []string{
		"1 invalid",
		"1 transient",
		"STATUS",
		"quota_exhausted",
		"refresh_token_reused",
		"HTTP 429",
	} {
		if !strings.Contains(dashText, want) {
			t.Errorf("dash output missing %q:\n%s", want, dashText)
		}
	}

	appDashJSON, dashJSONOut, dashJSONErr := env.app("")
	appDashJSON.CodexStore = store
	appDashJSON.CodexUsage = codexUsage
	appDashJSON.GatewaySettingsPath = filepath.Join(env.dir, "settings.json")
	appDashJSON.GatewayListenAddr = closedAddr
	if code := appDashJSON.Run([]string{"--json", "quota"}); code != 0 {
		t.Fatalf("dash --json failed: %d %s", code, dashJSONErr.String())
	}
	var dashEnv struct {
		Data dashReport `json:"data"`
	}
	if err := json.Unmarshal(dashJSONOut.Bytes(), &dashEnv); err != nil {
		t.Fatalf("decode dash JSON: %v", err)
	}
	if dashEnv.Data.Codex.OAuth.SeatsInvalid != 1 || dashEnv.Data.Codex.OAuth.SeatsTransient != 1 || dashEnv.Data.Codex.OAuth.SeatsExhausted != 1 {
		t.Fatalf("dash summary counts = %+v", dashEnv.Data.Codex.OAuth)
	}
	if len(dashEnv.Data.CodexSeats) != 5 {
		t.Fatalf("dash codex_seats = %d, want 5", len(dashEnv.Data.CodexSeats))
	}
}
