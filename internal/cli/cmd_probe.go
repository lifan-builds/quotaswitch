// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/probe"
)

func (a *App) cmdProbe(args []string) int {
	fs := a.newFlagSet("ops probe")
	baseURLFlag := fs.String("base-url", "", "OpenAI-compatible API base URL (e.g. http://127.0.0.1:18455/v1)")
	profileFlag := fs.String("profile", "", "stored Codex account or relay alias/ID to probe")
	modelFlag := fs.String("model", "", "claimed model ID to verify")
	apiKeyStdin := fs.Bool("api-key-stdin", false, "read API key from stdin")
	apiKeyEnv := fs.String("api-key-env", "", "read API key from the named environment variable")
	apiKeyDirect := fs.String("api-key", "", "API key (prefer --api-key-env or --api-key-stdin)")
	wireAPIFlag := fs.String("wire-api", "", "API wire format: chat_completions (default) or responses")
	roundsFlag := fs.Int("rounds", probe.DefaultRounds, "random-integer sample rounds (default 3)")
	samplesFlag := fs.Int("samples", probe.DefaultSamplesPerRound, "random integers requested per round in 1..355 (default 300)")
	tokenizerFlag := fs.Bool("tokenizer", false, "run deterministic 12-call tokenizer usage probe")
	tokenizerProbesFlag := fs.Int("tokenizer-probes", probe.DefaultTokenizerProbes, "number of deterministic tokenizer probe texts (default 12)")
	tokenizerOnlyFlag := fs.Bool("tokenizer-only", false, "run only the tokenizer usage probe (skip random-integer rounds)")
	refFlag := fs.String("reference", "", "merge custom reference bank JSON over the built-in bank")
	refOnlyFlag := fs.String("reference-only", "", "use only this custom reference bank JSON (replaces built-in bank)")
	refSaveFlag := fs.String("reference-save", "", "save the probed endpoint distribution to a reference JSON file")
	benchmarkFlag := fs.Bool("benchmark", false, "include a Markdown benchmark table in output")
	dryRunFlag := fs.Bool("dry-run", false, "validate target, lock guards, and planned calls without network traffic")
	forceFlag := fs.Bool("force", false, "override locked/cooldown Codex OAuth account guard")
	timeoutFlag := fs.Duration("timeout", probe.DefaultTimeout, "per-request HTTP timeout")
	var headerFlags stringSliceFlag
	fs.Var(&headerFlags, "header", "extra HTTP header in 'Name: Value' format (repeatable)")

	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}

	profileQuery := strings.TrimSpace(*profileFlag)
	if fs.NArg() > 1 {
		return a.usageFor("ops probe", "probe accepts at most one positional <profile>")
	}
	if fs.NArg() == 1 {
		if profileQuery != "" {
			return a.usageFor("ops probe", "specify profile either positionally or via --profile, not both")
		}
		profileQuery = strings.TrimSpace(fs.Arg(0))
	}

	baseURL := strings.TrimSpace(*baseURLFlag)
	if baseURL == "" && profileQuery == "" {
		return a.usageFor("ops probe", "specify --base-url <url> or --profile <alias>")
	}
	if baseURL != "" && profileQuery != "" {
		return a.usageFor("ops probe", "specify either --base-url or --profile, not both")
	}
	if *refFlag != "" && *refOnlyFlag != "" {
		return a.usageFor("ops probe", "specify at most one of --reference or --reference-only")
	}
	if *roundsFlag <= 0 {
		return a.usageFor("ops probe", "--rounds must be a positive integer")
	}
	if *samplesFlag < 20 || *samplesFlag > 2000 {
		return a.usageFor("ops probe", "--samples must be between 20 and 2000")
	}
	if *tokenizerProbesFlag <= 0 {
		return a.usageFor("ops probe", "--tokenizer-probes must be a positive integer")
	}

	apiKey, code := a.resolveProbeAPIKey(*apiKeyStdin, *apiKeyEnv, *apiKeyDirect)
	if code != 0 {
		return code
	}

	extraHeaders := make(map[string]string, len(headerFlags))
	for _, h := range headerFlags {
		name, val, err := codex.ParseRelayHeaderFlag(h)
		if err != nil {
			return a.failCode("invalid_argument", "", "%v", err)
		}
		extraHeaders[name] = val
	}

	wireAPI := strings.TrimSpace(*wireAPIFlag)
	claimedModel := strings.TrimSpace(*modelFlag)
	if codex.IsGPT(claimedModel) {
		claimedModel = codex.GPTModel
	}
	profileName := ""

	now := a.now()
	if profileQuery != "" {
		store, code := a.requireCodexStore()
		if code != 0 {
			return code
		}
		data, err := store.Load()
		if err != nil {
			return a.failCode("codex_store_error", "", "could not load Codex accounts: %v", err)
		}
		acct, err := codex.Resolve(data, profileQuery)
		if err != nil {
			return a.failCode("account_not_found", "Run `quotaswitch account list --provider codex` to view configured Codex accounts and relays.", "%v", err)
		}
		profileName = acct.DisplayName()

		// Respect the Codex OAuth pool gate (Item 633 72h zero-traffic cooldown / canary lock).
		gate, gateStatus := store.OAuthGate(now)
		if acct.AuthMode == codex.AuthModeChatGPT && !gate.AllowsSeat(*acct, now) && !*forceFlag {
			return a.emitProbeSkipped(profileName, claimedModel, wireAPI, gate, gateStatus, *benchmarkFlag)
		}

		if acct.IsRelay() {
			baseURL = acct.RelayBaseURL()
			if wireAPI == "" {
				wireAPI = acct.RelayWireAPI()
			}
			if apiKey == "" && acct.AuthData.Key != nil {
				apiKey = strings.TrimSpace(*acct.AuthData.Key)
			}
			for k, v := range acct.AuthData.ExtraHeaders {
				if _, overridden := extraHeaders[k]; !overridden {
					extraHeaders[k] = v
				}
			}
			if claimedModel == "" {
				claimedModel = codex.GPTModel
			}
			if !acct.SupportsModel(claimedModel) {
				return a.usageFor("ops probe", "relay does not allow the selected model")
			}
		} else if acct.AuthMode == codex.AuthModeAPIKey {
			if gateStatus == codex.OAuthPoolStatusDisabled && !*forceFlag && !*dryRunFlag {
				return a.emitProbeSkipped(profileName, claimedModel, wireAPI, gate, gateStatus, *benchmarkFlag)
			}
			baseURL = "https://api.openai.com/v1"
			if apiKey == "" && acct.AuthData.Key != nil {
				apiKey = strings.TrimSpace(*acct.AuthData.Key)
			}
		} else {
			// ChatGPT OAuth seat reached only when gate allows or --force was explicitly passed.
			baseURL = "https://chatgpt.com/backend-api/codex"
			if wireAPI == "" {
				wireAPI = probe.WireAPIResponses
			}
			if apiKey == "" {
				apiKey = strings.TrimSpace(acct.AuthData.AccessToken)
			}
		}
	} else {
		parsedURL, err := url.Parse(baseURL)
		if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || strings.TrimSpace(parsedURL.Hostname()) == "" {
			return a.failCode("invalid_argument", "", "invalid --base-url %q (expected http:// or https:// URL)", baseURL)
		}
		host := strings.ToLower(parsedURL.Hostname())
		if (host == "api.openai.com" || host == "chatgpt.com") && a.CodexStore != nil && !*forceFlag && !*dryRunFlag {
			gate, gateStatus := a.CodexStore.OAuthGate(now)
			if gateStatus == codex.OAuthPoolStatusDisabled {
				return a.emitProbeSkipped(baseURL, claimedModel, wireAPI, gate, gateStatus, *benchmarkFlag)
			}
		}
	}

	if claimedModel == "" {
		return a.usageFor("ops probe", "--model is required")
	}
	if wireAPI == "" {
		wireAPI = probe.WireAPIChatCompletions
	}

	bank, err := loadProbeBank(*refFlag, *refOnlyFlag)
	if err != nil {
		return a.failCode("reference_bank_error", "Verify the JSON format of --reference / --reference-only.", "%v", err)
	}

	runTokenizer := *tokenizerFlag || *tokenizerOnlyFlag
	if !runTokenizer && hasExplicitFlag(args, "--tokenizer-probes") {
		runTokenizer = true
	}

	timeout := *timeoutFlag
	if timeout <= 0 {
		timeout = probe.DefaultTimeout
	}
	totalTimeout := timeout * time.Duration(*roundsFlag+2)
	if runTokenizer {
		totalTimeout += timeout * time.Duration(*tokenizerProbesFlag+2)
	}
	if totalTimeout < timeout {
		totalTimeout = timeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), totalTimeout)
	defer cancel()

	var httpClient *http.Client
	if a.ProbeHTTPClient != nil {
		httpClient = a.ProbeHTTPClient
	}

	cfg := probe.Config{
		BaseURL:          baseURL,
		APIKey:           apiKey,
		ExtraHeaders:     extraHeaders,
		WireAPI:          wireAPI,
		ClaimedModel:     claimedModel,
		ProfileName:      profileName,
		Rounds:           *roundsFlag,
		SamplesPerRound:  *samplesFlag,
		RunTokenizer:     runTokenizer,
		TokenizerProbes:  *tokenizerProbesFlag,
		DryRun:           *dryRunFlag,
		ReferenceSave:    strings.TrimSpace(*refSaveFlag),
		Timeout:          timeout,
		Bank:             bank,
		HTTPClient:       httpClient,
		SkipDistribution: *tokenizerOnlyFlag,
	}

	report, err := probe.Run(ctx, cfg)
	if err != nil {
		return a.failCode("probe_error", "", "%s", codex.RedactSecret(err.Error(), apiKey))
	}
	if *benchmarkFlag {
		report.BenchmarkMarkdown = probe.FormatBenchmarkMarkdown(report)
	}

	exitCode := 0
	if report.Verdict == probe.VerdictSuspectedDowngrade {
		exitCode = 1
	}
	if a.JSON {
		return a.emitJSONExit(exitCode, report)
	}
	a.renderProbeReport(report, *benchmarkFlag)
	return exitCode
}

