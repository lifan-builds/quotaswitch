// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

const gatewayLaunchAgentLabel = "com.lfan.quotaswitch-gateway"

func (a *App) cmdGateway(args []string) int {
	if len(args) == 0 {
		a.printCommandHelp("gateway")
		return 0
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "help", "-h", "--help":
		a.printCommandHelp("gateway")
		return 0
	case "serve":
		a.Command = "gateway.serve"
		return a.cmdGatewayServe(rest)
	case "enable":
		a.Command = "gateway.enable"
		return a.cmdGatewayEnable(rest)
	case "disable":
		a.Command = "gateway.disable"
		return a.cmdGatewayDisable(rest)
	case "status":
		a.Command = "gateway.status"
		return a.cmdGatewayStatus(rest)
	case "models":
		a.Command = "gateway.models"
		return a.cmdGatewayModels(rest)
	case "probe":
		a.Command = "gateway.probe"
		return a.cmdGatewayProbe(rest)
	case "events":
		a.Command = "gateway.events"
		return a.cmdGatewayEvents(rest)
	default:
		return a.usageFor("gateway", "unknown gateway subcommand %q (expected serve, enable, disable, status, models, probe, or events)", sub)
	}
}

func (a *App) gatewayCodexHome() string {
	if a.CodexStore != nil {
		return a.CodexStore.CodexHome
	}
	return ""
}

func (a *App) newGatewayServer(apiKey string) *gateway.Server {
	pool := gateway.NewPool(a.CodexStore, a.Store, a.Storage, nil)
	pool.CodexRunning = func() bool { return a.codexOps().Inspect().Running() }
	gateway.AgyModelSource = gateway.CachedAgyModelSource(pool, gateway.DefaultAgyEndpoint, 30*time.Minute)
	srv := gateway.NewServer(pool, a.gatewayCodexHome(), apiKey)
	if a.CodexUsage != nil {
		srv.CodexUsage = a.CodexUsage
	} else {
		srv.CodexUsage = codex.NewUsageClient()
	}
	srv.Logf = func(format string, args ...any) {
		fmt.Fprintf(a.Err, "%s %s\n", a.now().Format(time.RFC3339), fmt.Sprintf(format, args...))
	}
	pool.Logf = srv.Logf
	if a.CodexAutoRelogin != nil {
		pool.AutoRelogin = a.CodexAutoRelogin
	} else if a.CodexStore != nil {
		pool.AutoRelogin = codex.NewAutoReloginer(a.CodexStore, a.autoReloginStateDir(), srv.Logf)
	}
	return srv
}

func (a *App) cmdGatewayServe(args []string) int {
	fs := a.newFlagSet("gateway")
	listen := fs.String("listen", gateway.DefaultListenAddr, "")
	apiKey := fs.String("api-key", gateway.DefaultAPIKey, "")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	a.rotateServiceLogs("gateway")
	srv := a.newGatewayServer(*apiKey)
	if err := srv.Pool.LoadCodexPoolState(); err != nil {
		a.warn("could not load codex pool state: %v", err)
	}
	if err := srv.Pool.EnableHealth(a.Store.Dir); err != nil {
		return a.failCode("health_state", "", "could not load gateway health state")
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return a.failCode("gateway_listen_failed", "Another gateway may already be running; check `quotaswitch gateway status`.", "could not listen on %s: %v", *listen, err)
	}
	if err := srv.EnableMetrics(a.Store.Dir); err != nil {
		a.warn("could not load gateway metrics: %v", err)
	}
	httpSrv := &http.Server{Handler: srv, ReadHeaderTimeout: 30 * time.Second}
	codexCount, agyCount := srv.Pool.Summary()
	fmt.Fprintf(a.Err, "quotaswitch gateway listening on http://%s (codex accounts: %d, agy accounts: %d)\n", ln.Addr(), codexCount, agyCount)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if srv.Pool.AutoRelogin != nil && !srv.Pool.CodexOAuthDisabled() {
		if srv.Pool.AutoRelogin.OnRecovered == nil {
			srv.Pool.AutoRelogin.OnRecovered = func(codex.AutoReloginRequest) {
				if srv.Pool.CodexOAuthDisabled() {
					return
				}
				syncCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
				defer cancel()
				srv.Pool.SyncSeatHeadroom(a.quotaContext(syncCtx, ""), srv.CodexUsage)
			}
		}
		srv.Pool.AutoRelogin.Start(ctx)
	}
	srv.Pool.StartAuthAlerts(ctx)
	go func() {
		syncOnce := func() {
			syncCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			srv.Pool.SyncSeatHeadroom(a.quotaContext(syncCtx, ""), srv.CodexUsage)
		}
		syncOnce()
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				syncOnce()
			}
		}
	}()
	// Serve returns as soon as Shutdown closes the listener. Keep the process
	// alive until the accepted requests, including streaming turns, finish.
	served := make(chan error, 1)
	go func() { served <- httpSrv.Serve(ln) }()
	select {
	case <-ctx.Done():
		if err := httpSrv.Shutdown(context.Background()); err != nil {
			return a.failCode("gateway_failed", "", "gateway shutdown: %v", err)
		}
	case err := <-served:
		if !errors.Is(err, http.ErrServerClosed) {
			return a.failCode("gateway_failed", "", "gateway stopped: %v", err)
		}
	}
	return 0
}

func gatewayLaunchAgentPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", gatewayLaunchAgentLabel+".plist")
}

func gatewayLaunchAgentPlist(binary, listen, apiKey string) string {
	home, _ := os.UserHomeDir()
	logDir := filepath.Join(home, "Library", "Application Support", "quotaswitch")
	_ = os.MkdirAll(logDir, 0o700)
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>%s</string>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>gateway</string>
    <string>serve</string>
    <string>--listen=%s</string>
    <string>--api-key=%s</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key>
    <string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
    <key>HOME</key>
    <string>%s</string>
  </dict>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>%s</string>
  <key>StandardErrorPath</key>
  <string>%s</string>
</dict>
</plist>
`, gatewayLaunchAgentLabel, binary, listen, apiKey, home,
		filepath.Join(logDir, "gateway.log"), filepath.Join(logDir, "gateway.err.log"))
}

func launchctlDomain() string {
	return fmt.Sprintf("gui/%d", os.Getuid())
}

func (a *App) gatewaySettingsPath(flagVal string) string {
	if strings.TrimSpace(flagVal) != "" {
		return flagVal
	}
	if strings.TrimSpace(a.GatewaySettingsPath) != "" {
		return a.GatewaySettingsPath
	}
	return gateway.DefaultAntigravitySettingsPath()
}

func gatewayFallbackStatePath(storeDir string) string {
	if strings.TrimSpace(storeDir) == "" {
		return ""
	}
	return filepath.Join(storeDir, "gateway_fallback_state.json")
}

func isGatewayAutoFallback(storeDir string) bool {
	p := gatewayFallbackStatePath(storeDir)
	if p == "" {
		return false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	var doc struct {
		AutoFallback bool `json:"auto_fallback"`
	}
	return json.Unmarshal(raw, &doc) == nil && doc.AutoFallback
}

func setGatewayAutoFallback(storeDir string, active bool) {
	p := gatewayFallbackStatePath(storeDir)
	if p == "" {
		return
	}
	if !active {
		_ = os.Remove(p)
		return
	}
	raw, _ := json.Marshal(map[string]bool{"auto_fallback": true})
	_ = os.WriteFile(p, raw, 0o600)
}

func (a *App) ensureGatewayLaunchAgent(listen, apiKey string) bool {
	binary, err := os.Executable()
	if err == nil {
		if resolved, rErr := filepath.EvalSymlinks(binary); rErr == nil {
			binary = resolved
		}
	}
	if brew := "/opt/homebrew/bin/quotaswitch"; fileExists(brew) {
		binary = brew
	}
	plistPath := gatewayLaunchAgentPath()
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		return false
	}
	if err := os.WriteFile(plistPath, []byte(gatewayLaunchAgentPlist(binary, listen, apiKey)), 0o644); err != nil {
		return false
	}
	domain := launchctlDomain()
	_ = exec.Command("launchctl", "bootout", domain+"/"+gatewayLaunchAgentLabel).Run()
	waitForServiceUnloaded(domain + "/" + gatewayLaunchAgentLabel)
	if err := bootstrapLaunchAgent(domain, gatewayLaunchAgentLabel, plistPath); err != nil {
		a.warn("could not load gateway LaunchAgent: %v", err)
		return false
	}
	return true
}

func (a *App) restartAntigravityLanguageServer(noRelaunch, noAutoContinue bool, targetModel hubModelSpec) ([]string, bool) {
	if noRelaunch || a.Desktop == nil || a.Desktop.Ops != nil {
		return nil, false
	}
	now := a.now()
	storeDir := ""
	if a.Store != nil {
		storeDir = a.Store.Dir
	}
	var hubState preSwitchHubState
	if !noAutoContinue || !targetModel.Empty() {
		hubState = capturePreSwitchHubState(a.Desktop.ConfigDir, a.AntigravityDataDir, now)
		hubState.TargetModel = targetModel
		if noAutoContinue {
			hubState.ToContinueIDs = nil
		}
	}
	if !targetModel.Empty() {
		updateAntigravityStateModelEnum(a.AntigravityDataDir, targetModel)
	}
	if exec.Command("pgrep", "-x", "language_server").Run() != nil {
		return nil, false
	}
	if !canRestartLanguageServer(storeDir, now) {
		return nil, false
	}
	_ = exec.Command("pkill", "-x", "language_server").Run()
	time.Sleep(400 * time.Millisecond)
	if a.Storage != nil {
		if _, _, err := a.Storage.HealMirror(); err != nil {
			a.warn("could not heal credential mirror: %v", err)
		}
	}
	var resumed []string
	if (!noAutoContinue || !targetModel.Empty()) && hubState.HasDevToolsPort {
		resumed, _ = resumeConversationsInHub(a.Desktop.ConfigDir, hubState, a.AutoContinueTimeout, true)
	}
	return resumed, true
}

func (a *App) cmdGatewayEnable(args []string) int {
	fs := a.newFlagSet("gateway")
	client := fs.String("client", "antigravity", "")
	listen := fs.String("listen", "", "")
	apiKey := fs.String("api-key", gateway.DefaultAPIKey, "")
	defaultModel := fs.String("default-model", "", "")
	settingsPath := fs.String("settings", "", "")
	noService := fs.Bool("no-service", false, "")
	noRelaunch := fs.Bool("no-relaunch", false, "")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	switch *client {
	case "codex", "claude-code":
		explicitKey := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "api-key" {
				explicitKey = true
			}
		})
		return a.enableGatewayClient(*client, *settingsPath, *listen, *apiKey, explicitKey, *noService)
	case "antigravity":
	default:
		return a.usageFor("gateway", "unknown client %q (expected antigravity, codex or claude-code)", *client)
	}
	if *listen == "" {
		*listen = gateway.DefaultListenAddr
	}
	gatewayURL := "http://" + *listen
	sPath := a.gatewaySettingsPath(*settingsPath)
	a.useLiveAgyModels()
	cfg, err := gateway.EnableAntigravitySettings(sPath, gatewayURL, *apiKey, *defaultModel, a.gatewayCodexHome())
	if err != nil {
		return a.failCode("gateway_settings_failed", "Check permissions on ~/.antigravity.", "could not write Antigravity settings: %v", err)
	}
	if a.Store != nil {
		setGatewayAutoFallback(a.Store.Dir, false)
	}

	serviceInstalled := false
	if !*noService {
		serviceInstalled = a.ensureGatewayLaunchAgent(*listen, *apiKey)
	}
	_, relaunched := a.restartAntigravityLanguageServer(*noRelaunch, true, hubModelSpec{})

	if a.JSON {
		return a.okJSON(map[string]any{
			"settings_path":     sPath,
			"gateway_url":       gatewayURL,
			"default_model":     cfg.Models.DefaultModelID,
			"models":            len(cfg.Models.List),
			"service_installed": serviceInstalled,
			"relaunched":        relaunched,
		})
	}
	fmt.Fprintf(a.Out, "Antigravity gateway enabled\n  settings: %s\n  url:      %s\n  default:  %s\n  models:   %d\n",
		sPath, gatewayURL, cfg.Models.DefaultModelID, len(cfg.Models.List))
	if serviceInstalled {
		fmt.Fprintf(a.Out, "  service:  %s (running)\n", gatewayLaunchAgentLabel)
	}
	if relaunched {
		fmt.Fprintln(a.Out, "Reloaded Antigravity language_server.")
	} else {
		fmt.Fprintln(a.Out, "Restart Antigravity to load the new model list.")
	}
	return 0
}

func (a *App) enableGatewayClient(client, path, listen, apiKey string, explicitKey, noService bool) int {
	plist := gatewayLaunchAgentPath()
	var installedListen string
	if fileExists(plist) && (!noService || listen == "" || (client == "claude-code" && !explicitKey)) {
		var err error
		var installedKey string
		installedListen, installedKey, err = gatewayLaunchAgentConfig(plist)
		if client == "claude-code" && !explicitKey && (listen == "" || listen == installedListen) {
			apiKey = installedKey
		}
		if err != nil {
			return a.failCode("gateway_service_failed", "", "could not read the installed gateway listener: %v", err)
		}
	}
	if listen == "" {
		listen = installedListen
		if listen == "" {
			listen = gateway.DefaultListenAddr
		}
	}
	home := a.gatewayCodexHome()
	gatewayURL := "http://" + listen
	var claude claudeSettings
	if client == "claude-code" {
		var err error
		claude, err = readClaudeSettings(path)
		if err != nil {
			return a.failCode("gateway_settings_failed", "", "could not read Claude Code settings: %v", err)
		}
	}
	if !noService {
		if client == "codex" {
			if err := codex.CheckCodexPoolSettings(home, gatewayURL); err != nil {
				return a.failCode("gateway_settings_failed", "", "could not enable Codex pooling: %v", err)
			}
		}
		if !nativeCodexGatewayReady(gatewayURL, 0) {
			switch installedListen {
			case "":
				if _, err := exec.LookPath("launchctl"); err != nil {
					return a.failCode("gateway_service_failed", "Start quotaswitch gateway serve on this host.", "the gateway at %s is unavailable", listen)
				}
				if !a.ensureGatewayLaunchAgent(listen, apiKey) {
					_ = os.Remove(plist)
					return a.failCode("gateway_service_failed", "", "could not start the gateway at %s", listen)
				}
			case listen:
				label := launchctlDomain() + "/" + gatewayLaunchAgentLabel
				start := exec.Command("launchctl", "bootstrap", launchctlDomain(), plist)
				if exec.Command("launchctl", "print", label).Run() == nil {
					start = exec.Command("launchctl", "kickstart", "-k", label)
				}
				if err := start.Run(); err != nil {
					return a.failCode("gateway_service_failed", "", "could not start the installed gateway: %v", err)
				}
			default:
				return a.failCode("gateway_service_failed", "", "the installed gateway listens on %s and no gateway is running on %s", installedListen, listen)
			}
			if !nativeCodexGatewayReady(gatewayURL, 5*time.Second) {
				if installedListen == "" {
					_ = exec.Command("launchctl", "bootout", launchctlDomain()+"/"+gatewayLaunchAgentLabel).Run()
					_ = os.Remove(plist)
				}
				return a.failCode("gateway_service_failed", "Install the current QuotaSwitch binary used by the gateway.", "the service at %s is not ready", listen)
			}
		}
	}
	if client == "claude-code" {
		if err := claude.enable(gatewayURL, apiKey); err != nil {
			return a.failCode("gateway_settings_failed", "", "could not configure Claude Code: %v", err)
		}
		if a.JSON {
			return a.okJSON(map[string]any{"client": client, "settings_path": claude.path, "gateway_url": gatewayURL, "enabled": true})
		}
		fmt.Fprintf(a.Out, "Claude Code gateway enabled at %s in %s. Restart Claude Code to apply.\n", gatewayURL, claude.path)
		return 0
	}
	if err := codex.EnableCodexPool(home, gatewayURL); err != nil {
		return a.failCode("gateway_settings_failed", "", "could not enable Codex pooling: %v", err)
	}
	path = filepath.Join(home, "config.toml")
	if a.JSON {
		return a.okJSON(map[string]any{"client": "codex", "settings_path": path, "gateway_url": gatewayURL, "enabled": true})
	}
	fmt.Fprintf(a.Out, "Codex pooling enabled in %s\n", path)
	return 0
}

func gatewayLaunchAgentConfig(plist string) (string, string, error) {
	raw, err := exec.Command("/usr/bin/plutil", "-extract", "ProgramArguments", "json", "-o", "-", plist).Output()
	if err != nil {
		return "", "", err
	}
	var args []string
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", "", err
	}
	listen, keyValue := gateway.DefaultListenAddr, gateway.DefaultAPIKey
	for i, arg := range args {
		key, value, inline := strings.Cut(arg, "=")
		switch key {
		case "--listen", "-listen", "--api-key", "-api-key":
			if !inline && i+1 < len(args) {
				value = args[i+1]
			}
			if strings.HasSuffix(key, "api-key") {
				keyValue = value
				continue
			}
			if value == "" {
				return "", "", errors.New("missing value for gateway --listen")
			}
			listen = value
		}
	}
	return listen, keyValue, nil
}

func nativeCodexGatewayReady(gatewayURL string, wait time.Duration) bool {
	client := http.Client{Timeout: time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	deadline := time.Now().Add(wait)
	for {
		resp, err := client.Head(gatewayURL + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && resp.Header.Get("X-Quotaswitch-Native-Codex") == "1" {
				return true
			}
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (a *App) cmdGatewayDisable(args []string) int {
	fs := a.newFlagSet("gateway")
	client := fs.String("client", "antigravity", "")
	settingsPath := fs.String("settings", "", "")
	keepService := fs.Bool("keep-service", false, "")
	noRelaunch := fs.Bool("no-relaunch", false, "")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	switch *client {
	case "claude-code":
		settings, err := readClaudeSettings(*settingsPath)
		if err == nil {
			err = settings.disable()
		}
		if err != nil {
			return a.failCode("gateway_settings_failed", "", "could not disable Claude Code gateway: %v", err)
		}
		if a.JSON {
			return a.okJSON(map[string]any{"client": *client, "settings_path": settings.path, "disabled": true})
		}
		fmt.Fprintln(a.Out, "Claude Code gateway disabled. Restart Claude Code to apply.")
		return 0
	case "codex":
		if err := codex.DisableCodexPool(a.gatewayCodexHome()); err != nil {
			return a.failCode("gateway_settings_failed", "", "could not disable Codex pooling: %v", err)
		}
		if a.JSON {
			return a.okJSON(map[string]any{"client": *client, "disabled": true})
		}
		fmt.Fprintln(a.Out, "Codex pooling disabled. The shared gateway is still available to other clients.")
		return 0
	case "antigravity":
	default:
		return a.usageFor("gateway", "unknown client %q (expected antigravity, codex or claude-code)", *client)
	}
	sPath := a.gatewaySettingsPath(*settingsPath)
	if err := gateway.DisableAntigravitySettings(sPath); err != nil {
		return a.failCode("gateway_settings_failed", "", "could not update Antigravity settings: %v", err)
	}
	if a.Store != nil {
		setGatewayAutoFallback(a.Store.Dir, false)
	}
	if !*keepService && !codex.CodexPoolEnabled(a.gatewayCodexHome()) && !fileExists(claudeSettingsPath("")+".quotaswitch.json") {
		_ = exec.Command("launchctl", "bootout", launchctlDomain()+"/"+gatewayLaunchAgentLabel).Run()
		_ = os.Remove(gatewayLaunchAgentPath())
	}
	_, relaunched := a.restartAntigravityLanguageServer(*noRelaunch, true, hubModelSpec{})
	if a.JSON {
		return a.okJSON(map[string]any{"disabled": true, "settings_path": sPath, "relaunched": relaunched})
	}
	if relaunched {
		fmt.Fprintln(a.Out, "Antigravity gateway disabled and language_server reloaded into native Google Account sign-in.")
	} else {
		fmt.Fprintln(a.Out, "Antigravity gateway disabled. Restart Antigravity to return to its built-in models.")
	}
	return 0
}

func (a *App) cmdGatewayStatus(args []string) int {
	fs := a.newFlagSet("gateway")
	listen := fs.String("listen", gateway.DefaultListenAddr, "")
	client := fs.String("client", "", "")
	settingsPath := fs.String("settings", "", "")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("gateway", "gateway status takes no positional arguments")
	}
	switch *client {
	case "claude-code":
		return a.claudeGatewayStatus(*settingsPath)
	case "", "antigravity", "codex":
	default:
		return a.usageFor("gateway", "unknown client %q", *client)
	}
	if *settingsPath == "" {
		*settingsPath = gateway.DefaultAntigravitySettingsPath()
	}
	status := gatewayStatusFor(*listen, *settingsPath)
	status.CodexPooling = codex.CodexPoolEnabled(a.gatewayCodexHome())
	if a.Store != nil {
		if s, err := gateway.LoadSavings(a.Store.Dir, a.CodexStore, a.now()); err == nil && (s.Avoided > 0 || s.Requests > 0 || s.MeteredUSD > 0 || s.Input > 0) {
			status.Savings = &s
		}
	}
	if a.JSON {
		return a.okJSON(status)
	}
	fmt.Fprintf(a.Out, "settings:  %s (gateway enabled: %v)\n", status.SettingsPath, status.SettingsActive)
	fmt.Fprintf(a.Out, "Codex pooling: %v\n", status.CodexPooling)
	fmt.Fprintf(a.Out, "service:   %v\n", status.ServiceFile)
	fmt.Fprintf(a.Out, "running:   %v on http://%s\n", status.Running, *listen)
	if h := status.Health; h != nil {
		if status.CodexPooling {
			var routing gateway.RoutingSummary
			mergeLiveRoutingStats(&routing, h)
			fmt.Fprintf(a.Out, "Codex route: %s\n", codexRouteLine(routing))
		}
		if _, ok := h["codex_accounts"]; ok {
			fmt.Fprintf(a.Out, "accounts:  codex=%v agy=%v, models=%v\n", h["codex_accounts"], h["agy_accounts"], h["models_count"])
		}
	}
	if s := status.Savings; s != nil {
		pct := 0.0
		switch {
		case s.Input > 0:
			pct = 100 * float64(s.Cached) / float64(s.Input)
		case s.LedgerInput > 0:
			pct = 100 * float64(s.LedgerCached) / float64(s.LedgerInput)
		}
		fmt.Fprintf(a.Out, "this week: %d 429s avoided · %.1f%% cache hit · ~$%.2f saved · %d reqs (%d final 429s) · $%.2f metered\n",
			s.Avoided, pct, s.SubscriptionUSD+s.CacheDiscountUSD, s.Requests, s.RateLimited, s.MeteredUSD)
	}
	return 0
}

type gatewayStatus struct {
	CodexPooling   bool                   `json:"codex_pooling"`
	Listen         string                 `json:"listen"`
	SettingsPath   string                 `json:"settings_path"`
	SettingsActive bool                   `json:"settings_active"`
	ServiceFile    bool                   `json:"service_file"`
	Running        bool                   `json:"running"`
	GatewayURL     string                 `json:"gateway_url,omitempty"`
	DefaultModel   string                 `json:"default_model,omitempty"`
	Health         map[string]any         `json:"health,omitempty"`
	Savings        *gateway.SavingsReport `json:"savings,omitempty"`
}

func (a *App) cmdGatewayProbe(args []string) int {
	fs := a.newFlagSet("gateway")
	listen := fs.String("listen", gateway.DefaultListenAddr, "")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("gateway", "gateway probe takes no positional arguments")
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return a.usageFor("gateway", "expected loopback IP and port")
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
		return a.emitJSONExit(code, map[string]any{
			"healthz":               healthy,
			"authenticated_routing": authenticated,
			"oauth_candidates":      routing.OAuthCandidates,
			"health_write_failed":   routing.HealthWriteFailed,
		})
	}
	fmt.Fprintf(a.Out, "healthz=%t authenticated_routing=%t oauth_candidates=%d health_write_failed=%t\n", healthy, authenticated, routing.OAuthCandidates, routing.HealthWriteFailed)
	return code
}

func (a *App) cmdGatewayEvents(args []string) int {
	fs := a.newFlagSet("gateway")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("gateway", "gateway events takes no positional arguments")
	}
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
}

func gatewayStatusFor(listen, settingsPath string) gatewayStatus {
	status := gatewayStatus{Listen: listen, SettingsPath: settingsPath, ServiceFile: fileExists(gatewayLaunchAgentPath())}
	apiKey := gateway.DefaultAPIKey
	if s, err := gateway.LoadAntigravitySettings(settingsPath); err == nil && s.Gateway != nil {
		status.SettingsActive = s.Gateway.Enabled
		status.GatewayURL = s.Gateway.URL
		if k := strings.TrimSpace(s.Gateway.APIKey); k != "" {
			apiKey = k
		}
		if s.Models != nil {
			status.DefaultModel = s.Models.DefaultModelID
		}
	}
	client := &http.Client{Timeout: 3 * time.Second}
	if req, err := http.NewRequest(http.MethodGet, "http://"+listen+"/healthz", nil); err == nil {
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		if resp, err := client.Do(req); err == nil {
			_ = json.NewDecoder(resp.Body).Decode(&status.Health)
			_ = resp.Body.Close()
			status.Running = resp.StatusCode == http.StatusOK
		}
	}
	return status
}

func (a *App) cmdGatewayModels(args []string) int {
	fs := a.newFlagSet("gateway")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	codexHome := a.gatewayCodexHome()
	a.useLiveAgyModels()
	entries := gateway.CombinedModelEntries(codexHome)
	if a.JSON {
		return a.okJSON(entries)
	}
	for _, e := range entries {
		backend, _, _ := gateway.ResolveModel(e.ModelID, codexHome)
		fmt.Fprintf(a.Out, "%-28s %-6s %s\n", e.ModelID, backend, e.DisplayName)
	}
	return 0
}

func (a *App) useLiveAgyModels() {
	pool := gateway.NewPool(a.CodexStore, a.Store, a.Storage, nil)
	gateway.AgyModelSource = gateway.CachedAgyModelSource(pool, gateway.DefaultAgyEndpoint, 30*time.Minute)
}

func (a *App) findHealthyCodexAccount() (string, int, bool) {
	if a.CodexStore == nil || !a.CodexStore.Exists() {
		return "", 0, false
	}
	now := a.now()
	gate, gateStatus := a.CodexStore.OAuthGate(now)
	if gateStatus == codex.OAuthPoolStatusDisabled {
		return "", 0, false
	}
	data, err := a.CodexStore.Load()
	if err != nil || len(data.Accounts) == 0 {
		return "", 0, false
	}
	_, _ = a.CodexStore.SyncActiveFromLiveAuth(data, now)
	if a.CodexUsage == nil {
		for _, acct := range data.Accounts {
			if gate.AllowsSeat(acct, now) {
				return acct.DisplayName(), 100, true
			}
		}
		return "", 0, false
	}
	codexRunning := a.codexOps().Inspect().Running()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Check active Codex account first.
	if data.ActiveAccountID != nil {
		for _, acct := range data.Accounts {
			if acct.ID == *data.ActiveAccountID {
				if gate.AllowsSeat(acct, now) {
					if snap, uErr := a.CodexUsage.FetchUsage(ctx, a.CodexStore, acct, codexRunning); uErr == nil && snap.CandidateAvailable() {
						return acct.DisplayName(), snap.MinRemainingPercent(), true
					}
				}
				break
			}
		}
	}
	for _, acct := range data.Accounts {
		if data.ActiveAccountID != nil && acct.ID == *data.ActiveAccountID {
			continue
		}
		if !gate.AllowsSeat(acct, now) {
			continue
		}
		if snap, uErr := a.CodexUsage.FetchUsage(ctx, a.CodexStore, acct, false); uErr == nil && snap.CandidateAvailable() {
			return acct.DisplayName(), snap.MinRemainingPercent(), true
		}
	}
	return "", 0, false
}

func (a *App) activateGatewayFallback(noRelaunch, noAutoContinue bool) (string, []string, bool, error) {
	sPath := a.gatewaySettingsPath("")
	a.useLiveAgyModels()
	cfg, err := gateway.EnableAntigravitySettings(sPath, gateway.DefaultGatewayURL, gateway.DefaultAPIKey, "", a.gatewayCodexHome())
	if err != nil {
		return "", nil, false, err
	}
	if a.Store != nil {
		setGatewayAutoFallback(a.Store.Dir, true)
	}
	if a.Desktop != nil && a.Desktop.Ops == nil {
		_ = a.ensureGatewayLaunchAgent(gateway.DefaultListenAddr, gateway.DefaultAPIKey)
	}
	defaultModel := "gpt-6.3-astra"
	if cfg.Models != nil && cfg.Models.DefaultModelID != "" {
		defaultModel = cfg.Models.DefaultModelID
	}
	resumed, relaunched := a.restartAntigravityLanguageServer(noRelaunch, noAutoContinue, hubModelSpec{})
	return defaultModel, resumed, relaunched, nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
