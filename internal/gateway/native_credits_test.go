// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func nativeCreditServer(t *testing.T, days int, quota string) *Server {
	t.Helper()
	s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer test-token-") {
			t.Error("key sent to subscription usage")
		}
		io.WriteString(w, quota)
	})
	s.CodexResponsesURL = ""
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	s.Pool.Now = func() time.Time { return now }
	store := s.Pool.CodexStore
	data, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	first := now.Add(time.Duration(days) * 24 * time.Hour)
	for _, item := range []struct {
		name        string
		expiry      time.Time
		grant, used float64
	}{
		{"later", first.Add(23 * time.Hour), 90.82, 0},
		{"unknown", now.Add(time.Hour), 0, 0},
		{"expired", now, 100, 0},
		{"spent", now.Add(2 * time.Hour), 10, 10},
		{"missing-key", now.Add(3 * time.Hour), 10, 0},
		{"first", first, 9.55, 0},
	} {
		key := "fixture-" + item.name
		if item.name == "missing-key" {
			key = " "
		}
		acct := codex.StoredAccount{ID: item.name, Name: item.name, AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &key}, SubscriptionExpiresAt: &item.expiry, CreatedAt: now.Add(-24 * time.Hour)}
		data.Accounts = append(data.Accounts, acct)
		if item.grant > 0 {
			if _, err := store.CalibrateCredit(acct, CreditCalibrationHelper(item.grant, item.used, nil), now); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := store.Save(data); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNativeCreditOrder(t *testing.T) {
	for _, tc := range []struct {
		name           string
		days, headroom int
		want           []string
		mode           string
	}{
		{"drain", 7, 90, []string{"first", "later", "acc-1", "acc-2"}, CreditDrain},
		{"normal", 21, 90, []string{"acc-1", "acc-2", "first", "later"}, CreditFallback},
		{"exhausted", 21, 0, []string{"first", "later"}, CreditFallback},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := nativeCreditServer(t, tc.days, availableWeeklyQuota)
			p := s.Pool
			for _, id := range []string{"acc-1", "acc-2"} {
				p.UpdateCodexSeatHeadroom(id, tc.headroom, true)
			}
			for range 3 {
				candidates, err := p.codexCandidates("", nativePoolAuth, TierPrimary)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, c := range candidates {
					got = append(got, c.ID)
				}
				if !slices.Equal(got, tc.want) {
					t.Fatalf("order %v, want %v", got, tc.want)
				}
			}
			for _, alias := range []string{"first", "later", ""} {
				rt, _, err := p.RoutingSummary(s.CodexHome, nil)
				if err != nil {
					t.Fatal(err)
				}
				if alias == "" {
					if rt.CodexCredit != nil {
						t.Fatalf("cooling grant %+v", rt.CodexCredit)
					}
					break
				}
				if rt.CodexCredit == nil || rt.CodexCredit.Account != alias || rt.CodexCredit.Mode != tc.mode || rt.CodexCredit.Model != "gpt-6.3-astra" {
					t.Fatalf("credit target %+v", rt.CodexCredit)
				}
				p.MarkCooldown(BackendCodex, alias, time.Hour)
			}
			candidates, _ := p.codexCandidates("", nativePoolAuth, TierPrimary)
			if _, hasAPI := candidateModes(candidates); hasAPI {
				t.Fatal("all grants cooling, unavailable or spent")
			}
		})
	}
}