func (a *App) resolveProbeAPIKey(stdin bool, envName, direct string) (string, int) {
	sources := 0
	if stdin {
		sources++
	}
	if strings.TrimSpace(envName) != "" {
		sources++
	}
	if direct != "" {
		sources++
	}
	if sources > 1 {
		return "", a.failCode("invalid_argument", "", "specify at most one of --api-key-stdin, --api-key-env, or --api-key")
	}
	switch {
	case stdin:
		if a.In == nil {
			return "", a.failCode("invalid_argument", "", "stdin is unavailable for --api-key-stdin")
		}
		raw, err := io.ReadAll(io.LimitReader(a.In, 16*1024))
		if err != nil {
			return "", a.failCode("input_error", "", "could not read API key from stdin: %v", err)
		}
		k := strings.TrimSpace(string(raw))
		if k == "" {
			return "", a.failCode("invalid_argument", "", "empty API key read from stdin")
		}
		return k, 0
	case strings.TrimSpace(envName) != "":
		name := strings.TrimSpace(envName)
		k := strings.TrimSpace(os.Getenv(name))
		if k == "" {
			return "", a.failCode("invalid_argument", "", "environment variable %s is empty or unset", name)
		}
		return k, 0
	case direct != "":
		k := strings.TrimSpace(direct)
		if k == "" {
			return "", a.failCode("invalid_argument", "", "API key must not be empty")
		}
		return k, 0
	default:
		return "", 0
	}
}

