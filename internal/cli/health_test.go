// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

func TestHealthCLI(t *testing.T) {
	env := newTestEnv(t, false)
	s := httptest.NewServer(gateway.NewServer(gateway.NewPool(nil, nil, nil, nil), "", "fixture"))
	defer s.Close()
	for _, authorized := range []bool{false, true} {
		key := "wrong"
		if authorized {
			key = "fixture"
		}
		t.Setenv("QUOTASWITCH_GATEWAY_API_KEY", key)
		a, out, _ := env.app("")
		code := a.Run([]string{"ops", "health", "probe", "--listen", strings.TrimPrefix(s.URL, "http://"), "--json"})
		var response struct {
			Data struct {
				Health        bool `json:"healthz"`
				Authenticated bool `json:"authenticated_routing"`
			}
		}
		if json.Unmarshal(out.Bytes(), &response) != nil || !response.Data.Health || response.Data.Authenticated != authorized || (code == 0) != authorized || strings.Contains(out.String(), key) {
			t.Fatal("incorrect probe result")
		}
	}
	a, out, _ := env.app("")
	if a.Run([]string{"ops", "health", "events", "--json"}) != 0 || !strings.Contains(out.String(), `"events": []`) {
		t.Fatal("empty inbox")
	}
}
