// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	defaultUpdateURL         = "https://api.github.com/repos/lifan-builds/quotaswitch/releases/latest"
	defaultUpdateReleaseURL  = "https://github.com/lifan-builds/quotaswitch/releases/download"
	updateCheckInterval      = 24 * time.Hour
	updateCheckTimeout       = 2 * time.Second
	updateDownloadTimeout    = 60 * time.Second
	autoUpdateLockStaleAfter = 15 * time.Minute
	autoUpdateRetryCooldown  = 6 * time.Hour
	noUpdateCheckEnv         = "QUOTASWITCH_NO_UPDATE_CHECK"
	legacyNoUpdateCheckEnv   = "AGY_AUTH_NO_UPDATE_CHECK"
	noUpdateNotifierEnv      = "NO_UPDATE_NOTIFIER"
	ciEnv                    = "CI"
	noAutoUpdateEnv          = "QUOTASWITCH_NO_AUTO_UPDATE"
	disableAutoUpdaterEnv    = "DISABLE_AUTOUPDATER"
	updateInstructions       = "go install github.com/lifan-builds/quotaswitch/cmd/quotaswitch@latest"
	homebrewUpdateCmd        = "brew upgrade quotaswitch"
	gitUpdateCmd             = "git pull && make install"
	npmUpdateCmd             = "npm install -g quotaswitch@latest"
	updateCacheFilename      = "update-check.json"
	autoUpdateLockFilename   = "auto-update.lock"
	updateResponseLimit      = 1 << 20
	updateBinaryLimit        = 64 << 20
)

