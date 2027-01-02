// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

func TestResolveCodexExecModel(t *testing.T) {
	if got := resolveCodexExecModel("", false); got != "gpt-6.3-astra" {
		t.Fatalf("read-only OAuth default = %q, want gpt-6.3-astra", got)
	}
	if got := resolveCodexExecModel("gpt-6.3-astra", true); got != "gpt-6.3-astra" {
		t.Fatalf("API-key Astra pin = %q", got)
	}
	if got := resolveCodexExecModel("", true); got != "gpt-6.3-astra" {
		t.Fatalf("API-key default = %q, want gpt-6.3-astra", got)
	}
	if got := resolveCodexExecModel("gpt-fixture", true); got != "gpt-6.3-astra" {
		t.Fatalf("explicit API-key model = %q, want gpt-6.3-astra", got)
	}
}

func newCodexExecRepo(t *testing.T) (string, func(...string)) {
	t.Helper()
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := gitCommand(repo, append([]string{"-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-q")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	return repo, runGit
}

func writeFakeCodexExec(t *testing.T, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake Codex executable uses sh")
	}
	path := filepath.Join(t.TempDir(), "fake-codex")
	preamble := `#!/bin/sh
set -eu
for arg in "$@"; do
  if [ "${prev:-}" = "-C" ]; then cd "$arg"; break; fi
  prev="$arg"
done
`
	if err := os.WriteFile(path, []byte(preamble+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCodexExecPreservesSiblingEdits(t *testing.T) {
	fakeCodex := writeFakeCodexExec(t, `while [ "$#" -gt 0 ]; do
  case "$1" in
    -s) sandbox="$2"; shift 2 ;;
    *) shift ;;
  esac
done
printf '%s\n' "$sandbox"
if [ "$sandbox" = workspace-write ]; then
  printf 'worker\n' > allowed.txt
  printf 'forbidden\n' > forbidden.txt
fi
cd "$SIBLING_REPO"
printf 'staged\n' > tracked.txt
git add tracked.txt
printf 'sibling\n' > tracked.txt
printf 'new\n' > new.txt
`)
	for _, sandbox := range []string{"read-only", "workspace-write"} {
		t.Run(sandbox, func(t *testing.T) {
			repo, git := newCodexExecRepo(t)
			t.Setenv("SIBLING_REPO", repo)
			if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("original\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git("add", ".")
			git("commit", "-qm", "init")
			if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("dirty\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			args := []string{"codex", "exec", "-C", repo, "--codex-bin", fakeCodex}
			want := map[string]string{"tracked.txt": "sibling\n", "new.txt": "new\n"}
			if sandbox == "workspace-write" {
				args = append(args, "--allow", "allowed.txt")
				want["allowed.txt"] = "worker\n"
			}
			app, out, stderr := newTestEnv(t, false).app("")
			if code := app.Run(append(args, "Check workspace")); code != 0 || strings.TrimSpace(out.String()) != sandbox {
				t.Errorf("exit = %d, sandbox = %q, stderr = %q", code, out, stderr)
			}
			if sandbox == "workspace-write" && !strings.Contains(stderr.String(), "quotaswitch: reverted out-of-scope file(s): forbidden.txt") {
				t.Errorf("missing scope report: %q", stderr)
			}
			for name, content := range want {
				if got, err := os.ReadFile(filepath.Join(repo, name)); err != nil || string(got) != content {
					t.Errorf("%s = %q, error = %v, want %q", name, got, err, content)
				}
			}
			if got := codexExecGitOutput(t, repo, "show", ":tracked.txt"); got != "staged" {
				t.Errorf("staged content = %q", got)
			}
			if _, err := os.Stat(filepath.Join(repo, "forbidden.txt")); !os.IsNotExist(err) {
				t.Errorf("forbidden file survived: %v", err)
			}
		})
	}
}

func TestCodexExecRejectsConflictingAllowedChange(t *testing.T) {
	repo, git := newCodexExecRepo(t)
	git("commit", "--allow-empty", "-qm", "init")
	file := filepath.Join(repo, "allowed.txt")
	if err := os.WriteFile(file, []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SIBLING_REPO", repo)
	fakeCodex := writeFakeCodexExec(t, `grep -qx local allowed.txt
printf 'worker\n' > allowed.txt
git add allowed.txt
printf 'sibling\n' > "$SIBLING_REPO/allowed.txt"
`)
	app, _, stderr := newTestEnv(t, false).app("")
	code := app.Run([]string{"codex", "exec", "-C", repo, "--codex-bin", fakeCodex, "--allow", "allowed.txt", "Edit file"})
	if code != 1 || !strings.Contains(stderr.String(), "git apply") {
		t.Fatalf("exit = %d, stderr = %q", code, stderr)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "sibling\n" {
		t.Fatalf("conflicting file = %q, error = %v", got, err)
	}
}

func TestCodexExecEnforcesScopeAndRevertsStagedOrDeletedFiles(t *testing.T) {
	fakeCodex := writeFakeCodexExec(t, `out=""
model=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -m) model="$2"; shift 2 ;;
    *) shift ;;
  esac
done
cd "$(git rev-parse --show-toplevel)"
printf 'package pkg\nvar x = 2\n' > pkg/allowed.go
printf 'package main\nvar slop = true\n' > forbidden.go
git add forbidden.go
printf 'extra\n' > staged_new.go
git add staged_new.go
mkdir -p .wrangler/cache demo.egg-info
printf '{}' > .wrangler/cache/wrangler-account.json
printf 'Metadata-Version: 2.1\n' > demo.egg-info/PKG-INFO
rm -f untracked.sh
chmod 644 dirty.sh
printf '{"status":"completed","summary":"ran %s","commands_run":["sh"],"data":"ok"}\n' "$model" > "$out"
`)
	repo, runGit := newCodexExecRepo(t)
	runGit("config", "core.filemode", "true")
	sub := filepath.Join(repo, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	allowedFile := filepath.Join(sub, "allowed.go")
	forbiddenFile := filepath.Join(repo, "forbidden.go")
	preDirty := filepath.Join(repo, "dirty.sh")
	preUntracked := filepath.Join(repo, "untracked.sh")

	for p, body := range map[string]string{
		allowedFile:   "package pkg\nvar x = 1\n",
		forbiddenFile: "package main\nvar keep = true\n",
		preDirty:      "#!/bin/sh\necho original\n",
	} {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-qm", "init")

	if err := os.WriteFile(preDirty, []byte("#!/bin/sh\necho local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(preUntracked, []byte("#!/bin/sh\necho keep-me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{preDirty, preUntracked} {
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	env := newTestEnv(t, false)
	app, outBuf, errBuf := env.app("")
	code := app.Run([]string{
		"codex", "exec",
		"-C", sub,
		"--allow", "allowed.go",
		"--json",
		"--codex-bin", fakeCodex,
		"Update x to 2",
	})
	if code != 0 {
		t.Fatalf("codex exec failed (code=%d): stderr=%s stdout=%s", code, errBuf.String(), outBuf.String())
	}
	if !strings.Contains(outBuf.String(), "ran gpt-6.3-astra") {
		t.Fatalf("expected gpt-6.3-astra model with --allow, got %q", outBuf.String())
	}
	if got, _ := os.ReadFile(allowedFile); string(got) != "package pkg\nvar x = 2\n" {
		t.Fatalf("allowed file not preserved: %q", string(got))
	}
	if got, _ := os.ReadFile(forbiddenFile); string(got) != "package main\nvar keep = true\n" {
		t.Fatalf("staged forbidden file was not reverted: %q", string(got))
	}
	if _, err := os.Stat(filepath.Join(repo, "staged_new.go")); !os.IsNotExist(err) {
		t.Fatalf("staged new out-of-scope file survived: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".wrangler")); !os.IsNotExist(err) {
		t.Fatalf("ephemeral .wrangler cache dir survived: err=%v", err)
	}
	if strings.Contains(errBuf.String(), ".wrangler") || strings.Contains(errBuf.String(), "egg-info") {
		t.Fatalf("ephemeral cache cleanup should not report scope_revert: %q", errBuf.String())
	}
	for path, want := range map[string]string{
		preDirty:     "#!/bin/sh\necho local\n",
		preUntracked: "#!/bin/sh\necho keep-me\n",
	} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Errorf("%s restored as %q (error %v), want %q", filepath.Base(path), got, err, want)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if mode := info.Mode().Perm(); mode != 0o755 {
				t.Errorf("%s mode = %04o, want 0755", filepath.Base(path), mode)
			}
		}
	}
}

func TestCodexExecForwardsRawPromptAndConfig(t *testing.T) {
	fakeCodex := writeFakeCodexExec(t, `printf '%s\000' "$@" > "$CODEX_EXEC_TEST_ARGS"
printf 'allowed\n' > allowed.txt
printf 'forbidden\n' > forbidden.txt
`)
	prompt := " \tReturn this exact instruction.\nKeep both newlines.\n\n "
	configs := []string{
		`mcp_servers.worker.args=["a,b", "c"]`,
		`mcp_servers.worker.env={ONE="d,e", TWO="f"}`,
		`mcp_servers.worker.command = "run,g"  `,
		`mcp_servers.worker.cwd="folder,h"`,
	}
	for _, tc := range []struct {
		name      string
		stdin     string
		args      []string
		apiKey    string
		wantModel string
	}{
		{name: "argument", args: []string{prompt}, wantModel: "gpt-6.3-astra"},
		{name: "stdin", stdin: prompt, apiKey: "test-api-key", wantModel: "gpt-6.3-astra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, runGit := newCodexExecRepo(t)
			runGit("commit", "--allow-empty", "-qm", "init")
			argsPath := filepath.Join(t.TempDir(), "args")
			t.Setenv("CODEX_EXEC_TEST_ARGS", argsPath)

			env := newTestEnv(t, false)
			app, _, stderr := env.app(tc.stdin)
			if tc.apiKey != "" {
				store := codex.NewStore(filepath.Join(env.dir, "store"), filepath.Join(env.dir, "codex-home"))
				if err := store.WriteLiveAuth(codex.StoredAccount{
					AuthMode: codex.AuthModeAPIKey,
					AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &tc.apiKey},
				}, testNow); err != nil {
					t.Fatal(err)
				}
				app.CodexStore = store
			}
			args := []string{
				"codex", "exec", "-C", repo, "--codex-bin", fakeCodex,
				"--allow", "allowed.txt", "--raw-prompt",
				"-c", configs[0], "--config", configs[1], "-c", configs[2], "--config=" + configs[3],
			}
			if code := app.Run(append(args, tc.args...)); code != 0 {
				t.Fatalf("codex exec exit = %d, stderr = %s", code, stderr.String())
			}
			raw, err := os.ReadFile(argsPath)
			if err != nil {
				t.Fatal(err)
			}
			forwarded := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
			if got := forwarded[len(forwarded)-1]; got != prompt {
				t.Errorf("forwarded prompt = %q, want %q", got, prompt)
			}
			var gotConfigs []string
			var gotModel string
			for i, arg := range forwarded[:len(forwarded)-1] {
				if (arg == "-c" || arg == "--config") && strings.HasPrefix(forwarded[i+1], "mcp_servers.worker.") {
					gotConfigs = append(gotConfigs, forwarded[i+1])
				}
				if arg == "-m" || arg == "--model" {
					gotModel = forwarded[i+1]
				}
			}
			if !slices.Equal(gotConfigs, configs) {
				t.Errorf("forwarded config = %q, want %q", gotConfigs, configs)
			}
			if gotModel != tc.wantModel {
				t.Errorf("forwarded model = %q, want %q", gotModel, tc.wantModel)
			}
			if got, err := os.ReadFile(filepath.Join(repo, "allowed.txt")); err != nil || string(got) != "allowed\n" {
				t.Errorf("allowed file = %q, error = %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(repo, "forbidden.txt")); !os.IsNotExist(err) {
				t.Errorf("forbidden file survived raw prompt scope enforcement: %v", err)
			}
		})
	}
}

func TestCodexExecRotatesAfterQuotaErrorOnHealthyActiveSeat(t *testing.T) {
	fakeCodex := writeFakeCodexExec(t, `cat >> "$CODEX_EXEC_TEST_ATTEMPTS.context"
if grep -Fq 'exec-active-access' "$CODEX_HOME/auth.json"; then
  printf 'active\n' >> "$CODEX_EXEC_TEST_ATTEMPTS"
  printf 'usage_limit_exceeded\n' >&2
  exit 1
fi
grep -Fq 'exec-next-access' "$CODEX_HOME/auth.json"
printf 'next\n' >> "$CODEX_EXEC_TEST_ATTEMPTS"
printf 'retried on next seat\n'
`)
	env := newTestEnv(t, false)
	store := codex.NewStore(filepath.Join(env.dir, "store"), filepath.Join(env.dir, "codex-home"))
	attemptsPath := filepath.Join(env.dir, "attempts")
	t.Setenv("CODEX_HOME", store.CodexHome)
	t.Setenv("CODEX_EXEC_TEST_ATTEMPTS", attemptsPath)
	var nextID string
	for _, alias := range []string{"active", "next"} {
		workspace := "exec-" + alias
		acct, _, err := store.UpsertTokens(codex.TokenData{
			IDToken:      makeCodexIDToken(t, alias+"@example.com", alias, workspace, "team"),
			AccessToken:  workspace + "-access",
			RefreshToken: workspace + "-refresh",
			AccountID:    &workspace,
		}, alias, alias == "active", testNow)
		if err != nil {
			t.Fatal(err)
		}
		if alias == "next" {
			nextID = acct.ID
		}
	}
	usageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"plan_type":"team","rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000}}}`)
	}))
	defer usageServer.Close()

	app, out, stderr := env.app("")
	app.CodexStore = store
	app.CodexUsage = codex.NewUsageClient()
	app.CodexUsage.UsageURL = usageServer.URL
	app.CodexUsage.Now = func() time.Time { return testNow }
	app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
	args := []string{"codex", "exec", "-C", env.dir, "--codex-bin", fakeCodex, "Retry on a usable seat"}
	if err := codex.EnableCodexPool(store.CodexHome, gateway.DefaultGatewayURL); err != nil {
		t.Fatal(err)
	}
	if code := app.Run(args); code != 1 || !strings.Contains(stderr.String(), "usage_limit_exceeded") {
		t.Fatalf("pooled quota error: exit=%d stderr=%s", code, stderr)
	}
	if got, err := os.ReadFile(attemptsPath); err != nil || string(got) != "active\n" {
		t.Fatalf("pooled attempts = %q, error = %v", got, err)
	}
	if err := codex.DisableCodexPool(store.CodexHome); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(attemptsPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(attemptsPath + ".context"); err != nil {
		t.Fatal(err)
	}
	app.Now = func() time.Time {
		if _, err := os.Stat(attemptsPath); err == nil {
			return testNow.Add(480 * time.Second)
		}
		return testNow
	}
	stderr.Reset()
	if code := app.Run(args); code != 0 {
		t.Fatalf("codex exec exit = %d, stdout = %q, stderr = %q", code, out.String(), stderr.String())
	}
	if got, err := os.ReadFile(attemptsPath); err != nil || string(got) != "active\nnext\n" {
		t.Errorf("Codex attempts = %q, error = %v, want one attempt per seat", got, err)
	}
	contexts, err := os.ReadFile(attemptsPath + ".context")
	if err != nil {
		t.Fatal(err)
	}
	deadline := testNow.Add(600 * time.Second).Format(time.RFC3339)
	lines := strings.Split(strings.TrimSpace(string(contexts)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], deadline) || !strings.Contains(lines[1], deadline) ||
		!strings.Contains(lines[0], "600s remaining") || !strings.Contains(lines[1], "120s remaining") || strings.Contains(lines[1], "600s") {
		t.Errorf("expected 600s then 120s until %s, got %q", deadline, contexts)
	}
	if out.String() != "retried on next seat\n" || stderr.Len() != 0 {
		t.Errorf("stdout = %q, stderr = %q", out.String(), stderr.String())
	}
	data, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if data.ActiveAccountID == nil || *data.ActiveAccountID != nextID {
		t.Error("retry seat was not saved as the active account")
	}
}

func TestCodexExecDeadlineStartsBeforeReadingStdin(t *testing.T) {
	fakeCodex := writeFakeCodexExec(t, `cat
for arg in "$@"; do last="$arg"; done
printf '%s' "$last"
`)
	const goal = "Keep the literal 600s deadline and resume state."
	for _, tc := range []struct {
		timeout string
		code    int
	}{
		{"15s", 0},
		{"3s", 124},
	} {
		t.Run(tc.timeout, func(t *testing.T) {
			env := newTestEnv(t, false)
			app, out, stderr := env.app("")
			input := strings.NewReader(goal)
			app.In = input
			app.Now = func() time.Time {
				if input.Len() == 0 {
					return testNow.Add(3 * time.Second)
				}
				return testNow
			}
			code := app.Run([]string{"codex", "exec", "-C", env.dir, "--raw-prompt", "--timeout", tc.timeout, "--codex-bin", fakeCodex})
			if code != tc.code {
				t.Fatalf("exit=%d want %d, stderr=%s", code, tc.code, stderr)
			}
			if code == 124 {
				if out.Len() != 0 || !strings.Contains(stderr.String(), "timed out after 3s") {
					t.Errorf("expired launch stdout=%q stderr=%q", out, stderr)
				}
				return
			}
			deadline := testNow.Add(15 * time.Second).Format(time.RFC3339)
			if !strings.Contains(out.String(), deadline) || !strings.Contains(out.String(), "12s remaining") || !strings.HasSuffix(out.String(), goal+"\n") {
				t.Errorf("expected 12s until %s and literal stdin, got %q", deadline, out)
			}
		})
	}
}

func TestCodexExecEnforcesRecursiveAllowGlobs(t *testing.T) {
	fakeCodex := writeFakeCodexExec(t, `cd "$(git rev-parse --show-toplevel)"
mkdir -p pkg/deeper/dir other
for path in a.go pkg/a.go pkg/deeper/dir/a.go pkg/a.txt pkg/deeper/dir/a.txt other/a.go other/a.txt; do
  printf 'edited\n' > "$path"
done
`)
	for _, tc := range []struct {
		name    string
		workDir string
		pattern string
		want    []string
	}{
		{name: "globstar", workDir: ".", pattern: "pkg/**/*.txt", want: []string{"pkg/a.txt", "pkg/deeper/dir/a.txt"}},
		{name: "root_basename", workDir: ".", pattern: "*.go", want: []string{"a.go", "pkg/a.go", "pkg/deeper/dir/a.go", "other/a.go"}},
		{name: "scoped_basename", workDir: "pkg", pattern: "*.go", want: []string{"pkg/a.go", "pkg/deeper/dir/a.go"}},
		{name: "exact_basename", workDir: "pkg", pattern: "a.go", want: []string{"pkg/a.go"}},
		{name: "directory_prefix", workDir: "pkg", pattern: "deeper/", want: []string{"pkg/deeper/dir/a.go", "pkg/deeper/dir/a.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, runGit := newCodexExecRepo(t)
			runGit("commit", "--allow-empty", "-qm", "init")
			workDir := filepath.Join(repo, tc.workDir)
			if err := os.MkdirAll(workDir, 0o755); err != nil {
				t.Fatal(err)
			}
			env := newTestEnv(t, false)
			app, _, stderr := env.app("")
			if code := app.Run([]string{
				"codex", "exec", "-C", workDir, "--codex-bin", fakeCodex,
				"--allow", tc.pattern, "Edit the allowed files",
			}); code != 0 {
				t.Fatalf("codex exec exit = %d, stderr = %s", code, stderr.String())
			}
			for _, file := range []string{
				"a.go", "pkg/a.go", "pkg/deeper/dir/a.go", "pkg/a.txt", "pkg/deeper/dir/a.txt", "other/a.go", "other/a.txt",
			} {
				got, err := os.ReadFile(filepath.Join(repo, file))
				if slices.Contains(tc.want, file) {
					if err != nil || string(got) != "edited\n" {
						t.Errorf("allowed file %s = %q, error = %v", file, got, err)
					}
				} else if !os.IsNotExist(err) {
					t.Errorf("out-of-scope file %s survived, error = %v", file, err)
				}
			}
		})
	}
}

func codexExecGitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitCommand(dir, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestCodexExecRepoIgnoresWorktreeEnvOverrides(t *testing.T) {
	parentRepo := t.TempDir()
	codexExecGitOutput(t, parentRepo, "init", "-q")
	codexExecGitOutput(t, parentRepo, "config", "user.email", "parent@example.com")
	codexExecGitOutput(t, parentRepo, "config", "user.name", "Parent User")
	if err := os.WriteFile(filepath.Join(parentRepo, "README.md"), []byte("parent\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	codexExecGitOutput(t, parentRepo, "add", "README.md")
	codexExecGitOutput(t, parentRepo, "-c", "commit.gpgsign=false", "commit", "-m", "chore: initial parent commit")
	parentHead := codexExecGitOutput(t, parentRepo, "rev-parse", "HEAD")

	worktreeDir := filepath.Join(t.TempDir(), "wt")
	codexExecGitOutput(t, parentRepo, "worktree", "add", "-q", "-b", "wt-branch", worktreeDir)
	worktreeGitDir := codexExecGitOutput(t, worktreeDir, "rev-parse", "--absolute-git-dir")
	parentCommonDir := codexExecGitOutput(t, parentRepo, "rev-parse", "--absolute-git-dir")

	t.Setenv("GIT_DIR", worktreeGitDir)
	t.Setenv("GIT_WORK_TREE", worktreeDir)
	t.Setenv("GIT_IMPLICIT_WORK_TREE", "1")
	t.Setenv("GIT_INDEX_FILE", filepath.Join(worktreeGitDir, "index"))
	t.Setenv("GIT_COMMON_DIR", parentCommonDir)
	t.Setenv("GIT_OBJECT_DIRECTORY", filepath.Join(parentCommonDir, "objects"))
	t.Setenv("GIT_ALTERNATE_OBJECT_DIRECTORIES", filepath.Join(parentCommonDir, "objects"))
	t.Setenv("GIT_CONFIG_PARAMETERS", "'user.name=Leaked Config'")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.bare")
	t.Setenv("GIT_CONFIG_VALUE_0", "true")
	t.Setenv("GIT_PREFIX", "")

	TestCodexExecEnforcesScopeAndRevertsStagedOrDeletedFiles(t)

	if got := codexExecGitOutput(t, parentRepo, "rev-parse", "HEAD"); got != parentHead {
		t.Fatalf("parent HEAD changed from %s to %s", parentHead, got)
	}
	if got := codexExecGitOutput(t, worktreeDir, "rev-parse", "HEAD"); got != parentHead {
		t.Fatalf("worktree HEAD changed from %s to %s", parentHead, got)
	}
	if got := codexExecGitOutput(t, parentRepo, "config", "--get", "user.name"); got != "Parent User" {
		t.Fatalf("parent user.name mutated to %q", got)
	}
	if got := codexExecGitOutput(t, parentRepo, "config", "--get", "core.bare"); got != "false" {
		t.Fatalf("parent core.bare mutated to %q", got)
	}
	if got := codexExecGitOutput(t, worktreeDir, "status", "--porcelain"); got != "" {
		t.Fatalf("worktree status dirtied: %q", got)
	}
}

func TestBuildCodexExecArgsDefaultsToStandardAndDisablesOverhead(t *testing.T) {
	args := buildCodexExecArgs("/tmp/repo", true, "read-only", "gpt-6.3-astra", false, "/tmp/out.txt", "", []string{`model_reasoning_effort="low"`}, "check")
	for _, want := range []string{
		`service_tier="default"`,
		`model_reasoning_effort="high"`,
		"features.memories=false",
		"notify=[]",
		`model_reasoning_effort="low"`,
	} {
		if !slices.Contains(args, want) {
			t.Errorf("buildCodexExecArgs missing %q in %v", want, args)
		}
	}
	override := buildCodexExecArgs("/tmp/repo", true, "read-only", "gpt-6.3-astra", true, "/tmp/out.txt", "", []string{`service_tier="priority"`}, "check")
	if slices.Index(override, `service_tier="priority"`) <= slices.Index(override, `service_tier="default"`) {
		t.Errorf("explicit speed must follow the default: %v", override)
	}
	if slices.Index(args, `model_reasoning_effort="high"`) < slices.Index(args, `model_reasoning_effort="low"`) {
		t.Errorf("policy must follow caller overrides: %v", args)
	}
}

func writeTimeoutFake(t *testing.T, script string) string {
	t.Helper()
	path := writeFakeCodexExec(t, `if [ "$1" = "--warmup" ]; then exit 0; fi
`+script)
	// First launch of a new script on macOS can exceed the entire 500ms deadline.
	if err := exec.Command(path, "--warmup").Run(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCodexExecTimeoutPreservesStderrTail(t *testing.T) {
	fakeCodex := writeTimeoutFake(t, `printf 'step 1 edited foo.go\nstep 2 running tests\n' >&2
sleep 5
`)
	env := newTestEnv(t, false)
	app, _, stderr := env.app("")
	code := app.Run([]string{"codex", "exec", "-C", env.dir, "--timeout", "500ms", "--codex-bin", fakeCodex, "slow task"})
	if code != 124 {
		t.Fatalf("codex exec exit = %d, want 124 (stderr=%q)", code, stderr.String())
	}
	errOut := stderr.String()
	if !strings.Contains(errOut, "step 2 running tests") {
		t.Errorf("timeout stderr missing captured progress tail: %q", errOut)
	}
	if !strings.Contains(errOut, "timed out after 500ms") {
		t.Errorf("timeout stderr missing timeout banner: %q", errOut)
	}
}

func TestCodexExecSkipsDuplicateRotationWhenSeatAlreadyChanged(t *testing.T) {
	env := newTestEnv(t, false)
	store := codex.NewStore(filepath.Join(env.dir, "store"), filepath.Join(env.dir, "codex-home"))
	var seat1ID string
	for _, alias := range []string{"seat1", "seat2"} {
		workspace := "exec-" + alias
		acct, _, err := store.UpsertTokens(codex.TokenData{
			IDToken:      makeCodexIDToken(t, alias+"@example.com", alias, workspace, "team"),
			AccessToken:  workspace + "-access",
			RefreshToken: workspace + "-refresh",
			AccountID:    &workspace,
		}, alias, alias == "seat2", testNow)
		if err != nil {
			t.Fatal(err)
		}
		if alias == "seat1" {
			seat1ID = acct.ID
		}
	}
	app, _, _ := env.app("")
	app.CodexStore = store
	// Active account is already seat2 while caller reports seat1 failed: must succeed without invoking usage API.
	if !app.rotateCodexAfterQuotaError(seat1ID) {
		t.Fatalf("expected rotateCodexAfterQuotaError to reuse already-rotated seat2")
	}
}

func TestCodexExecRedeemsResetCreditInPlaceOnQuotaError(t *testing.T) {
	fakeCodex := writeFakeCodexExec(t, `count_file="$CODEX_EXEC_TEST_ATTEMPTS"
n=0
if [ -f "$count_file" ]; then n=$(cat "$count_file"); fi
n=$((n + 1))
printf '%d' "$n" > "$count_file"
if [ "$n" -eq 1 ]; then
  printf 'usage_limit_exceeded\n' >&2
  exit 1
fi
printf 'succeeded after reset\n'
`)
	env := newTestEnv(t, false)
	store := codex.NewStore(filepath.Join(env.dir, "store"), filepath.Join(env.dir, "codex-home"))
	attemptsPath := filepath.Join(env.dir, "attempts")
	t.Setenv("CODEX_HOME", store.CodexHome)
	t.Setenv("CODEX_EXEC_TEST_ATTEMPTS", attemptsPath)

	ws := "ws-exec-reset"
	acct, _, err := store.UpsertTokens(codex.TokenData{
		IDToken:      makeCodexIDToken(t, "exec-reset@example.com", "sub-er", ws, "team"),
		AccessToken:  "tok-exec-reset",
		RefreshToken: "ref-exec-reset",
		AccountID:    &ws,
	}, "ExecResetSeat", true, testNow)
	if err != nil {
		t.Fatal(err)
	}

	redeemed := false
	usageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if redeemed {
			_, _ = io.WriteString(w, `{"plan_type":"team","rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000},"secondary_window":{"used_percent":0,"limit_window_seconds":604800}}}`)
			return
		}
		_, _ = io.WriteString(w, `{"plan_type":"team","rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":18000},"secondary_window":{"used_percent":100,"limit_window_seconds":604800}}}`)
	}))
	defer usageServer.Close()

	resetMux := http.NewServeMux()
	resetMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/consume" {
			redeemed = true
			_, _ = io.WriteString(w, `{"code":"reset","credit":{"id":"credit-exec"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"available_count":1,"credits":[{"id":"credit-exec","status":"available","is_supported_by_plan":true,"expires_at":"2026-11-30T20:06:00Z"}]}`)
	})
	resetServer := httptest.NewServer(resetMux)
	defer resetServer.Close()

	app, out, stderr := env.app("")
	app.CodexStore = store
	app.CodexUsage = codex.NewUsageClient()
	app.CodexUsage.UsageURL = usageServer.URL
	app.CodexUsage.ResetCreditsURL = resetServer.URL
	app.CodexUsage.Now = func() time.Time { return testNow }
	app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
	if code := app.Run([]string{"codex", "exec", "-C", env.dir, "--codex-bin", fakeCodex, "Run task"}); code != 0 {
		t.Fatalf("codex exec exit = %d, stdout = %q, stderr = %q", code, out.String(), stderr.String())
	}
	if !redeemed {
		t.Fatal("expected reset credit to be redeemed on quota error")
	}
	if strings.TrimSpace(out.String()) != "succeeded after reset" {
		t.Fatalf("stdout = %q, want succeeded after reset", out.String())
	}
	data, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if data.ActiveAccountID == nil || *data.ActiveAccountID != acct.ID {
		t.Fatalf("expected active seat to stay on %s after in-place reset", acct.ID)
	}
}

func TestCodexExecTimeoutPreservesMessageAndAppliedFiles(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{
		{"flush", "flushed on interrupt"},
		{"stream", "latest partial"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			repo, git := newCodexExecRepo(t)
			git("commit", "--allow-empty", "-qm", "initial")
			t.Setenv("FAKE_MODE", tc.mode)
			fake := writeTimeoutFake(t, `while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    --json) stream=yes; shift ;;
    *) shift ;;
  esac
done
test "$stream" = yes
trap 'if [ "$FAKE_MODE" = flush ]; then echo "flushed on interrupt" > "$out"; fi; exit 0' INT
echo partial > "file one.txt"
echo done > second.txt
echo discard > ignored.go
echo '{"type":"item.completed","item":{"type":"agent_message","text":"earlier"}}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"latest partial"}}'
echo '{"type":"item.completed","item":{"type":"command_execution","text":"private"}}'
printf '{"type":'
while :; do sleep 0.05; done
`)
			app, stdout, stderr := newTestEnv(t, false).app("")
			rc := app.Run([]string{"codex", "exec", "-C", repo, "--timeout", "500ms", "--codex-bin", fake, "--allow", "*.txt", "edit"})
			if rc != 124 || stdout.String() != tc.want+"\n" || !strings.Contains(stderr.String(), `applied files: ["file one.txt" "second.txt"]`) {
				t.Fatalf("rc=%d stdout=%q stderr=%q", rc, stdout, stderr)
			}
			for path, want := range map[string]string{"file one.txt": "partial\n", "second.txt": "done\n"} {
				if got, err := os.ReadFile(filepath.Join(repo, path)); err != nil || string(got) != want {
					t.Errorf("read %s: %q %v", path, got, err)
				}
			}
			if _, err := os.Stat(filepath.Join(repo, "ignored.go")); !os.IsNotExist(err) {
				t.Errorf("unexpected out-of-scope file: %v", err)
			}
		})
	}
}