func TestNativeCreditRequests(t *testing.T) {
	const exhausted = `{"rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":18000}}}`
	for _, tc := range []struct {
		name         string
		days         int
		quota, model string
		fail         int
		want         []string
		wantModel    string
	}{
		{"drain zstd", 7, availableWeeklyQuota, "gpt-6.3-astra", 0, []string{"fixture-first"}, "gpt-6.3-astra"},
		{"reserve", 21, nearWeeklyLimit, "gpt-6.3-astra", 0, []string{"fixture-first"}, "gpt-6.3-astra"},
		{"live exhaustion", 21, exhausted, "gpt-5.4", 0, []string{"fixture-first"}, "gpt-5.4"},
		{"exhausted key", 7, availableWeeklyQuota, "gpt-6.3-astra", 429, []string{"fixture-first", "fixture-later"}, "gpt-6.3-astra"},
		{"unhealthy key", 7, availableWeeklyQuota, "gpt-5.3-codex", 401, []string{"fixture-first", "fixture-later"}, "gpt-5.4"},
		{"both keys fail", 7, availableWeeklyQuota, "gpt-6.3-astra", 503, []string{"fixture-first", "fixture-later", "test-token-1"}, "gpt-6.3-astra"},
		{"OAuth first", 21, availableWeeklyQuota, "gpt-6.3-astra", 0, []string{"test-token-1"}, "gpt-6.3-astra"},
		{"OAuth 429", 21, availableWeeklyQuota, "gpt-6.3-astra", 429, []string{"test-token-1", "test-token-2", "fixture-first"}, "gpt-6.3-astra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := nativeCreditServer(t, tc.days, tc.quota)
			raw := []byte(`{"model":"` + tc.model + `","stream":true,"input":[{"type":"additional_tools","tools":[]},{"type":"message","role":"user","content":"test"},{"type":"configuration_update","reasoning":{"effort":"xhigh"}}],"service_tier":"priority","client_metadata":{"session_id":"private"},"store":false,"reasoning":{"effort":"xhigh"},"seed":9007199254740993}`)
			enc, err := zstd.NewWriter(nil)
			if err != nil {
				t.Fatal(err)
			}
			wire := enc.EncodeAll(raw, nil)
			enc.Close()
			var got []string
			s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
				token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				got = append(got, token)
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				if strings.HasPrefix(token, "fixture-") {
					if r.URL.String() != DefaultOpenAIResponsesURL || r.Header.Get("Content-Encoding") != "" || r.Header.Get("ChatGPT-Account-Id") != "" || r.Header.Get("X-Codex-Turn-State") != "" {
						t.Error("platform used Codex transport")
					}
					var fields map[string]json.RawMessage
					if json.Unmarshal(body, &fields) != nil || string(fields["model"]) != "\""+tc.wantModel+"\"" || fields["service_tier"] != nil || fields["client_metadata"] != nil || string(fields["seed"]) != "9007199254740993" || !bytes.Contains(fields["input"], []byte("additional_tools")) || string(fields["reasoning"]) != `{"effort":"xhigh"}` {
						t.Fatalf("platform body %s", body)
					}
					if bytes.Contains(fields["input"], []byte("configuration_update")) != (tc.wantModel == "gpt-6.3-astra") {
						t.Fatalf("incorrect configuration for %s: %s", tc.wantModel, fields["input"])
					}
				} else if r.URL.String() != DefaultCodexResponsesURL || !bytes.Equal(body, wire) || r.Header.Get("Content-Encoding") != "zstd" || r.Header.Get("X-Codex-Turn-State") != "private" {
					t.Error("OAuth request changed")
				}
				if len(got) < len(tc.want) {
					msg := "unavailable"
					if tc.fail == 429 {
						msg = `{"error":{"code":"insufficient_quota"}}`
					}
					return &http.Response{StatusCode: tc.fail, Body: io.NopCloser(strings.NewReader(msg))}, nil
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(completedCodexTestStream))}, nil
			})
			r := httptest.NewRequest("POST", nativeCodexPath+"/responses", bytes.NewReader(wire))
			r.RemoteAddr = "127.0.0.1:5000"
			r.Header.Set("Authorization", "Bearer test-token-1")
			r.Header.Set(HeaderAccount, "unknown")
			r.Header.Set(HeaderTier, TierBackground)
			r.Header.Set(HeaderAuth, "credits_first")
			r.Header.Set("Content-Encoding", "zstd")
			r.Header.Set("X-Codex-Turn-State", "private")
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, r)
			if rec.Code != 200 || !slices.Equal(got, tc.want) || rec.Header().Get(HeaderModel) != tc.wantModel || rec.Header().Get(HeaderTier) != TierPrimary || rec.Body.String() != completedCodexTestStream {
				t.Fatalf("got %v, want %v, response %d %v %s", got, tc.want, rec.Code, rec.Header(), rec.Body)
			}
			if strings.HasPrefix(got[len(got)-1], "fixture-") {
				alias := strings.TrimPrefix(got[len(got)-1], "fixture-")
				if rec.Header().Get(HeaderAuth) != "api_key" || rec.Header().Get(HeaderAccount) != alias || s.Stats.PromoCreditRequests.Load() != 1 {
					t.Fatalf("API route %v", rec.Header())
				}
				report, err := s.Pool.CreditsSummary()
				if err != nil {
					t.Fatal(err)
				}
				for _, acct := range report.Accounts {
					if acct.ID == alias {
						if acct.Requests != 1 || acct.LastModel != tc.wantModel || acct.InputTokens != 2 || acct.OutputTokens != 3 || acct.MeteredUSD <= 0 {
							t.Fatalf("metering %+v", acct)
						}
					} else if acct.Requests != 0 {
						t.Fatalf("charged %s", acct.ID)
					}
					if acct.ID == "first" && alias == "later" && (!acct.CoolingDown || acct.Exhausted != (tc.fail == 429)) {
						t.Fatalf("failure state %+v", acct)
					}
				}
			} else if rec.Header().Get(HeaderAuth) != "oauth" || s.Stats.PromoCreditRequests.Load() != 0 {
				t.Fatalf("OAuth route %v", rec.Header())
			}
		})
	}
}