func loadProbeBank(refPath, refOnlyPath string) (*probe.Bank, error) {
	if strings.TrimSpace(refOnlyPath) != "" {
		return probe.LoadBankFile(strings.TrimSpace(refOnlyPath))
	}
	base, err := probe.DefaultBank()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(refPath) == "" {
		return base, nil
	}
	overlay, err := probe.LoadBankFile(strings.TrimSpace(refPath))
	if err != nil {
		return nil, err
	}
	return probe.MergeBank(base, overlay)
}

func hasExplicitFlag(args []string, name string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		if arg == name || strings.HasPrefix(arg, name+"=") {
			return true
		}
	}
	return false
}

func (a *App) emitProbeSkipped(target, claimedModel, wireAPI string, gate *codex.OAuthPoolGate, gateStatus string, includeBenchmark bool) int {
	guardReason := "codex_oauth_gate_" + gateStatus
	cooldown := ""
	gateNote := ""
	if gate != nil {
		if gate.CooldownUntil != nil {
			cooldown = gate.CooldownUntil.Format(time.RFC3339)
		}
		gateNote = strings.TrimSpace(gate.Reason)
	}
	reason := fmt.Sprintf("skipped locked Codex account/endpoint %q (gate=%s", target, gateStatus)
	if cooldown != "" {
		reason += ", cooldown_until=" + cooldown
	}
	if gateNote != "" {
		reason += ", reason=" + gateNote
	}
	reason += "); zero requests sent; pass --force to override"

	if wireAPI == "" {
		wireAPI = probe.WireAPIChatCompletions
	}
	report := &probe.Report{
		Verdict:       probe.VerdictSkipped,
		Confidence:    0,
		Reason:        reason,
		Target:        target,
		Profile:       target,
		WireAPI:       wireAPI,
		ClaimedModel:  claimedModel,
		GuardBlocked:  true,
		GuardReason:   guardReason,
		CooldownUntil: cooldown,
		RequestsSent:  0,
	}
	if includeBenchmark {
		report.BenchmarkMarkdown = probe.FormatBenchmarkMarkdown(report)
	}
	if a.JSON {
		return a.emitJSONExit(0, report)
	}
	a.renderProbeReport(report, includeBenchmark)
	return 0
}