type updateStatus struct {
	Current   string     `json:"current"`
	Latest    string     `json:"latest,omitempty"`
	Available bool       `json:"update_available"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
}

type updateCheckResult struct {
	Current           string     `json:"current"`
	Latest            string     `json:"latest,omitempty"`
	Available         bool       `json:"update_available"`
	CheckedAt         *time.Time `json:"checked_at,omitempty"`
	InstallMethod     string     `json:"install_method"`
	AutoUpdateEnabled bool       `json:"auto_update_enabled"`
	AutoUpdatedTo     string     `json:"auto_updated_to,omitempty"`
	AutoUpdateError   string     `json:"auto_update_error,omitempty"`
}

type updateCache struct {
	CheckedAt                  time.Time `json:"checked_at"`
	Latest                     string    `json:"latest,omitempty"`
	Skipped                    string    `json:"skipped,omitempty"`
	AutoUpdateAttemptedVersion string    `json:"auto_update_attempted_version,omitempty"`
	AutoUpdateAttemptedAt      time.Time `json:"auto_update_attempted_at,omitempty"`
	AutoUpdatedTo              string    `json:"auto_updated_to,omitempty"`
	AutoUpdatedReported        string    `json:"auto_updated_reported,omitempty"`
	AutoUpdateError            string    `json:"auto_update_error,omitempty"`
}

func envSetNotFalse(name string) bool {
	value := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	return value != "" && value != "0" && value != "false"
}

func envTruthy(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func isUpdateCheckDisabled() bool {
	return envSetNotFalse(noUpdateCheckEnv) ||
		envSetNotFalse(legacyNoUpdateCheckEnv) ||
		envSetNotFalse(noUpdateNotifierEnv) ||
		envSetNotFalse(ciEnv)
}

func isAutoUpdateDisabled() bool {
	return isUpdateCheckDisabled() ||
		envTruthy(noAutoUpdateEnv) ||
		envTruthy(disableAutoUpdaterEnv)
}

func (a *App) checkForUpdate(force bool) (updateStatus, error) {
	status := updateStatus{Current: Version}
	if a.UpdateURL == "" {
		return status, errors.New("update checks are not configured")
	}
	now := a.now()
	cached, cacheOK := a.readUpdateCache()
	if !force && cacheOK && !cached.CheckedAt.IsZero() {
		elapsed := now.Sub(cached.CheckedAt)
		if elapsed >= 0 && elapsed < updateCheckInterval {
			return a.updateStatus(cached.Latest, cached.CheckedAt), nil
		}
	}

	latest, err := fetchLatestVersion(a.UpdateURL)
	checkedAt := now
	if err != nil {
		cached.CheckedAt = checkedAt
		a.writeUpdateCache(cached)
		return a.updateStatus(cached.Latest, checkedAt), err
	}
	if cached.Latest != latest {
		cached.Skipped = ""
	}
	cached.CheckedAt = checkedAt
	cached.Latest = latest
	a.writeUpdateCache(cached)
	return a.updateStatus(latest, checkedAt), nil
}

func (a *App) updateStatus(latest string, checkedAt time.Time) updateStatus {
	status := updateStatus{Current: Version, Latest: latest, Available: versionNewer(latest, Version)}
	if !checkedAt.IsZero() {
		value := checkedAt
		status.CheckedAt = &value
	}
	return status
}

func (a *App) maybeNotifyUpdate() {
	if a.UpdateURL == "" || isUpdateCheckDisabled() {
		return
	}
	cache, _ := a.readUpdateCache()
	if cache.AutoUpdatedTo != "" && versionNewer(cache.AutoUpdatedTo, Version) && cache.AutoUpdatedReported != cache.AutoUpdatedTo {
		if !a.JSON {
			fmt.Fprintf(a.Err, "Updated quotaswitch to %s in the background (active on next run; restart running gateway/rotate instances).\n", cache.AutoUpdatedTo)
			cache.AutoUpdatedReported = cache.AutoUpdatedTo
			a.writeUpdateCache(cache)
		}
	}

	status, err := a.checkForUpdate(false)
	if err != nil || !status.Available {
		return
	}
	cache, _ = a.readUpdateCache()
	if cache.AutoUpdatedTo != "" && !versionNewer(status.Latest, cache.AutoUpdatedTo) {
		return
	}
	if !isAutoUpdateDisabled() && a.canAutoUpdate() {
		a.maybeTriggerAutoUpdate(status)
		return
	}
	if a.JSON || cache.Skipped == status.Latest {
		return
	}
	if a.lastNotifiedUpdate == status.Latest {
		return
	}
	a.lastNotifiedUpdate = status.Latest
	fmt.Fprintf(a.Err, "\nupdate available: %s -> %s\n  %s\n", status.Current, status.Latest, updateInstructionsForMethod(a.installMethod()))
}

func (a *App) maybeTriggerAutoUpdate(status updateStatus) bool {
	if isAutoUpdateDisabled() || !a.canAutoUpdate() || a.Store == nil {
		return false
	}
	if a.isAutoUpdateLocked() {
		return false
	}
	now := a.now()
	cache, _ := a.readUpdateCache()
	if cache.AutoUpdatedTo != "" && !versionNewer(status.Latest, cache.AutoUpdatedTo) {
		return false
	}
	if cache.AutoUpdateAttemptedVersion == status.Latest && !cache.AutoUpdateAttemptedAt.IsZero() {
		elapsed := now.Sub(cache.AutoUpdateAttemptedAt)
		if elapsed >= 0 && elapsed < autoUpdateRetryCooldown {
			return false
		}
	}
	executable, err := a.executablePath()
	if err != nil || executable == "" {
		return false
	}
	if cache.CheckedAt.IsZero() {
		cache.CheckedAt = now
	}
	if cache.Latest == "" {
		cache.Latest = status.Latest
	}
	cache.AutoUpdateAttemptedVersion = status.Latest
	cache.AutoUpdateAttemptedAt = now
	a.writeUpdateCache(cache)
	if err := a.spawnBackgroundUpdate(executable); err != nil {
		cache.AutoUpdateError = err.Error()
		a.writeUpdateCache(cache)
		return false
	}
	return true
}

func (a *App) spawnBackgroundUpdate(executable string) error {
	args := []string{"update", "--background-apply"}
	env := backgroundUpdateEnv(os.Environ())
	if a.SpawnBackgroundUpdate != nil {
		return a.SpawnBackgroundUpdate(executable, args, env)
	}
	cmd := exec.Command(executable, args...)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.Env = env
	setDetachedSysProcAttr(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	if cmd.Process != nil {
		_ = cmd.Process.Release()
	}
	return nil
}

func backgroundUpdateEnv(base []string) []string {
	filtered := make([]string, 0, len(base)+3)
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(key, noAutoUpdateEnv) ||
			strings.EqualFold(key, noUpdateCheckEnv) ||
			strings.EqualFold(key, disableAutoUpdaterEnv) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return append(filtered,
		noAutoUpdateEnv+"=1",
		noUpdateCheckEnv+"=1",
		disableAutoUpdaterEnv+"=1",
	)
}

func (a *App) runBackgroundAutoUpdate() {
	if a.UpdateURL == "" || !a.canAutoUpdate() {
		return
	}
	release, ok := a.acquireAutoUpdateLock()
	if !ok {
		return
	}
	defer release()

	now := a.now()
	status, err := a.checkForUpdate(true)
	if err != nil {
		cache, _ := a.readUpdateCache()
		cache.AutoUpdateError = err.Error()
		a.writeUpdateCache(cache)
		return
	}
	if !status.Available {
		cache, _ := a.readUpdateCache()
		if cache.AutoUpdateError != "" {
			cache.AutoUpdateError = ""
			a.writeUpdateCache(cache)
		}
		return
	}
	cache, _ := a.readUpdateCache()
	if cache.AutoUpdatedTo != "" && !versionNewer(status.Latest, cache.AutoUpdatedTo) {
		return
	}
	cache.AutoUpdateAttemptedVersion = status.Latest
	cache.AutoUpdateAttemptedAt = now
	a.writeUpdateCache(cache)

	if err := a.applyUpdate(status, true); err != nil {
		cache, _ = a.readUpdateCache()
		cache.AutoUpdateAttemptedVersion = status.Latest
		cache.AutoUpdateAttemptedAt = a.now()
		cache.AutoUpdateError = err.Error()
		a.writeUpdateCache(cache)
		return
	}
	cache, _ = a.readUpdateCache()
	cache.AutoUpdateAttemptedVersion = status.Latest
	cache.AutoUpdateAttemptedAt = a.now()
	cache.AutoUpdatedTo = status.Latest
	cache.AutoUpdateError = ""
	a.writeUpdateCache(cache)
}

func (a *App) autoUpdateLockPath() string {
	if a.Store == nil {
		return ""
	}
	return filepath.Join(a.Store.Dir, autoUpdateLockFilename)
}

func (a *App) isAutoUpdateLocked() bool {
	lockPath := a.autoUpdateLockPath()
	if lockPath == "" {
		return false
	}
	info, err := os.Stat(lockPath)
	if err != nil {
		return false
	}
	age := a.now().Sub(info.ModTime())
	return age < autoUpdateLockStaleAfter
}

func (a *App) acquireAutoUpdateLock() (func(), bool) {
	lockPath := a.autoUpdateLockPath()
	if lockPath == "" {
		return nil, false
	}
	if err := os.MkdirAll(a.Store.Dir, 0o700); err != nil {
		return nil, false
	}
	now := a.now()
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		info, statErr := os.Stat(lockPath)
		if statErr != nil || now.Sub(info.ModTime()) < autoUpdateLockStaleAfter {
			return nil, false
		}
		_ = os.Remove(lockPath)
		file, err = os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	}
	if err != nil {
		return nil, false
	}
	_, _ = fmt.Fprintf(file, "%d\n", os.Getpid())
	_ = file.Close()
	if a.Now != nil {
		_ = os.Chtimes(lockPath, now, now)
	}
	return func() {
		_ = os.Remove(lockPath)
	}, true
}

func (a *App) cmdUpdate(args []string) int {
	fs := a.newFlagSet("update")
	check := fs.Bool("check", false, "check for updates without installing")
	backgroundApply := fs.Bool("background-apply", false, "apply update silently in background")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("update", "update takes no arguments")
	}
	if *check && *backgroundApply {
		return a.usageFor("update", "--check and --background-apply cannot be used together")
	}
	if *backgroundApply {
		a.runBackgroundAutoUpdate()
		return 0
	}

	status, err := a.checkForUpdate(true)
	if err != nil {
		return a.failCode("update_check_failed", "Check network access to api.github.com and try again.", "could not check for updates")
	}
	method := a.installMethod()
	if *check {
		cache, _ := a.readUpdateCache()
		result := updateCheckResult{
			Current:           status.Current,
			Latest:            status.Latest,
			Available:         status.Available,
			CheckedAt:         status.CheckedAt,
			InstallMethod:     method,
			AutoUpdateEnabled: !isAutoUpdateDisabled() && a.canAutoUpdate(),
			AutoUpdatedTo:     cache.AutoUpdatedTo,
			AutoUpdateError:   cache.AutoUpdateError,
		}
		if a.JSON {
			return a.okJSON(result)
		}
		fmt.Fprintf(a.Out, "quotaswitch %s\n", result.Current)
		if result.Latest != "" {
			fmt.Fprintf(a.Out, "latest %s\n", result.Latest)
		}
		fmt.Fprintf(a.Out, "install method: %s\n", result.InstallMethod)
		if result.AutoUpdateEnabled {
			fmt.Fprintln(a.Out, "auto-update: enabled")
		} else {
			fmt.Fprintln(a.Out, "auto-update: disabled")
		}
		if result.AutoUpdatedTo != "" && versionNewer(result.AutoUpdatedTo, Version) {
			fmt.Fprintf(a.Out, "background update applied: %s (active on next run)\n", result.AutoUpdatedTo)
		}
		if result.Available {
			fmt.Fprintf(a.Out, "update available\n  %s\n", updateInstructionsForMethod(method))
		} else {
			fmt.Fprintln(a.Out, "up to date")
		}
		return 0
	}

	if !status.Available {
		if a.JSON {
			return a.okJSON(map[string]any{
				"current":          status.Current,
				"latest":           status.Latest,
				"update_available": false,
				"updated":          false,
				"install_method":   method,
			})
		}
		fmt.Fprintf(a.Out, "quotaswitch %s is already up to date.\n", status.Current)
		return 0
	}

	if !a.canAutoUpdate() {
		instructions := updateInstructionsForMethod(method)
		if a.JSON {
			return a.okJSON(map[string]any{
				"current":          status.Current,
				"latest":           status.Latest,
				"update_available": true,
				"updated":          false,
				"install_method":   method,
				"instructions":     instructions,
			})
		}
		fmt.Fprintf(a.Out, "update available: %s -> %s (managed by %s)\n  %s\n", status.Current, status.Latest, method, instructions)
		return 0
	}

	if !a.JSON {
		fmt.Fprintf(a.Out, "Updating quotaswitch %s -> %s...\n", status.Current, status.Latest)
	}
	if err := a.applyUpdate(status, a.JSON); err != nil {
		cache, _ := a.readUpdateCache()
		cache.AutoUpdateAttemptedVersion = status.Latest
		cache.AutoUpdateAttemptedAt = a.now()
		cache.AutoUpdateError = err.Error()
		a.writeUpdateCache(cache)
		return a.failCode("update_failed", updateInstructionsForMethod(method), "update failed: %v", err)
	}

	cache, _ := a.readUpdateCache()
	cache.AutoUpdateAttemptedVersion = status.Latest
	cache.AutoUpdateAttemptedAt = a.now()
	cache.AutoUpdatedTo = status.Latest
	cache.AutoUpdatedReported = status.Latest
	cache.AutoUpdateError = ""
	a.writeUpdateCache(cache)

	if a.JSON {
		return a.okJSON(map[string]any{
			"current":          status.Current,
			"latest":           status.Latest,
			"update_available": true,
			"updated":          true,
			"install_method":   method,
		})
	}
	fmt.Fprintf(a.Out, "Updated quotaswitch to %s. Restart running gateway/rotate instances.\n", status.Latest)
	return 0
}

func (a *App) skipUpdate(latest string) {
	cache, _ := a.readUpdateCache()
	if cache.CheckedAt.IsZero() {
		cache.CheckedAt = a.now()
	}
	cache.Latest = latest
	cache.Skipped = latest
	a.writeUpdateCache(cache)
}

func (a *App) executablePath() (string, error) {
	if a.ExecutablePath != nil {
		return a.ExecutablePath()
	}
	return os.Executable()
}

func (a *App) installMethod() string {
	executable, err := a.executablePath()
	if err != nil || executable == "" {
		return "manual"
	}
	return installMethodForPath(executable)
}

func (a *App) canAutoUpdate() bool {
	executable, err := a.executablePath()
	if err != nil || executable == "" {
		return false
	}
	method := installMethodForPath(executable)
	target := executable
	if resolved, err := filepath.EvalSymlinks(executable); err == nil {
		target = resolved
	}
	switch method {
	case "npm":
		if !isDirWritable(filepath.Dir(target)) {
			return false
		}
		if nmDir := nodeModulesDir(target); nmDir != "" && !isDirWritable(nmDir) {
			return false
		}
		return true
	case "standalone":
		if runtime.GOOS == "windows" {
			return false
		}
		return isDirWritable(filepath.Dir(target))
	default:
		return false
	}
}

func installMethod() string {
	executable, err := os.Executable()
	if err != nil {
		return "manual"
	}
	return installMethodForPath(executable)
}

func installMethodForPath(executable string) string {
	candidates := []string{executable}
	if resolved, err := filepath.EvalSymlinks(executable); err == nil && resolved != executable {
		candidates = append(candidates, resolved)
	}
	for _, path := range candidates {
		normalized := filepath.ToSlash(path)
		lower := strings.ToLower(normalized)
		if strings.Contains(normalized, "/opt/homebrew/") ||
			strings.Contains(normalized, "/usr/local/Cellar/") ||
			strings.Contains(lower, "linuxbrew") {
			return "homebrew"
		}
	}
	for _, path := range candidates {
		normalized := filepath.ToSlash(path)
		if strings.Contains(normalized, "/node_modules/quotaswitch/") ||
			strings.Contains(normalized, "/node_modules/@fikrilal/agy-auth/") {
			return "npm"
		}
	}
	for _, path := range candidates {
		if isInGitCheckout(path) {
			return "git"
		}
	}
	return "standalone"
}

func isInGitCheckout(executable string) bool {
	dir := filepath.Dir(executable)
	if dir == "" || dir == "." {
		return false
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

func nodeModulesDir(path string) string {
	dir := filepath.Dir(path)
	for {
		if filepath.Base(dir) == "node_modules" {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func isDirWritable(dir string) bool {
	if dir == "" {
		return false
	}
	probe, err := os.CreateTemp(dir, ".quotaswitch-write-check-*")
	if err != nil {
		return false
	}
	name := probe.Name()
	_ = probe.Close()
	_ = os.Remove(name)
	return true
}

func updateInstructionsForMethod(method string) string {
	switch method {
	case "homebrew":
		return homebrewUpdateCmd
	case "git":
		return gitUpdateCmd
	case "npm":
		return npmUpdateCmd
	default:
		return updateInstructions
	}
}

func (a *App) applyUpdate(status updateStatus, quiet bool) error {
	switch a.installMethod() {
	case "npm":
		return a.applyNPMUpdate(quiet)
	case "standalone":
		target, err := a.executablePath()
		if err != nil {
			return fmt.Errorf("locate current binary: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(target); err == nil {
			target = resolved
		}
		base := a.UpdateReleaseURL
		if base == "" {
			base = defaultUpdateReleaseURL
		}
		return installReleaseBinary(base, status.Latest, target)
	default:
		return errors.New("automatic update is not supported for this install")
	}
}

func (a *App) applyNPMUpdate(quiet bool) error {
	command := exec.Command("npm", "install", "-g", "quotaswitch@latest")
	if quiet {
		command.Stdin = nil
		command.Stdout = io.Discard
		command.Stderr = io.Discard
	} else {
		command.Stdin = a.In
		command.Stdout = a.Out
		command.Stderr = a.Err
	}
	if err := command.Run(); err != nil {
		return fmt.Errorf("npm update: %w", err)
	}
	return nil
}

func installReleaseBinary(baseURL, version, target string) error {
	asset, ok := releaseAssetName()
	if !ok {
		return errors.New("no release binary for this platform")
	}
	tag := "v" + strings.TrimPrefix(strings.TrimSpace(version), "v")
	base := strings.TrimRight(baseURL, "/") + "/" + tag
	checksums, err := downloadUpdateFile(base+"/checksums.txt", updateResponseLimit)
	if err != nil {
		return fmt.Errorf("download checksums: %w", err)
	}
	expected := checksumFor(checksums, asset)
	if expected == "" {
		return fmt.Errorf("release has no checksum for %s", asset)
	}
	binary, err := downloadUpdateFile(base+"/"+asset, updateBinaryLimit)
	if err != nil {
		return fmt.Errorf("download %s: %w", asset, err)
	}
	sum := sha256.Sum256(binary)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), expected) {
		return errors.New("downloaded binary checksum does not match")
	}
	return replaceExecutable(target, binary)
}

func releaseAssetName() (string, bool) {
	var arch string
	switch runtime.GOARCH {
	case "amd64":
		arch = "x64"
	case "arm64":
		arch = "arm64"
	default:
		return "", false
	}
	switch runtime.GOOS {
	case "linux", "darwin":
		return "quotaswitch-" + runtime.GOOS + "-" + arch, true
	case "windows":
		return "quotaswitch-windows-" + arch + ".exe", true
	default:
		return "", false
	}
}

func checksumFor(checksums []byte, asset string) string {
	for _, line := range strings.Split(string(checksums), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == asset {
			return fields[0]
		}
	}
	return ""
}

func downloadUpdateFile(url string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), updateDownloadTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "quotaswitch/"+Version)
	client := &http.Client{Timeout: updateDownloadTimeout}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("download is too large")
	}
	return data, nil
}

func replaceExecutable(target string, binary []byte) error {
	dir := filepath.Dir(target)
	temp, err := os.CreateTemp(dir, ".quotaswitch-update-*")
	if err != nil {
		return fmt.Errorf("create update file: %w", err)
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(0o755); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(binary); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempName, target); err != nil {
		return fmt.Errorf("replace binary: %w", err)
	}
	return nil
}

func (a *App) readUpdateCache() (updateCache, bool) {
	if a.Store == nil {
		return updateCache{}, false
	}
	raw, err := os.ReadFile(filepath.Join(a.Store.Dir, updateCacheFilename))
	if err != nil {
		return updateCache{}, false
	}
	var cache updateCache
	if err := json.Unmarshal(raw, &cache); err != nil {
		return updateCache{}, false
	}
	return cache, true
}

func (a *App) writeUpdateCache(cache updateCache) {
	if a.Store == nil {
		return
	}
	raw, err := json.Marshal(cache)
	if err != nil {
		return
	}
	if err := os.MkdirAll(a.Store.Dir, 0o700); err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(a.Store.Dir, updateCacheFilename), append(raw, '\n'), 0o600)
}

func fetchLatestVersion(url string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), updateCheckTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("build update request: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "quotaswitch/"+Version)
	client := &http.Client{Timeout: updateCheckTimeout}
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("check update: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("check update: HTTP %d", response.StatusCode)
	}
	var payload struct {
		Version string `json:"version"`
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, updateResponseLimit)).Decode(&payload); err != nil {
		return "", fmt.Errorf("decode update response: %w", err)
	}
	version := strings.TrimSpace(payload.Version)
	if version == "" {
		version = strings.TrimPrefix(strings.TrimSpace(payload.TagName), "v")
	}
	if version == "" {
		return "", errors.New("update response has no version")
	}
	return version, nil
}

func versionNewer(latest, current string) bool {
	latestParts, latestOK := parseVersion(latest)
	currentParts, currentOK := parseVersion(current)
	if !latestOK || !currentOK {
		return false
	}
	for i := range latestParts {
		if latestParts[i] != currentParts[i] {
			return latestParts[i] > currentParts[i]
		}
	}
	return false
}

func parseVersion(value string) ([3]int, bool) {
	value = strings.TrimSpace(strings.TrimPrefix(value, "v"))
	value = strings.SplitN(value, "-", 2)[0]
	value = strings.SplitN(value, "+", 2)[0]
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return [3]int{}, false
	}
	var result [3]int
	for i, part := range parts {
		number, err := strconv.Atoi(part)
		if err != nil || number < 0 {
			return [3]int{}, false
		}
		result[i] = number
	}
	return result, true
}

func shouldCheckForUpdates(command string, args []string) bool {
	if canonicalCommand(command) == "codex" && len(args) > 0 && strings.EqualFold(strings.TrimSpace(args[0]), "reset-pending") {
		return false
	}
	for _, arg := range args {
		if arg == "--live" || arg == "-h" || arg == "--help" || arg == "help" {
			return false
		}
	}
	switch canonicalCommand(command) {
	case "list", "switch", "status", "usage", "codex", "rotate", "gateway", "dash", "current", "ignite", "add", "login", "remove", "alias", "import", "export", "path", "clean", "config":
		return true
	default:
		return false
	}
}
