// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

func (a *App) cmdHealth(args []string) int {
	fs := a.newFlagSet("ops health")
	listen := fs.String("listen", gateway.DefaultListenAddr, "")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		return a.usageFor("ops health", "expected events or probe")
	}
	switch fs.Arg(0) {
	case "events":
		a.Command = "ops.health.events"
		err := gateway.ConsumeHealthEvents(a.Store.Dir, func(events []gateway.HealthEvent) error {
			if a.JSON {
				return a.emitJSON(map[string]any{"events": events})
			}
			for _, e := range events {
				if _, err := fmt.Fprintln(a.Out, e.At.Format(time.RFC3339), e.Alias, e.Bucket, e.Class, e.State); err != nil {
					return err
				}
				renderSample(a.Out, "", e.Sample)
			}
			return nil
		})
		if err != nil {
			return a.failCode("health_state", "", "could not deliver health transitions")
		}
		return 0
	case "probe":
		a.Command = "ops.health.probe"
		host, _, err := net.SplitHostPort(*listen)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			return a.usageFor("ops health", "expected loopback IP and port")
		}
		key := os.Getenv("QUOTASWITCH_GATEWAY_API_KEY")
		if key == "" {
			key = gateway.DefaultAPIKey
		}
		url := "http://" + *listen
		client := http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		healthy := nativeCodexGatewayReady(url, 0)
		var routing gateway.RoutingSummary
		authenticated := false
		if healthy {
			req, err := http.NewRequest(http.MethodGet, url+"/v1/routing", nil)
			if err == nil {
				req.Header.Set("Authorization", "Bearer "+key)
				if res, err := client.Do(req); err == nil {
					defer res.Body.Close()
					authenticated = res.StatusCode == http.StatusOK && json.NewDecoder(res.Body).Decode(&routing) == nil && routing.Primary.Tier == gateway.TierPrimary
				}
			}
		}
		code := 0
		if !authenticated || routing.HealthWriteFailed {
			code = 1
		}
		if a.JSON {
			return a.emitJSONExit(code, map[string]any{"healthz": healthy, "authenticated_routing": authenticated, "oauth_candidates": routing.OAuthCandidates, "health_write_failed": routing.HealthWriteFailed})
		}
		fmt.Fprintf(a.Out, "healthz=%t authenticated_routing=%t oauth_candidates=%d health_write_failed=%t\n", healthy, authenticated, routing.OAuthCandidates, routing.HealthWriteFailed)
		return code
	default:
		return a.usageFor("ops health", "expected events or probe")
	}
}
