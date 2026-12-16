// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/devin"
	"github.com/lifan-builds/quotaswitch/internal/filelock"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

const (
	defaultOrcaGeminiModel    = "gemini-4-neon"
	defaultOrcaCodexModel     = "gpt-6.3-astra"
	defaultOrcaDevinHardModel = devin.DefaultHardModel
	defaultOrcaEffort         = "high"
	defaultOrcaCodexEffort    = "xhigh"
	codexSessionReservePct    = 1
	devinHardReservePct       = 5
	launchLedgerRetention     = 7 * 24 * time.Hour
)

type sessionPoolAttempt struct {
	Pool      string `json:"pool"`
	Agent     string `json:"agent"`
	Eligible  bool   `json:"eligible"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

type sessionDecision struct {
	Alias              string               `json:"account_alias"`
	Bucket             string               `json:"bucket"`
	Five               *int                 `json:"five_hour_pct"`
	Daily              *int                 `json:"daily_pct,omitempty"`
	Weekly             *int                 `json:"weekly_pct"`
	At                 *time.Time           `json:"snapshot_at"`
	ResetAt            *time.Time           `json:"reset_at,omitempty"`
	Decision           string               `json:"decision"`
	Lease              string               `json:"lease_id"`
	Provider           string               `json:"provider,omitempty"`
	Agent              string               `json:"agent,omitempty"`
	Model              string               `json:"model,omitempty"`
	ModelConfigApplied *bool                `json:"model_config_applied,omitempty"`
	Effort             string               `json:"effort,omitempty"`
	Work               string               `json:"work,omitempty"`
	OrcaArgs           []string             `json:"orca_args,omitempty"`
	Fallback           []sessionPoolAttempt `json:"fallback,omitempty"`
	OrcaExitCode       *int                 `json:"orca_exit_code,omitempty"`
	OrcaResult         any                  `json:"orca_result,omitempty"`
	OrcaError          string               `json:"orca_error,omitempty"`
}

type sessionLease struct {
	ID, Previous, Target, Bucket string
	Session                      [32]byte
	Expires                      time.Time
}

type sessionLaunchRecord struct {
	State     string    `json:"state"`
	Agent     string    `json:"agent"`
	Bucket    string    `json:"bucket"`
	UpdatedAt time.Time `json:"updated_at"`
}

type sessionLaunchLedger struct {
	Sessions map[string]sessionLaunchRecord `json:"sessions"`
}

func safeSessionAlias(alias, fallbackID string) string {
	trimmed := strings.TrimSpace(alias)
	if at := strings.IndexByte(trimmed, '@'); at >= 0 {
		trimmed = trimmed[:at]
	}
	trimmed = strings.Join(strings.Fields(trimmed), "-")
	return registry.SafeAlias(trimmed, fallbackID)
}

func sessionBucket(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	// ACP GPT models share the Claude bucket. Desktop treats GPT as gateway-only.
	switch {
	case strings.HasPrefix(model, "gpt-"), strings.HasPrefix(model, "claude-"):
		return "3p"
	case strings.HasPrefix(model, "gemini-"):
		if g := classifyModelGroupLabel(model); g == "gemini" || g == "argon" {
			return "gemini"
		}
	}
	return ""
}

func normalizeWorkKind(work string) (string, bool) {
	w := strings.ToLower(strings.TrimSpace(work))
	if w == "" {
		return "coding", true
	}
	switch w {
	case "coding", "creative", "research", "coordination", "hard":
		return w, true
	default:
		return "", false
	}
}

func normalizeOrcaAgent(agent string) (string, bool) {
	a := strings.ToLower(strings.TrimSpace(agent))
	switch a {
	case "":
		return "", true
	case "antigravity", "agy":
		return "antigravity", true
	case "codex":
		return "codex", true
	case "devin":
		return "devin", true
	default:
		return "", false
	}
}

func orcaArgsForSelection(agent, model, effort string) []string {
	if agent == "" {
		return nil
	}
	if agent == "devin" {
		// Orca rejects --model and --effort for devin ("Agent devin does not
		// support launch-time model selection. Omit --model to run the model
		// from its own config."). QuotaSwitch applies requested Devin models
		// atomically via ~/.config/devin/config.json (agent.model) + DEVIN_MODEL.
		return []string{"--agent", "devin"}
	}
	args := []string{"--agent", agent}
	if model != "" {
		args = append(args, "--model", model)
		if effort != "" {
			args = append(args, "--effort", effort)
		}
	}
	return args
}

// Rotation ignores Free Claude quota and may use the Argon group. For a
// specific ACP model, rank only the two windows belonging to its bucket.
func sessionQuota(row *accountRow, bucket string, now time.Time) (sessionDecision, bool) {
	d := sessionDecision{Alias: safeSessionAlias(row.Alias, row.ID), Bucket: bucket}
	if !groupDataUsable(row) || row.UsageError != "" {
		return d, false
	}
	at := row.groups.UpdatedAt.UTC()
	if at.After(now) || now.Sub(at) > 2*time.Minute {
		return d, false
	}
	var bindingReset *time.Time
	var bindingPct int
	collectGroup := func(match func(gName usage.Group) bool) bool {
		for _, g := range row.groups.Groups {
			if !match(g) {
				continue
			}
			five, week := groupBucket(g, "5h"), groupBucket(g, "weekly")
			if five == nil || week == nil {
				return false
			}
			if d.Five == nil || five.RemainingPercent < *d.Five {
				v := five.RemainingPercent
				d.Five = &v
			}
			if d.Weekly == nil || week.RemainingPercent < *d.Weekly {
				v := week.RemainingPercent
				d.Weekly = &v
			}
			for _, b := range []*struct {
				pct   int
				reset string
			}{
				{five.RemainingPercent, five.ResetTime},
				{week.RemainingPercent, week.ResetTime},
			} {
				if rst := parseBucketResetTime(b.reset); rst != nil && (bindingReset == nil || b.pct < bindingPct) {
					bindingPct = b.pct
					bindingReset = rst
				}
			}
		}
		return true
	}
	if bucket == "3p" {
		if !collectGroup(isClaudeGroup) {
			return d, false
		}
	} else if bucket == "gemini" {
		if !collectGroup(isGeminiModelsGroup) {
			return d, false
		}
		if d.Five == nil || d.Weekly == nil {
			if !collectGroup(isArgonGroup) {
				return d, false
			}
		}
	}
	d.At = &at
	d.ResetAt = bindingReset
	return d, d.Five != nil && d.Weekly != nil
}

func parseBucketResetTime(raw string) *time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			u := parsed.UTC()
			return &u
		}
	}
	return nil
}

func isPaidAgySessionPlan(plan string) bool {
	switch strings.ToLower(strings.TrimSpace(plan)) {
	case "ultra", "pro", "standard":
		return true
	default:
		return false
	}
}

func chooseSession(rows []accountRow, active, bucket string, now time.Time) (*accountRow, sessionDecision) {
	var ultra, free, current *accountRow
	var primary, fallback, live sessionDecision
	bestUltra, bestFree := -1, -1
	unknown := sessionDecision{Bucket: bucket, Decision: "snapshot_unknown"}
	for i := range rows {
		row := &rows[i]
		d, ok := sessionQuota(row, bucket, now)
		if row.ID == active {
			if !ok {
				return nil, unknown
			}
			current, live = row, d
		}
		if !ok {
			continue
		}
		pct := min(*d.Five, *d.Weekly)
		switch {
		case isPaidAgySessionPlan(row.Plan):
			if pct > bestUltra || (pct == bestUltra && row.ID == active) {
				ultra, primary, bestUltra = row, d, pct
			}
		case row.Plan == "Free":
			if pct > bestFree || (pct == bestFree && row.ID == active) {
				free, fallback, bestFree = row, d, pct
			}
		}
	}
	if current == nil || ultra == nil || (!isPaidAgySessionPlan(current.Plan) && current.Plan != "Free") {
		return nil, unknown
	}
	if current.Plan == "Free" && bestUltra < 25 {
		if min(*live.Five, *live.Weekly) > 0 {
			live.Decision = "hold_free"
			return current, live
		}
		live.Decision = "pause"
		return nil, live
	}
	if bestUltra < 10 && bestFree >= 20 {
		fallback.Decision = "rotate_free"
		return free, fallback
	}
	if bestUltra == 0 {
		primary.Decision = "pause"
		return nil, primary
	}
	primary.Decision = "primary"
	if current.Plan == "Free" {
		primary.Decision = "return_ultra"
	}
	return ultra, primary
}

func (a *App) sessionIdentity(reg *registry.Registry) string {
	live, err := a.Storage.Read()
	if err != nil {
		return ""
	}
	match, err := reg.Match(live.Raw)
	if err != nil || match == nil {
		return ""
	}
	return match.ID
}

func (a *App) sessionResult(d sessionDecision, code int) int {
	if a.JSON {
		return a.emitJSONExit(code, d)
	}
	target := d.Bucket
	if d.Agent != "" {
		target = d.Agent
		if d.Model != "" {
			target += ":" + d.Model
		}
	}
	fmt.Fprintf(a.Out, "%s %s %s %s\n", d.Decision, target, d.Alias, d.Lease)
	return code
}

func (a *App) cmdPrepareSession(args []string, running func() int) int {
	fs := a.newFlagSet("prepare-session")
	model := fs.String("model", "", "")
	agentFlag := fs.String("agent", "", "")
	effortFlag := fs.String("effort", "", "")
	autoFlag := fs.Bool("auto", false, "")
	workFlag := fs.String("work", "", "")
	session := fs.String("session", "", "")
	readonly := fs.Bool("readonly", false, "")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}

	pos := fs.Args()
	action := ""
	if len(pos) > 0 {
		action = pos[0]
	}

	switch action {
	case "confirm", "rollback":
		if len(pos) != 2 || *readonly || *model != "" || *agentFlag != "" || *effortFlag != "" || *autoFlag || *workFlag != "" {
			return a.usageFor("prepare-session", "expected confirm or rollback and a lease ID")
		}
		return a.finishAgySessionLease(action, pos[1], *session, running)
	case "launch":
		if *readonly {
			return a.usageFor("prepare-session", "prepare-session launch cannot be combined with --readonly")
		}
		if len(pos) < 3 || pos[1] != "--" {
			return a.usageFor("prepare-session", "expected `prepare-session launch [options] -- <orca command...>`")
		}
		return a.cmdPrepareSessionLaunch(*autoFlag, *agentFlag, *model, *effortFlag, *workFlag, *session, pos[2:], running)
	case "":
	default:
		return a.usageFor("prepare-session", "expected confirm, rollback, or launch")
	}

	agent, ok := normalizeOrcaAgent(*agentFlag)
	if !ok {
		return a.usageFor("prepare-session", "agent must be antigravity, codex, or devin")
	}
	work, ok := normalizeWorkKind(*workFlag)
	if !ok {
		return a.usageFor("prepare-session", "work must be coding, creative, research, coordination, or hard")
	}
	trimmedModel := strings.TrimSpace(*model)
	trimmedEffort := strings.ToLower(strings.TrimSpace(*effortFlag))

	if *autoFlag && (agent != "" || trimmedModel != "") {
		return a.usageFor("prepare-session", "cannot combine --auto with an explicit --agent or --model pin")
	}
	if agent == "devin" && trimmedEffort != "" {
		return a.usageFor("prepare-session", "devin encodes reasoning effort in --model (e.g. %s); omit --effort", defaultOrcaDevinHardModel)
	}
	if trimmedEffort != "" && trimmedModel == "" && agent == "" && !*autoFlag {
		return a.usageFor("prepare-session", "--effort requires --model, --agent, or --auto")
	}

	// 1. Automatic subscription fallback:
	//    - --work hard: Devin Max (claude-opus-5-5-high) -> Antigravity Gemini -> pooled GPT.
	//    - --work coding: pooled GPT (5H seats preferred, xhigh) -> Antigravity Gemini -> native Devin.
	//    - creative/research/coordination: Antigravity Gemini -> native Devin (never GPT).
	if *autoFlag || (*workFlag != "" && agent == "" && trimmedModel == "") {
		d, _, ok := a.prepareAutoSession(work, *session, *readonly, running)
		if !ok {
			return a.sessionResult(d, 1)
		}
		return a.sessionResult(d, 0)
	}

	// 2. Explicit Devin selection (with optional --model uid/alias or --work hard default).
	if agent == "devin" {
		chosenModel, err := devin.NormalizeModel(trimmedModel)
		if err != nil {
			return a.usageFor("prepare-session", "invalid devin model %q: %v", trimmedModel, err)
		}
		if chosenModel == "" && strings.TrimSpace(*workFlag) != "" && work == "hard" {
			chosenModel = defaultOrcaDevinHardModel
		}
		d, _, ok := a.chooseDevinSession("devin", chosenModel, 0, *readonly)
		if strings.TrimSpace(*workFlag) != "" {
			d.Work = work
		}
		if !ok {
			return a.sessionResult(d, 1)
		}
		return a.sessionResult(d, 0)
	}

	// 3. Explicit pooled Codex OAuth selection.
	if agent == "codex" {
		chosenModel := trimmedModel
		if chosenModel == "" {
			chosenModel = defaultOrcaCodexModel
		}
		if !strings.HasPrefix(strings.ToLower(chosenModel), "gpt-") {
			return a.usageFor("prepare-session", "codex requires a GPT model ID")
		}
		chosenEffort := trimmedEffort
		if chosenEffort == "" {
			chosenEffort = defaultOrcaCodexEffort
		}
		d, ok := a.chooseCodexSession(chosenModel, chosenEffort, "codex_oauth")
		if !ok {
			return a.sessionResult(d, 1)
		}
		return a.sessionResult(d, 0)
	}

	// 4. Antigravity per-bucket session selection (preserves legacy `--model <id>` contract).
	chosenModel := trimmedModel
	if chosenModel == "" && agent == "antigravity" {
		chosenModel = defaultOrcaGeminiModel
	}
	bucket := sessionBucket(chosenModel)
	if bucket == "" {
		return a.usageFor("prepare-session", "expected a Gemini, Claude or GPT model ID (or --agent devin / --auto)")
	}
	d, code, ok := a.acquireAgySession(bucket, agent, chosenModel, trimmedEffort, *session, *readonly, running)
	if code != 0 {
		return code
	}
	if !ok {
		return a.sessionResult(d, 1)
	}
	return a.sessionResult(d, 0)
}

func (a *App) finishAgySessionLease(action, leaseID, session string, running func() int) int {
	d, code, fatal := a.completeAgyLease(action, leaseID, session, running)
	if fatal != 0 {
		return fatal
	}
	return a.sessionResult(d, code)
}

func (a *App) completeAgyLease(action, leaseID, session string, running func() int) (sessionDecision, int, int) {
	path := filepath.Join(a.Store.Dir, "session.json")
	if err := os.MkdirAll(a.Store.Dir, 0o700); err != nil {
		return sessionDecision{}, 1, a.failCode("session_lock", "", "could not lock session state")
	}
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return sessionDecision{}, 1, a.failCode("session_lock", "", "could not lock session state")
	}
	defer unlock()

	reg, err := a.Store.Load()
	if err != nil {
		return sessionDecision{}, 1, a.failCode("registry_error", "", "could not load accounts")
	}
	active := a.sessionIdentity(reg)
	if active == "" || (reg.Active != "" && reg.Active != active) {
		return sessionDecision{Decision: "identity_changed"}, 1, 0
	}
	var lease sessionLease
	raw, err := os.ReadFile(path)
	if (err != nil && !errors.Is(err, os.ErrNotExist)) || (err == nil && json.Unmarshal(raw, &lease) != nil) {
		return sessionDecision{}, 1, a.failCode("lease_error", "", "could not read session lease")
	}
	owner := sha256.Sum256([]byte(session))
	held := a.now().Before(lease.Expires)
	d := sessionDecision{Bucket: lease.Bucket, Decision: "lease_lost"}
	if !held || lease.ID != leaseID || lease.Session != owner || lease.Target != active {
		return d, 1, 0
	}
	if action == "rollback" && lease.Previous != active {
		previous := reg.FindByID(lease.Previous)
		if previous == nil || running() != 0 || a.sessionIdentity(reg) != active || !a.now().Before(lease.Expires) {
			return d, 1, 0
		}
		if _, code := a.switchAccount(reg, previous, switchOptions{Target: "cli"}); code != 0 {
			return sessionDecision{}, 1, code
		}
		active = lease.Previous
		if a.sessionIdentity(reg) != active {
			return d, 1, 0
		}
	}
	if err := os.Remove(path); err != nil {
		return sessionDecision{}, 1, a.failCode("lease_error", "", "could not release lease")
	}
	d.Alias = safeSessionAlias(reg.FindByID(active).Alias, active)
	d.Decision = action
	return d, 0, 0
}

func (a *App) acquireAgySession(bucket, explicitAgent, model, effort, session string, readonly bool, running func() int) (sessionDecision, int, bool) {
	path := filepath.Join(a.Store.Dir, "session.json")
	var unlock func()
	var err error
	if !readonly {
		if err = os.MkdirAll(a.Store.Dir, 0o700); err == nil {
			unlock, err = filelock.Acquire(path + ".lock")
		}
		if err != nil {
			return sessionDecision{}, a.failCode("session_lock", "", "could not lock session state"), false
		}
		defer unlock()
	}
	reg, err := a.Store.Load()
	if err != nil {
		return sessionDecision{}, a.failCode("registry_error", "", "could not load accounts"), false
	}
	if !readonly && a.Storage != nil && a.Storage.InspectMirror().NeedsHeal {
		if healed, _, _ := a.healStorageMirror(reg); healed {
			if reloaded, lErr := a.Store.Load(); lErr == nil {
				reg = reloaded
			}
		}
	}
	active := a.sessionIdentity(reg)
	if active == "" || (reg.Active != "" && reg.Active != active) {
		return sessionDecision{Bucket: bucket, Decision: "identity_changed"}, 0, false
	}
	var lease sessionLease
	if !readonly {
		raw, err := os.ReadFile(path)
		if (err != nil && !errors.Is(err, os.ErrNotExist)) || (err == nil && json.Unmarshal(raw, &lease) != nil) {
			return sessionDecision{}, a.failCode("lease_error", "", "could not read session lease"), false
		}
	}
	if a.now().Before(lease.Expires) {
		return sessionDecision{Bucket: bucket, Decision: "lease_busy"}, 0, false
	}

	rows := a.pickerRows(reg.Accounts, active, nil)
	a.enrichUsageFull(rows)
	target, d := chooseSession(rows, active, bucket, a.now())
	if explicitAgent != "" {
		chosenEffort := effort
		if chosenEffort == "" {
			chosenEffort = defaultOrcaEffort
		}
		d.Provider = "agy"
		d.Agent = "antigravity"
		d.Model = model
		d.Effort = chosenEffort
		d.OrcaArgs = orcaArgsForSelection("antigravity", model, chosenEffort)
	}
	if target == nil {
		return d, 0, false
	}
	if readonly {
		return d, 0, true
	}
	if target.ID != active && running() != 0 {
		d.Decision = "session_busy"
		return d, 0, false
	}
	if a.sessionIdentity(reg) != active {
		d.Decision = "identity_changed"
		return d, 0, false
	}

	owner := sha256.Sum256([]byte(session))
	lease = sessionLease{ID: rand.Text(), Previous: active, Target: target.ID, Bucket: bucket, Session: owner, Expires: a.now().UTC().Add(time.Minute)}
	raw, err := json.Marshal(lease)
	if err != nil || backup.WriteFileAtomic(path, raw, 0o600) != nil {
		return sessionDecision{}, a.failCode("lease_error", "", "could not reserve the session"), false
	}
	if target.ID != active {
		if _, code := a.switchAccount(reg, reg.FindByID(target.ID), switchOptions{Target: "cli", RefreshedToken: target.token}); code != 0 {
			_ = os.Remove(path)
			return sessionDecision{}, code, false
		}
	}
	if a.sessionIdentity(reg) != target.ID || !a.now().Before(lease.Expires) {
		d.Decision = "lease_lost"
		return d, 0, false
	}
	d.Lease = lease.ID
	return d, 0, true
}

func (a *App) chooseDevinSession(successDecision, requestedModel string, minRemainingPct int, readonly bool) (sessionDecision, devin.ModelConfigUpdate, bool) {
	st := a.fetchDevinStatus(true)
	d := sessionDecision{
		Alias:    st.SafeAlias(),
		Bucket:   "devin",
		Provider: "devin",
		Agent:    "devin",
	}
	if requestedModel != "" {
		d.Model = requestedModel
	}
	if !st.UpdatedAt.IsZero() {
		at := st.UpdatedAt.UTC()
		d.At = &at
	}
	if st.Daily != nil {
		v := st.Daily.RemainingPercent
		d.Daily = &v
	}
	if st.Weekly != nil {
		v := st.Weekly.RemainingPercent
		d.Weekly = &v
	}
	if st.ResetsAt != nil {
		rst := st.ResetsAt.UTC()
		d.ResetAt = &rst
	}
	switch st.State {
	case devin.StateMissing:
		d.Decision = "devin_missing"
		return d, devin.ModelConfigUpdate{}, false
	case devin.StateLoggedOut:
		d.Decision = "devin_logged_out"
		return d, devin.ModelConfigUpdate{}, false
	case devin.StateStale:
		d.Decision = "devin_stale"
		return d, devin.ModelConfigUpdate{}, false
	case devin.StateExhausted:
		d.Decision = "devin_exhausted"
		return d, devin.ModelConfigUpdate{}, false
	case devin.StateUsable:
		if st.OverageBlocked {
			d.Decision = "devin_exhausted"
			return d, devin.ModelConfigUpdate{}, false
		}
		if !st.Usable || st.RemainingPercent == nil || *st.RemainingPercent <= 0 {
			d.Decision = "devin_unavailable"
			return d, devin.ModelConfigUpdate{}, false
		}
		if minRemainingPct > 0 && (*st.RemainingPercent <= minRemainingPct || (st.Weekly != nil && st.Weekly.RemainingPercent <= minRemainingPct)) {
			d.Decision = "devin_low_headroom"
			return d, devin.ModelConfigUpdate{}, false
		}
		var upd devin.ModelConfigUpdate
		if requestedModel != "" {
			if readonly {
				applied := false
				d.ModelConfigApplied = &applied
			} else {
				var err error
				upd, err = devin.SetConfiguredModel(a.devinConfigPath(), requestedModel)
				if err != nil {
					d.Decision = "devin_config_error"
					return d, devin.ModelConfigUpdate{}, false
				}
				applied := true
				d.ModelConfigApplied = &applied
			}
		}
		d.Decision = successDecision
		d.OrcaArgs = orcaArgsForSelection("devin", requestedModel, "")
		return d, upd, true
	default:
		d.Decision = "devin_unavailable"
		return d, devin.ModelConfigUpdate{}, false
	}
}

func (a *App) probeLoopbackGatewayOAuth() (bool, string) {
	listen := strings.TrimSpace(a.GatewayListenAddr)
	if listen == "" {
		sPath := a.gatewaySettingsPath("")
		listen = gateway.DefaultListenAddr
		if s, err := gateway.LoadAntigravitySettings(sPath); err == nil && s.Gateway != nil && s.Gateway.Enabled {
			if custom := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s.Gateway.URL), "http://"), "https://"); custom != "" {
				listen = strings.TrimRight(custom, "/")
			}
		}
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return false, "gateway_non_loopback"
	}
	url := "http://" + listen
	if !nativeCodexGatewayReady(url, 0) {
		return false, "gateway_down"
	}
	key := os.Getenv("QUOTASWITCH_GATEWAY_API_KEY")
	if key == "" {
		key = gateway.DefaultAPIKey
	}
	client := http.Client{
		Timeout:       2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequest(http.MethodGet, url+"/v1/routing", nil)
	if err != nil {
		return false, "gateway_probe_error"
	}
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := client.Do(req)
	if err != nil {
		return false, "gateway_routing_unreachable"
	}
	defer res.Body.Close()
	var routing gateway.RoutingSummary
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&routing) != nil {
		return false, "gateway_auth_failed"
	}
	if routing.HealthWriteFailed {
		return false, "gateway_health_write_failed"
	}
	if routing.OAuthCandidates <= 0 {
		return false, "gateway_no_oauth_candidates"
	}
	return true, ""
}

// chooseCodexSession verifies that Orca's native Codex pool is active on loopback,
// backed by a live local OAuth login (never an API key), and that at least one
// ChatGPT OAuth subscription seat has fresh headroom above the 1% reserve.
// Seats with an active 5-hour rolling window are strictly preferred over
// weekly-only seats; API credit grants and Devin are never counted.
func (a *App) chooseCodexSession(model, effort, successDecision string) (sessionDecision, bool) {
	d := sessionDecision{
		Bucket:   "codex_oauth",
		Provider: "codex",
		Agent:    "codex",
		Model:    model,
		Effort:   effort,
	}
	if a.CodexStore == nil || !a.CodexStore.Exists() {
		d.Decision = "codex_unavailable"
		return d, false
	}
	codexHome := a.gatewayCodexHome()
	if !codex.CodexPoolEnabled(codexHome) {
		d.Decision = "codex_unpooled"
		return d, false
	}
	liveAuth, err := a.CodexStore.ReadLiveAuth()
	if err != nil || liveAuth == nil || liveAuth.Tokens == nil || strings.TrimSpace(liveAuth.Tokens.AccessToken) == "" {
		d.Decision = "codex_logged_out"
		return d, false
	}
	if ok, _ := a.probeLoopbackGatewayOAuth(); !ok {
		d.Decision = "gateway_unavailable"
		return d, false
	}
	data, err := a.CodexStore.Load()
	if err != nil {
		d.Decision = "codex_unavailable"
		return d, false
	}
	syncNow := a.now().UTC()
	_, _ = a.CodexStore.SyncActiveFromLiveAuth(data, syncNow)
	rows := a.buildCodexAccountRows(a.CodexStore, data, syncNow, true)
	now := a.now().UTC()

	var best *accountRow
	bestHasFiveHour := false
	bestPct := -1
	sawSeat := false
	sawExhausted := false
	for i := range rows {
		row := &rows[i]
		if row.AuthMethod != codex.AuthModeChatGPT {
			continue
		}
		sawSeat = true
		if row.UsageError != "" || row.Usage == nil || row.Usage.Stale || (row.Usage.FiveHour == nil && row.Usage.Weekly == nil) {
			continue
		}
		if !row.Usage.UpdatedAt.IsZero() && (row.Usage.UpdatedAt.After(now.Add(5*time.Second)) || now.Sub(row.Usage.UpdatedAt) > 2*time.Minute) {
			continue
		}
		hasFiveHour := row.Usage.FiveHour != nil
		var pct int
		switch {
		case row.Usage.FiveHour != nil && row.Usage.Weekly != nil:
			pct = min(row.Usage.FiveHour.RemainingPercent, row.Usage.Weekly.RemainingPercent)
		case row.Usage.FiveHour != nil:
			pct = row.Usage.FiveHour.RemainingPercent
		default:
			pct = row.Usage.Weekly.RemainingPercent
		}
		if pct <= codexSessionReservePct {
			sawExhausted = true
			continue
		}
		if best == nil ||
			(hasFiveHour && !bestHasFiveHour) ||
			(hasFiveHour == bestHasFiveHour && (pct > bestPct || (pct == bestPct && row.Active))) {
			best = row
			bestHasFiveHour = hasFiveHour
			bestPct = pct
		}
	}
	if best == nil {
		switch {
		case !sawSeat:
			d.Decision = "codex_unavailable"
		case sawExhausted:
			d.Decision = "codex_exhausted"
		default:
			d.Decision = "codex_snapshot_unknown"
		}
		return d, false
	}
	if best.Usage.FiveHour != nil {
		five := best.Usage.FiveHour.RemainingPercent
		d.Five = &five
	}
	if best.Usage.Weekly != nil {
		week := best.Usage.Weekly.RemainingPercent
		d.Weekly = &week
	}
	at := best.Usage.UpdatedAt.UTC()
	if at.IsZero() {
		at = now
	}
	var resetAt *time.Time
	if best.Usage.FiveHour != nil && best.Usage.FiveHour.ResetsAt != nil &&
		(best.Usage.Weekly == nil || best.Usage.Weekly.ResetsAt == nil || best.Usage.FiveHour.RemainingPercent <= best.Usage.Weekly.RemainingPercent) {
		t := best.Usage.FiveHour.ResetsAt.UTC()
		resetAt = &t
	} else if best.Usage.Weekly != nil && best.Usage.Weekly.ResetsAt != nil {
		t := best.Usage.Weekly.ResetsAt.UTC()
		resetAt = &t
	}
	d.Alias = safeSessionAlias(best.Alias, best.ID)
	d.At = &at
	d.ResetAt = resetAt
	d.Decision = successDecision
	d.OrcaArgs = orcaArgsForSelection("codex", model, effort)
	return d, true
}

func (a *App) prepareAutoSession(work, session string, readonly bool, running func() int) (sessionDecision, devin.ModelConfigUpdate, bool) {
	trace := make([]sessionPoolAttempt, 0, 3)

	switch work {
	case "hard":
		// Hard-task routing: prefer Devin Max (claude-opus-5-5-high) while
		// weekly subscription headroom is healthy above reserve (zero paid
		// overage), falling back to Antigravity Gemini -> pooled Codex OAuth.
		devinDecision, devinUpd, devinOK := a.chooseDevinSession("primary_devin", defaultOrcaDevinHardModel, devinHardReservePct, readonly)
		if devinOK {
			trace = append(trace, sessionPoolAttempt{Pool: "devin", Agent: "devin", Eligible: true, Available: true})
			devinDecision.Work = work
			devinDecision.Fallback = trace
			return devinDecision, devinUpd, true
		}
		trace = append(trace, sessionPoolAttempt{
			Pool:      "devin",
			Agent:     "devin",
			Eligible:  true,
			Available: false,
			Reason:    devinDecision.Decision,
		})

		agyDecision, code, ok := a.acquireAgySession("gemini", "antigravity", defaultOrcaGeminiModel, defaultOrcaEffort, session, readonly, running)
		if code == 0 && ok {
			trace = append(trace, sessionPoolAttempt{Pool: "gemini", Agent: "antigravity", Eligible: true, Available: true})
			agyDecision.Decision = "fallback_gemini"
			agyDecision.Work = work
			agyDecision.Fallback = trace
			return agyDecision, devin.ModelConfigUpdate{}, true
		}
		agyReason := agyDecision.Decision
		if agyReason == "" {
			agyReason = "unavailable"
		}
		trace = append(trace, sessionPoolAttempt{Pool: "gemini", Agent: "antigravity", Eligible: true, Available: false, Reason: agyReason})

		codexDecision, codexOK := a.chooseCodexSession(defaultOrcaCodexModel, defaultOrcaCodexEffort, "fallback_codex")
		if codexOK {
			trace = append(trace, sessionPoolAttempt{Pool: "codex_oauth", Agent: "codex", Eligible: true, Available: true})
			codexDecision.Work = work
			codexDecision.Fallback = trace
			return codexDecision, devin.ModelConfigUpdate{}, true
		}
		trace = append(trace, sessionPoolAttempt{
			Pool:      "codex_oauth",
			Agent:     "codex",
			Eligible:  true,
			Available: false,
			Reason:    codexDecision.Decision,
		})

		return sessionDecision{
			Bucket:   "auto",
			Decision: "pause",
			Work:     work,
			Fallback: trace,
		}, devin.ModelConfigUpdate{}, false

	case "coding":
		// Coding routing: prefer pooled Codex OAuth (gpt-6.3-astra xhigh,
		// preferring 5H-limited seats), falling back to Antigravity Gemini -> native Devin.
		codexDecision, codexOK := a.chooseCodexSession(defaultOrcaCodexModel, defaultOrcaCodexEffort, "primary_codex")
		if codexOK {
			trace = append(trace, sessionPoolAttempt{Pool: "codex_oauth", Agent: "codex", Eligible: true, Available: true})
			codexDecision.Work = work
			codexDecision.Fallback = trace
			return codexDecision, devin.ModelConfigUpdate{}, true
		}
		trace = append(trace, sessionPoolAttempt{
			Pool:      "codex_oauth",
			Agent:     "codex",
			Eligible:  true,
			Available: false,
			Reason:    codexDecision.Decision,
		})

		agyDecision, code, ok := a.acquireAgySession("gemini", "antigravity", defaultOrcaGeminiModel, defaultOrcaEffort, session, readonly, running)
		if code == 0 && ok {
			trace = append(trace, sessionPoolAttempt{Pool: "gemini", Agent: "antigravity", Eligible: true, Available: true})
			agyDecision.Decision = "fallback_gemini"
			agyDecision.Work = work
			agyDecision.Fallback = trace
			return agyDecision, devin.ModelConfigUpdate{}, true
		}
		agyReason := agyDecision.Decision
		if agyReason == "" {
			agyReason = "unavailable"
		}
		trace = append(trace, sessionPoolAttempt{Pool: "gemini", Agent: "antigravity", Eligible: true, Available: false, Reason: agyReason})

	default:
		// Creative, research, and coordination routing: Antigravity Gemini first,
		// skipping pooled GPT -> native Devin.
		agyDecision, code, ok := a.acquireAgySession("gemini", "antigravity", defaultOrcaGeminiModel, defaultOrcaEffort, session, readonly, running)
		if code == 0 && ok {
			trace = append(trace, sessionPoolAttempt{Pool: "gemini", Agent: "antigravity", Eligible: true, Available: true})
			agyDecision.Work = work
			agyDecision.Fallback = trace
			return agyDecision, devin.ModelConfigUpdate{}, true
		}
		agyReason := agyDecision.Decision
		if agyReason == "" {
			agyReason = "unavailable"
		}
		trace = append(trace, sessionPoolAttempt{Pool: "gemini", Agent: "antigravity", Eligible: true, Available: false, Reason: agyReason})

		trace = append(trace, sessionPoolAttempt{
			Pool:      "codex_oauth",
			Agent:     "codex",
			Eligible:  false,
			Available: false,
			Reason:    "ineligible_for_" + work,
		})
	}

	// Final fallback: native Devin (`devin` subscription pool, preserving configured model).
	devinDecision, devinUpd, devinOK := a.chooseDevinSession("fallback_devin", "", 0, readonly)
	if devinOK {
		trace = append(trace, sessionPoolAttempt{Pool: "devin", Agent: "devin", Eligible: true, Available: true})
		devinDecision.Work = work
		devinDecision.Fallback = trace
		return devinDecision, devinUpd, true
	}
	trace = append(trace, sessionPoolAttempt{
		Pool:      "devin",
		Agent:     "devin",
		Eligible:  true,
		Available: false,
		Reason:    devinDecision.Decision,
	})

	return sessionDecision{
		Bucket:   "auto",
		Decision: "pause",
		Work:     work,
		Fallback: trace,
	}, devin.ModelConfigUpdate{}, false
}

type parsedOrcaLaunchArgs struct {
	agent       string
	model       string
	effort      string
	hasTerminal bool
	stripped    []string
}

func inspectOrcaLaunchArgs(orcaArgs []string) (parsedOrcaLaunchArgs, string) {
	var out parsedOrcaLaunchArgs
	if len(orcaArgs) == 0 {
		return out, "expected an Orca launch command after `--`"
	}
	isSupported := (len(orcaArgs) >= 2 && orcaArgs[0] == "orchestration" && orcaArgs[1] == "worker-start") ||
		(len(orcaArgs) >= 2 && orcaArgs[0] == "agent" && orcaArgs[1] == "launch") ||
		(len(orcaArgs) >= 2 && orcaArgs[0] == "worktree" && orcaArgs[1] == "create")
	if !isSupported {
		return out, "prepare-session launch supports Orca 'orchestration worker-start', 'agent launch', or 'worktree create'"
	}

	stripped := make([]string, 0, len(orcaArgs))
	for i := 0; i < len(orcaArgs); i++ {
		arg := orcaArgs[i]
		if arg == "--terminal" || strings.HasPrefix(arg, "--terminal=") {
			out.hasTerminal = true
			stripped = append(stripped, arg)
			continue
		}
		readFlag := func(name string) (string, bool, string) {
			if arg == name {
				if i+1 >= len(orcaArgs) {
					return "", true, fmt.Sprintf("missing value for %s in Orca arguments", name)
				}
				i++
				return orcaArgs[i], true, ""
			}
			prefix := name + "="
			if strings.HasPrefix(arg, prefix) {
				return strings.TrimPrefix(arg, prefix), true, ""
			}
			return "", false, ""
		}
		if val, matched, errMsg := readFlag("--agent"); matched {
			if errMsg != "" {
				return out, errMsg
			}
			out.agent = val
			continue
		}
		if val, matched, errMsg := readFlag("--model"); matched {
			if errMsg != "" {
				return out, errMsg
			}
			out.model = val
			continue
		}
		if val, matched, errMsg := readFlag("--effort"); matched {
			if errMsg != "" {
				return out, errMsg
			}
			out.effort = val
			continue
		}
		stripped = append(stripped, arg)
	}
	out.stripped = stripped
	return out, ""
}

func (a *App) cmdPrepareSessionLaunch(autoFlag bool, agentFlag, modelFlag, effortFlag, workFlag, session string, orcaArgs []string, running func() int) int {
	inspected, errMsg := inspectOrcaLaunchArgs(orcaArgs)
	if errMsg != "" {
		return a.usageFor("prepare-session", "%s", errMsg)
	}
	if inspected.hasTerminal {
		return a.usageFor("prepare-session", "prepare-session launch cannot route an existing --terminal target")
	}

	mergeOpt := func(label, aVal, bVal string) (string, bool) {
		aVal = strings.TrimSpace(aVal)
		bVal = strings.TrimSpace(bVal)
		if aVal != "" && bVal != "" && !strings.EqualFold(aVal, bVal) {
			return "", false
		}
		if aVal != "" {
			return aVal, true
		}
		return bVal, true
	}
	mergedAgentRaw, ok := mergeOpt("--agent", agentFlag, inspected.agent)
	if !ok {
		return a.usageFor("prepare-session", "conflicting --agent values between prepare-session and Orca arguments")
	}
	agent, ok := normalizeOrcaAgent(mergedAgentRaw)
	if !ok {
		return a.usageFor("prepare-session", "agent must be antigravity, codex, or devin")
	}

	modelA, modelB := modelFlag, inspected.model
	if agent == "devin" {
		if strings.TrimSpace(modelA) != "" {
			normA, err := devin.NormalizeModel(modelA)
			if err != nil {
				return a.usageFor("prepare-session", "invalid devin model %q: %v", modelA, err)
			}
			modelA = normA
		}
		if strings.TrimSpace(modelB) != "" {
			normB, err := devin.NormalizeModel(modelB)
			if err != nil {
				return a.usageFor("prepare-session", "invalid devin model %q: %v", modelB, err)
			}
			modelB = normB
		}
	}
	mergedModel, ok := mergeOpt("--model", modelA, modelB)
	if !ok {
		return a.usageFor("prepare-session", "conflicting --model values between prepare-session and Orca arguments")
	}
	mergedEffort, ok := mergeOpt("--effort", effortFlag, inspected.effort)
	if !ok {
		return a.usageFor("prepare-session", "conflicting --effort values between prepare-session and Orca arguments")
	}
	mergedEffort = strings.ToLower(mergedEffort)

	work, ok := normalizeWorkKind(workFlag)
	if !ok {
		return a.usageFor("prepare-session", "work must be coding, creative, research, coordination, or hard")
	}
	if autoFlag && (agent != "" || mergedModel != "") {
		return a.usageFor("prepare-session", "cannot combine --auto with an explicit --agent or --model pin")
	}
	if agent == "devin" && mergedEffort != "" {
		return a.usageFor("prepare-session", "devin encodes reasoning effort in --model (e.g. %s); omit --effort", defaultOrcaDevinHardModel)
	}

	// Prevent duplicate job execution for the same session ID before mutating
	// credentials or spawning an Orca worker.
	if strings.TrimSpace(session) != "" {
		dup, fatal := a.checkSessionAlreadyLaunched(session)
		if fatal != 0 {
			return fatal
		}
		if dup {
			return a.sessionResult(sessionDecision{Decision: "duplicate_session"}, 1)
		}
	}

	var decision sessionDecision
	var devinUpd devin.ModelConfigUpdate
	var ready bool

	switch {
	case agent == "devin":
		chosenModel := mergedModel
		if chosenModel == "" && strings.TrimSpace(workFlag) != "" && work == "hard" {
			chosenModel = defaultOrcaDevinHardModel
		}
		decision, devinUpd, ready = a.chooseDevinSession("devin", chosenModel, 0, false)
		if strings.TrimSpace(workFlag) != "" {
			decision.Work = work
		}
	case agent == "codex":
		chosenModel := mergedModel
		if chosenModel == "" {
			chosenModel = defaultOrcaCodexModel
		}
		if !strings.HasPrefix(strings.ToLower(chosenModel), "gpt-") {
			return a.usageFor("prepare-session", "codex requires a GPT model ID")
		}
		chosenEffort := mergedEffort
		if chosenEffort == "" {
			chosenEffort = defaultOrcaCodexEffort
		}
		decision, ready = a.chooseCodexSession(chosenModel, chosenEffort, "codex_oauth")
	case agent == "antigravity" || mergedModel != "":
		chosenModel := mergedModel
		if chosenModel == "" {
			chosenModel = defaultOrcaGeminiModel
		}
		bucket := sessionBucket(chosenModel)
		if bucket == "" {
			return a.usageFor("prepare-session", "expected a Gemini, Claude or GPT model ID")
		}
		var fatal int
		decision, fatal, ready = a.acquireAgySession(bucket, "antigravity", chosenModel, mergedEffort, session, false, running)
		if fatal != 0 {
			return fatal
		}
	default:
		// Eligible new Orca launch with no explicit agent or model pin: run
		// automatic subscription fallback.
		decision, devinUpd, ready = a.prepareAutoSession(work, session, false, running)
	}

	if !ready {
		return a.sessionResult(decision, 1)
	}

	if strings.TrimSpace(session) != "" {
		reserved, fatal := a.recordSessionLaunch(session, sessionLaunchRecord{
			State:     "in_flight",
			Agent:     decision.Agent,
			Bucket:    decision.Bucket,
			UpdatedAt: a.now().UTC(),
		}, true)
		if fatal != 0 {
			if decision.Lease != "" {
				_, _, _ = a.completeAgyLease("rollback", decision.Lease, session, running)
			}
			_ = devin.RestoreConfiguredModel(devinUpd)
			return fatal
		}
		if !reserved {
			if decision.Lease != "" {
				_, _, _ = a.completeAgyLease("rollback", decision.Lease, session, running)
			}
			_ = devin.RestoreConfiguredModel(devinUpd)
			return a.sessionResult(sessionDecision{Bucket: decision.Bucket, Decision: "duplicate_session"}, 1)
		}
	}

	finalOrcaArgs := append(append([]string{}, inspected.stripped...), decision.OrcaArgs...)
	var extraEnv []string
	if decision.Agent == "devin" && decision.Model != "" {
		extraEnv = append(extraEnv, devin.EnvModel+"="+decision.Model)
	}
	// Execute Orca at most once; never fall back to a second pool after Orca is
	// invoked so ambiguous or partial launches cannot cause duplicate job execution.
	stdout, stderr, exitCode, execErr := a.runOrcaCLIWithEnv(finalOrcaArgs, extraEnv)
	if execErr != nil && exitCode == 0 {
		exitCode = 1
	}

	if strings.TrimSpace(session) != "" {
		state := "succeeded"
		if exitCode != 0 {
			state = "invoked_failed"
		}
		_, _ = a.recordSessionLaunch(session, sessionLaunchRecord{
			State:     state,
			Agent:     decision.Agent,
			Bucket:    decision.Bucket,
			UpdatedAt: a.now().UTC(),
		}, false)
	}

	if decision.Lease != "" {
		leaseAction := "confirm"
		if exitCode != 0 && running() == 0 {
			leaseAction = "rollback"
		}
		if _, leaseCode, _ := a.completeAgyLease(leaseAction, decision.Lease, session, running); leaseCode == 0 {
			decision.Lease = ""
		}
	}
	if exitCode != 0 && devinUpd.Changed {
		_ = devin.RestoreConfiguredModel(devinUpd)
	}

	decision.OrcaExitCode = &exitCode
	var parsed any
	if trimmed := strings.TrimSpace(stdout); trimmed != "" && json.Unmarshal([]byte(trimmed), &parsed) == nil {
		decision.OrcaResult = parsed
	}
	if exitCode != 0 {
		errDetail := strings.TrimSpace(stderr)
		if errDetail == "" && execErr != nil {
			errDetail = execErr.Error()
		}
		decision.OrcaError = errDetail
	}

	if a.JSON {
		if exitCode != 0 {
			return a.emitJSONExit(1, decision)
		}
		return a.emitJSONExit(0, decision)
	}
	if stdout != "" {
		fmt.Fprint(a.Out, stdout)
		if !strings.HasSuffix(stdout, "\n") {
			fmt.Fprintln(a.Out)
		}
	}
	if stderr != "" {
		fmt.Fprint(a.Err, stderr)
		if !strings.HasSuffix(stderr, "\n") {
			fmt.Fprintln(a.Err)
		}
	}
	if exitCode != 0 {
		return 1
	}
	return 0
}

func sessionHashHex(session string) string {
	sum := sha256.Sum256([]byte(session))
	return hex.EncodeToString(sum[:])
}

func (a *App) checkSessionAlreadyLaunched(session string) (bool, int) {
	path := filepath.Join(a.Store.Dir, "launches.json")
	if err := os.MkdirAll(a.Store.Dir, 0o700); err != nil {
		return false, a.failCode("session_lock", "", "could not lock launch ledger")
	}
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return false, a.failCode("session_lock", "", "could not lock launch ledger")
	}
	defer unlock()

	ledger, err := readLaunchLedger(path)
	if err != nil {
		return false, a.failCode("lease_error", "", "could not read launch ledger")
	}
	key := sessionHashHex(session)
	rec, exists := ledger.Sessions[key]
	if !exists {
		return false, 0
	}
	if a.now().UTC().Sub(rec.UpdatedAt) > launchLedgerRetention {
		return false, 0
	}
	return true, 0
}

func (a *App) recordSessionLaunch(session string, rec sessionLaunchRecord, onlyIfAbsent bool) (bool, int) {
	path := filepath.Join(a.Store.Dir, "launches.json")
	if err := os.MkdirAll(a.Store.Dir, 0o700); err != nil {
		return false, a.failCode("session_lock", "", "could not lock launch ledger")
	}
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return false, a.failCode("session_lock", "", "could not lock launch ledger")
	}
	defer unlock()

	ledger, err := readLaunchLedger(path)
	if err != nil {
		return false, a.failCode("lease_error", "", "could not read launch ledger")
	}
	now := a.now().UTC()
	for k, existing := range ledger.Sessions {
		if now.Sub(existing.UpdatedAt) > launchLedgerRetention {
			delete(ledger.Sessions, k)
		}
	}
	key := sessionHashHex(session)
	if onlyIfAbsent {
		if _, exists := ledger.Sessions[key]; exists {
			return false, 0
		}
	}
	ledger.Sessions[key] = rec
	raw, err := json.Marshal(ledger)
	if err != nil || backup.WriteFileAtomic(path, raw, 0o600) != nil {
		return false, a.failCode("lease_error", "", "could not persist launch ledger")
	}
	return true, 0
}

func readLaunchLedger(path string) (sessionLaunchLedger, error) {
	ledger := sessionLaunchLedger{Sessions: map[string]sessionLaunchRecord{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ledger, nil
	}
	if err != nil {
		return ledger, err
	}
	if err := json.Unmarshal(raw, &ledger); err != nil {
		return ledger, err
	}
	if ledger.Sessions == nil {
		ledger.Sessions = map[string]sessionLaunchRecord{}
	}
	return ledger, nil
}

func resolveOrcaBinary() string {
	if cmd := strings.TrimSpace(os.Getenv("ORCA_CLI_COMMAND")); cmd != "" {
		return cmd
	}
	if strings.TrimSpace(os.Getenv("ORCA_DEV_REPO_ROOT")) != "" {
		return "orca-dev"
	}
	if runtime.GOOS == "linux" && strings.TrimSpace(os.Getenv("ORCA_TERMINAL_HANDLE")) == "" {
		return "orca-ide"
	}
	if found, err := exec.LookPath("orca"); err == nil && found != "" {
		return found
	}
	if runtime.GOOS == "darwin" {
		const macBundleCLI = "/Applications/Orca.app/Contents/Resources/bin/orca"
		if info, err := os.Stat(macBundleCLI); err == nil && !info.IsDir() {
			return macBundleCLI
		}
	}
	return "orca"
}

func (a *App) runOrcaCLI(args []string) (string, string, int, error) {
	return a.runOrcaCLIWithEnv(args, nil)
}

func (a *App) runOrcaCLIWithEnv(args, extraEnv []string) (string, string, int, error) {
	if a.OrcaExec != nil {
		return a.OrcaExec(args)
	}
	bin := resolveOrcaBinary()
	cmd := exec.Command(bin, args...)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = 1
		}
	}
	return outBuf.String(), errBuf.String(), code, err
}
