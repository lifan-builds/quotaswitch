// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestHelpJSONMatchesText(t *testing.T) {
	env := newTestEnv(t, false)
	for _, args := range [][]string{{"version", "--help"}, {"help", "version"}, {"help"}, {"--help"}, {"account", "list", "-h"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			app, plain, errOut := env.app("")
			if code := app.Run(args); code != 0 || !strings.Contains(plain.String(), "Usage:") || errOut.Len() != 0 {
				t.Fatalf("text help exit %d, stdout %q, stderr %q", code, plain, errOut)
			}
			app, out, errOut := env.app("")
			if code := app.Run(append(args, "--json")); code != 0 || errOut.Len() != 0 {
				t.Fatalf("JSON help exit %d, stderr %q", code, errOut)
			}
			env := decodeTestEnvelope(t, out)
			want := map[string]string{"version": "version", "help": "help", "--help": "help", "account": "account.list"}[args[0]]
			if env.SchemaVersion != 1 || env.Command != want || env.Error != nil {
				t.Fatalf("unexpected envelope %+v", env)
			}
			var data struct{ Help string }
			if err := json.Unmarshal(env.Data, &data); err != nil || data.Help != plain.String() {
				t.Fatalf("JSON help differs from text help: %s", env.Data)
			}
		})
	}
}

func TestUnknownHelpTopic(t *testing.T) {
	env := newTestEnv(t, false)
	args := []string{"help", "nonesuch"}
	app, out, errOut := env.app("")
	if code := app.Run(args); code != 2 || out.Len() != 0 || !strings.Contains(errOut.String(), `unknown help topic "nonesuch"`) {
		t.Fatalf("text help exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	app, out, errOut = env.app("")
	if code := app.Run(append(args, "--json")); code != 2 || errOut.Len() != 0 {
		t.Fatalf("JSON help exit %d, stderr %q", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "usage" || !strings.Contains(envelope.Error.Message, `unknown help topic "nonesuch"`) {
		t.Fatalf("unexpected error %+v", envelope.Error)
	}
}

func TestRejectExtraHelpAndGatewayStatusArguments(t *testing.T) {
	env := newTestEnv(t, false)
	for _, args := range [][]string{
		{"help", "path", "typo"},
		{"help", "config", "bogus"},
		{"gateway", "status", "typo"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			app, out, stderr := env.app("")
			if code := app.Run(append(args, "--json")); code != 2 {
				t.Fatalf("exit = %d, want 2, stderr = %s", code, stderr)
			}
			if doc := decodeTestEnvelope(t, out).Error; doc == nil || doc.Code != "usage" {
				t.Fatalf("expected usage error, got %+v", doc)
			}
		})
	}
}

func TestGlobalsStopAtDoubleDash(t *testing.T) {
	app, out, stderr := newTestEnv(t, false).app("")
	code := app.Run([]string{"account", "clean", "--dry-run", "--", "--json", "--no-color"})
	if code != 2 || app.JSON || app.NoColor || out.Len() != 0 || !strings.Contains(stderr.String(), "clean takes no positional arguments") {
		t.Fatalf("exit = %d, JSON = %t, NoColor = %t, stdout = %q, stderr = %q", code, app.JSON, app.NoColor, out, stderr)
	}
}