func (a *App) renderProbeReport(r *probe.Report, includeBenchmark bool) {
	badge := strings.ToUpper(r.Verdict)
	switch r.Verdict {
	case probe.VerdictMatch:
		badge = a.green(badge)
	case probe.VerdictSuspectedDowngrade:
		badge = a.red(badge)
	case probe.VerdictSkipped, probe.VerdictInconclusive:
		badge = a.yellow(badge)
	}

	fmt.Fprintf(a.Out, "Probe verdict: %s", badge)
	if r.Confidence > 0 {
		fmt.Fprintf(a.Out, "  (confidence %.1f%%", r.Confidence*100)
		if r.Distance > 0 {
			fmt.Fprintf(a.Out, ", distance %.4f", r.Distance)
		}
		fmt.Fprint(a.Out, ")")
	}
	fmt.Fprintln(a.Out)
	fmt.Fprintf(a.Out, "  target:        %s (%s)\n", r.Target, r.WireAPI)
	if r.Profile != "" && r.Profile != r.Target {
		fmt.Fprintf(a.Out, "  profile:       %s\n", r.Profile)
	}
	if r.ClaimedModel != "" {
		fmt.Fprintf(a.Out, "  claimed_model: %s\n", r.ClaimedModel)
	}
	if r.ObservedModel != "" && r.ObservedModel != r.ClaimedModel {
		fmt.Fprintf(a.Out, "  response_id:   %s\n", r.ObservedModel)
	}
	fmt.Fprintf(a.Out, "  reason:        %s\n", r.Reason)

	if r.Plan != nil {
		fmt.Fprintf(a.Out, "  dry_run_plan:  %d distribution rounds x %d samples, tokenizer=%t (%d calls), total=%d calls, bank=%d models\n",
			r.Plan.DistributionRounds, r.Plan.SamplesPerRound, r.Plan.TokenizerEnabled, r.Plan.TokenizerCalls, r.Plan.TotalPlannedCalls, r.Plan.ReferenceBankModels)
	}

	if d := r.Distribution; d != nil {
		fmt.Fprintf(a.Out, "\nDistribution (%d/%d valid rounds):\n", d.RoundsAccepted, d.RoundsRequested)
		if d.Features != nil {
			fmt.Fprintf(a.Out, "  samples:       %d integers (%d unique), entropy %.3f / %.3f bits\n",
				d.Features.TotalNumbers, d.Features.UniqueNumbers, d.Features.EntropyBits, d.Features.MaxEntropyBits)
			if len(d.Features.TopFavorites) > 0 {
				favs := make([]string, 0, len(d.Features.TopFavorites))
				for _, f := range d.Features.TopFavorites {
					favs = append(favs, fmt.Sprintf("%d (%dx, %.1fx)", f.Value, f.Count, f.Ratio))
				}
				fmt.Fprintf(a.Out, "  favorites:     %s\n", strings.Join(favs, ", "))
			}
		}
		if d.Sequence != nil {
			fmt.Fprintf(a.Out, "  sequence:      model_like=%t (autocorr=%.3f, small_step=%.3f, nearby=%.3f)\n",
				d.Sequence.ModelLike, d.Sequence.Autocorrelation, d.Sequence.SmallStepShare, d.Sequence.NearbyPairShare)
		}
		if len(d.TopMatches) > 0 {
			fmt.Fprintln(a.Out, "  top_matches:")
			for _, m := range d.TopMatches {
				marker := " "
				if d.ClaimedScore != nil && m.Model == d.ClaimedScore.Model {
					marker = "*"
				}
				fmt.Fprintf(a.Out, "   %s #%d %-22s dist=%.4f jsd=%.4f hel=%.4f cos=%.4f z=%+.2f p=%.1f%%\n",
					marker, m.Rank, m.Model, m.CompositeDistance, m.JSDivergence, m.HellingerDistance, m.CosineDistance, m.ZScore, m.Probability*100)
			}
		}
	}

	if t := r.Tokenizer; t != nil && t.Status != probe.TokenizerStatusSkipped {
		fmt.Fprintf(a.Out, "\nTokenizer (%s):\n", t.Status)
		if t.ExpectedClass != "" || t.PredictedClass != "" {
			fmt.Fprintf(a.Out, "  expected=%s  predicted=%s (p=%.1f%%, L1=%d)\n",
				valueOr(strings.TrimSpace(t.ExpectedClass), "-"), valueOr(strings.TrimSpace(t.PredictedClass), "-"), t.PredictedProb*100, t.PredictedL1Distance)
		}
		if t.BaselineStartTokens > 0 {
			fmt.Fprintf(a.Out, "  baseline:      start=%d end=%d drift=%+d (%d probes)\n",
				t.BaselineStartTokens, t.BaselineEndTokens, t.BaselineDrift, t.ProbesSent)
		}
		if t.Reason != "" {
			fmt.Fprintf(a.Out, "  detail:        %s\n", t.Reason)
		}
	}

	if r.ReferenceSavedTo != "" {
		fmt.Fprintf(a.Out, "\nSaved reference fingerprint to %s\n", r.ReferenceSavedTo)
	}
	if includeBenchmark && r.BenchmarkMarkdown != "" {
		fmt.Fprintf(a.Out, "\n%s", r.BenchmarkMarkdown)
	}
}
