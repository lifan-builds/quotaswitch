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
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/filelock"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

const (
	defaultOrcaGeminiModel        = gateway.DefaultAgyModel
	defaultOrcaCodexModel         = gateway.DefaultCodexModel
	defaultOrcaEffort             = "high"
	defaultOrcaCodexEffort        = codex.GPTEffort
	codexAutoSpilloverHeadroomPct = 20
	launchLedgerRetention         = 7 * 24 * time.Hour
)

type sessionPoolAttempt struct {
	Pool      string `json:"pool"`
	Agent     string `json:"agent"`
	Eligible  bool   `json:"eligible"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

type sessionDecision struct {
	*SessionRouting
	Sample          *usage.Sample        `json:"sample,omitempty"`
	Alias           string               `json:"account_alias"`
	Bucket          string               `json:"bucket"`
	Five            *int                 `json:"five_hour_pct"`
	Weekly          *int                 `json:"weekly_pct"`
	At              *time.Time           `json:"snapshot_at"`
	ResetAt         *time.Time           `json:"reset_at,omitempty"`
	Decision        string               `json:"decision"`
	Lease           string               `json:"lease_id"`
	Provider        string               `json:"provider,omitempty"`
	Agent           string               `json:"agent,omitempty"`
	Model           string               `json:"model,omitempty"`
	RequestedModel  string               `json:"requested_model,omitempty"`
	RelayBaseURL    string               `json:"relay_base_url,omitempty"`
	CreditUSD       *float64             `json:"credit_remaining_usd,omitempty"`
	CreditUsableUSD *float64             `json:"credit_usable_usd,omitempty"`
	CreditFloorUSD  *float64             `json:"credit_safety_floor_usd,omitempty"`
	CreditExpiry    *time.Time           `json:"credit_expires_at,omitempty"`
	Effort          string               `json:"effort,omitempty"`
	Work            string               `json:"work,omitempty"`
	OrcaArgs        []string             `json:"orca_args,omitempty"`
	Fallback        []sessionPoolAttempt `json:"fallback,omitempty"`
	OrcaExitCode    *int                 `json:"orca_exit_code,omitempty"`
	OrcaResult      any                  `json:"orca_result,omitempty"`
	OrcaError       string               `json:"orca_error,omitempty"`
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
	default:
		return "", false
	}
}

func orcaArgsForSelection(agent, model, effort string) []string {
	return []string{"--agent", agent, "--model", model, "--effort", effort}
}

// The sampler has already resolved the requested model and its windows.
func sessionQuota(row *accountRow, bucket string, now time.Time) (sessionDecision, bool) {
	d := sessionDecision{Alias: safeSessionAlias(row.Alias, row.ID), Bucket: bucket}
	if row.Usage == nil || row.Usage.Stale || row.UsageError != "" {
		return d, false
	}
	s := row.Usage.Sample
	if s == nil || s.SampledAt.After(now) || now.Sub(s.SampledAt) > 2*time.Minute {
		return d, false
	}
	d.Sample = s
	d.At = &s.SampledAt
	d.Five, d.Weekly = s.FiveHour.RemainingPercent, s.Weekly.RemainingPercent
	if !s.Complete() {
		return d, false
	}
	d.ResetAt = s.FiveHour.ResetsAt
	if d.ResetAt == nil || (*d.Weekly < *d.Five && s.Weekly.ResetsAt != nil) {
		d.ResetAt = s.Weekly.ResetsAt
	}
	return d, true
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
			unknown.Sample = d.Sample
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
	if current == nil {
		return nil, unknown
	}
	if current.Plan == "Free" && (ultra == nil || bestUltra < 25) {
		if min(*live.Five, *live.Weekly) > 0 {
			live.Decision = "hold_free"
			return current, live
		}
		live.Decision = "pause"
		return nil, live
	}
	if ultra == nil || (!isPaidAgySessionPlan(current.Plan) && current.Plan != "Free") {
		return nil, unknown
	}
	if bestUltra < usage.LowHeadroomPercent && bestFree >= 20 {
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
	d.printRouting(a.Out)
	renderSample(a.Out, "", d.Sample)
	return code
}

func (a *App) cmdPrepareSession(args []string, running func() int) int {
	fs := a.newFlagSet("ops prepare-session")
	model := fs.String("model", "", "")
	agentFlag := fs.String("agent", "", "")
	effortFlag := fs.String("effort", "", "")
	autoFlag := fs.Bool("auto", false, "")
	workFlag := fs.String("work", "", "")
	category := fs.String("category", "", "")
	complexity := fs.String("complexity", "", "")
	session := fs.String("session", "", "")
	readonly := fs.Bool("readonly", false, "")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}

	var routing *SessionRouting
	if *category != "" || *complexity != "" {
		if *complexity == "" {
			*complexity = "medium"
		}
		switch *complexity {
		case "low", "medium", "high":
		default:
			return a.usageFor("ops prepare-session", "complexity must be low, medium, or high")
		}
		routing = &SessionRouting{Category: *category, Complexity: *complexity, Reason: "explicit_pin"}
	}

	pos := fs.Args()
	action := ""
	if len(pos) > 0 {
		action = pos[0]
	}

	switch action {
	case "confirm", "rollback":
		if len(pos) != 2 || routing != nil || *readonly || *model != "" || *agentFlag != "" || *effortFlag != "" || *autoFlag || *workFlag != "" {
			return a.usageFor("ops prepare-session", "expected confirm or rollback and a lease ID")
		}
		return a.finishAgySessionLease(action, pos[1], *session, running)
	case "launch":
		if *readonly {
			return a.usageFor("ops prepare-session", "prepare-session launch cannot be combined with --readonly")
		}
		if len(pos) < 3 || pos[1] != "--" {
			return a.usageFor("ops prepare-session", "expected `quotaswitch ops prepare-session launch [options] -- <orca command...>`")
		}
		return a.cmdPrepareSessionLaunch(*autoFlag, *agentFlag, *model, *effortFlag, *workFlag, *session, routing, pos[2:], running)
	case "":
	default:
		return a.usageFor("ops prepare-session", "expected confirm, rollback, or launch")
	}

	agent, ok := normalizeOrcaAgent(*agentFlag)
	if !ok {
		return a.usageFor("ops prepare-session", "agent must be antigravity or codex")
	}
	work, ok := normalizeWorkKind(routing.workKind(*workFlag))
	if !ok {
		return a.usageFor("ops prepare-session", "work must be coding, creative, research, coordination, or hard")
	}
	trimmedModel := strings.TrimSpace(*model)
	trimmedEffort := strings.ToLower(strings.TrimSpace(*effortFlag))

	if *autoFlag && (agent != "" || trimmedModel != "") {
		return a.usageFor("ops prepare-session", "cannot combine --auto with an explicit --agent or --model pin")
	}
	if trimmedEffort != "" && trimmedModel == "" && agent == "" && !*autoFlag && routing == nil {
		return a.usageFor("ops prepare-session", "--effort requires --model, --agent, or --auto")
	}

	if *autoFlag || ((*workFlag != "" || routing != nil) && agent == "" && trimmedModel == "") {
		d, fatal, ok := a.prepareAutoSession(work, trimmedEffort, *session, routing, *readonly, running)
		if fatal != 0 {
			return fatal
		}
		if !ok {
			return a.sessionResult(d, 1)
		}
		return a.sessionResult(d, 0)
	}

	if agent == "codex" || codex.IsGPT(trimmedModel) {
		if trimmedModel != "" && !codex.IsGPT(trimmedModel) {
			return a.usageFor("ops prepare-session", "codex requires a GPT model ID")
		}
		d, ok := a.chooseCodexSession("codex_oauth")
		d.SessionRouting, d.Work = routing, work
		if !ok {
			return a.sessionResult(d, 1)
		}
		return a.sessionResult(d, 0)
	}

	chosenModel := trimmedModel
	if chosenModel == "" && agent == "antigravity" {
		chosenModel = defaultOrcaGeminiModel
	}
	bucket := sessionBucket(chosenModel)
	if bucket == "" {
		return a.usageFor("ops prepare-session", "specify a Gemini, Claude or GPT model ID or use --auto")
	}
	if routing != nil && agent == "" {
		agent = "antigravity"
	}
	d, code, ok := a.acquireAgySession(bucket, agent, chosenModel, trimmedEffort, *session, *readonly, false, running)
	d.SessionRouting = routing
	if code != 0 {
		return code
	}
	if !ok {
		return a.sessionResult(d, 1)
	}
	return a.sessionResult(d, 0)
}

func (a *App) finishAgySessionLease(action, leaseID, session string, running func() int) int {
	d, code, errDoc := a.completeAgyLease(action, leaseID, session, running)
	if errDoc != nil {
		return a.errorDoc(1, *errDoc)
	}
	if d.Decision == "switch_failed" {
		return code
	}
	return a.sessionResult(d, code)
}

func (a *App) completeAgyLease(action, leaseID, session string, running func() int) (sessionDecision, int, *ErrorDoc) {
	path := filepath.Join(a.Store.Dir, "session.json")
	if err := os.MkdirAll(a.Store.Dir, 0o700); err != nil {
		return sessionDecision{}, 1, &ErrorDoc{Code: "session_lock", Message: "could not lock session state"}
	}
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return sessionDecision{}, 1, &ErrorDoc{Code: "session_lock", Message: "could not lock session state"}
	}
	defer unlock()

	reg, err := a.Store.Load()
	if err != nil {
		return sessionDecision{}, 1, &ErrorDoc{Code: "registry_error", Message: "could not load accounts"}
	}
	active := a.sessionIdentity(reg)
	if active == "" || (reg.Active != "" && reg.Active != active) {
		return sessionDecision{Decision: "identity_changed"}, 1, nil
	}
	var lease sessionLease
	raw, err := os.ReadFile(path)
	if (err != nil && !errors.Is(err, os.ErrNotExist)) || (err == nil && json.Unmarshal(raw, &lease) != nil) {
		return sessionDecision{}, 1, &ErrorDoc{Code: "lease_error", Message: "could not read session lease"}
	}
	owner := sha256.Sum256([]byte(session))
	held := a.now().Before(lease.Expires)
	d := sessionDecision{Bucket: lease.Bucket, Decision: "lease_lost"}
	if !held || lease.ID != leaseID || lease.Session != owner || lease.Target != active {
		return d, 1, nil
	}
	if action == "rollback" && lease.Previous != active {
		previous := reg.FindByID(lease.Previous)
		if previous == nil || running() != 0 || a.sessionIdentity(reg) != active || !a.now().Before(lease.Expires) {
			return d, 1, nil
		}
		if _, code := a.switchAccount(reg, previous, switchOptions{Target: "cli"}); code != 0 {
			return sessionDecision{Decision: "switch_failed"}, code, nil
		}
		active = lease.Previous
		if a.sessionIdentity(reg) != active {
			return d, 1, nil
		}
	}
	if err := os.Remove(path); err != nil {
		return sessionDecision{}, 1, &ErrorDoc{Code: "lease_error", Message: "could not release lease"}
	}
	d.Alias = safeSessionAlias(reg.FindByID(active).Alias, active)
	d.Decision = action
	return d, 0, nil
}

func (a *App) acquireAgySession(bucket, explicitAgent, model, effort, session string, readonly, preferHealthy bool, running func() int) (sessionDecision, int, bool) {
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
	if !readonly && a.Storage != nil {
		if _, _, err := a.Storage.HealMirror(); err != nil {
			a.warn("could not heal credential mirror: %v", err)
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
	a.enrichUsageFull(rows, model)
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
	if preferHealthy && d.lowHeadroom() {
		d.Decision = "low_headroom"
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

func probeCodexRouting(url string) (gateway.RoutingSummary, bool) {
	var routing gateway.RoutingSummary
	if !nativeCodexGatewayReady(url, 0) {
		return routing, false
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
		return routing, false
	}
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := client.Do(req)
	if err != nil {
		return routing, false
	}
	defer res.Body.Close()
	ok := res.StatusCode == http.StatusOK && json.NewDecoder(res.Body).Decode(&routing) == nil && !routing.HealthWriteFailed
	return routing, ok
}

func codexRoutingHasRelay(routing gateway.RoutingSummary, model string) bool {
	relays := routing.CodexRelays
	if len(relays) == 0 && routing.CodexRelay != nil {
		relays = []gateway.CodexRelayTarget{*routing.CodexRelay}
	}
	for i := range relays {
		if relays[i].SupportsModel(model) {
			return true
		}
	}
	return false
}

func (a *App) chooseCodexSession(successDecision string) (sessionDecision, bool) {
	d, _, ok := a.chooseCodexSessionWithRouting(successDecision, true)
	return d, ok
}

func (a *App) chooseCodexSessionWithRouting(successDecision string, allowRelay bool) (sessionDecision, gateway.RoutingSummary, bool) {
	const model, effort = defaultOrcaCodexModel, defaultOrcaCodexEffort
	d := sessionDecision{
		Bucket:   "codex_oauth",
		Provider: "codex",
		Agent:    "codex",
		Model:    model,
		Effort:   effort,
	}
	if a.CodexStore == nil || !a.CodexStore.Exists() {
		d.Decision = "codex_unavailable"
		return d, gateway.RoutingSummary{}, false
	}
	url := codex.CodexPoolURL(a.gatewayCodexHome())
	if url == "" {
		d.Decision = "codex_unpooled"
		return d, gateway.RoutingSummary{}, false
	}
	liveAuth, err := a.CodexStore.ReadLiveAuth()
	if err != nil || strings.TrimSpace(liveAuth.BearerToken()) == "" {
		d.Decision = "codex_logged_out"
		return d, gateway.RoutingSummary{}, false
	}
	routing, ok := probeCodexRouting(url)
	if !ok {
		d.Decision = "gateway_unavailable"
		return d, gateway.RoutingSummary{}, false
	}
	// Strict 3-tier order: (1) official Codex OAuth -> (2) official OpenAI API credits -> (3) third-party relays.
	d.Decision = "codex_exhausted"
	if routing.OAuthCandidates > 0 {
		d, ok = a.chooseOAuthSeat(d, successDecision)
		if ok {
			return d, routing, true
		}
	}
	if credit := routing.CodexCredit; credit != nil {
		d.Fallback = append(d.Fallback, sessionPoolAttempt{Pool: d.Bucket, Agent: d.Agent, Eligible: true, Reason: d.Decision})
		d.Bucket, d.Provider = "codex_api_credits", "openai-api-key"
		d.Alias, d.CreditUSD, d.CreditExpiry = credit.Account, &credit.RemainingUSD, credit.ExpiresAt
		d.CreditUsableUSD, d.CreditFloorUSD = &credit.UsableUSD, &credit.SafetyFloorUSD
		d.Decision = "fallback_api_credits"
		d.OrcaArgs = orcaArgsForSelection(d.Agent, model, effort)
		d.Fallback = append(d.Fallback, sessionPoolAttempt{Pool: d.Bucket, Agent: d.Agent, Eligible: true, Available: true})
		return d, routing, true
	}
	if !allowRelay {
		return d, routing, false
	}
	relays := routing.CodexRelays
	if len(relays) == 0 && routing.CodexRelay != nil {
		relays = []gateway.CodexRelayTarget{*routing.CodexRelay}
	}
	if len(relays) > 0 {
		var matched *gateway.CodexRelayTarget
		for i := range relays {
			if relays[i].SupportsModel(model) {
				matched = &relays[i]
				break
			}
		}
		if matched == nil {
			d.Decision = "relay_model_unsupported"
			return d, routing, false
		}
		d.Fallback = append(d.Fallback,
			sessionPoolAttempt{Pool: d.Bucket, Agent: d.Agent, Eligible: true, Reason: d.Decision},
			sessionPoolAttempt{Pool: "codex_api_credits", Agent: d.Agent, Eligible: true, Reason: "no_api_credits"},
		)
		d.Bucket, d.Provider = "codex_relay", "codex-relay"
		d.Alias, d.RelayBaseURL = matched.Account, matched.BaseURL
		d.CreditUSD, d.CreditUsableUSD = matched.RemainingUSD, matched.UsableUSD
		floor := matched.SafetyFloorUSD
		d.CreditFloorUSD = &floor
		d.CreditExpiry = matched.ExpiresAt
		d.Decision = "fallback_relay"
		d.Model = model
		d.OrcaArgs = orcaArgsForSelection(d.Agent, model, effort)
		d.Fallback = append(d.Fallback, sessionPoolAttempt{Pool: d.Bucket, Agent: d.Agent, Eligible: true, Available: true})
		return d, routing, true
	}
	return d, routing, false
}

func (a *App) chooseOAuthSeat(d sessionDecision, successDecision string) (sessionDecision, bool) {
	data, err := a.CodexStore.LoadSynced(a.now().UTC())
	if err != nil {
		d.Decision = "codex_unavailable"
		return d, false
	}
	rows := a.buildCodexAccountRows(a.CodexStore, data, a.now().UTC(), true)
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
		if pct <= gateway.CodexSessionReservePct {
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
	d.OrcaArgs = orcaArgsForSelection(d.Agent, d.Model, d.Effort)
	return d, true
}

func (a *App) prepareAutoSession(work, effort, session string, routing *SessionRouting, readonly bool, running func() int) (sessionDecision, int, bool) {
	// Automatic Gemini routing caps effort at high.
	geminiEffort := defaultOrcaEffort
	if effort == "low" || effort == "medium" {
		geminiEffort = effort
	}
	gemini := sessionPoolAttempt{Pool: "gemini", Agent: "antigravity", Eligible: true}
	codexPool := sessionPoolAttempt{Pool: "codex_oauth", Agent: "codex", Eligible: work == "coding" || work == "hard"}
	pools := []sessionPoolAttempt{gemini, codexPool}
	codexFirst, geminiModel := routing.preference(work, a.now())
	if codexFirst {
		pools[0], pools[1] = codexPool, gemini
	}

	codexLastResortQueued := false
	for i := 0; i < len(pools); i++ {
		preferHealthy := i == 0 && pools[1].Eligible
		if !pools[i].Eligible {
			pools[i].Reason = "ineligible_for_" + work
			continue
		}
		var d sessionDecision
		var ready bool
		if pools[i].Agent == "codex" {
			decision := "primary_codex"
			if i > 0 {
				decision = "fallback_codex"
			}
			allowRelay := !preferHealthy
			var rt gateway.RoutingSummary
			d, rt, ready = a.chooseCodexSessionWithRouting(decision, allowRelay)
			if ready && preferHealthy && d.Bucket == "codex_oauth" {
				if d.codexLowHeadroom() {
					d.Decision = "low_headroom"
					ready = false
				} else if rt.OAuthSlotCapacity > 0 && rt.OAuthActiveLoad >= rt.OAuthSlotCapacity {
					d.Decision = "codex_saturated"
					ready = false
				}
			}
			if !ready && preferHealthy && !codexLastResortQueued {
				if d.Decision == "low_headroom" || d.Decision == "codex_saturated" || codexRoutingHasRelay(rt, defaultOrcaCodexModel) {
					codexLastResortQueued = true
					pools = append(pools, sessionPoolAttempt{Pool: pools[i].Pool, Agent: pools[i].Agent, Eligible: true})
				}
			}
		} else {
			var fatal int
			d, fatal, ready = a.acquireAgySession(pools[i].Pool, pools[i].Agent, geminiModel, geminiEffort, session, readonly, preferHealthy, running)
			if fatal != 0 {
				return d, fatal, false
			}
			if ready && i > 0 {
				d.Decision = "fallback_gemini"
			}
			if !ready && preferHealthy && d.Decision == "low_headroom" {
				// Keep a usable low seat as a last resort without taking its lease yet.
				pools = append(pools, sessionPoolAttempt{Pool: pools[i].Pool, Agent: pools[i].Agent, Eligible: true})
			}
		}
		if !ready {
			pools[i].Reason = d.Decision
			if routing != nil {
				routing.Reason += " " + pools[i].Pool + "=" + d.Decision
			}
			continue
		}
		pools[i].Available = true
		d.Work = work
		d.SessionRouting = routing
		if len(d.Fallback) > 0 {
			d.Fallback = append(pools[:i:i], d.Fallback...)
		} else {
			d.Fallback = pools[:i+1]
		}
		return d, 0, true
	}
	return sessionDecision{SessionRouting: routing, Bucket: "auto", Decision: "pause", Work: work, Fallback: pools}, 0, false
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
	if base := filepath.Base(orcaArgs[0]); base == "orca" || base == "orca-ide" {
		orcaArgs = orcaArgs[1:]
		if len(orcaArgs) == 0 {
			return out, "expected an Orca launch command after `--`"
		}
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

func (a *App) cmdPrepareSessionLaunch(autoFlag bool, agentFlag, modelFlag, effortFlag, workFlag, session string, routing *SessionRouting, orcaArgs []string, running func() int) int {
	inspected, errMsg := inspectOrcaLaunchArgs(orcaArgs)
	if errMsg != "" {
		return a.usageFor("ops prepare-session", "%s", errMsg)
	}
	if inspected.hasTerminal {
		return a.usageFor("ops prepare-session", "prepare-session launch cannot route an existing --terminal target")
	}

	mergeOpt := func(aVal, bVal string) (string, bool) {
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
	mergedAgentRaw, ok := mergeOpt(agentFlag, inspected.agent)
	if !ok {
		return a.usageFor("ops prepare-session", "conflicting --agent values between prepare-session and Orca arguments")
	}
	agent, ok := normalizeOrcaAgent(mergedAgentRaw)
	if !ok {
		return a.usageFor("ops prepare-session", "agent must be antigravity or codex")
	}

	mergedModel, ok := mergeOpt(modelFlag, inspected.model)
	if !ok {
		return a.usageFor("ops prepare-session", "conflicting --model values between prepare-session and Orca arguments")
	}
	mergedEffort, ok := mergeOpt(effortFlag, inspected.effort)
	if !ok {
		return a.usageFor("ops prepare-session", "conflicting --effort values between prepare-session and Orca arguments")
	}
	mergedEffort = strings.ToLower(mergedEffort)

	work, ok := normalizeWorkKind(routing.workKind(workFlag))
	if !ok {
		return a.usageFor("ops prepare-session", "work must be coding, creative, research, coordination, or hard")
	}
	if autoFlag && (agent != "" || mergedModel != "") {
		return a.usageFor("ops prepare-session", "cannot combine --auto with an explicit --agent or --model pin")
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
	var ready bool
	var fatal int

	switch {
	case agent == "codex" || codex.IsGPT(mergedModel):
		if mergedModel != "" && !codex.IsGPT(mergedModel) {
			return a.usageFor("ops prepare-session", "codex requires a GPT model ID")
		}
		decision, ready = a.chooseCodexSession("codex_oauth")
		decision.Work = work
	case agent == "antigravity" || mergedModel != "":
		chosenModel := mergedModel
		if chosenModel == "" {
			chosenModel = defaultOrcaGeminiModel
		}
		bucket := sessionBucket(chosenModel)
		if bucket == "" {
			return a.usageFor("ops prepare-session", "expected a Gemini, Claude or GPT model ID")
		}
		decision, fatal, ready = a.acquireAgySession(bucket, "antigravity", chosenModel, mergedEffort, session, false, false, running)
	default:
		decision, fatal, ready = a.prepareAutoSession(work, mergedEffort, session, routing, false, running)
	}
	decision.SessionRouting = routing
	if fatal != 0 {
		return fatal
	}
	if !ready {
		return a.sessionResult(decision, 1)
	}

	if strings.TrimSpace(session) != "" {
		reserved, errDoc := a.recordSessionLaunch(session, sessionLaunchRecord{
			State:     "in_flight",
			Agent:     decision.Agent,
			Bucket:    decision.Bucket,
			UpdatedAt: a.now().UTC(),
		}, true)
		if errDoc != nil || !reserved {
			if decision.Lease != "" {
				if d, leaseCode, leaseErr := a.completeAgyLease("rollback", decision.Lease, session, running); leaseErr != nil {
					a.warn("could not roll back session lease %s: %s", decision.Lease, leaseErr.Message)
				} else if leaseCode != 0 {
					a.warn("could not roll back session lease %s (%s)", decision.Lease, d.Decision)
				}
			}
			if errDoc != nil {
				return a.errorDoc(1, *errDoc)
			}
			return a.sessionResult(sessionDecision{Bucket: decision.Bucket, Decision: "duplicate_session"}, 1)
		}
	}

	finalOrcaArgs := append(append([]string{}, inspected.stripped...), decision.OrcaArgs...)
	// Execute Orca at most once; never fall back to a second pool after Orca is
	// invoked so ambiguous or partial launches cannot cause duplicate job execution.
	stdout, stderr, exitCode, execErr := a.runOrcaCLI(finalOrcaArgs)
	if execErr != nil && exitCode == 0 {
		exitCode = 1
	}

	if strings.TrimSpace(session) != "" {
		state := "succeeded"
		if exitCode != 0 {
			state = "invoked_failed"
		}
		if _, errDoc := a.recordSessionLaunch(session, sessionLaunchRecord{
			State:     state,
			Agent:     decision.Agent,
			Bucket:    decision.Bucket,
			UpdatedAt: a.now().UTC(),
		}, false); errDoc != nil {
			a.warn("could not record session launch state %q: %s", state, errDoc.Message)
		}
	}

	if decision.Lease != "" {
		leaseAction := "confirm"
		if exitCode != 0 && running() == 0 {
			leaseAction = "rollback"
		}
		if d, leaseCode, leaseErr := a.completeAgyLease(leaseAction, decision.Lease, session, running); leaseErr != nil {
			a.warn("could not %s session lease %s: %s", leaseAction, decision.Lease, leaseErr.Message)
		} else if leaseCode != 0 {
			a.warn("could not %s session lease %s (%s)", leaseAction, decision.Lease, d.Decision)
		} else {
			decision.Lease = ""
		}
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
	decision.printRouting(a.Err)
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

func (a *App) recordSessionLaunch(session string, rec sessionLaunchRecord, onlyIfAbsent bool) (bool, *ErrorDoc) {
	path := filepath.Join(a.Store.Dir, "launches.json")
	if err := os.MkdirAll(a.Store.Dir, 0o700); err != nil {
		return false, &ErrorDoc{Code: "session_lock", Message: "could not lock launch ledger"}
	}
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return false, &ErrorDoc{Code: "session_lock", Message: "could not lock launch ledger"}
	}
	defer unlock()

	ledger, err := readLaunchLedger(path)
	if err != nil {
		return false, &ErrorDoc{Code: "lease_error", Message: "could not read launch ledger"}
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
			return false, nil
		}
	}
	ledger.Sessions[key] = rec
	raw, err := json.Marshal(ledger)
	if err != nil || backup.WriteFileAtomic(path, raw, 0o600) != nil {
		return false, &ErrorDoc{Code: "lease_error", Message: "could not persist launch ledger"}
	}
	return true, nil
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
	if a.OrcaExec != nil {
		return a.OrcaExec(args)
	}
	bin := resolveOrcaBinary()
	cmd := exec.Command(bin, args...)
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
