// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRelayValidationBoundaries(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"https://api.binzzz.xyz/v1/", "https://api.binzzz.xyz/v1", false},
		{"HTTPS://KeyRuo.com/v1", "https://KeyRuo.com/v1", false},
		{"http://127.0.0.1:9999/v1", "http://127.0.0.1:9999/v1", false},
		{"", "", true},
		{"ftp://relay.example.com/v1", "", true},
		{"https://user:pass@relay.example.com/v1", "", true},
		{"https://relay.example.com/v1?foo=bar", "", true},
		{"https://relay.example.com/v1#frag", "", true},
		{"https://api.openai.com/v1", "", true},
		{"https://chatgpt.com/backend-api/codex", "", true},
	} {
		got, err := NormalizeRelayBaseURL(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("NormalizeRelayBaseURL(%q) err=%v, wantErr=%v", tc.in, err, tc.wantErr)
		}
		if !tc.wantErr && got != tc.want {
			t.Fatalf("NormalizeRelayBaseURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	if k, v, err := ParseRelayHeaderFlag("X-Tenant-ID: alpha-1"); err != nil || k != "X-Tenant-ID" || v != "alpha-1" {
		t.Fatalf("valid header parse failed: %q %q %v", k, v, err)
	}
	for _, bad := range []string{
		"NoColon",
		"Bad Header: val",
		"X-Test: line1\r\nInjected: yes",
		"Authorization: Bearer leaked",
		"Host: evil.example",
		"Content-Length: 42",
	} {
		if _, _, err := ParseRelayHeaderFlag(bad); err == nil {
			t.Fatalf("expected ParseRelayHeaderFlag(%q) to fail", bad)
		}
	}

	if w, err := NormalizeRelayWireAPI(""); err != nil || w != WireAPIResponses {
		t.Fatalf("default wire_api = %q, %v", w, err)
	}
	if w, err := NormalizeRelayWireAPI("chat"); err != nil || w != WireAPIChatCompletions {
		t.Fatalf("chat wire_api = %q, %v", w, err)
	}
	if _, err := NormalizeRelayWireAPI("grpc"); err == nil {
		t.Fatal("expected invalid wire_api error")
	}

	models, err := NormalizeRelayModels([]string{"gpt-6.3-astra, gpt-fixture-mini", "GPT-6.3-ASTRA"})
	if err != nil || len(models) != 2 || models[0] != "gpt-6.3-astra" || models[1] != "gpt-fixture-mini" {
		t.Fatalf("NormalizeRelayModels = %v, %v", models, err)
	}
	if _, err := NormalizeRelayModels([]string{"bad model name"}); err == nil {
		t.Fatal("expected invalid model name error")
	}
}

func TestOfficialFloorVsRelayFloor(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	store := NewStore(filepath.Join(t.TempDir(), "switcher"), filepath.Join(t.TempDir(), "codex-home"))

	officialKey := "official-fixture-key"
	officialAcct := StoredAccount{
		ID:        "official-1",
		Name:      "official-org",
		AuthMode:  AuthModeAPIKey,
		AuthData:  AuthData{Type: AuthModeAPIKey, Key: &officialKey},
		CreatedAt: now,
	}
	if err := store.Save(&AccountsStore{Version: 1, Accounts: []StoredAccount{officialAcct}}); err != nil {
		t.Fatal(err)
	}

	grant10 := 10.0
	used75 := 7.50
	entry, err := store.CalibrateCredit(officialAcct, CreditCalibration{GrantUSD: &grant10, UsedUSD: &used75, ResetMetered: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if floor := entry.EffectiveSafetyFloorUSD(officialAcct); floor != CreditSafetyFloorUSD {
		t.Fatalf("official floor = %.2f, want %.2f", floor, CreditSafetyFloorUSD)
	}
	if usable := entry.UsableUSDForAccount(officialAcct, now); usable != 0 {
		t.Fatalf("official usable at $2.50 remaining = %.2f, want 0", usable)
	}
	zero := 0.0
	if _, err := store.CalibrateCredit(officialAcct, CreditCalibration{SafetyFloorUSD: &zero}, now); err == nil {
		t.Fatal("expected unverified official account custom $0 floor to be rejected")
	}
	noCard := true
	entry, err = store.CalibrateCredit(officialAcct, CreditCalibration{SafetyFloorUSD: &zero, NoCardVerified: &noCard}, now)
	if err != nil {
		t.Fatalf("verified no-card official account custom $0 floor failed: %v", err)
	}
	if floor := entry.EffectiveSafetyFloorUSD(officialAcct); floor != 0 {
		t.Fatalf("official custom floor = %.2f, want 0.00", floor)
	}
	if usable := entry.UsableUSDForAccount(officialAcct, now); usable != 2.50 {
		t.Fatalf("official usable at $2.50 remaining with $0 floor = %.2f, want 2.50", usable)
	}
	neg := -1.0
	if _, err := store.CalibrateCredit(officialAcct, CreditCalibration{SafetyFloorUSD: &neg}, now); err == nil {
		t.Fatal("expected negative safety floor to be rejected")
	}

	relayKey := "relay-fixture-key"
	relayAcct, added, err := store.UpsertRelay(RelayConfig{
		Alias:        "keyruo",
		BaseURL:      "https://keyruo.com/v1",
		APIKey:       &relayKey,
		ExtraHeaders: map[string]string{"X-Client": "quotaswitch"},
		Models:       []string{"gpt-6.3-astra", "gpt-fixture-mini"},
	}, now)
	if err != nil || !added || !relayAcct.IsRelay() {
		t.Fatalf("UpsertRelay failed: acct=%+v added=%v err=%v", relayAcct, added, err)
	}

	used95 := 9.50
	rEntry, err := store.CalibrateCredit(*relayAcct, CreditCalibration{GrantUSD: &grant10, UsedUSD: &used95, ResetMetered: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if floor := rEntry.EffectiveSafetyFloorUSD(*relayAcct); floor != 0 {
		t.Fatalf("default relay floor = %.2f, want 0.00", floor)
	}
	if usable := rEntry.UsableUSDForAccount(*relayAcct, now); usable != 0.50 {
		t.Fatalf("relay usable at $0.50 remaining with $0 floor = %.2f, want 0.50", usable)
	}

	customFloor := 2.00
	used85 := 8.50
	rEntry, err = store.CalibrateCredit(*relayAcct, CreditCalibration{UsedUSD: &used85, SafetyFloorUSD: &customFloor, ResetMetered: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if floor := rEntry.EffectiveSafetyFloorUSD(*relayAcct); floor != 2.00 {
		t.Fatalf("custom relay floor = %.2f, want 2.00", floor)
	}
	if usable := rEntry.UsableUSDForAccount(*relayAcct, now); usable != 0 {
		t.Fatalf("relay usable below custom floor = %.2f, want 0", usable)
	}
}

func TestRelayProbeHeadersAndRedaction(t *testing.T) {
	secretKey := "relay-super-secret-value-9911"
	t.Run("success with codex headers and extra headers", func(t *testing.T) {
		var sawModelsAuth, sawModelsUA, sawModelsExtra bool
		var sawRespAuth, sawRespUA, sawRespOrig, sawRespExtra bool
		var sawModel string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				sawModelsAuth = r.Header.Get("Authorization") == "Bearer "+secretKey
				sawModelsUA = strings.HasPrefix(r.Header.Get("User-Agent"), "codex_cli_rs/")
				sawModelsExtra = r.Header.Get("X-Relay-Zone") == "us-west"
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"gpt-6.3-astra"},{"id":"gpt-fixture-mini"}]}`)
			case "/v1/responses":
				sawRespAuth = r.Header.Get("Authorization") == "Bearer "+secretKey
				sawRespUA = strings.HasPrefix(r.Header.Get("User-Agent"), "codex_cli_rs/")
				sawRespOrig = r.Header.Get("originator") == "codex_cli_rs"
				sawRespExtra = r.Header.Get("X-Relay-Zone") == "us-west"
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				sawModel, _ = body["model"].(string)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\"}}\n\n")
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		acct := StoredAccount{
			ID:       "relay-1",
			Name:     "keyruo",
			AuthMode: AuthModeAPIKey,
			AuthData: AuthData{
				Type:         AuthModeAPIKey,
				Key:          &secretKey,
				BaseURL:      srv.URL + "/v1",
				ExtraHeaders: map[string]string{"X-Relay-Zone": "us-west"},
				Models:       []string{"gpt-6.3-astra"},
			},
		}
		res, err := TestRelay(context.Background(), srv.Client(), acct, "")
		if err != nil {
			t.Fatal(err)
		}
		if !res.OK || !res.ModelsProbe.OK || !res.ResponsesProbe.OK || res.ModelsProbe.ModelCount != 2 || sawModel != "gpt-6.3-astra" {
			t.Fatalf("unexpected probe result: %+v (model=%q)", res, sawModel)
		}
		if !sawModelsAuth || !sawModelsUA || !sawModelsExtra || !sawRespAuth || !sawRespUA || !sawRespOrig || !sawRespExtra {
			t.Fatalf("headers missing: models(%v,%v,%v) resp(%v,%v,%v,%v)", sawModelsAuth, sawModelsUA, sawModelsExtra, sawRespAuth, sawRespUA, sawRespOrig, sawRespExtra)
		}
		raw, _ := json.Marshal(res)
		if strings.Contains(string(raw), secretKey) {
			t.Fatalf("probe result leaked secret key: %s", raw)
		}
	})

	t.Run("upstream error redacts raw api key", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"invalid token `+secretKey+` rejected"}}`)
		}))
		defer srv.Close()

		acct := StoredAccount{
			ID:       "relay-2",
			Name:     "bad-relay",
			AuthMode: AuthModeAPIKey,
			AuthData: AuthData{
				Type:    AuthModeAPIKey,
				Key:     &secretKey,
				BaseURL: srv.URL + "/v1",
			},
		}
		res, err := TestRelay(context.Background(), srv.Client(), acct, "gpt-6.3-astra")
		if err != nil {
			t.Fatal(err)
		}
		if res.OK || res.ModelsProbe.OK || res.ResponsesProbe.OK {
			t.Fatalf("expected failed probe, got %+v", res)
		}
		raw, _ := json.Marshal(res)
		if strings.Contains(string(raw), secretKey) {
			t.Fatalf("probe error leaked raw API key: %s", raw)
		}
		if !strings.Contains(res.ModelsProbe.Error, "[REDACTED]") || !strings.Contains(res.ResponsesProbe.Error, "[REDACTED]") {
			t.Fatalf("expected [REDACTED] in probe errors: %+v", res)
		}
	})
}
