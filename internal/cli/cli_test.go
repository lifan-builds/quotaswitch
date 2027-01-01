// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/desktop"
	"github.com/lifan-builds/quotaswitch/internal/oauth"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

var testNow = time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

func makeCLIToken(t *testing.T, email, subject, refresh string) []byte {
	t.Helper()
	document := map[string]any{
		"token": map[string]any{
			"access_token":  "access-" + refresh,
			"token_type":    "Bearer",
			"refresh_token": refresh,
			"expiry":        testNow.Add(time.Hour).Format(time.RFC3339Nano),
		},
		"auth_method": "consumer",
		"id_token":    makeCLIIDToken(t, email, subject),
	}
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func makeCLIIDToken(t *testing.T, email, subject string) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"email": email, "sub": subject})
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
}

type testEnv struct {
	dir       string
	tokenPath string
	storeDir  string
	raw       []byte
}

func newTestEnv(t *testing.T, withToken bool) *testEnv {
	t.Helper()
	dir := t.TempDir()
	env := &testEnv{
		dir:       dir,
		tokenPath: filepath.Join(dir, "agy", "antigravity-oauth-token"),
		storeDir:  filepath.Join(dir, "config"),
	}
	if withToken {
		env.raw = makeCLIToken(t, "user@example.com", "subject-1", "refresh-1")
		if err := os.MkdirAll(filepath.Dir(env.tokenPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(env.tokenPath, env.raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return env
}

func (e *testEnv) app(input string) (*App, *bytes.Buffer, *bytes.Buffer) {
	out := &bytes.Buffer{}
	errOut := &bytes.Buffer{}
	store := registry.NewStore(e.storeDir)
	deskMgr := desktop.NewManager(filepath.Join(e.dir, "desktop_config"), "/bin/echo", store.Backups.Dir)
	deskMgr.Ops = &desktop.ProcessOps{
		FindProcesses: func() ([]int, error) {
			return nil, nil
		},
		KillProcess: func(pid int) error {
			return nil
		},
		StartProcess: func(bin string) error {
			return nil
		},
	}
	return &App{
		In:      strings.NewReader(input),
		Out:     out,
		Err:     errOut,
		Store:   store,
		Storage: &agy.Storage{Service: "test", User: "test", FilePath: e.tokenPath, NoKeyring: true, Backup: store.Backups},
		Desktop: deskMgr,
		// Never read the developer's ~/.antigravity/settings.json: it can
		// point dash/status at a live gateway on this machine.
		GatewaySettingsPath: filepath.Join(e.dir, "settings.json"),
		CodexIgniteDelay:    -1,
		Now:                 func() time.Time { return testNow },
		TTY:                 false,
		OutTTY:              false,
	}, out, errOut
}

func addSecondAccount(t *testing.T, env *testEnv, email, subject, refresh, alias string) {
	t.Helper()
	path := filepath.Join(env.dir, subject+".json")
	if err := os.WriteFile(path, makeCLIToken(t, email, subject, refresh), 0o600); err != nil {
		t.Fatal(err)
	}
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "import", path, "--alias", alias}); code != 0 {
		t.Fatalf("import %s exit = %d, stderr = %s", alias, code, errOut)
	}
}

func TestAllProviderReports(t *testing.T) {
	env, store := newDashEnv(t)
	for _, command := range []string{"list", "usage"} {
		app, out, stderr := env.app("")
		app.CodexStore = store
		if code := app.Run([]string{"account", command, "--provider=all", "--json"}); code != 0 {
			t.Fatalf("%s exit=%d stderr=%s", command, code, stderr)
		}
		doc := decodeTestEnvelope(t, out)
		var rows map[string][]accountRow
		if err := json.Unmarshal(doc.Data, &rows); err != nil || len(rows) != 2 || len(rows["agy"]) != 1 || len(rows["codex"]) != 1 {
			t.Errorf("unexpected %s providers: %s (%v)", command, doc.Data, err)
		}
	}
}

func TestCLILifecycle(t *testing.T) {
	env := newTestEnv(t, true)

	app, out, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "personal"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out.String(), "Added account") {
		t.Errorf("add output = %q", out.String())
	}

	app, out, _ = env.app("")
	if code := app.Run([]string{"account", "list", "--json"}); code != 0 {
		t.Fatalf("list exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.SchemaVersion != 1 || envelope.Command != "account.list" || envelope.Error != nil {
		t.Fatalf("unexpected list envelope: %+v", envelope)
	}
	var listPayload struct {
		Accounts []accountRow `json:"accounts"`
		Current  *accountRow  `json:"current"`
	}
	if err := json.Unmarshal(envelope.Data, &listPayload); err != nil {
		t.Fatal(err)
	}
	if len(listPayload.Accounts) != 1 {
		t.Fatalf("accounts = %d", len(listPayload.Accounts))
	}
	if !listPayload.Accounts[0].Active || listPayload.Accounts[0].Alias != "personal" {
		t.Errorf("unexpected account: %+v", listPayload.Accounts[0])
	}
	if listPayload.Current == nil || !listPayload.Current.Stored {
		t.Errorf("unexpected current: %+v", listPayload.Current)
	}

	app, _, _ = env.app("")
	if code := app.Run([]string{"switch", "agy", "1"}); code != 0 {
		t.Fatalf("switch exit = %d", code)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(env.tokenPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("token permissions = %o", info.Mode().Perm())
		}
	}

	app, _, errOut = env.app("")
	if code := app.Run([]string{"account", "alias", "set", "1", "work"}); code != 0 {
		t.Fatalf("alias exit = %d, stderr = %s", code, errOut)
	}

	exportDir := filepath.Join(env.dir, "export")
	app, _, errOut = env.app("")
	if code := app.Run([]string{"account", "export", "--dir", exportDir}); code != 0 {
		t.Fatalf("export exit = %d, stderr = %s", code, errOut)
	}
	entries, err := os.ReadDir(exportDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("exported files = %d", len(entries))
	}
	exported := filepath.Join(exportDir, entries[0].Name())

	// Flags after the positional argument must still parse.
	app, _, errOut = env.app("")
	if code := app.Run([]string{"account", "import", exported, "--alias", "imported"}); code != 0 {
		t.Fatalf("import exit = %d, stderr = %s", code, errOut)
	}

	app, out, _ = env.app("")
	if code := app.Run([]string{"--json", "account", "list"}); code != 0 {
		t.Fatalf("list exit = %d", code)
	}
	envelope = decodeTestEnvelope(t, out)
	if envelope.Command != "account.list" {
		t.Fatalf("command = %q", envelope.Command)
	}
	listPayload.Accounts = nil
	if err := json.Unmarshal(envelope.Data, &listPayload); err != nil {
		t.Fatal(err)
	}
	if len(listPayload.Accounts) != 1 || listPayload.Accounts[0].Alias != "imported" {
		t.Errorf("unexpected accounts after import: %+v", listPayload.Accounts)
	}

	app, _, errOut = env.app("")
	if code := app.Run([]string{"account", "remove", "--all", "--yes", "--logout"}); code != 0 {
		t.Fatalf("remove exit = %d, stderr = %s", code, errOut)
	}
	if _, err := os.Stat(env.tokenPath); !os.IsNotExist(err) {
		t.Error("token file should have been removed")
	}

	app, out, _ = env.app("")
	if code := app.Run([]string{"account", "list"}); code != 0 {
		t.Fatalf("list exit = %d", code)
	}
	if !strings.Contains(out.String(), "No accounts yet") {
		t.Errorf("list output = %q", out.String())
	}
}

func TestSwitchPrevious(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")

	store := registry.NewStore(env.storeDir)
	app, out, errOut := env.app("")
	if code := app.Run([]string{"switch", "agy", "second", "--json"}); code != 0 {
		t.Fatalf("switch exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	var data struct {
		Account registry.Account `json:"account"`
	}
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.Account.Email != "second@example.com" {
		t.Errorf("switched account = %+v", data.Account)
	}
	reg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if reg.Active != data.Account.ID || reg.Previous == "" {
		t.Fatalf("active = %q, previous = %q", reg.Active, reg.Previous)
	}
	previousID := reg.Previous

	app, out, errOut = env.app("")
	if code := app.Run([]string{"switch", "agy", "-", "--json"}); code != 0 {
		t.Fatalf("switch - exit = %d, stderr = %s", code, errOut)
	}
	envelope = decodeTestEnvelope(t, out)
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.Account.ID != previousID || data.Account.Email != "user@example.com" {
		t.Errorf("previous switch = %+v, want %q", data.Account, previousID)
	}
	reg, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if reg.Active != previousID {
		t.Errorf("active = %q, want %q", reg.Active, previousID)
	}
}

func TestSwitchPreviousMissing(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}

	app, out, _ := env.app("")
	if code := app.Run([]string{"switch", "agy", "-", "--json"}); code != 1 {
		t.Fatalf("switch - exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "previous_not_found" {
		t.Fatalf("unexpected error: %+v", envelope.Error)
	}
}

func TestSwitchAmbiguousPicker(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")

	app, out, errOut := env.app("2\n")
	app.TTY = true
	app.Usage = &testUsageProvider{snapshot: usageSnapshot()}
	if code := app.Run([]string{"switch", "agy", "example.com"}); code != 0 {
		t.Fatalf("switch exit = %d, stderr = %s", code, errOut)
	}
	for _, want := range []string{"Select an account to activate", "PLAN", "WEEKLY RESET", "Gemini Models", "01", "02", "Switched to second"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("picker output missing %q: %q", want, out.String())
		}
	}
}

func TestSwitchNoQueryPickerUsage(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")

	app, out, errOut := env.app("2\n")
	app.TTY = true
	app.Usage = &testUsageProvider{snapshot: usageSnapshot()}
	if code := app.Run([]string{"switch", "agy"}); code != 0 {
		t.Fatalf("switch exit = %d, stderr = %s", code, errOut)
	}
	for _, want := range []string{"PLAN", "5H", "WEEKLY", "GROUP", "WEEKLY RESET", "Gemini Models", "Switched to second"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("switch picker output missing %q: %q", want, out.String())
		}
	}
}

func TestSwitchAmbiguousNonTTY(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")

	app, out, _ := env.app("")
	if code := app.Run([]string{"switch", "agy", "example.com", "--json"}); code != 1 {
		t.Fatalf("switch exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "ambiguous_query" {
		t.Fatalf("unexpected error: %+v", envelope.Error)
	}
	if len(envelope.Error.Candidates) != 2 {
		t.Errorf("candidates = %d", len(envelope.Error.Candidates))
	}
}

type confirmationReader func()

func (confirm confirmationReader) Read(p []byte) (int, error) {
	confirm()
	return copy(p, "y\n"), io.EOF
}

func TestRemovePreservesConcurrentAddDuringPrompt(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, stderr := env.app("")
	if _, err := app.Store.Upsert(env.raw, "first", true); err != nil {
		t.Fatal(err)
	}
	app.TTY = true
	app.In = confirmationReader(func() {
		addSecondAccount(t, env, "later@example.com", "second", "later", "second")
	})
	if code := app.Run([]string{"account", "remove", "--all"}); code != 0 {
		t.Fatalf("remove failed: %s", stderr)
	}
	reg, err := app.Store.Load()
	if err != nil || len(reg.Accounts) != 1 || reg.Accounts[0].Alias != "second" {
		t.Fatalf("lost account added during confirmation: %+v, %v", reg, err)
	}
}

func TestRemovePreservesSnapshotsOnRegistryFailure(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, _ := env.app("")
	result, err := app.Store.Upsert(env.raw, "first", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(app.Store.Backups.Dir, ".snapshots.lock"), 0700); err != nil {
		t.Fatal(err)
	}
	if code := app.Run([]string{"account", "remove", "--all", "--yes"}); code == 0 {
		t.Fatal("expected removal to fail")
	}
	if got, err := app.Store.LoadToken(result.Account.ID); err != nil || !bytes.Equal(got, env.raw) {
		t.Fatalf("lost snapshot: %v", err)
	}
}

func TestRemoveLogoutKeepsUnrelatedCredential(t *testing.T) {
	env := newTestEnv(t, true)
	addSecondAccount(t, env, "other@example.com", "second", "later", "second")
	app, _, stderr := env.app("")
	if code := app.Run([]string{"account", "remove", "second", "--yes", "--logout"}); code != 0 {
		t.Fatalf("remove failed: %s", stderr)
	}
	if got, err := os.ReadFile(env.tokenPath); err != nil || !bytes.Equal(got, env.raw) {
		t.Fatalf("unrelated live credential removed: %v", err)
	}
}

func TestRemoveClearsPrevious(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")

	app, _, errOut = env.app("")
	if code := app.Run([]string{"switch", "agy", "second", "--json"}); code != 0 {
		t.Fatalf("switch exit = %d, stderr = %s", code, errOut)
	}
	store := registry.NewStore(env.storeDir)
	reg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if reg.Previous == "" {
		t.Fatal("previous account not recorded")
	}

	app, _, errOut = env.app("")
	if code := app.Run([]string{"account", "remove", "first", "--yes", "--json"}); code != 0 {
		t.Fatalf("remove exit = %d, stderr = %s", code, errOut)
	}
	reg, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if reg.Previous != "" {
		t.Errorf("previous = %q after removing it", reg.Previous)
	}

	app, out, _ := env.app("")
	if code := app.Run([]string{"switch", "agy", "-", "--json"}); code != 1 {
		t.Fatalf("switch - exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "previous_not_found" {
		t.Fatalf("unexpected error: %+v", envelope.Error)
	}
}

func TestCLIWithoutCredentials(t *testing.T) {
	env := newTestEnv(t, false)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add"}); code != 1 {
		t.Fatalf("add exit = %d", code)
	}
	if !strings.Contains(errOut.String(), "no agy credentials") {
		t.Errorf("stderr = %q", errOut.String())
	}

	app, _, errOut = env.app("")
	if code := app.Run([]string{"switch", "agy"}); code != 1 {
		t.Fatalf("switch exit = %d", code)
	}
	if !strings.Contains(errOut.String(), "no stored accounts") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestCLIHelpAndUnknown(t *testing.T) {
	env := newTestEnv(t, false)
	app, out, _ := env.app("")
	if code := app.Run([]string{"help"}); code != 0 {
		t.Fatalf("help exit = %d", code)
	}
	if !strings.Contains(out.String(), "switch") {
		t.Errorf("help output missing commands")
	}

	app, _, _ = env.app("")
	if code := app.Run([]string{"unknown-command"}); code != 2 {
		t.Errorf("unknown command exit = %d", code)
	}

	app, out, _ = env.app("")
	if code := app.Run([]string{"help", "switch", "agy"}); code != 0 {
		t.Fatalf("help switch exit = %d", code)
	}
	if !strings.Contains(out.String(), "interactive picker") {
		t.Errorf("switch help output = %q", out.String())
	}
}

func TestDailyAndAdvancedHelp(t *testing.T) {
	env := newTestEnv(t, false)
	app, out, _ := env.app("")
	if app.Run(nil) != 0 {
		t.Fatal("missing help")
	}
	var names []string
	for _, line := range strings.Split(out.String(), "\n") {
		if len(line) > 80 {
			t.Errorf("overlong help: %s", line)
		}
		if strings.HasPrefix(line, "  ") {
			names = append(names, strings.Fields(line)[0])
		}
	}
	if strings.Join(names, " ") != "quota login switch gateway" {
		t.Fatalf("daily commands: %v", names)
	}
	out.Reset()
	if app.Run([]string{"help", "all"}) != 0 {
		t.Fatal("missing advanced help")
	}
	for _, spec := range commandSpecs {
		if !strings.Contains(out.String(), "\n  "+spec.Name+" ") {
			t.Errorf("missing %s", spec.Name)
		}
	}
}

func TestUsageErrorsExitTwo(t *testing.T) {
	env := newTestEnv(t, false)
	cases := []struct {
		name string
		args []string
	}{
		{"list extra", []string{"account", "list", "extra"}},
		{"add extra", []string{"account", "add", "extra"}},
		{"add invalid alias", []string{"account", "add", "--alias", "1"}},
		{"login extra", []string{"login", "agy", "extra"}},
		{"login invalid alias", []string{"login", "agy", "--alias", "1"}},
		{"switch two queries", []string{"switch", "agy", "one", "two"}},
		{"remove all plus query", []string{"account", "remove", "--all", "work"}},
		{"remove missing selector", []string{"account", "remove"}},
		{"alias missing subcommand", []string{"account", "alias"}},
		{"alias set missing alias", []string{"account", "alias", "set", "work"}},
		{"alias list extra", []string{"account", "alias", "list", "extra"}},
		{"import missing path", []string{"account", "import"}},
		{"status extra", []string{"account", "status", "extra"}},
		{"path extra", []string{"account", "path", "extra"}},
		{"version extra", []string{"version", "extra"}},
		{"unknown flag", []string{"account", "list", "--nope"}},
		{"unknown command", []string{"unknown-command"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, _, errOut := env.app("")
			if code := app.Run(tc.args); code != 2 {
				t.Fatalf("exit = %d, stderr = %s", code, errOut)
			}
			for _, want := range []string{"error:", "Usage:", "hint:"} {
				if !strings.Contains(errOut.String(), want) {
					t.Errorf("stderr missing %q: %q", want, errOut.String())
				}
			}
		})
	}
}

func TestAliasSubcommandHelp(t *testing.T) {
	env := newTestEnv(t, false)
	for _, args := range [][]string{
		{"account", "alias", "--help"},
	} {
		app, out, errOut := env.app("")
		if code := app.Run(args); code != 0 {
			t.Errorf("%v exit = %d, stderr = %s", args, code, errOut)
			continue
		}
		if !strings.Contains(out.String(), "Usage:") {
			t.Errorf("%v output = %q", args, out.String())
		}
	}
}

func TestJSONEnvelopeVersionAndPath(t *testing.T) {
	env := newTestEnv(t, false)

	app, out, errOut := env.app("")
	if code := app.Run([]string{"-v", "--json"}); code != 0 {
		t.Fatalf("version exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.SchemaVersion != 1 || envelope.Command != "version" || envelope.Error != nil {
		t.Fatalf("unexpected version envelope: %+v", envelope)
	}
	var versionData struct {
		Version     string `json:"version"`
		Attribution string `json:"attribution"`
	}
	if err := json.Unmarshal(envelope.Data, &versionData); err != nil {
		t.Fatal(err)
	}
	if versionData.Version != Version {
		t.Errorf("version = %q, want %q", versionData.Version, Version)
	}
	if versionData.Attribution != Attribution {
		t.Errorf("attribution = %q, want %q", versionData.Attribution, Attribution)
	}
	if errOut.Len() != 0 {
		t.Errorf("version stderr = %q", errOut.String())
	}

	app, out, errOut = env.app("")
	if code := app.Run([]string{"account", "path", "--json"}); code != 0 {
		t.Fatalf("path exit = %d, stderr = %s", code, errOut)
	}
	envelope = decodeTestEnvelope(t, out)
	if envelope.SchemaVersion != 1 || envelope.Command != "account.path" || envelope.Error != nil {
		t.Fatalf("unexpected path envelope: %+v", envelope)
	}
	var pathData map[string]any
	if err := json.Unmarshal(envelope.Data, &pathData); err != nil {
		t.Fatal(err)
	}
	registryDir, _ := pathData["registry"].(string)
	registryFile, _ := pathData["registry_file"].(string)
	if registryDir == "" || registryFile == "" {
		t.Errorf("unexpected path data: %+v", pathData)
	}
	if errOut.Len() != 0 {
		t.Errorf("path stderr = %q", errOut.String())
	}
}

func TestJSONUsageErrors(t *testing.T) {
	env := newTestEnv(t, false)
	cases := []struct {
		name    string
		args    []string
		command string
	}{
		{"extra positional", []string{"account", "list", "extra", "--json"}, "account.list"},
		{"unknown flag", []string{"account", "list", "--json", "--nope"}, "account.list"},
		{"unknown command", []string{"unknown-command", "--json"}, "unknown-command"},
		{"no command", []string{"--json"}, "help"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, out, errOut := env.app("")
			if code := app.Run(tc.args); code != 2 {
				t.Fatalf("exit = %d, stderr = %s", code, errOut)
			}
			envelope := decodeTestEnvelope(t, out)
			if envelope.SchemaVersion != 1 || envelope.Command != tc.command {
				t.Fatalf("unexpected envelope: %+v", envelope)
			}
			if envelope.Error == nil {
				t.Fatal("missing error document")
			}
			if envelope.Error.Code != "usage" {
				t.Errorf("code = %q", envelope.Error.Code)
			}
			if envelope.Error.Message == "" || envelope.Error.Hint == "" {
				t.Errorf("incomplete error: %+v", envelope.Error)
			}
			if errOut.Len() != 0 {
				t.Errorf("stderr = %q", errOut.String())
			}
		})
	}
}

func TestJSONOperationError(t *testing.T) {
	env := newTestEnv(t, false)
	app, out, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--json"}); code != 1 {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.SchemaVersion != 1 || envelope.Command != "account.add" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
	if envelope.Error == nil || envelope.Error.Code != "credential_not_found" {
		t.Fatalf("unexpected error: %+v", envelope.Error)
	}
	if !strings.Contains(envelope.Error.Message, "no agy credentials") {
		t.Errorf("message = %q", envelope.Error.Message)
	}
	if envelope.Error.Hint == "" {
		t.Errorf("missing hint: %+v", envelope.Error)
	}
	if errOut.Len() != 0 {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestJSONWarningsStayOnStderr(t *testing.T) {
	env := newTestEnv(t, false)
	app, out, errOut := env.app("")
	app.JSON = true
	app.Command = "login.agy"
	result := registry.UpsertResult{
		Created: true,
		Account: registry.Account{ID: "acct_test", Email: "user@example.com"},
	}
	if code := app.finishLogin(result, agy.WriteReport{}, []string{"test warning"}); code != 0 {
		t.Fatalf("finishLogin exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Command != "login.agy" {
		t.Fatalf("command = %q", envelope.Command)
	}
	if bytes.Contains(out.Bytes(), []byte(`"warnings"`)) {
		t.Errorf("warnings leaked into JSON: %q", out.String())
	}
	if !strings.Contains(errOut.String(), "warning: test warning") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestAliasMessages(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}

	cases := []struct {
		args []string
		want string
	}{
		{[]string{"account", "alias", "set", "1", "work"}, "Set alias"},
		{[]string{"account", "alias", "set", "1", "work"}, "already"},
		{[]string{"account", "alias", "set", "1", "office"}, "Updated alias"},
		{[]string{"account", "alias", "clear", "1"}, "Cleared alias"},
	}
	for _, tc := range cases {
		app, out, errOut := env.app("")
		if code := app.Run(tc.args); code != 0 {
			t.Fatalf("%v exit = %d, stderr = %s", tc.args, code, errOut)
		}
		if !strings.Contains(out.String(), tc.want) {
			t.Errorf("%v output = %q, want %q", tc.args, out.String(), tc.want)
		}
	}
}

func TestAliasAmbiguousPicker(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")

	store := registry.NewStore(env.storeDir)
	reg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	firstMatches := reg.Resolve("first")
	if len(firstMatches) != 1 {
		t.Fatalf("first account matches = %d", len(firstMatches))
	}
	firstID := firstMatches[0].ID

	app, out, errOut := env.app("1\n")
	app.TTY = true
	if code := app.Run([]string{"account", "alias", "set", "example.com", "chosen"}); code != 0 {
		t.Fatalf("alias exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out.String(), "Select an account") {
		t.Errorf("missing candidate picker: %q", out.String())
	}
	reg, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	account := reg.FindByID(firstID)
	if account == nil || account.Alias != "chosen" {
		t.Errorf("first account = %+v", account)
	}
}

func TestRemoveAtomicResolution(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")

	app, out, _ := env.app("")
	if code := app.Run([]string{"account", "remove", "first", "missing", "--yes", "--json"}); code != 1 {
		t.Fatalf("remove exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "account_not_found" {
		t.Fatalf("unexpected error: %+v", envelope.Error)
	}

	reg, err := registry.NewStore(env.storeDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Accounts) != 2 {
		t.Errorf("accounts = %d after failed resolution", len(reg.Accounts))
	}
	if _, err := os.Stat(env.tokenPath); err != nil {
		t.Errorf("first snapshot was removed before resolution completed: %v", err)
	}
}

func TestRemoveDeduplicatesSelectors(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")

	app, out, _ := env.app("")
	if code := app.Run([]string{"account", "remove", "first", "first", "--yes", "--json"}); code != 0 {
		t.Fatalf("remove exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	var data struct {
		Removed []registry.Account `json:"removed"`
	}
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Removed) != 1 {
		t.Errorf("removed = %d, want 1", len(data.Removed))
	}

	reg, err := registry.NewStore(env.storeDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Accounts) != 1 {
		t.Errorf("accounts = %d, want 1", len(reg.Accounts))
	}
}

func TestRemoveAmbiguousPicker(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")

	store := registry.NewStore(env.storeDir)
	reg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	secondMatches := reg.Resolve("second")
	if len(secondMatches) != 1 {
		t.Fatalf("second account matches = %d", len(secondMatches))
	}
	secondID := secondMatches[0].ID

	app, out, errOut := env.app("2\n")
	app.TTY = true
	if code := app.Run([]string{"account", "remove", "example.com", "--yes"}); code != 0 {
		t.Fatalf("remove exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out.String(), "Select an account to remove") {
		t.Errorf("missing candidate picker: %q", out.String())
	}
	reg, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Accounts) != 1 || reg.FindByID(secondID) != nil {
		t.Errorf("unexpected accounts after remove: %+v", reg.Accounts)
	}
}

func TestExportAmbiguousPicker(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")

	dir := filepath.Join(env.dir, "export-picker")
	app, out, errOut := env.app("1\n")
	app.TTY = true
	if code := app.Run([]string{"account", "export", "--dir", dir, "example.com"}); code != 0 {
		t.Fatalf("export exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out.String(), "Select an account to export") {
		t.Errorf("missing candidate picker: %q", out.String())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("exported files = %d", len(entries))
	}
}

func TestCleanJSON(t *testing.T) {
	env := newTestEnv(t, false)
	store := registry.NewStore(env.storeDir)
	if err := store.Save(&registry.Registry{Version: 1}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(store.AccountsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	orphanPath := filepath.Join(store.AccountsDir, "acct_orphan.json")
	if err := os.WriteFile(orphanPath, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}

	app, out, errOut := env.app("")
	if code := app.Run([]string{"account", "clean", "--dry-run", "--json"}); code != 0 {
		t.Fatalf("clean exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Command != "account.clean" {
		t.Fatalf("command = %q", envelope.Command)
	}
	var data struct {
		DryRun    bool     `json:"dry_run"`
		Backups   []string `json:"backups"`
		Snapshots []string `json:"snapshots"`
		Preserved bool     `json:"preserved"`
	}
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if !data.DryRun || data.Preserved || !reflect.DeepEqual(data.Snapshots, []string{"acct_orphan.json"}) {
		t.Fatalf("unexpected dry-run data: %+v", data)
	}
	if _, err := os.Stat(orphanPath); err != nil {
		t.Errorf("dry run removed orphan: %v", err)
	}

	app, out, errOut = env.app("")
	if code := app.Run([]string{"account", "clean", "--json"}); code != 0 {
		t.Fatalf("clean exit = %d, stderr = %s", code, errOut)
	}
	envelope = decodeTestEnvelope(t, out)
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.DryRun || data.Preserved || !reflect.DeepEqual(data.Snapshots, []string{"acct_orphan.json"}) {
		t.Fatalf("unexpected clean data: %+v", data)
	}
	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Errorf("orphan still exists: %v", err)
	}

	app, out, errOut = env.app("")
	if code := app.Run([]string{"account", "clean", "--json"}); code != 0 {
		t.Fatalf("second clean exit = %d, stderr = %s", code, errOut)
	}
	envelope = decodeTestEnvelope(t, out)
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Snapshots) != 0 {
		t.Errorf("snapshots = %v after clean", data.Snapshots)
	}
}

func writeTestToken(t *testing.T, dir, name, email, subject, refresh string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, makeCLIToken(t, email, subject, refresh), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestImportReportSkipsInvalidFiles(t *testing.T) {
	env := newTestEnv(t, false)
	dir := filepath.Join(env.dir, "imports")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestToken(t, dir, "a.json", "a@example.com", "subject-a", "refresh-a")
	writeTestToken(t, dir, "b.json", "b@example.com", "subject-b", "refresh-b")
	badPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	app, out, errOut := env.app("")
	if code := app.Run([]string{"account", "import", dir, "--json"}); code != 0 {
		t.Fatalf("import exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Command != "account.import" {
		t.Fatalf("command = %q", envelope.Command)
	}
	var report importReport
	if err := json.Unmarshal(envelope.Data, &report); err != nil {
		t.Fatal(err)
	}
	if report.Summary.Imported != 2 || report.Summary.Updated != 0 || report.Summary.Skipped != 1 || report.Summary.Total != 3 {
		t.Fatalf("summary = %+v", report.Summary)
	}
	if len(report.Files) != 3 || report.Files[2].Outcome != outcomeSkipped || report.Files[2].Reason != "invalid credential" {
		t.Errorf("files = %+v", report.Files)
	}
	reg, err := registry.NewStore(env.storeDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Accounts) != 2 {
		t.Errorf("accounts = %d, want 2", len(reg.Accounts))
	}
}

func TestImportReportHuman(t *testing.T) {
	env := newTestEnv(t, false)
	dir := filepath.Join(env.dir, "imports-human")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestToken(t, dir, "good.json", "good@example.com", "subject-good", "refresh-good")
	badPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badPath, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}

	app, out, errOut := env.app("")
	if code := app.Run([]string{"account", "import", dir}); code != 0 {
		t.Fatalf("import exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out.String(), "imported  good.json") {
		t.Errorf("stdout = %q", out.String())
	}
	if !strings.Contains(out.String(), "Import Summary: 1 imported, 0 updated, 1 skipped") {
		t.Errorf("stdout summary = %q", out.String())
	}
	if !strings.Contains(errOut.String(), "skipped  bad.json: invalid credential") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestImportSingleInvalidFails(t *testing.T) {
	env := newTestEnv(t, false)
	badPath := filepath.Join(env.dir, "bad.json")
	if err := os.WriteFile(badPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	app, out, _ := env.app("")
	if code := app.Run([]string{"account", "import", badPath, "--json"}); code != 1 {
		t.Fatalf("import exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	var report importReport
	if err := json.Unmarshal(envelope.Data, &report); err != nil {
		t.Fatal(err)
	}
	if report.Summary.Imported != 0 || report.Summary.Skipped != 1 || report.Summary.Total != 1 {
		t.Errorf("summary = %+v", report.Summary)
	}
	if len(report.Files) != 1 || report.Files[0].Reason != "invalid credential" {
		t.Errorf("files = %+v", report.Files)
	}
}

func TestImportActivate(t *testing.T) {
	env := newTestEnv(t, false)
	path := writeTestToken(t, env.dir, "new.json", "new@example.com", "subject-new", "refresh-new")
	app, out, errOut := env.app("")
	if code := app.Run([]string{"account", "import", path, "--activate", "--json"}); code != 0 {
		t.Fatalf("import exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	var report importReport
	if err := json.Unmarshal(envelope.Data, &report); err != nil {
		t.Fatal(err)
	}
	if !report.Activated || report.Summary.Imported != 1 {
		t.Errorf("report = %+v", report)
	}
	if _, err := os.Stat(env.tokenPath); err != nil {
		t.Errorf("live credential was not written: %v", err)
	}
	reg, err := registry.NewStore(env.storeDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if reg.Active != report.Imported[0].ID {
		t.Errorf("active = %q, want %q", reg.Active, report.Imported[0].ID)
	}
}

func TestPurgeRebuildsRegistry(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")
	app, _, errOut = env.app("")
	if code := app.Run([]string{"account", "alias", "set", "second", "work"}); code != 0 {
		t.Fatalf("alias exit = %d, stderr = %s", code, errOut)
	}
	app, _, errOut = env.app("")
	if code := app.Run([]string{"switch", "agy", "second", "--json"}); code != 0 {
		t.Fatalf("switch exit = %d, stderr = %s", code, errOut)
	}

	app, out, errOut := env.app("")
	if code := app.Run([]string{"account", "import", "--purge", "--json"}); code != 0 {
		t.Fatalf("purge exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	var report importReport
	if err := json.Unmarshal(envelope.Data, &report); err != nil {
		t.Fatal(err)
	}
	if !report.Rebuilt || report.Summary.Imported != 2 || report.Summary.Skipped != 0 {
		t.Fatalf("report = %+v", report)
	}
	reg, err := registry.NewStore(env.storeDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Accounts) != 2 {
		t.Fatalf("accounts = %d", len(reg.Accounts))
	}
	first := reg.Resolve("first")
	second := reg.Resolve("work")
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("aliases not carried: first=%v second=%v", first, second)
	}
	if reg.Active != second[0].ID || reg.Previous != first[0].ID {
		t.Errorf("active = %q, previous = %q", reg.Active, reg.Previous)
	}
}

func TestPurgeWithoutRegistry(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")
	if err := os.Remove(filepath.Join(env.storeDir, "registry.json")); err != nil {
		t.Fatal(err)
	}

	app, out, errOut := env.app("")
	if code := app.Run([]string{"account", "import", "--purge", "--json"}); code != 0 {
		t.Fatalf("purge exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	var report importReport
	if err := json.Unmarshal(envelope.Data, &report); err != nil {
		t.Fatal(err)
	}
	if report.Summary.Imported != 2 || report.Active == "" {
		t.Fatalf("report = %+v", report)
	}
	reg, err := registry.NewStore(env.storeDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Accounts) != 2 || reg.Active == "" {
		t.Errorf("registry = %+v", reg)
	}
}

func TestExportReport(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")

	dir := filepath.Join(env.dir, "export-report")
	app, out, errOut := env.app("")
	if code := app.Run([]string{"account", "export", "--dir", dir, "--json"}); code != 0 {
		t.Fatalf("export exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	var report exportReport
	if err := json.Unmarshal(envelope.Data, &report); err != nil {
		t.Fatal(err)
	}
	if report.Summary.Exported != 2 || report.Summary.Skipped != 0 || report.Summary.Total != 2 {
		t.Fatalf("summary = %+v", report.Summary)
	}
	if len(report.Exported) != 2 || len(report.Files) != 2 {
		t.Errorf("report = %+v", report)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("exported files = %d", len(entries))
	}
	for _, event := range report.Files {
		if event.Outcome != outcomeExported || !strings.HasSuffix(event.Path, ".json") {
			t.Errorf("event = %+v", event)
		}
	}
}

func TestExportSkipsUnreadableCredential(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")
	reg, err := registry.NewStore(env.storeDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	second := reg.Resolve("second")
	if len(second) != 1 {
		t.Fatalf("second matches = %d", len(second))
	}
	if err := os.Remove(filepath.Join(env.storeDir, "accounts", second[0].ID+".json")); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(env.dir, "export-skip")
	app, out, errOut := env.app("")
	if code := app.Run([]string{"account", "export", "--dir", dir, "--json"}); code != 0 {
		t.Fatalf("export exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	var report exportReport
	if err := json.Unmarshal(envelope.Data, &report); err != nil {
		t.Fatal(err)
	}
	if report.Summary.Exported != 1 || report.Summary.Skipped != 1 {
		t.Errorf("summary = %+v", report.Summary)
	}
	for _, event := range report.Files {
		if event.Outcome == outcomeSkipped && event.Reason != "credential unreadable" {
			t.Errorf("skipped event = %+v", event)
		}
	}

	first := reg.Resolve("first")
	if len(first) != 1 {
		t.Fatalf("first matches = %d", len(first))
	}
	if err := os.Remove(filepath.Join(env.storeDir, "accounts", first[0].ID+".json")); err != nil {
		t.Fatal(err)
	}
	app, out, _ = env.app("")
	if code := app.Run([]string{"account", "export", "--dir", filepath.Join(env.dir, "export-skip-all"), "--json"}); code != 1 {
		t.Fatalf("all-skipped export exit = %d", code)
	}
	envelope = decodeTestEnvelope(t, out)
	var all exportReport
	if err := json.Unmarshal(envelope.Data, &all); err != nil {
		t.Fatal(err)
	}
	if all.Summary.Exported != 0 || all.Summary.Skipped != 2 {
		t.Errorf("all-skipped summary = %+v", all.Summary)
	}
}

func TestPurgeMalformedRegistry(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")
	if err := os.WriteFile(filepath.Join(env.storeDir, "registry.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	app, out, errOut := env.app("")
	if code := app.Run([]string{"account", "import", "--purge", "--json"}); code != 0 {
		t.Fatalf("purge exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	var report importReport
	if err := json.Unmarshal(envelope.Data, &report); err != nil {
		t.Fatal(err)
	}
	if report.Summary.Imported != 2 {
		t.Errorf("summary = %+v", report.Summary)
	}
	if !strings.Contains(errOut.String(), "rebuilding without aliases") {
		t.Errorf("stderr = %q", errOut.String())
	}
	reg, err := registry.NewStore(env.storeDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Accounts) != 2 {
		t.Errorf("accounts = %d", len(reg.Accounts))
	}
}

func TestListJSONCanonicalOrder(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "aaa@example.com", "subject-aaa", "refresh-aaa", "aaa")

	listEmails := func() []accountRow {
		t.Helper()
		app, out, errOut := env.app("")
		if code := app.Run([]string{"account", "list", "--json"}); code != 0 {
			t.Fatalf("list exit = %d, stderr = %s", code, errOut)
		}
		envelope := decodeTestEnvelope(t, out)
		var payload struct {
			Accounts []accountRow `json:"accounts"`
		}
		if err := json.Unmarshal(envelope.Data, &payload); err != nil {
			t.Fatal(err)
		}
		return payload.Accounts
	}

	accounts := listEmails()
	if len(accounts) != 2 {
		t.Fatalf("accounts = %d", len(accounts))
	}
	if accounts[0].Email != "user@example.com" || accounts[0].Number != 1 {
		t.Errorf("first row = %+v", accounts[0])
	}
	if accounts[1].Email != "aaa@example.com" || accounts[1].Number != 2 {
		t.Errorf("second row = %+v", accounts[1])
	}

	app, _, errOut = env.app("")
	if code := app.Run([]string{"switch", "agy", "aaa", "--json"}); code != 0 {
		t.Fatalf("switch exit = %d, stderr = %s", code, errOut)
	}
	accounts = listEmails()
	if accounts[0].Email != "aaa@example.com" || accounts[0].Number != 1 || !accounts[0].Active {
		t.Errorf("active first row = %+v", accounts[0])
	}
	if accounts[1].Email != "user@example.com" || accounts[1].Number != 2 {
		t.Errorf("active second row = %+v", accounts[1])
	}
}

func TestRenderAccountTableNarrow(t *testing.T) {
	env := newTestEnv(t, false)
	app, out, _ := env.app("")
	app.Width = 34
	future := testNow.Add(2 * time.Hour)
	past := testNow.Add(-24 * time.Hour)
	rows := []accountRow{
		{Number: 1, ID: "acct_1", Active: true, Stored: true, Email: "very.long.account.name@example.com", Alias: "long-alias", AuthMethod: "consumer", ExpiresAt: &future, LastUsedAt: &past},
		{Number: 2, ID: "acct_2", Stored: true, Email: "second@example.com", AuthMethod: "consumer", ExpiresAt: &future, LastUsedAt: &past},
	}
	app.renderAccountRows(rows, testNow)
	for _, line := range strings.Split(strings.TrimRight(out.String(), "\n"), "\n") {
		if visibleWidth(line) > app.Width {
			t.Errorf("line exceeds width: %q (%d)", line, visibleWidth(line))
		}
	}
	if !strings.Contains(out.String(), "…") {
		t.Errorf("expected truncated account: %q", out.String())
	}
	for _, unwanted := range []string{"EXPIRES", "METHOD", "LAST"} {
		if strings.Contains(out.String(), unwanted) {
			t.Errorf("account table kept status column %q: %q", unwanted, out.String())
		}
	}
}

func TestRenderAccountTableWide(t *testing.T) {
	env := newTestEnv(t, false)
	app, out, _ := env.app("")
	app.Width = 140
	snapshot := usageSnapshot()
	rows := []accountRow{
		{Number: 1, ID: "acct_1", Active: true, Stored: true, Email: "very.long.account.name@example.com", Alias: "long-alias", Plan: "Pro", Usage: &snapshot},
	}
	app.renderAccountRows(rows, testNow)
	for _, want := range []string{"PLAN", "5H", "WEEKLY", "GROUP", "5H RESET", "WEEKLY RESET", "Gemini Models", "very.long.account.name@example.com"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("wide table missing %q: %q", want, out.String())
		}
	}
	for _, unwanted := range []string{"EXPIRES", "METHOD", "LAST"} {
		if strings.Contains(out.String(), unwanted) {
			t.Errorf("wide table kept status column %q: %q", unwanted, out.String())
		}
	}
}

func TestRenderAccountTableGroupsSameEmail(t *testing.T) {
	env := newTestEnv(t, false)
	app, out, _ := env.app("")
	app.Width = 100
	rows := []accountRow{
		{Number: 1, ID: "acct_1", Active: true, Stored: true, Email: "same@example.com", Alias: "one"},
		{Number: 2, ID: "acct_2", Stored: true, Email: "same@example.com", Alias: "two"},
	}
	app.renderAccountRows(rows, testNow)
	if !strings.Contains(out.String(), "same@example.com") {
		t.Errorf("missing group header: %q", out.String())
	}
	for _, want := range []string{"  one", "  two", "01", "02"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("grouped table missing %q: %q", want, out.String())
		}
	}
}

func TestRenderAccountTableInteractiveHighlight(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	env := newTestEnv(t, false)
	app, out, _ := env.app("")
	app.Width = 100
	app.OutTTY = true
	rows := []accountRow{
		{Number: 1, ID: "acct_1", Active: true, Stored: true, Email: "first@example.com", Alias: "one"},
		{Number: 2, ID: "acct_2", Stored: true, Email: "second@example.com", Alias: "two"},
	}

	app.renderAccountTable(rows, testNow, 0, "\n")
	output := out.String()

	if !strings.Contains(output, "\x1b[32m>\x1b[0m") {
		t.Errorf("expected green cursor prefix in output: %q", output)
	}
	if !strings.Contains(output, "\x1b[36m") {
		t.Errorf("expected cyan account styling in output: %q", output)
	}
	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	if len(lines) < 3 {
		t.Fatalf("expected at least 3 lines, got %d: %q", len(lines), output)
	}
	if !strings.HasPrefix(lines[0], "   #") {
		t.Errorf("header should have padding prefix: %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "\x1b[32m>\x1b[0m \x1b[1m01\x1b[0m") {
		t.Errorf("selected row should have cursor prefix: %q", lines[1])
	}
	if !strings.HasPrefix(lines[2], "  02") {
		t.Errorf("unselected row should have padding prefix: %q", lines[2])
	}

	out.Reset()
	app.NoColor = true
	app.renderAccountTable(rows, testNow, 1, "\n")
	noColorOutput := out.String()
	if strings.Contains(noColorOutput, "\x1b[") {
		t.Errorf("expected no ANSI escape sequences with NoColor: %q", noColorOutput)
	}
	noColorLines := strings.Split(strings.TrimRight(noColorOutput, "\n"), "\n")
	if !strings.HasPrefix(noColorLines[1], "  01") {
		t.Errorf("unselected row 1 should have padding: %q", noColorLines[1])
	}
	if !strings.HasPrefix(noColorLines[2], "> 02") {
		t.Errorf("selected row 2 should have plain cursor prefix: %q", noColorLines[2])
	}

	out.Reset()
	app.NoColor = false
	t.Setenv("NO_COLOR", "1")
	app.renderAccountTable(rows, testNow, 1, "\n")
	if got := out.String(); got != noColorOutput {
		t.Errorf("NO_COLOR=1 output = %q, want %q", got, noColorOutput)
	}
}

func makeLiveRows(count int) []accountRow {
	rows := make([]accountRow, count)
	for i := range rows {
		rows[i] = accountRow{
			Number:     i + 1,
			ID:         fmt.Sprintf("acct_%d", i+1),
			Stored:     true,
			Email:      fmt.Sprintf("user%d@example.com", i+1),
			Alias:      fmt.Sprintf("alias%d", i+1),
			AuthMethod: "consumer",
		}
	}
	return rows
}

func TestLiveRequiresTTY(t *testing.T) {
	env := newTestEnv(t, false)
	for _, args := range [][]string{
		{"account", "list", "--live"},
		{"switch", "agy", "--live"},
		{"account", "remove", "--live"},
	} {
		app, _, errOut := env.app("")
		if code := app.Run(args); code != 2 {
			t.Errorf("%v exit = %d", args, code)
		}
		if !strings.Contains(errOut.String(), "requires an interactive terminal") {
			t.Errorf("%v stderr = %q", args, errOut.String())
		}
	}

	app, out, _ := env.app("")
	if code := app.Run([]string{"account", "list", "--live", "--json"}); code != 2 {
		t.Fatalf("json live exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "usage" || !strings.Contains(envelope.Error.Message, "cannot be used with --json") {
		t.Errorf("unexpected error: %+v", envelope.Error)
	}
}

func TestLiveSwitchRejectsInvalidTarget(t *testing.T) {
	app, _, errOut := newTestEnv(t, false).app("")
	if code := app.Run([]string{"switch", "agy", "--live", "--target=typo"}); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "target must be 'all', 'cli', or 'desktop'") {
		t.Fatalf("unexpected usage error: %s", errOut)
	}
}

func TestLiveViewport(t *testing.T) {
	state := liveState{rows: makeLiveRows(10), selectedID: "acct_10"}
	start, end := state.viewport(10)
	if start != 6 || end != 10 {
		t.Errorf("viewport = [%d,%d), want [6,10)", start, end)
	}
	state.moveTo(0)
	start, end = state.viewport(10)
	if start != 0 || end != 4 {
		t.Errorf("home viewport = [%d,%d), want [0,4)", start, end)
	}
	state.selectedID = "acct_5"
	start, end = state.viewport(10)
	if start > 4 || end <= 4 {
		t.Errorf("selected row not visible: [%d,%d)", start, end)
	}
}

func TestLiveStatusLine(t *testing.T) {
	state := liveState{source: "keyring", nextRefresh: testNow.Add(42 * time.Second)}
	if line := state.statusLine(testNow); line != "Live refresh: keyring | Refresh in 42s" {
		t.Errorf("status = %q", line)
	}
	state.refreshing = true
	if line := state.statusLine(testNow); !strings.Contains(line, "Refresh running") {
		t.Errorf("running status = %q", line)
	}
	state.refreshing = false
	state.refreshErr = "refresh failed"
	if line := state.statusLine(testNow); !strings.Contains(line, "Error: refresh failed") {
		t.Errorf("error status = %q", line)
	}
}

func TestRenderLiveFrame(t *testing.T) {
	env := newTestEnv(t, false)
	app, out, _ := env.app("")
	app.Width = 48
	app.Height = 10
	state := liveState{
		rows:        makeLiveRows(10),
		selectedID:  "acct_10",
		checked:     map[string]bool{"acct_10": true},
		action:      "Removed 1 account(s).",
		source:      "keyring",
		nextRefresh: testNow.Add(42 * time.Second),
		interval:    time.Minute,
	}
	app.renderLiveFrame(&state, liveModeRemove)
	text := out.String()
	for _, want := range []string{"Select accounts to remove", "[x]", "Live refresh: keyring | Refresh in 42s", "Removed 1 account(s).", "space toggle"} {
		if !strings.Contains(text, want) {
			t.Errorf("frame missing %q: %q", want, text)
		}
	}
	if !strings.Contains(text, "07") || strings.Contains(text, "01 ") {
		t.Errorf("viewport did not start at the selected row: %q", text)
	}
	for _, line := range strings.Split(text, "\r\n") {
		if visibleWidth(line) > app.Width {
			t.Errorf("line exceeds width: %q (%d)", line, visibleWidth(line))
		}
	}
}

func TestLiveNavigationAndToggle(t *testing.T) {
	env := newTestEnv(t, false)
	app, _, _ := env.app("")
	state := liveState{rows: makeLiveRows(5), selectedID: "acct_1", checked: map[string]bool{}}
	if quit, refresh := app.handleLiveKey(&state, keyEvent{kind: keyRune, r: 'j'}, liveModeRemove); quit || refresh {
		t.Fatalf("j = quit %v refresh %v", quit, refresh)
	}
	if state.selectedID != "acct_2" {
		t.Errorf("selected = %q", state.selectedID)
	}
	app.handleLiveKey(&state, keyEvent{kind: keySpace}, liveModeRemove)
	if !state.checked["acct_2"] {
		t.Errorf("checked = %+v", state.checked)
	}
	app.handleLiveKey(&state, keyEvent{kind: keyRune, r: 'G'}, liveModeRemove)
	if state.selectedID != "acct_5" {
		t.Errorf("end selected = %q", state.selectedID)
	}
	app.handleLiveKey(&state, keyEvent{kind: keyRune, r: 'g'}, liveModeRemove)
	if state.selectedID != "acct_1" {
		t.Errorf("home selected = %q", state.selectedID)
	}
	if quit, _ := app.handleLiveKey(&state, keyEvent{kind: keyRune, r: 'q'}, liveModeRemove); !quit {
		t.Error("q did not quit")
	}
}

func TestLiveTypeahead(t *testing.T) {
	env := newTestEnv(t, false)
	app, _, _ := env.app("")
	state := liveState{rows: makeLiveRows(12), selectedID: "acct_1"}
	app.handleLiveKey(&state, keyEvent{kind: keyRune, r: '1'}, liveModeRemove)
	if state.selectedID != "acct_1" {
		t.Errorf("first digit selected = %q", state.selectedID)
	}
	app.handleLiveKey(&state, keyEvent{kind: keyRune, r: '2'}, liveModeRemove)
	if state.selectedID != "acct_12" {
		t.Errorf("two-digit selected = %q", state.selectedID)
	}
	state.digits = "1"
	state.digitAt = testNow.Add(-2 * time.Second)
	app.handleLiveKey(&state, keyEvent{kind: keyRune, r: '2'}, liveModeRemove)
	if state.selectedID != "acct_2" {
		t.Errorf("expired typeahead selected = %q", state.selectedID)
	}
}

func TestLiveSilentActions(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")
	reg, err := registry.NewStore(env.storeDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	first := reg.Resolve("first")
	second := reg.Resolve("second")
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("resolution first=%v second=%v", first, second)
	}

	app, _, _ = env.app("")
	row := accountRow{ID: second[0].ID, Alias: second[0].Alias}
	action := app.liveSwitch(&row, switchOptions{Target: "all"})
	if !strings.Contains(action, "Switched to") {
		t.Errorf("switch action = %q", action)
	}
	reg, err = registry.NewStore(env.storeDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if reg.Active != second[0].ID {
		t.Errorf("active = %q, want %q", reg.Active, second[0].ID)
	}

	app, _, _ = env.app("")
	action = app.liveRemove([]string{first[0].ID}, false)
	if !strings.Contains(action, "Removed 1") {
		t.Errorf("remove action = %q", action)
	}
	reg, err = registry.NewStore(env.storeDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Accounts) != 1 || reg.FindByID(first[0].ID) != nil {
		t.Errorf("registry after remove = %+v", reg.Accounts)
	}
}

func TestJSONInteractiveGuards(t *testing.T) {
	env := newTestEnv(t, false)
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"switch without query", []string{"switch", "agy", "--json"}, "requires a query"},
		{"remove without selection", []string{"account", "remove", "--json"}, "requires one or more queries"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, out, errOut := env.app("")
			if code := app.Run(tc.args); code != 2 {
				t.Fatalf("exit = %d, stderr = %s", code, errOut)
			}
			envelope := decodeTestEnvelope(t, out)
			if envelope.Error == nil || envelope.Error.Code != "usage" {
				t.Fatalf("unexpected error: %+v", envelope.Error)
			}
			if !strings.Contains(envelope.Error.Message, tc.want) {
				t.Errorf("message = %q, want %q", envelope.Error.Message, tc.want)
			}
		})
	}
}

func TestAmbiguousQueryCandidates(t *testing.T) {
	env := newTestEnv(t, false)
	app, out, _ := env.app("")
	app.JSON = true
	app.Command = "switch.agy"
	matches := []registry.Account{
		{ID: "acct_1", Email: "same@example.com", Alias: "one"},
		{ID: "acct_2", Email: "same@example.com", Alias: "two"},
	}
	if code := app.resolveFailureWithNumbers("same@example.com", matches, map[string]int{"acct_1": 3, "acct_2": 5}); code != 1 {
		t.Fatalf("exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "ambiguous_query" {
		t.Fatalf("unexpected error: %+v", envelope.Error)
	}
	if len(envelope.Error.Candidates) != 2 {
		t.Fatalf("candidates = %d", len(envelope.Error.Candidates))
	}
	if envelope.Error.Candidates[0].ID != "acct_1" || envelope.Error.Candidates[1].ID != "acct_2" {
		t.Errorf("candidates = %+v", envelope.Error.Candidates)
	}
	if envelope.Error.Candidates[0].Number != 3 || envelope.Error.Candidates[1].Number != 5 {
		t.Errorf("candidate numbers = %+v", envelope.Error.Candidates)
	}
}

func TestAccountNotFoundCode(t *testing.T) {
	env := newTestEnv(t, false)

	app, out, _ := env.app("")
	if code := app.Run([]string{"switch", "agy", "missing", "--json"}); code != 1 {
		t.Fatalf("switch exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "account_not_found" {
		t.Fatalf("unexpected switch error: %+v", envelope.Error)
	}

	app, out, _ = env.app("")
	if code := app.Run([]string{"account", "remove", "--all", "--yes", "--json"}); code != 1 {
		t.Fatalf("remove exit = %d", code)
	}
	envelope = decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "account_not_found" {
		t.Fatalf("unexpected remove error: %+v", envelope.Error)
	}
}

func TestRegistryErrorSanitized(t *testing.T) {
	env := newTestEnv(t, false)
	if err := os.MkdirAll(env.storeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	registryPath := filepath.Join(env.storeDir, "registry.json")
	if err := os.WriteFile(registryPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	app, out, errOut := env.app("")
	if code := app.Run([]string{"account", "list", "--json"}); code != 1 {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "registry_error" {
		t.Fatalf("unexpected error: %+v", envelope.Error)
	}
	if strings.Contains(envelope.Error.Message, env.storeDir) || strings.Contains(envelope.Error.Message, "json:") {
		t.Errorf("error leaked internal detail: %q", envelope.Error.Message)
	}
	if envelope.Error.Hint == "" {
		t.Errorf("missing hint: %+v", envelope.Error)
	}
	if errOut.Len() != 0 {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestImportErrorCode(t *testing.T) {
	env := newTestEnv(t, false)
	app, out, _ := env.app("")
	if code := app.Run([]string{"account", "import", filepath.Join(env.dir, "missing.json"), "--json"}); code != 1 {
		t.Fatalf("exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "import_failed" {
		t.Fatalf("unexpected error: %+v", envelope.Error)
	}
	if envelope.Error.Hint == "" {
		t.Errorf("missing hint: %+v", envelope.Error)
	}
}

func TestHumanErrorHint(t *testing.T) {
	env := newTestEnv(t, false)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add"}); code != 1 {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(errOut.String(), "error: no agy credentials") {
		t.Errorf("stderr = %q", errOut.String())
	}
	if !strings.Contains(errOut.String(), "hint:") {
		t.Errorf("stderr missing hint: %q", errOut.String())
	}
}

func TestJSONRemoveSuccess(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}

	app, out, errOut := env.app("")
	if code := app.Run([]string{"account", "remove", "--all", "--yes", "--logout", "--json"}); code != 0 {
		t.Fatalf("remove exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Command != "account.remove" {
		t.Fatalf("command = %q", envelope.Command)
	}
	var data struct {
		Removed   []registry.Account `json:"removed"`
		LoggedOut bool               `json:"logged_out"`
	}
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Removed) != 1 || !data.LoggedOut {
		t.Errorf("unexpected remove data: %+v", data)
	}
	if strings.Contains(out.String(), "Removed the live agy credential.") {
		t.Errorf("human output leaked into JSON: %q", out.String())
	}
}

func TestConfirmationRequired(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}

	app, out, _ := env.app("")
	if code := app.Run([]string{"account", "remove", "1", "--json"}); code != 1 {
		t.Fatalf("remove exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "confirmation_required" {
		t.Fatalf("unexpected error: %+v", envelope.Error)
	}
}

func TestConfirmationDeclinedJSON(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}

	app, out, _ := env.app("n\n")
	app.TTY = true
	if code := app.Run([]string{"account", "remove", "1", "--json"}); code != 1 {
		t.Fatalf("remove exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "confirmation_declined" {
		t.Fatalf("unexpected error: %+v", envelope.Error)
	}
	if strings.Contains(out.String(), "Cancelled.") {
		t.Errorf("human output leaked into JSON: %q", out.String())
	}
}

func TestReorderArgs(t *testing.T) {
	fs := newTestFlagSet()
	got := reorderArgs(fs, []string{"file.json", "--alias", "work"})
	want := []string{"--alias", "work", "file.json"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("reorderArgs = %v, want %v", got, want)
	}

	got = reorderArgs(fs, []string{"--yes", "file.json"})
	if strings.Join(got, "|") != "--yes|file.json" {
		t.Errorf("reorderArgs = %v", got)
	}

	got = reorderArgs(fs, []string{"file.json", "--", "--alias"})
	if strings.Join(got, "|") != "file.json|--|--alias" {
		t.Errorf("reorderArgs = %v", got)
	}
}

func newTestFlagSet() *flag.FlagSet {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.String("alias", "", "")
	fs.Bool("yes", false, "")
	return fs
}

type testEnvelope struct {
	SchemaVersion int             `json:"schema_version"`
	Command       string          `json:"command"`
	Data          json.RawMessage `json:"data"`
	Error         *testErrorDoc   `json:"error"`
}

type testErrorDoc struct {
	Code       string          `json:"code"`
	Message    string          `json:"message"`
	Hint       string          `json:"hint"`
	Candidates []testCandidate `json:"candidates"`
}

type testCandidate struct {
	Number int    `json:"number"`
	ID     string `json:"id"`
	Email  string `json:"email"`
	Alias  string `json:"alias"`
}

func decodeTestEnvelope(t *testing.T, out *bytes.Buffer) testEnvelope {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(out.Bytes()))
	var envelope testEnvelope
	if err := decoder.Decode(&envelope); err != nil {
		t.Fatalf("decode envelope: %v; output = %q", err, out.String())
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		t.Fatalf("stdout must contain exactly one JSON document, extra decode = %v; output = %q", err, out.String())
	}
	return envelope
}

func setTestOAuthClient(t *testing.T) {
	t.Helper()
	oldID, oldSecret := oauth.ClientID, oauth.ClientSecret
	oauth.ClientID, oauth.ClientSecret = "test-client", "test-secret"
	t.Cleanup(func() {
		oauth.ClientID, oauth.ClientSecret = oldID, oldSecret
	})
}

func TestLoginOAuthFlow(t *testing.T) {
	setTestOAuthClient(t)
	env := newTestEnv(t, false)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"access_token":  "new-access",
			"expires_in":    3600,
			"refresh_token": "new-refresh",
			"token_type":    "Bearer",
			"id_token":      makeCLIIDToken(t, "login@example.com", "subject-login"),
		})
	}))
	defer server.Close()
	oldEndpoint, oldClient := oauth.TokenEndpoint, oauth.HTTPClient
	oauth.TokenEndpoint = server.URL
	oauth.HTTPClient = server.Client()
	t.Cleanup(func() {
		oauth.TokenEndpoint = oldEndpoint
		oauth.HTTPClient = oldClient
	})

	app, out, errOut := env.app("the-code\n")
	if code := app.Run([]string{"login", "agy", "--no-browser", "--alias", "work"}); code != 0 {
		t.Fatalf("login exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out.String(), "Added account work (login@example.com)") {
		t.Errorf("login output = %q", out.String())
	}
	reg, err := registry.NewStore(env.storeDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Accounts) != 1 || reg.Accounts[0].Email != "login@example.com" || reg.Accounts[0].Alias != "work" {
		t.Errorf("unexpected registry: %+v", reg.Accounts)
	}
	raw, err := os.ReadFile(env.tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	tokenFile, err := agy.ParseTokenFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	if tokenFile.Token.RefreshToken != "new-refresh" {
		t.Errorf("refresh token = %q", tokenFile.Token.RefreshToken)
	}
}

func TestLoginReusesStoredRefreshToken(t *testing.T) {
	setTestOAuthClient(t)
	env := newTestEnv(t, true)
	app, _, _ := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "personal"}); code != 0 {
		t.Fatalf("add exit = %d", code)
	}

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"access_token": "new-access",
			"expires_in":   3600,
			"token_type":   "Bearer",
			"id_token":     makeCLIIDToken(t, "user@example.com", "subject-1"),
		})
	}))
	defer server.Close()
	oldEndpoint, oldClient := oauth.TokenEndpoint, oauth.HTTPClient
	oauth.TokenEndpoint = server.URL
	oauth.HTTPClient = server.Client()
	t.Cleanup(func() {
		oauth.TokenEndpoint = oldEndpoint
		oauth.HTTPClient = oldClient
	})

	app, _, errOut := env.app("the-code\n")
	if code := app.Run([]string{"login", "agy", "--no-browser"}); code != 0 {
		t.Fatalf("login exit = %d, stderr = %s", code, errOut)
	}
	raw, err := os.ReadFile(env.tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	tokenFile, err := agy.ParseTokenFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	if tokenFile.Token.RefreshToken != "refresh-1" {
		t.Errorf("refresh token = %q, want stored refresh-1", tokenFile.Token.RefreshToken)
	}
	if tokenFile.Token.AccessToken != "new-access" {
		t.Errorf("access token = %q", tokenFile.Token.AccessToken)
	}
}

func fakeAgyLogin(t *testing.T, token []byte, exitCode int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agy")
	script := "#!/bin/sh\n"
	if token != nil {
		script += "mkdir -p \"$HOME/.gemini/antigravity-cli\"\n"
		script += "cat > \"$HOME/.gemini/antigravity-cli/antigravity-oauth-token\" <<'TOKEN'\n"
		script += string(token) + "\nTOKEN\n"
	}
	script += fmt.Sprintf("exit %d\n", exitCode)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func loginTestApp(t *testing.T, env *testEnv) (*App, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	app, out, errOut := env.app("")
	app.TTY = true
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		stdout.Close()
		stderr.Close()
	})
	app.StdinFile = stdin
	app.StdoutFile = stdout
	app.StderrFile = stderr
	return app, out, errOut
}

func TestLoginViaAgyImportsIntoRealStorage(t *testing.T) {
	env := newTestEnv(t, true)
	script := fakeAgyLogin(t, makeCLIToken(t, "second@example.com", "subject-2", "refresh-2"), 0)
	app, out, errOut := loginTestApp(t, env)
	if code := app.Run([]string{"login", "agy", "--via-agy", "--agy", script, "--alias", "second", "--json"}); code != 0 {
		t.Fatalf("login exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	var payload struct {
		Account registry.Account `json:"account"`
	}
	if err := json.Unmarshal(envelope.Data, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Account.Email != "second@example.com" || payload.Account.Alias != "second" {
		t.Errorf("account = %+v", payload.Account)
	}

	raw, err := os.ReadFile(env.tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	live, err := agy.ParseTokenFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	if live.Email() != "second@example.com" {
		t.Errorf("live credential = %q", live.Email())
	}
	reg, err := registry.NewStore(env.storeDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Accounts) != 2 || reg.Active != payload.Account.ID {
		t.Errorf("registry = %+v active=%q", reg.Accounts, reg.Active)
	}
}

func TestLoginViaAgyFailureLeavesActiveUntouched(t *testing.T) {
	env := newTestEnv(t, true)
	before, err := os.ReadFile(env.tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		code int
	}{
		{"cancel", 0},
		{"error", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			script := fakeAgyLogin(t, nil, test.code)
			app, out, _ := loginTestApp(t, env)
			if code := app.Run([]string{"login", "agy", "--via-agy", "--agy", script, "--json"}); code != 1 {
				t.Fatalf("login exit = %d", code)
			}
			envelope := decodeTestEnvelope(t, out)
			if envelope.Error == nil || envelope.Error.Code != "credential_not_found" {
				t.Fatalf("error = %+v", envelope.Error)
			}
			after, err := os.ReadFile(env.tokenPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Error("active credential changed on failed login")
			}
		})
	}
}

func TestLoginViaAgyInvalidTokenLeavesActiveUntouched(t *testing.T) {
	env := newTestEnv(t, true)
	before, err := os.ReadFile(env.tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	script := fakeAgyLogin(t, []byte(`{"token":{}}`), 0)
	app, out, _ := loginTestApp(t, env)
	if code := app.Run([]string{"login", "agy", "--via-agy", "--agy", script, "--json"}); code != 1 {
		t.Fatalf("login exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "credential_error" {
		t.Fatalf("error = %+v", envelope.Error)
	}
	after, err := os.ReadFile(env.tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("active credential changed on invalid login")
	}
}

func TestListActiveWithoutLiveCredential(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, _ := env.app("")
	if code := app.Run([]string{"account", "add"}); code != 0 {
		t.Fatalf("add exit = %d", code)
	}
	if err := os.Remove(env.tokenPath); err != nil {
		t.Fatal(err)
	}
	app, out, errOut := env.app("")
	if code := app.Run([]string{"account", "list", "--active"}); code != 0 {
		t.Fatalf("list exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out.String(), "No active account") {
		t.Errorf("output = %q", out.String())
	}
}

type testUsageProvider struct {
	mu        sync.Mutex
	snapshot  usage.Snapshot
	snapshots map[string]usage.Snapshot
	err       error
	calls     int
}

func (p *testUsageProvider) Fetch(_ context.Context, key string, token *agy.TokenFile) (usage.Snapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.snapshots != nil {
		if s, ok := p.snapshots[key]; ok {
			return s, p.err
		}
		if token != nil {
			if s, ok := p.snapshots[token.Email()]; ok {
				return s, p.err
			}
		}
	}
	return p.snapshot, p.err
}

func (p *testUsageProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func usageSnapshot() usage.Snapshot {
	fiveReset := testNow.Add(2 * time.Hour)
	weeklyReset := testNow.Add(6 * 24 * time.Hour)
	return usage.Snapshot{
		Plan:      "Pro",
		FiveHour:  &usage.Window{RemainingPercent: 75, ResetsAt: &fiveReset, Group: "Claude and GPT models"},
		Weekly:    &usage.Window{RemainingPercent: 50, ResetsAt: &weeklyReset, Group: "Gemini Models"},
		UpdatedAt: testNow,
	}
}

func TestListUsageColumnsAndJSON(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "personal"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}

	app, out, errOut := env.app("")
	app.Width = 120
	app.Usage = &testUsageProvider{snapshot: usageSnapshot()}
	if code := app.Run([]string{"account", "list", "--no-sync"}); code != 0 {
		t.Fatalf("list exit = %d, stderr = %s", code, errOut)
	}
	for _, want := range []string{"PLAN", "5H", "WEEKLY", "GROUP", "Gemini Models", "Pro", "75%", "50%"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("list output missing %q: %q", want, out.String())
		}
	}
	if errOut.Len() != 0 {
		t.Errorf("stderr = %q", errOut.String())
	}

	app, out, errOut = env.app("")
	app.Usage = &testUsageProvider{snapshot: usageSnapshot()}
	if code := app.Run([]string{"account", "list", "--no-sync", "--json"}); code != 0 {
		t.Fatalf("list json exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	var payload struct {
		Accounts []accountRow `json:"accounts"`
	}
	if err := json.Unmarshal(envelope.Data, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Accounts) != 1 {
		t.Fatalf("accounts = %d", len(payload.Accounts))
	}
	row := payload.Accounts[0]
	if row.Plan != "Pro" || row.Usage == nil || row.Usage.FiveHour == nil || row.Usage.Weekly == nil {
		t.Fatalf("usage row = %+v", row)
	}
	if row.Usage.FiveHour.RemainingPercent != 75 || row.Usage.Weekly.RemainingPercent != 50 {
		t.Errorf("usage = %+v", row.Usage)
	}
	if row.Usage.Weekly.Group != "Gemini Models" || row.Usage.LimitGroup() != "Gemini Models" {
		t.Errorf("usage group = %+v", row.Usage)
	}
	if row.UsageError != "" {
		t.Errorf("usage error = %q", row.UsageError)
	}
}

func TestListNoUsageSkipsProvider(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}

	provider := &testUsageProvider{snapshot: usageSnapshot()}
	app, out, errOut := env.app("")
	app.Width = 120
	app.Usage = provider
	if code := app.Run([]string{"account", "list", "--no-sync", "--no-usage"}); code != 0 {
		t.Fatalf("list exit = %d, stderr = %s", code, errOut)
	}
	if provider.callCount() != 0 {
		t.Errorf("provider calls = %d", provider.callCount())
	}
	if strings.Contains(out.String(), "PLAN") {
		t.Errorf("no-usage output has plan column: %q", out.String())
	}
}

func TestListUsageFailureIsNonFatal(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}

	snapshot := usage.Snapshot{Plan: "Pro"}
	app, out, errOut := env.app("")
	app.Usage = &testUsageProvider{snapshot: snapshot, err: usage.ErrForbidden}
	if code := app.Run([]string{"account", "list", "--no-sync"}); code != 0 {
		t.Fatalf("list exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out.String(), "PLAN") || !strings.Contains(out.String(), "Pro") {
		t.Errorf("list output = %q", out.String())
	}
	if !strings.Contains(errOut.String(), "quota lookup failed") || !strings.Contains(errOut.String(), "forbidden") {
		t.Errorf("stderr = %q", errOut.String())
	}

	app, out, _ = env.app("")
	app.Usage = &testUsageProvider{snapshot: snapshot, err: usage.ErrForbidden}
	if code := app.Run([]string{"account", "list", "--no-sync", "--json"}); code != 0 {
		t.Fatalf("list json exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	var payload struct {
		Accounts []accountRow `json:"accounts"`
	}
	if err := json.Unmarshal(envelope.Data, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Accounts) != 1 || payload.Accounts[0].UsageError != "forbidden" {
		t.Errorf("accounts = %+v", payload.Accounts)
	}
}

func TestRenderAccountTableUsageWidth(t *testing.T) {
	env := newTestEnv(t, false)
	app, out, _ := env.app("")
	app.Width = 80
	snapshot := usageSnapshot()
	rows := []accountRow{
		{Number: 1, ID: "acct_1", Active: true, Stored: true, Email: "user@example.com", Plan: "Pro", Usage: &snapshot},
	}
	app.renderAccountRows(rows, testNow)
	for _, want := range []string{"PLAN", "5H", "WEEKLY", "GROUP", "Gemini Models", "75%", "50%"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("table missing %q: %q", want, out.String())
		}
	}
	for _, line := range strings.Split(strings.TrimRight(out.String(), "\n"), "\n") {
		if visibleWidth(line) > app.Width {
			t.Errorf("line exceeds width: %q (%d)", line, visibleWidth(line))
		}
	}

	out.Reset()
	app.Width = 40
	app.renderAccountRows(rows, testNow)
	for _, line := range strings.Split(strings.TrimRight(out.String(), "\n"), "\n") {
		if visibleWidth(line) > app.Width {
			t.Errorf("narrow line exceeds width: %q (%d)", line, visibleWidth(line))
		}
	}
}

func TestAutoSwitchCandidate(t *testing.T) {
	fiveResetSoon := testNow.Add(time.Hour)
	fiveResetLater := testNow.Add(2 * time.Hour)
	weeklyReset := testNow.Add(6 * 24 * time.Hour)
	active := accountRow{
		ID:     "acct_active",
		Active: true,
		Usage: &usage.Snapshot{
			FiveHour: &usage.Window{RemainingPercent: 0, ResetsAt: &fiveResetSoon},
			Weekly:   &usage.Window{RemainingPercent: 80, ResetsAt: &weeklyReset},
		},
	}
	later := accountRow{
		ID: "acct_later",
		Usage: &usage.Snapshot{
			FiveHour: &usage.Window{RemainingPercent: 100, ResetsAt: &fiveResetLater},
			Weekly:   &usage.Window{RemainingPercent: 100, ResetsAt: &weeklyReset},
		},
	}
	sooner := accountRow{
		ID: "acct_sooner",
		Usage: &usage.Snapshot{
			FiveHour: &usage.Window{RemainingPercent: 90, ResetsAt: &fiveResetSoon},
			Weekly:   &usage.Window{RemainingPercent: 90, ResetsAt: &weeklyReset},
		},
	}
	candidate := autoSwitchCandidate([]accountRow{active, later, sooner})
	if candidate == nil || candidate.ID != "acct_sooner" {
		t.Fatalf("candidate = %+v", candidate)
	}

	active.Usage.FiveHour.RemainingPercent = 50
	if candidate := autoSwitchCandidate([]accountRow{active, later, sooner}); candidate != nil {
		t.Errorf("unexpected candidate for healthy active: %+v", candidate)
	}
	active.Usage.FiveHour.RemainingPercent = 0
	active.Usage.Stale = true
	if candidate := autoSwitchCandidate([]accountRow{active, later, sooner}); candidate != nil {
		t.Errorf("unexpected candidate for stale active: %+v", candidate)
	}
	active.Usage.Stale = false
	sooner.Usage.Weekly.RemainingPercent = 0
	if candidate := autoSwitchCandidate([]accountRow{active, later, sooner}); candidate == nil || candidate.ID != "acct_later" {
		t.Errorf("exhausted candidate was selected: %+v", candidate)
	}
}

func TestAutoSwitchCandidateUsesModelDetail(t *testing.T) {
	reset := testNow.Add(time.Hour)
	active := accountRow{
		ID:     "acct_active",
		Active: true,
		Usage:  &usage.Snapshot{FiveHour: &usage.Window{RemainingPercent: 100}, Weekly: &usage.Window{RemainingPercent: 100}},
		detail: &usage.Detail{Buckets: []usage.Model{{ModelID: "gemini-2.5-pro", RemainingPercent: 0, ResetsAt: &reset}}},
	}
	candidate := accountRow{
		ID:     "acct_candidate",
		Usage:  &usage.Snapshot{FiveHour: &usage.Window{RemainingPercent: 100}, Weekly: &usage.Window{RemainingPercent: 100}},
		detail: &usage.Detail{Buckets: []usage.Model{{ModelID: "gemini-2.5-pro", RemainingPercent: 90, ResetsAt: &reset}}},
	}
	if got := autoSwitchCandidate([]accountRow{active, candidate}); got == nil || got.ID != "acct_candidate" {
		t.Errorf("candidate = %+v", got)
	}
	active.detail.Stale = true
	if got := autoSwitchCandidate([]accountRow{active, candidate}); got != nil {
		t.Errorf("stale detail should be ignored: %+v", got)
	}
}

func TestAutoSwitchCandidatePrefersNamedGroups(t *testing.T) {
	reset := testNow.Add(time.Hour)
	healthy := usage.Groups{Groups: []usage.Group{
		{Name: "Gemini Models", Buckets: []usage.GroupBucket{
			{Window: "weekly", RemainingPercent: 58, RemainingFraction: 0.58, ResetTime: reset.Format(time.RFC3339)},
			{Window: "5h", RemainingPercent: 100, RemainingFraction: 1, ResetTime: reset.Format(time.RFC3339)},
		}},
		{Name: "Claude and GPT models", Buckets: []usage.GroupBucket{
			{Window: "weekly", RemainingPercent: 100, RemainingFraction: 1, ResetTime: reset.Format(time.RFC3339)},
			{Window: "5h", RemainingPercent: 100, RemainingFraction: 1, ResetTime: reset.Format(time.RFC3339)},
		}},
	}}
	exhausted := usage.Groups{Groups: []usage.Group{
		{Name: "Gemini Models", Buckets: []usage.GroupBucket{
			{Window: "weekly", RemainingPercent: 0, RemainingFraction: 0, ResetTime: reset.Format(time.RFC3339)},
			{Window: "5h", RemainingPercent: 100, RemainingFraction: 1, ResetTime: reset.Format(time.RFC3339)},
		}},
	}}
	active := accountRow{
		ID:     "acct_active",
		Active: true,
		groups: &healthy,
		Usage:  &usage.Snapshot{FiveHour: &usage.Window{RemainingPercent: 0}},
		detail: &usage.Detail{Buckets: []usage.Model{{ModelID: "old-detail", RemainingPercent: 0}}},
	}
	candidate := accountRow{ID: "acct_candidate", groups: &healthy}
	if got := autoSwitchCandidate([]accountRow{active, candidate}); got != nil {
		t.Errorf("named groups should override stale model detail: %+v", got)
	}

	active.groups = &exhausted
	if got := autoSwitchCandidate([]accountRow{active, candidate}); got == nil || got.ID != "acct_candidate" {
		t.Errorf("exhausted named group did not trigger switch: %+v", got)
	}

	candidate.groups = &exhausted
	if got := autoSwitchCandidate([]accountRow{active, candidate}); got != nil {
		t.Errorf("exhausted candidate should be skipped: %+v", got)
	}
}

func TestMaybeAutoSwitch(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")
	store := registry.NewStore(env.storeDir)
	reg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	first := reg.Resolve("first")
	second := reg.Resolve("second")
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("resolution first=%v second=%v", first, second)
	}
	profile := store.DesktopProfilePath(second[0].ID)
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profile, "Preferences"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	reset := testNow.Add(time.Hour)
	state := &liveState{switchOptions: switchOptions{Target: "desktop"}, rows: []accountRow{
		{ID: first[0].ID, Active: true, Usage: &usage.Snapshot{
			FiveHour: &usage.Window{RemainingPercent: 0, ResetsAt: &reset},
			Weekly:   &usage.Window{RemainingPercent: 50, ResetsAt: &reset},
		}},
		{ID: second[0].ID, Usage: &usage.Snapshot{
			FiveHour: &usage.Window{RemainingPercent: 100, ResetsAt: &reset},
			Weekly:   &usage.Window{RemainingPercent: 100, ResetsAt: &reset},
		}},
	}}
	action := app.maybeAutoSwitch(state, liveModeSwitch)
	if !strings.Contains(action, "Auto-switched to") {
		t.Fatalf("action = %q", action)
	}
	if !state.autoSwitched || state.activeRow() == nil || state.activeRow().ID != second[0].ID {
		t.Errorf("state after auto-switch = %+v", state)
	}
	reg, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if reg.Active != second[0].ID {
		t.Errorf("registry active = %q, want %q", reg.Active, second[0].ID)
	}
	if _, err := os.Stat(filepath.Join(app.Desktop.ConfigDir, "Preferences")); err != nil {
		t.Errorf("desktop profile was not restored: %v", err)
	}
	if raw, err := os.ReadFile(env.tokenPath); err != nil || !bytes.Equal(raw, env.raw) {
		t.Errorf("desktop auto-switch changed CLI credentials (read error: %v)", err)
	}
	if action := app.maybeAutoSwitch(state, liveModeSwitch); action != "" {
		t.Errorf("second auto-switch = %q", action)
	}
}

func TestLiveCLISwitchSkipsDesktopModelChange(t *testing.T) {
	app, _, _ := newTestEnv(t, false).app("")
	app.AntigravityDataDir = t.TempDir()
	modelPath := filepath.Join(app.AntigravityDataDir, "antigravity_state.pbtxt")
	const model = "last_selected_agent_model: MODEL_PLACEHOLDER_M405\n"
	if err := os.WriteFile(modelPath, []byte(model), 0o600); err != nil {
		t.Fatal(err)
	}
	groups := makePriorityGroups(0, 100, 100)
	state := &liveState{
		switchOptions: switchOptions{Target: "cli"},
		rows:          []accountRow{{ID: "first", Active: true, groups: &groups}},
	}
	if action := app.maybeAutoSwitch(state, liveModeSwitch); action != "" {
		t.Fatalf("unexpected action for healthy CLI account: %q", action)
	}
	if raw, err := os.ReadFile(modelPath); err != nil || string(raw) != model {
		t.Errorf("unexpected desktop model: %q, %v", raw, err)
	}
}

type testGroupsProvider struct {
	mu     sync.Mutex
	groups usage.Groups
	err    error
	calls  int
}

func (p *testGroupsProvider) FetchGroups(context.Context, *agy.TokenFile) (usage.Groups, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	return p.groups, p.err
}

func (p *testGroupsProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func usageGroups() usage.Groups {
	return usage.Groups{
		Plan:        "Ultra",
		Description: "Within each group, models share a weekly limit and a 5-hour limit.",
		Groups: []usage.Group{
			{
				Name:        "Gemini Models",
				Description: "Models within this group: Gemini Flash, Gemini Pro",
				Buckets: []usage.GroupBucket{
					{ID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.58, RemainingPercent: 58, ResetTime: "2026-10-24T02:39:46Z"},
					{ID: "gemini-5h", Window: "5h", RemainingFraction: 1, RemainingPercent: 100, ResetTime: "2026-10-22T22:32:29Z"},
				},
			},
			{
				Name:        "Claude and GPT models",
				Description: "Models within this group: Claude Opus, Claude Sonnet, GPT-OSS",
				Buckets: []usage.GroupBucket{
					{ID: "3p-weekly", Window: "weekly", RemainingFraction: 1, RemainingPercent: 100, ResetTime: "2026-10-29T17:32:29Z"},
					{ID: "3p-5h", Window: "5h", RemainingFraction: 1, RemainingPercent: 100, ResetTime: "2026-10-22T22:32:29Z"},
				},
			},
		},
		UpdatedAt: testNow,
	}
}

func TestUsageCommandAll(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	addSecondAccount(t, env, "second@example.com", "subject-2", "refresh-2", "second")

	provider := &testGroupsProvider{groups: usageGroups()}
	app, out, errOut := env.app("")
	app.Width = 140
	app.UsageGroups = provider
	if code := app.Run([]string{"account", "usage", "--all"}); code != 0 {
		t.Fatalf("usage --all exit = %d, stderr = %s", code, errOut)
	}
	for _, want := range []string{"ACCOUNT", "GROUP", "5H", "WEEKLY", "Gemini Models", "Claude and GPT models", "58%", "first", "second"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("usage --all output missing %q: %q", want, out.String())
		}
	}
	if strings.Contains(out.String(), "LOWEST") || strings.Contains(out.String(), "MODEL") {
		t.Errorf("usage --all still has the old model columns: %q", out.String())
	}
	if strings.Count(out.String(), "Gemini Models") != 2 {
		t.Errorf("gemini group rows = %d", strings.Count(out.String(), "Gemini Models"))
	}
	if provider.callCount() != 2 {
		t.Errorf("provider calls = %d", provider.callCount())
	}
	if !strings.Contains(out.String(), "\n\n") {
		t.Errorf("usage --all has no blank line between accounts: %q", out.String())
	}

	provider = &testGroupsProvider{groups: usageGroups()}
	app, out, errOut = env.app("")
	app.UsageGroups = provider
	if code := app.Run([]string{"account", "usage", "--all", "--json"}); code != 0 {
		t.Fatalf("usage --all json exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	var payload struct {
		Accounts []struct {
			Email      string        `json:"email"`
			Plan       string        `json:"plan"`
			Groups     []usage.Group `json:"groups"`
			UsageError string        `json:"usage_error"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(envelope.Data, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Accounts) != 2 {
		t.Fatalf("accounts = %+v", payload.Accounts)
	}
	first := payload.Accounts[0]
	if first.Email != "user@example.com" || first.Plan != "Ultra" || len(first.Groups) != 2 || first.UsageError != "" {
		t.Errorf("first account = %+v", first)
	}
	if first.Groups[0].Name != "Gemini Models" || len(first.Groups[0].Buckets) != 2 || first.Groups[0].Buckets[0].RemainingPercent != 58 {
		t.Errorf("first groups = %+v", first.Groups)
	}
}

func TestUsageCommandAllValidation(t *testing.T) {
	env := newTestEnv(t, false)
	app, out, _ := env.app("")
	app.UsageGroups = &testGroupsProvider{groups: usageGroups()}
	if code := app.Run([]string{"account", "usage", "--all", "--json"}); code != 1 {
		t.Fatalf("usage --all exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "account_not_found" {
		t.Errorf("error = %+v", envelope.Error)
	}

	app, out, _ = env.app("")
	if code := app.Run([]string{"account", "usage", "work", "--all", "--json"}); code != 2 {
		t.Fatalf("usage --all query exit = %d", code)
	}
	envelope = decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "usage" {
		t.Errorf("error = %+v", envelope.Error)
	}
}

func TestUsageCommandAllFetchFailure(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	app, _, errOut = env.app("")
	app.UsageGroups = &testGroupsProvider{err: usage.ErrForbidden}
	if code := app.Run([]string{"account", "usage", "--all"}); code != 0 {
		t.Fatalf("usage --all exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(errOut.String(), "forbidden") {
		t.Errorf("stderr = %q", errOut.String())
	}
	app, out, _ := env.app("")
	app.UsageGroups = &testGroupsProvider{err: usage.ErrForbidden}
	if code := app.Run([]string{"account", "usage", "--all", "--json"}); code != 0 {
		t.Fatalf("usage --all json exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	var payload struct {
		Accounts []struct {
			UsageError string `json:"usage_error"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(envelope.Data, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Accounts) != 1 || payload.Accounts[0].UsageError != "forbidden" {
		t.Errorf("accounts = %+v", payload.Accounts)
	}
}

func TestUsageCommand(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "personal"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}

	provider := &testGroupsProvider{groups: usageGroups()}
	app, out, errOut := env.app("")
	app.Width = 100
	app.UsageGroups = provider
	if code := app.Run([]string{"account", "usage"}); code != 0 {
		t.Fatalf("usage exit = %d, stderr = %s", code, errOut)
	}
	weeklyReset := time.Date(2026, time.October, 24, 2, 39, 46, 0, time.UTC).Local()
	for _, want := range []string{"Account:", "GROUP", "Gemini Models", "Claude and GPT models", "58%", "100%", weeklyReset.Format("2006-01-02 15:04")} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("usage output missing %q: %q", want, out.String())
		}
	}
	if strings.Contains(out.String(), "LOWEST") || strings.Contains(out.String(), "MODEL") {
		t.Errorf("usage output still has the old model columns: %q", out.String())
	}

	provider = &testGroupsProvider{groups: usageGroups()}
	app, out, errOut = env.app("")
	app.UsageGroups = provider
	if code := app.Run([]string{"account", "usage", "personal", "--json"}); code != 0 {
		t.Fatalf("usage json exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	var payload struct {
		Email   string            `json:"email"`
		Plan    string            `json:"plan"`
		Groups  []usage.Group     `json:"groups"`
		Account *registry.Account `json:"account"`
	}
	if err := json.Unmarshal(envelope.Data, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Email != "user@example.com" || payload.Plan != "Ultra" || len(payload.Groups) != 2 {
		t.Errorf("payload = %+v", payload)
	}
	if payload.Account == nil || payload.Account.Alias != "personal" {
		t.Errorf("account = %+v", payload.Account)
	}
	if payload.Groups[0].Name != "Gemini Models" || len(payload.Groups[0].Buckets) != 2 || payload.Groups[0].Buckets[0].RemainingPercent != 58 {
		t.Errorf("groups = %+v", payload.Groups)
	}
}

func TestUsageCommandFallsBackToStoredAccount(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	if err := os.Remove(env.tokenPath); err != nil {
		t.Fatal(err)
	}
	provider := &testGroupsProvider{groups: usageGroups()}
	app, out, errOut := env.app("")
	app.UsageGroups = provider
	if code := app.Run([]string{"account", "usage"}); code != 0 {
		t.Fatalf("usage exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out.String(), "user@example.com") || provider.callCount() != 1 {
		t.Errorf("output = %q calls = %d", out.String(), provider.callCount())
	}
}

func TestUsageCommandNoCredential(t *testing.T) {
	env := newTestEnv(t, false)
	app, out, _ := env.app("")
	app.UsageGroups = &testGroupsProvider{groups: usageGroups()}
	if code := app.Run([]string{"account", "usage", "--json"}); code != 1 {
		t.Fatalf("usage exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "credential_not_found" {
		t.Errorf("error = %+v", envelope.Error)
	}
}

func TestUsageCommandFetchFailure(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	app, out, _ := env.app("")
	app.UsageGroups = &testGroupsProvider{err: usage.ErrForbidden}
	if code := app.Run([]string{"account", "usage", "--json"}); code != 1 {
		t.Fatalf("usage exit = %d", code)
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "quota_error" {
		t.Fatalf("error = %+v", envelope.Error)
	}
	if !strings.Contains(envelope.Error.Message, "forbidden") {
		t.Errorf("message = %q", envelope.Error.Message)
	}
}

func TestConfigLiveInterval(t *testing.T) {
	env := newTestEnv(t, false)
	store := registry.NewStore(env.storeDir)

	app, out, errOut := env.app("")
	if code := app.Run([]string{"ops", "config", "--json"}); code != 0 {
		t.Fatalf("config get exit = %d, stderr = %s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	var setting struct {
		Interval int `json:"live_interval_seconds"`
	}
	if err := json.Unmarshal(envelope.Data, &setting); err != nil {
		t.Fatal(err)
	}
	if setting.Interval != 60 {
		t.Errorf("default interval = %d", setting.Interval)
	}

	app, out, errOut = env.app("")
	if code := app.Run([]string{"ops", "config", "--interval", "15", "--json"}); code != 0 {
		t.Fatalf("config set exit = %d, stderr = %s", code, errOut)
	}
	envelope = decodeTestEnvelope(t, out)
	if err := json.Unmarshal(envelope.Data, &setting); err != nil {
		t.Fatal(err)
	}
	if setting.Interval != 15 {
		t.Errorf("set interval = %d", setting.Interval)
	}
	reg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if reg.LiveIntervalSeconds() != 15 {
		t.Errorf("stored interval = %d", reg.LiveIntervalSeconds())
	}

	app, out, errOut = env.app("")
	if code := app.Run([]string{"ops", "config"}); code != 0 {
		t.Fatalf("config human exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out.String(), "15s") {
		t.Errorf("human output = %q", out.String())
	}
	app, _, _ = env.app("")
	if interval := app.liveInterval(); interval != 15*time.Second {
		t.Errorf("live interval = %s", interval)
	}

	app, out, errOut = env.app("")
	if code := app.Run([]string{"ops", "config", "--interval", "4", "--json"}); code != 2 {
		t.Fatalf("invalid interval exit = %d, stderr = %s", code, errOut)
	}
	envelope = decodeTestEnvelope(t, out)
	if envelope.Error == nil || envelope.Error.Code != "usage" {
		t.Errorf("invalid interval error = %+v", envelope.Error)
	}
	reg, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if reg.LiveIntervalSeconds() != 15 {
		t.Errorf("invalid interval changed registry to %d", reg.LiveIntervalSeconds())
	}
}

func TestConfigLiveIntervalSurvivesPurge(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "first"}); code != 0 {
		t.Fatalf("add exit = %d, stderr = %s", code, errOut)
	}
	app, _, errOut = env.app("")
	if code := app.Run([]string{"ops", "config", "--interval", "30"}); code != 0 {
		t.Fatalf("config exit = %d, stderr = %s", code, errOut)
	}
	app, _, errOut = env.app("")
	if code := app.Run([]string{"account", "import", "--purge"}); code != 0 {
		t.Fatalf("purge exit = %d, stderr = %s", code, errOut)
	}
	reg, err := registry.NewStore(env.storeDir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if reg.LiveIntervalSeconds() != 30 {
		t.Errorf("purge lost interval: %d", reg.LiveIntervalSeconds())
	}
}

func TestEveryCommandHasHelp(t *testing.T) {
	env := newTestEnv(t, false)
	for _, spec := range commandSpecs {
		app, out, errOut := env.app("")
		if code := app.Run(append(strings.Fields(spec.Name), "--help")); code != 0 || !strings.Contains(out.String(), "Usage:") || app.Command != strings.ReplaceAll(spec.Name, " ", ".") {
			t.Errorf("%s --help exit=%d command=%s stderr=%s", spec.Name, code, app.Command, errOut)
		}
	}
}

func TestFailedRegistrySaveKeepsPriorDesktopSnapshot(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, _ := env.app("")
	if err := os.MkdirAll(app.Desktop.ConfigDir, 0700); err != nil {
		t.Fatal(err)
	}
	cookies := filepath.Join(app.Desktop.ConfigDir, "Cookies")
	if err := os.WriteFile(cookies, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if code := app.Run([]string{"account", "add", "--target=desktop"}); code != 0 {
		t.Fatal("first capture failed")
	}
	reg, err := app.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cookies, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(app.Store.Backups.Dir, ".snapshots.lock"), 0700); err != nil {
		t.Fatal(err)
	}
	app, _, _ = env.app("")
	if code := app.Run([]string{"account", "add", "--target=desktop", "--alias=update"}); code == 0 {
		t.Fatal("expected a registry error")
	}
	path := filepath.Join(app.Store.DesktopProfilePath(reg.Active), "Cookies")
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "old" {
		t.Fatalf("lost old desktop snapshot: %v", err)
	}
}

func TestFailedDesktopOperationPreservesRegistry(t *testing.T) {
	for _, failure := range []string{"missing profile", "snapshot failure", "running process"} {
		t.Run(failure, func(t *testing.T) {
			env := newTestEnv(t, true)
			app, _, _ := env.app("")
			addSecondAccount(t, env, "two@example.com", "two", "two", "two")
			args := []string{"account", "add", "--target=desktop"}
			switch failure {
			case "snapshot failure":
				if err := os.MkdirAll(filepath.Join(app.Desktop.ConfigDir, "Cookies"), 0700); err != nil {
					t.Fatal(err)
				}
			case "running process":
				if _, err := app.Store.Upsert(env.raw, "first", true); err != nil {
					t.Fatal(err)
				}
				reg, err := app.Store.Load()
				if err != nil {
					t.Fatal(err)
				}
				dir := app.Store.DesktopProfilePath(reg.Resolve("two")[0].ID)
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "Cookies"), nil, 0600); err != nil {
					t.Fatal(err)
				}
				app.Desktop.Ops.FindProcesses = func() ([]int, error) { return []int{99}, nil }
				app.Desktop.Ops.KillProcess = func(int) error { return os.ErrPermission }
				args = []string{"switch", "agy", "two", "--target=desktop", "--close-desktop"}
			}
			before, err := os.ReadFile(app.Store.Registry)
			if err != nil {
				t.Fatal(err)
			}
			if code := app.Run(args); code == 0 {
				t.Error("reported success")
			}
			if after, err := os.ReadFile(app.Store.Registry); err != nil || !bytes.Equal(before, after) {
				t.Errorf("registry changed: %v", err)
			}
		})
	}
}

func TestFailedImportActivationKeepsPriorSelection(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, _ := env.app("")
	first, err := app.Store.Upsert(env.raw, "first", true)
	if err != nil {
		t.Fatal(err)
	}
	app.Storage.UnifiedFlagPath = env.dir
	path := filepath.Join(env.dir, "new.json")
	if err := os.WriteFile(path, []byte(`{"unified":true,"token":{"refresh_token":"other"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if code := app.Run([]string{"account", "import", path, "--activate"}); code == 0 {
		t.Fatal("reported success")
	}
	reg, err := app.Store.Load()
	if err != nil || reg.Active != first.Account.ID || len(reg.Accounts) != 2 {
		t.Fatalf("active selection or saved import lost: %v", err)
	}
}

func TestFailedFirstImportDoesNotSelectAccount(t *testing.T) {
	env := newTestEnv(t, false)
	app, _, _ := env.app("")
	app.Storage.FilePath = env.dir
	path := writeTestToken(t, env.dir, "other.json", "other@example.com", "other", "new")
	if code := app.Run([]string{"account", "import", path, "--activate"}); code == 0 {
		t.Fatal("expected failed activation")
	}
	reg, err := app.Store.Load()
	if err != nil || reg.Active != "" || len(reg.Accounts) != 1 {
		t.Fatalf("failed activation changed selection or lost snapshot: %v", err)
	}
}

func TestSwitchDesktopTargetAndRelaunch(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, _ := env.app("")
	addSecondAccount(t, env, "two@example.com", "subject-2", "refresh-2", "two")

	reg, _ := app.Store.Load()
	matches := reg.Resolve("two")
	if len(matches) == 0 {
		t.Fatal("account two not found")
	}
	acct2 := matches[0]
	deskProfile2 := app.Store.DesktopProfilePath(acct2.ID)
	if err := os.MkdirAll(deskProfile2, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deskProfile2, "Cookies"), []byte("cookies-two"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Switch target=desktop only (should restore desktop without mutating CLI token)
	cliBefore, _ := os.ReadFile(env.tokenPath)
	app, out, errOut := env.app("")
	code := app.Run([]string{"switch", "agy", "two", "--target=desktop"})
	if code != 0 {
		t.Fatalf("switch --target=desktop failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "Restored Antigravity Desktop profile") {
		t.Errorf("output missing desktop restore notice: %q", out.String())
	}
	cliAfter, _ := os.ReadFile(env.tokenPath)
	if !bytes.Equal(cliBefore, cliAfter) {
		t.Error("switch --target=desktop should not modify CLI token")
	}
	deskRestored, err := os.ReadFile(filepath.Join(app.Desktop.ConfigDir, "Cookies"))
	if err != nil || string(deskRestored) != "cookies-two" {
		t.Fatalf("unexpected restored desktop cookies: %v, %s", err, string(deskRestored))
	}

	// 2. Switch with running desktop process without --relaunch (should warn/guard)
	app, _, _ = env.app("")
	app.Desktop.Ops = &desktop.ProcessOps{
		FindProcesses: func() ([]int, error) {
			return []int{9999}, nil
		},
	}
	code = app.Run([]string{"switch", "agy", "two", "--target=desktop"})
	if code == 0 {
		t.Fatal("expected switch --target=desktop to fail when desktop is running without --relaunch")
	}

	// 3. Switch with running desktop process WITH --relaunch
	killCalled := false
	startCalled := false
	app, out, errOut = env.app("")
	app.Desktop.Ops = &desktop.ProcessOps{
		FindProcesses: func() ([]int, error) {
			if !killCalled {
				return []int{9999}, nil
			}
			return nil, nil
		},
		KillProcess: func(pid int) error {
			if pid == 9999 {
				killCalled = true
			}
			return nil
		},
		StartProcess: func(bin string) error {
			startCalled = true
			return nil
		},
	}
	code = app.Run([]string{"switch", "agy", "two", "--target=desktop", "--relaunch"})
	if code != 0 {
		t.Fatalf("switch --relaunch failed (%d): %s", code, errOut.String())
	}
	if !killCalled || !startCalled {
		t.Errorf("expected kill and start called, got kill=%v, start=%v", killCalled, startCalled)
	}
	if !strings.Contains(out.String(), "Relaunched Antigravity Desktop") {
		t.Errorf("output missing relaunch notice: %q", out.String())
	}

	// 4. Default target=all switches both CLI and desktop
	app, out, errOut = env.app("")
	code = app.Run([]string{"switch", "agy", "two"})
	if code != 0 {
		t.Fatalf("switch default failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "Wrote") || !strings.Contains(out.String(), "Restored Antigravity Desktop profile") {
		t.Errorf("expected both CLI and Desktop restored: %q", out.String())
	}
}

func TestAddCapturesDesktopProfile(t *testing.T) {
	env := newTestEnv(t, true)
	app, out, errOut := env.app("")

	if err := os.MkdirAll(app.Desktop.ConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app.Desktop.ConfigDir, "Cookies"), []byte("active-live-cookies"), 0o600); err != nil {
		t.Fatal(err)
	}

	code := app.Run([]string{"account", "add", "--alias", "captured"})
	if code != 0 {
		t.Fatalf("add failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "Captured Antigravity Desktop profile") {
		t.Errorf("output missing desktop capture notice: %q", out.String())
	}

	reg, _ := app.Store.Load()
	matches := reg.Resolve("captured")
	if len(matches) == 0 {
		t.Fatal("captured account not found in registry")
	}
	acct := matches[0]
	if !acct.HasDesktop {
		t.Error("account HasDesktop should be true")
	}
	savedCookies, err := os.ReadFile(filepath.Join(app.Store.DesktopProfilePath(acct.ID), "Cookies"))
	if err != nil || string(savedCookies) != "active-live-cookies" {
		t.Fatalf("saved desktop profile cookies incorrect: %v, %s", err, string(savedCookies))
	}
}

func TestRotateHealthyActive(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, _ := env.app("")

	tok1 := makeCLIToken(t, "user1@example.com", "sub-1", "refresh-1")
	tok2 := makeCLIToken(t, "user2@example.com", "sub-2", "refresh-2")
	res1, _ := app.Store.Upsert(tok1, "first", false)
	res2, _ := app.Store.Upsert(tok2, "second", false)
	id1, id2 := res1.Account.ID, res2.Account.ID

	reg, _ := app.Store.Load()
	reg.Active = id1
	_ = app.Store.Save(reg)

	fiveReset := testNow.Add(2 * time.Hour)
	weeklyReset := testNow.Add(24 * time.Hour)

	provider := &testUsageProvider{
		snapshots: map[string]usage.Snapshot{
			id1: {FiveHour: &usage.Window{RemainingPercent: 80, ResetsAt: &fiveReset}, Weekly: &usage.Window{RemainingPercent: 80, ResetsAt: &weeklyReset}},
			id2: {FiveHour: &usage.Window{RemainingPercent: 100, ResetsAt: &fiveReset}, Weekly: &usage.Window{RemainingPercent: 100, ResetsAt: &weeklyReset}},
		},
	}

	app, out, errOut := env.app("")
	app.Usage = provider
	code := app.Run([]string{"ops", "rotate"})
	if code != 0 {
		t.Fatalf("rotate failed with %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "Active account first") || !strings.Contains(out.String(), "is healthy") {
		t.Errorf("output = %q", out.String())
	}

	app, out, _ = env.app("")
	app.Usage = provider
	code = app.Run([]string{"ops", "rotate", "--json"})
	if code != 0 {
		t.Fatalf("rotate --json failed with %d", code)
	}
	envl := decodeTestEnvelope(t, out)
	var res map[string]any
	if err := json.Unmarshal(envl.Data, &res); err != nil {
		t.Fatalf("json unmarshal: %v", err)
	}
	if res["rotated"] != false || res["reason"] != "active_healthy" {
		t.Errorf("unexpected json result: %+v", res)
	}
}

func TestRotateExhaustedActive(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, _ := env.app("")

	tok1 := makeCLIToken(t, "user1@example.com", "sub-1", "refresh-1")
	tok2 := makeCLIToken(t, "user2@example.com", "sub-2", "refresh-2")
	res1, _ := app.Store.Upsert(tok1, "first", false)
	res2, _ := app.Store.Upsert(tok2, "second", false)
	id1, id2 := res1.Account.ID, res2.Account.ID

	reg, _ := app.Store.Load()
	reg.Active = id1
	_ = app.Store.Save(reg)

	fiveReset := testNow.Add(2 * time.Hour)
	weeklyReset := testNow.Add(24 * time.Hour)

	provider := &testUsageProvider{
		snapshots: map[string]usage.Snapshot{
			id1: {FiveHour: &usage.Window{RemainingPercent: 0, ResetsAt: &fiveReset}, Weekly: &usage.Window{RemainingPercent: 80, ResetsAt: &weeklyReset}},
			id2: {FiveHour: &usage.Window{RemainingPercent: 100, ResetsAt: &fiveReset}, Weekly: &usage.Window{RemainingPercent: 100, ResetsAt: &weeklyReset}},
		},
	}

	app, out, errOut := env.app("")
	app.Usage = provider
	code := app.Run([]string{"ops", "rotate"})
	if code != 0 {
		t.Fatalf("rotate failed with %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "Rotated to second") || !strings.Contains(out.String(), "(active account exhausted)") {
		t.Errorf("output = %q", out.String())
	}

	reloaded, _ := app.Store.Load()
	if reloaded.Active != id2 {
		t.Errorf("active = %q, want %q", reloaded.Active, id2)
	}
}

func TestRotateForced(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, _ := env.app("")

	tok1 := makeCLIToken(t, "user1@example.com", "sub-1", "refresh-1")
	tok2 := makeCLIToken(t, "user2@example.com", "sub-2", "refresh-2")
	res1, _ := app.Store.Upsert(tok1, "first", false)
	res2, _ := app.Store.Upsert(tok2, "second", false)
	id1, id2 := res1.Account.ID, res2.Account.ID

	reg, _ := app.Store.Load()
	reg.Active = id1
	_ = app.Store.Save(reg)

	fiveReset := testNow.Add(2 * time.Hour)
	weeklyReset := testNow.Add(24 * time.Hour)

	provider := &testUsageProvider{
		snapshots: map[string]usage.Snapshot{
			id1: {FiveHour: &usage.Window{RemainingPercent: 80, ResetsAt: &fiveReset}, Weekly: &usage.Window{RemainingPercent: 80, ResetsAt: &weeklyReset}},
			id2: {FiveHour: &usage.Window{RemainingPercent: 100, ResetsAt: &fiveReset}, Weekly: &usage.Window{RemainingPercent: 100, ResetsAt: &weeklyReset}},
		},
	}

	app, out, errOut := env.app("")
	app.Usage = provider
	code := app.Run([]string{"ops", "rotate", "--force", "--json"})
	if code != 0 {
		t.Fatalf("rotate --force failed with %d: %s", code, errOut.String())
	}
	envl := decodeTestEnvelope(t, out)
	var res map[string]any
	if err := json.Unmarshal(envl.Data, &res); err != nil {
		t.Fatalf("json unmarshal: %v", err)
	}
	if res["rotated"] != true || res["forced"] != true || res["reason"] != "forced" {
		t.Errorf("unexpected json result: %+v", res)
	}

	reloaded, _ := app.Store.Load()
	if reloaded.Active != id2 {
		t.Errorf("active = %q, want %q", reloaded.Active, id2)
	}
}

func TestRotateNoCandidateAvailable(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, _ := env.app("")

	tok1 := makeCLIToken(t, "user1@example.com", "sub-1", "refresh-1")
	tok2 := makeCLIToken(t, "user2@example.com", "sub-2", "refresh-2")
	res1, _ := app.Store.Upsert(tok1, "first", false)
	res2, _ := app.Store.Upsert(tok2, "second", false)
	id1 := res1.Account.ID

	reg, _ := app.Store.Load()
	reg.Active = id1
	_ = app.Store.Save(reg)

	fiveReset := testNow.Add(2 * time.Hour)
	weeklyReset := testNow.Add(24 * time.Hour)

	provider := &testUsageProvider{
		snapshots: map[string]usage.Snapshot{
			id1:             {FiveHour: &usage.Window{RemainingPercent: 0, ResetsAt: &fiveReset}, Weekly: &usage.Window{RemainingPercent: 80, ResetsAt: &weeklyReset}},
			res2.Account.ID: {FiveHour: &usage.Window{RemainingPercent: 0, ResetsAt: &fiveReset}, Weekly: &usage.Window{RemainingPercent: 80, ResetsAt: &weeklyReset}},
		},
	}

	app, _, errOut := env.app("")
	app.Usage = provider
	code := app.Run([]string{"ops", "rotate"})
	if code == 0 {
		t.Fatalf("expected rotate to fail when no accounts have quota")
	}
	if !strings.Contains(errOut.String(), "no activated accounts have remaining quota") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestRotateNoAccounts(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	code := app.Run([]string{"ops", "rotate"})
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "no stored accounts") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestRotateDesktopTargetAndRelaunch(t *testing.T) {
	env := newTestEnv(t, true)
	app, _, _ := env.app("")

	tok1 := makeCLIToken(t, "user1@example.com", "sub-1", "refresh-1")
	tok2 := makeCLIToken(t, "user2@example.com", "sub-2", "refresh-2")
	res1, _ := app.Store.Upsert(tok1, "first", false)
	res2, _ := app.Store.Upsert(tok2, "second", false)
	id1, id2 := res1.Account.ID, res2.Account.ID

	deskDir2 := app.Store.DesktopProfilePath(id2)
	_ = os.MkdirAll(deskDir2, 0o700)
	_ = os.WriteFile(filepath.Join(deskDir2, "Cookies"), []byte("cookies-2"), 0o600)

	reg, _ := app.Store.Load()
	reg.Active = id1
	_ = app.Store.Save(reg)

	fiveReset := testNow.Add(2 * time.Hour)
	weeklyReset := testNow.Add(24 * time.Hour)

	provider := &testUsageProvider{
		snapshots: map[string]usage.Snapshot{
			id1: {FiveHour: &usage.Window{RemainingPercent: 0, ResetsAt: &fiveReset}, Weekly: &usage.Window{RemainingPercent: 80, ResetsAt: &weeklyReset}},
			id2: {FiveHour: &usage.Window{RemainingPercent: 100, ResetsAt: &fiveReset}, Weekly: &usage.Window{RemainingPercent: 100, ResetsAt: &weeklyReset}},
		},
	}

	app, out, errOut := env.app("")
	app.Usage = provider
	startCalled := false
	app.Desktop.Ops = &desktop.ProcessOps{
		FindProcesses: func() ([]int, error) {
			return nil, nil
		},
		StartProcess: func(bin string) error {
			startCalled = true
			return nil
		},
	}

	code := app.Run([]string{"ops", "rotate", "--target=desktop", "--relaunch"})
	if code != 0 {
		t.Fatalf("rotate failed (%d): %s", code, errOut.String())
	}
	if !startCalled {
		t.Errorf("desktop relaunch was not called")
	}
	if !strings.Contains(out.String(), "Relaunched Antigravity Desktop") {
		t.Errorf("output missing relaunch message: %q", out.String())
	}
}

func TestSelectRotateCandidateSkipsUnactivatedAndBroken(t *testing.T) {
	exhausted := &usage.Groups{Groups: []usage.Group{
		{Name: "Claude and GPT models", Buckets: []usage.GroupBucket{{ID: "3p-5h", RemainingPercent: 0}}},
		{Name: "Gemini 4 Argon", Buckets: []usage.GroupBucket{{ID: "gemini-argon-wtu-weekly", RemainingPercent: 0}}},
	}}
	rows := []accountRow{
		{ID: "active", Active: true, groups: exhausted},
		{ID: "spent", groups: exhausted},
		{ID: "fresh", UsageError: "forbidden"},
		{ID: "broken", UsageError: "network"},
	}
	if c := selectRotateCandidate(rows, "active"); c != nil {
		t.Fatalf("expected no quota-visible candidate, got %s", c.ID)
	}
}

type mapFullUsageProvider struct {
	byID map[string]usage.Full
	errs map[string]error
}

func (m *mapFullUsageProvider) FetchFull(ctx context.Context, key string, _ *agy.TokenFile) (usage.Full, error) {
	if err, ok := m.errs[key]; ok {
		return usage.Full{}, err
	}
	if full, ok := m.byID[key]; ok {
		full.Snapshot.Sample = full.Groups.Snapshot(ctx).Sample
		return full, nil
	}
	return usage.Full{}, usage.ErrUnavailable
}

func makePriorityGroups(claudePct, argonPct, geminiPct int) usage.Groups {
	return usage.Groups{
		Groups: []usage.Group{
			{Name: "Gemini Models", Buckets: []usage.GroupBucket{{ID: "gemini-5h", RemainingPercent: geminiPct}}},
			{Name: "Claude and GPT models", Buckets: []usage.GroupBucket{{ID: "3p-5h", RemainingPercent: claudePct}, {ID: "3p-weekly", RemainingPercent: 90}}},
			{Name: "Gemini 4 Argon", Buckets: []usage.GroupBucket{{ID: "gemini-argon-wtu-weekly", RemainingPercent: argonPct}}},
		},
	}
}

func TestRotateClaudeAndArgonPriorityEndToEnd(t *testing.T) {
	env := newTestEnv(t, false)
	app, _, _ := env.app("")

	tok1 := makeCLIToken(t, "a1@example.com", "sub-1", "ref-1")
	tok2 := makeCLIToken(t, "a2@example.com", "sub-2", "ref-2")
	tok3 := makeCLIToken(t, "a3@example.com", "sub-3", "ref-3")
	r1, _ := app.Store.Upsert(tok1, "acct1", true)
	r2, _ := app.Store.Upsert(tok2, "acct2", false)
	r3, _ := app.Store.Upsert(tok3, "acct3", false)
	_ = os.MkdirAll(filepath.Dir(env.tokenPath), 0o700)
	_ = os.WriteFile(env.tokenPath, tok1, 0o600)

	// 1. Claude=0%, Argon=75% -> healthy, must NOT rotate.
	prov := &mapFullUsageProvider{
		byID: map[string]usage.Full{
			r1.Account.ID: {Groups: makePriorityGroups(0, 75, 100)},
			r2.Account.ID: {Groups: makePriorityGroups(80, 100, 100)},
			r3.Account.ID: {Groups: makePriorityGroups(0, 90, 100)},
		},
	}
	app, out, errOut := env.app("")
	app.UsageFull = prov
	if code := app.Run([]string{"ops", "rotate"}); code != 0 {
		t.Fatalf("rotate healthy argon exit=%d err=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "No rotation needed") || !strings.Contains(out.String(), "Gemini 4 Argon: 75%") {
		t.Fatalf("expected healthy Argon message, got: %s", out.String())
	}

	// 2. Claude=0%, Argon=0% (even with Gemini=100%) -> rotates to acct2 (Claude=80%) over acct3 (Claude=0%, Argon=90%).
	prov.byID[r1.Account.ID] = usage.Full{Groups: makePriorityGroups(0, 0, 100)}
	app, out, errOut = env.app("")
	app.UsageFull = prov
	if code := app.Run([]string{"ops", "rotate"}); code != 0 {
		t.Fatalf("rotate exhausted exit=%d err=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "Rotated to acct2") {
		t.Fatalf("expected rotation to acct2 (Claude > 0), got: %s", out.String())
	}

	// 3. Now acct2 also hits Claude=0%, Argon=0% -> rotates to acct3 (Claude=0%, Argon=90%).
	prov.byID[r2.Account.ID] = usage.Full{Groups: makePriorityGroups(0, 0, 100)}
	app, out, errOut = env.app("")
	app.UsageFull = prov
	if code := app.Run([]string{"ops", "rotate"}); code != 0 {
		t.Fatalf("rotate to argon fallback exit=%d err=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "Rotated to acct3") {
		t.Fatalf("expected rotation to acct3 (Argon > 0), got: %s", out.String())
	}
}

func TestRotateAndLiveSwitchUnactivatedFallbackEndToEnd(t *testing.T) {
	env := newTestEnv(t, false)
	app, _, _ := env.app("")
	_ = os.MkdirAll(app.Desktop.ConfigDir, 0o700)

	tok1 := makeCLIToken(t, "onboarded@example.com", "sub-onboarded", "ref-1")
	tok2 := makeCLIToken(t, "fresh@example.com", "sub-fresh", "ref-2")
	tok3 := makeCLIToken(t, "broken@example.com", "sub-broken", "ref-3")
	r1, _ := app.Store.Upsert(tok1, "onboarded", true)
	r2, _ := app.Store.Upsert(tok2, "fresh", false)
	r3, _ := app.Store.Upsert(tok3, "broken", false)
	_ = os.MkdirAll(filepath.Dir(env.tokenPath), 0o700)
	_ = os.WriteFile(env.tokenPath, tok1, 0o600)

	prov := &mapFullUsageProvider{
		byID: map[string]usage.Full{
			r1.Account.ID: {Groups: makePriorityGroups(0, 0, 100)},
			r2.Account.ID: {Detail: usage.Detail{Buckets: []usage.Model{}}, Err: usage.ErrForbidden},
			r3.Account.ID: {Detail: usage.Detail{Buckets: []usage.Model{}}, Err: usage.ErrRefresh},
		},
	}

	// Like Codex Switcher, rotate must NOT switch into `fresh` (403 VALIDATION_REQUIRED needs a
	// manual sign-in) or `broken` (refresh_failed). It reports no candidate instead.
	app, out, errOut := env.app("")
	app.UsageFull = prov
	if code := app.Run([]string{"ops", "rotate"}); code == 0 {
		t.Fatalf("expected rotate to report no candidate, got success: %s", out.String())
	}
	if !strings.Contains(errOut.String(), "no activated accounts have remaining quota") {
		t.Fatalf("expected no-candidate error, got: %s", errOut.String())
	}
	if reg, _ := app.Store.Load(); reg.Active != r1.Account.ID {
		t.Fatalf("active changed to %s; expected to stay on %s", reg.Active, r1.Account.ID)
	}

	// Live mode must not auto-switch into the unactivated account either.
	app, _, _ = env.app("")
	app.UsageFull = prov
	rows, src, loadErr := app.loadLiveRows(liveModeSwitch, true)
	state := &liveState{checked: map[string]bool{}, interval: 60 * time.Second}
	state.apply(rows, src, loadErr, testNow, state.interval)
	msg := app.maybeAutoSwitch(state, liveModeSwitch)
	if !strings.Contains(msg, "no activated account has quota left") {
		t.Fatalf("expected live mode to stay put, got: %q", msg)
	}

	// Even with --force, rotate must NOT switch into an unactivated (403 VALIDATION_REQUIRED)
	// account because Antigravity's language_server rejects it at startup.
	app, out, errOut = env.app("")
	app.UsageFull = prov
	if code := app.Run([]string{"ops", "rotate", "--force"}); code == 0 {
		t.Fatalf("expected rotate --force to refuse unactivated account, got success: %s", out.String())
	}
	if !strings.Contains(errOut.String(), "no activated accounts have remaining quota") {
		t.Fatalf("expected no-candidate error on --force, got: %s", errOut.String())
	}
	_ = r2
	_ = r3
}

func TestRotateLeavesUnactivatedActiveForActivatedAccount(t *testing.T) {
	env := newTestEnv(t, false)
	app, _, _ := env.app("")

	tok1 := makeCLIToken(t, "unverified@example.com", "sub-u", "ref-u")
	tok2 := makeCLIToken(t, "ready@example.com", "sub-r", "ref-r")
	r1, _ := app.Store.Upsert(tok1, "unverified", true)
	r2, _ := app.Store.Upsert(tok2, "ready", false)
	_ = os.MkdirAll(filepath.Dir(env.tokenPath), 0o700)
	_ = os.WriteFile(env.tokenPath, tok1, 0o600)

	prov := &mapFullUsageProvider{byID: map[string]usage.Full{
		r1.Account.ID: {Err: usage.ErrForbidden},
		r2.Account.ID: {Groups: makePriorityGroups(70, 100, 100)},
	}}
	app, out, errOut := env.app("")
	app.UsageFull = prov
	if code := app.Run([]string{"ops", "rotate"}); code != 0 {
		t.Fatalf("rotate failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "Rotated to ready") || !strings.Contains(out.String(), "active account not activated") {
		t.Fatalf("expected rotation off the unactivated account, got: %s", out.String())
	}
}

func TestDesktopIDTokenEmailPreservesSubject(t *testing.T) {
	env := newTestEnv(t, false)
	app, _, _ := env.app("")

	tok1 := makeCLIToken(t, "desk@example.com", "sub-desk-123", "ref-old")
	r1, err := app.Store.Upsert(tok1, "desk", true)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate Antigravity Desktop writing a refreshed token with id_token_email and no id_token
	desktopRaw := []byte(`{"token":{"access_token":"new-at","token_type":"Bearer","refresh_token":"ref-new","expiry":"2026-10-24T13:00:00Z"},"auth_method":"consumer","id_token_email":"desk@example.com"}`)
	_ = os.MkdirAll(filepath.Dir(env.tokenPath), 0o700)
	_ = os.WriteFile(env.tokenPath, desktopRaw, 0o600)

	app, out, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--target=cli", "--alias", "desk"}); code != 0 {
		t.Fatalf("add desktop token failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "Updated account desk") {
		t.Fatalf("expected in-place update of desk account, got: %s", out.String())
	}

	reg, _ := app.Store.Load()
	updated := reg.FindByID(r1.Account.ID)
	if updated == nil || updated.Subject != "sub-desk-123" {
		t.Fatalf("expected subject preserved on %+v", updated)
	}
}

func TestRotateAntiThrashAndTransientErrorGuard(t *testing.T) {
	env := newTestEnv(t, false)
	app, _, _ := env.app("")

	tok1 := makeCLIToken(t, "fresh1@example.com", "sub-f1", "ref-f1")
	tok2 := makeCLIToken(t, "fresh2@example.com", "sub-f2", "ref-f2")
	r1, _ := app.Store.Upsert(tok1, "fresh1", true)
	r2, _ := app.Store.Upsert(tok2, "fresh2", false)
	_ = os.MkdirAll(filepath.Dir(env.tokenPath), 0o700)
	_ = os.WriteFile(env.tokenPath, tok1, 0o600)

	// 1. Active account is already unactivated (forbidden) -> do NOT thrash to fresh2 on next watch poll!
	prov := &mapFullUsageProvider{
		byID: map[string]usage.Full{
			r1.Account.ID: {Err: usage.ErrForbidden},
			r2.Account.ID: {Err: usage.ErrForbidden},
		},
	}
	app, out, errOut := env.app("")
	app.UsageFull = prov
	if code := app.Run([]string{"ops", "rotate"}); code != 0 {
		t.Fatalf("rotate on unactivated active failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "not activated in Antigravity") {
		t.Fatalf("expected awaiting activation message, got: %s", out.String())
	}
	reg, _ := app.Store.Load()
	if reg.Active != r1.Account.ID {
		t.Fatalf("expected active to remain %s, got %s", r1.Account.ID, reg.Active)
	}

	// 2. With --force, rotate still refuses to move into an unactivated (forbidden) account.
	app, out, errOut = env.app("")
	app.UsageFull = prov
	if code := app.Run([]string{"ops", "rotate", "--force"}); code == 0 {
		t.Fatalf("expected rotate --force to refuse unactivated account, got: %s", out.String())
	}

	// 3. Transient network error on active account -> skip rotation instead of killing active session.
	prov.byID[r1.Account.ID] = usage.Full{Err: usage.ErrNetwork}
	prov.byID[r2.Account.ID] = usage.Full{Groups: makePriorityGroups(100, 100, 100)}
	app, out, errOut = env.app("")
	app.UsageFull = prov
	if code := app.Run([]string{"ops", "rotate"}); code != 0 {
		t.Fatalf("rotate on transient network error failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "failed transiently (network)") {
		t.Fatalf("expected transient error skip message, got: %s", out.String())
	}

	// 4. Hard credential failure (refresh_failed) on active account -> DOES rotate to healthy r2.
	prov.byID[r1.Account.ID] = usage.Full{Err: usage.ErrRefresh}
	app, out, errOut = env.app("")
	app.UsageFull = prov
	if code := app.Run([]string{"ops", "rotate"}); code != 0 {
		t.Fatalf("rotate on refresh_failed active failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "Rotated to fresh2") {
		t.Fatalf("expected rotation to healthy fresh2 on refresh_failed, got: %s", out.String())
	}
}

func TestRetiredCommandsFailBeforeDoingWork(t *testing.T) {
	for _, command := range []string{"ls", "use", "rm", "paths", "warmup", "dash", "login --no-browser", "switch work", "list", "codex list", "codex login", "codex add", "codex status", "account status --provider codex --fix", "account add --provider codex --target desktop", "account add --target unknown", "codex warmup --all", "codex usage", "codex rotate", "codex switch work", "prepare-session", "rotate", "health events", "daemon restart", "ops service status --role rotate", "current", "alias list", "config live", "report-issue", "codex ls", "codex use", "codex credit", "codex billing", "gateway setup", "gateway restart", "update --background-apply"} {
		var out bytes.Buffer
		app := App{Out: &out, Err: &out}
		if code := app.Run(append(strings.Fields(command), "--json")); code != 2 {
			t.Fatalf("%s exit %d", command, code)
		}
		if got := decodeTestEnvelope(t, &out); got.Error == nil || got.Error.Code != "usage" {
			t.Errorf("%s: %+v", command, got)
		}
	}
}

func TestStatusReadsLiveIdentityBeforeRegistration(t *testing.T) {
	env := newTestEnv(t, true)
	app, out, stderr := env.app("")
	if code := app.Run([]string{"account", "status", "--json"}); code != 0 {
		t.Fatalf("status exit %d: %s", code, stderr)
	}
	var data struct{ Current *accountRow }
	if err := json.Unmarshal(decodeTestEnvelope(t, out).Data, &data); err != nil || data.Current == nil || data.Current.Email != "user@example.com" || data.Current.Stored {
		t.Fatalf("unexpected identity: %+v, err=%v", data.Current, err)
	}
}
