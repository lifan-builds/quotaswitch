// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

const (
	TierPrimary    = "primary"
	TierBackground = "background"

	HeaderTier    = "X-Quotaswitch-Tier"
	HeaderTask    = "X-Quotaswitch-Task"
	HeaderAuth    = "X-Quotaswitch-Auth"
	HeaderAccount = "X-Quotaswitch-Account"
	HeaderModel   = "X-Quotaswitch-Model"

	ModelProfileAuto       = "quotaswitch/auto"
	ModelProfilePrimary    = "quotaswitch/primary"
	ModelProfileBackground = "quotaswitch/background"

	DefaultAPIKeyPrimaryModel    = "gpt-5.4"
	DefaultAPIKeyBackgroundModel = "gpt-5.4-mini"
	DefaultAgyPrimaryModel       = "gemini-4-carbon-high"
	DefaultAgyFlashModel         = "gemini-3.8-flash-low"
)

var ErrInvalidRoutingTier = errors.New("invalid X-Quotaswitch-Tier value")

type RouteDecision struct {
	Tier           string
	Explicit       bool
	ProfileModel   bool
	RequestedModel string
}

// ClassifyRequest resolves the routing tier ("primary" or "background") from
// X-Quotaswitch-Tier, X-Quotaswitch-Task, router profile aliases, and model family.
func ClassifyRequest(model, tierHeader, taskHeader string) (RouteDecision, error) {
	cleanedModel := strings.TrimPrefix(strings.TrimSpace(model), "models/")
	lowerModel := strings.ToLower(cleanedModel)

	d := RouteDecision{
		Tier:           TierPrimary,
		RequestedModel: cleanedModel,
	}

	switch strings.ToLower(strings.TrimSpace(tierHeader)) {
	case "", "auto":
	case "primary", "interactive", "foreground", "pro", "opus", "carbon":
		d.Tier = TierPrimary
		d.Explicit = true
	case "background", "subagent", "batch", "cheap", "economy", "flash", "mini", "fast", "autopilot", "promo":
		d.Tier = TierBackground
		d.Explicit = true
	default:
		return RouteDecision{}, fmt.Errorf("%w %q (expected primary, background, subagent, batch, cheap, or auto)", ErrInvalidRoutingTier, strings.TrimSpace(tierHeader))
	}

	if !d.Explicit {
		switch strings.ToLower(strings.TrimSpace(taskHeader)) {
		case "":
		case "background", "subagent", "batch", "cheap", "economy", "summarize", "summary",
			"classify", "classification", "extract", "extraction", "triage", "lint",
			"test", "ci", "cron", "autopilot", "worker", "eval", "index":
			d.Tier = TierBackground
			d.Explicit = true
		case "primary", "interactive", "foreground", "architect", "architecture",
			"design", "review", "audit", "chat", "code", "plan", "debug":
			d.Tier = TierPrimary
			d.Explicit = true
		}
	}

	switch lowerModel {
	case "quotaswitch/background", "qs/background", "quotaswitch/subagent", "qs/subagent",
		"quotaswitch/batch", "qs/batch", "quotaswitch/cheap", "qs/cheap",
		"auto:background", "auto:subagent", "auto:batch", "auto:cheap":
		d.ProfileModel = true
		if !d.Explicit {
			d.Tier = TierBackground
			d.Explicit = true
		}
	case "quotaswitch/primary", "qs/primary", "auto:primary",
		"quotaswitch/auto", "qs/auto", "auto":
		d.ProfileModel = true
	}

	if !d.Explicit && !d.ProfileModel {
		if isCheapOpenAIModel(lowerModel) || isFlashAgyModel(lowerModel) {
			d.Tier = TierBackground
		}
	}
	return d, nil
}

func isCheapOpenAIModel(lower string) bool {
	if strings.HasPrefix(lower, "gemini-") || strings.HasPrefix(lower, "claude-") || strings.HasPrefix(lower, "gpt-oss-") {
		return false
	}
	return strings.Contains(lower, "-mini") || strings.Contains(lower, "-nano")
}

func isFlashAgyModel(lower string) bool {
	l := strings.ToLower(strings.TrimSpace(lower))
	return strings.HasPrefix(l, "gemini-") && strings.Contains(l, "flash")
}

func isAgyFamilyModel(model string) bool {
	l := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(model), "models/"))
	return strings.HasPrefix(l, "claude-") || strings.HasPrefix(l, "gemini-") || strings.HasPrefix(l, "gpt-oss-")
}

func isFastCodexSlug(model string) bool {
	l := strings.ToLower(strings.TrimSpace(model))
	return strings.Contains(l, "astra") || strings.Contains(l, "terra") || strings.Contains(l, "mini")
}

func stripCodexEffortSuffix(model string) string {
	cleaned := strings.TrimSpace(model)
	lower := strings.ToLower(cleaned)
	for _, eff := range []string{"xhigh", "high", "medium", "low", "minimal"} {
		suffix := "-" + eff
		if strings.HasSuffix(lower, suffix) {
			base := cleaned[:len(cleaned)-len(suffix)]
			if base != "" && !strings.EqualFold(base, "gpt-3.1-pro") && !strings.EqualFold(base, "gemini-3.1-pro") {
				return base
			}
		}
	}
	return cleaned
}

func openAIAPIKeyModelFor(d RouteDecision) string {
	if !d.ProfileModel && d.RequestedModel != "" && !isAgyFamilyModel(d.RequestedModel) {
		base := stripCodexEffortSuffix(d.RequestedModel)
		lower := strings.ToLower(base)
		codexOnly := strings.HasPrefix(lower, "gpt-6") || strings.HasPrefix(lower, "gpt-5.6") ||
			strings.Contains(lower, "-codex") || lower == "codex"
		if !codexOnly {
			if d.Tier == TierBackground && d.Explicit && !isCheapOpenAIModel(lower) {
				return DefaultAPIKeyBackgroundModel
			}
			return base
		}
	}
	if d.Tier == TierBackground {
		return DefaultAPIKeyBackgroundModel
	}
	return DefaultAPIKeyPrimaryModel
}

func codexOAuthModelFor(d RouteDecision, codexHome string) (string, string) {
	entries := LoadCodexModelEntries(codexHome)
	primaryCodex, fastCodex := primaryAndFastCodex(entries)
	if d.ProfileModel || d.RequestedModel == "" || isAgyFamilyModel(d.RequestedModel) {
		if d.Tier == TierBackground {
			return fastCodex, "low"
		}
		return primaryCodex, defaultEffortForModel(primaryCodex)
	}
	_, upstream, eff := ResolveModel(d.RequestedModel, codexHome)
	if d.Tier == TierBackground {
		if d.Explicit && !isFastCodexSlug(upstream) {
			return fastCodex, "low"
		}
		if eff == "" || d.Explicit {
			eff = "low"
		}
	}
	return upstream, eff
}

func agyModelFor(d RouteDecision, upstreamModel string) string {
	if d.ProfileModel || upstreamModel == "" || !isAgyFamilyModel(upstreamModel) {
		if d.Tier == TierBackground {
			return DefaultAgyFlashModel
		}
		return DefaultAgyPrimaryModel
	}
	if d.Tier == TierBackground && d.Explicit && !isFlashAgyModel(upstreamModel) {
		return DefaultAgyFlashModel
	}
	return upstreamModel
}

// RouterModelEntries exposes virtual task-aware smart-router model IDs on /v1/models.
func RouterModelEntries() []ModelEntry {
	mimes := defaultImageMimeTypes()
	return []ModelEntry{
		{
			ModelID:            ModelProfileAuto,
			DisplayName:        "QuotaSwitch Smart Router (Auto)",
			Description:        "Routes primary interactive turns to highest-headroom OAuth seats and X-Quotaswitch-Tier=background/subagent/batch traffic to expiring promo credits first",
			Provider:           "quotaswitch",
			MaxTokens:          500000,
			MaxOutputTokens:    65536,
			SupportsThinking:   boolPtr(true),
			ThinkingBudget:     32768,
			SupportedMimeTypes: mimes,
			SupportsImages:     boolPtr(true),
		},
		{
			ModelID:            ModelProfilePrimary,
			DisplayName:        "QuotaSwitch Smart Router (Primary)",
			Description:        "Routes interactive architecture, coding, and review requests to the highest-headroom primary OAuth seat",
			Provider:           "quotaswitch",
			MaxTokens:          500000,
			MaxOutputTokens:    65536,
			SupportsThinking:   boolPtr(true),
			ThinkingBudget:     32768,
			SupportedMimeTypes: mimes,
			SupportsImages:     boolPtr(true),
		},
		{
			ModelID:            ModelProfileBackground,
			DisplayName:        "QuotaSwitch Credit-Expiry Autopilot (Background)",
			Description:        "Drains soonest-expiring promo API credits first, falling back to Flash/mini secondary seats before primary OAuth seats",
			Provider:           "quotaswitch",
			MaxTokens:          272000,
			MaxOutputTokens:    65536,
			SupportsThinking:   boolPtr(true),
			ThinkingBudget:     16384,
			SupportedMimeTypes: mimes,
			SupportsImages:     boolPtr(true),
		},
	}
}

type RouterStats struct {
	PrimaryRequests       atomic.Int64
	BackgroundRequests    atomic.Int64
	PromoCreditRequests   atomic.Int64
	PromoFallbackRequests atomic.Int64
}

func (s *RouterStats) Record(tier, authMode string, promoFallback bool) {
	if s == nil {
		return
	}
	if strings.EqualFold(tier, TierBackground) {
		s.BackgroundRequests.Add(1)
	} else {
		s.PrimaryRequests.Add(1)
	}
	if authMode == codex.AuthModeAPIKey || authMode == "api_key" {
		s.PromoCreditRequests.Add(1)
	} else if promoFallback {
		s.PromoFallbackRequests.Add(1)
	}
}

type RoutingTierTarget struct {
	Tier     string `json:"tier"`
	Mode     string `json:"mode"`
	Provider string `json:"provider,omitempty"`
	Account  string `json:"account,omitempty"`
	Model    string `json:"model,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

type RoutingSummary struct {
	AutopilotState        string            `json:"autopilot_state"`
	Primary               RoutingTierTarget `json:"primary"`
	Background            RoutingTierTarget `json:"background"`
	PrimaryRequests       int64             `json:"primary_requests"`
	BackgroundRequests    int64             `json:"background_requests"`
	PromoCreditRequests   int64             `json:"promo_credit_requests"`
	PromoFallbackRequests int64             `json:"promo_fallback_requests"`
}

func (p *Pool) RoutingSummary(codexHome string, stats *RouterStats) RoutingSummary {
	out := RoutingSummary{
		AutopilotState: "idle",
		Primary:        RoutingTierTarget{Tier: TierPrimary, Mode: "unavailable"},
		Background:     RoutingTierTarget{Tier: TierBackground, Mode: "unavailable"},
	}
	if stats != nil {
		out.PrimaryRequests = stats.PrimaryRequests.Load()
		out.BackgroundRequests = stats.BackgroundRequests.Load()
		out.PromoCreditRequests = stats.PromoCreditRequests.Load()
		out.PromoFallbackRequests = stats.PromoFallbackRequests.Load()
	}
	if p == nil {
		return out
	}

	primaryCodex, fastCodex := primaryAndFastCodex(LoadCodexModelEntries(codexHome))
	codexOAuth, _ := p.CodexCandidatesForTier("", "oauth", TierPrimary)
	agyPrimary, _ := p.AgyCandidatesForTier("", TierPrimary)

	// Determine primary interactive seat target (highest headroom across Codex & Antigravity).
	bestCodexPct, hasCodexPct := -1, false
	if len(codexOAuth) > 0 {
		if pct, ok := p.SeatHeadroom(BackendCodex, codexOAuth[0].ID); ok {
			bestCodexPct, hasCodexPct = pct, true
		}
	}
	bestAgyPct, hasAgyPct := -1, false
	if len(agyPrimary) > 0 {
		if pct, ok := p.SeatHeadroom(BackendAgy, agyPrimary[0].ID); ok {
			bestAgyPct, hasAgyPct = pct, true
		}
	}

	chooseAgyPrimary := len(codexOAuth) == 0 && len(agyPrimary) > 0
	if len(codexOAuth) > 0 && len(agyPrimary) > 0 && hasAgyPct && (!hasCodexPct || bestAgyPct > bestCodexPct) {
		chooseAgyPrimary = true
	}
	switch {
	case chooseAgyPrimary:
		detail := "primary seat"
		if hasAgyPct {
			detail = fmt.Sprintf("%d%% headroom", bestAgyPct)
		}
		out.Primary = RoutingTierTarget{
			Tier:     TierPrimary,
			Mode:     "oauth_headroom_first",
			Provider: BackendAgy,
			Account:  agyPrimary[0].DisplayName,
			Model:    DefaultAgyPrimaryModel,
			Detail:   detail,
		}
	case len(codexOAuth) > 0:
		detail := "primary seat"
		if hasCodexPct {
			detail = fmt.Sprintf("%d%% headroom", bestCodexPct)
		}
		out.Primary = RoutingTierTarget{
			Tier:     TierPrimary,
			Mode:     "oauth_headroom_first",
			Provider: BackendCodex,
			Account:  codexOAuth[0].DisplayName,
			Model:    primaryCodex,
			Detail:   detail,
		}
	}

	// Determine background / subagent / batch credit-expiry autopilot target (side-effect-free).
	var activeCredit *AccountCreditStatus
	if credits, err := p.CreditsSummary(); err == nil && credits != nil {
		for i := range credits.Accounts {
			st := &credits.Accounts[i]
			if st.Expired || st.Exhausted || st.CoolingDown || (st.GrantUSD > 0 && st.RemainingUSD <= 0) {
				continue
			}
			activeCredit = st
			break
		}
	}

	switch {
	case activeCredit != nil:
		name := activeCredit.Alias
		if name == "" {
			name = activeCredit.Email
		}
		if name == "" {
			name = activeCredit.ID
		}
		detail := fmt.Sprintf("$%.2f left", activeCredit.RemainingUSD)
		if activeCredit.DaysUntilExpiry != nil {
			out.AutopilotState = "draining_expiring_credits"
			detail = fmt.Sprintf("$%.2f left · %.1fd", activeCredit.RemainingUSD, *activeCredit.DaysUntilExpiry)
		} else {
			out.AutopilotState = "promo_credits_ready"
		}
		out.Background = RoutingTierTarget{
			Tier:     TierBackground,
			Mode:     "promo_credits_first",
			Provider: "openai-api-key",
			Account:  name,
			Model:    DefaultAPIKeyBackgroundModel,
			Detail:   detail,
		}
		if out.Primary.Mode == "unavailable" {
			out.Primary = RoutingTierTarget{
				Tier:     TierPrimary,
				Mode:     "api_credits_only",
				Provider: "openai-api-key",
				Account:  name,
				Model:    DefaultAPIKeyPrimaryModel,
				Detail:   detail,
			}
		}
	case len(codexOAuth) > 0:
		bgCodex, _ := p.CodexCandidatesForTier("", "oauth", TierBackground)
		cand := codexOAuth[0]
		if len(bgCodex) > 0 {
			cand = bgCodex[0]
		}
		detail := "secondary seat"
		if cand.Active {
			detail = "shared seat"
		}
		out.AutopilotState = "flash_mini_fallback"
		out.Background = RoutingTierTarget{
			Tier:     TierBackground,
			Mode:     "flash_mini_fallback",
			Provider: BackendCodex,
			Account:  cand.DisplayName,
			Model:    fastCodex,
			Detail:   detail,
		}
	case len(agyPrimary) > 0:
		bgAgy, _ := p.AgyCandidatesForTier("", TierBackground)
		cand := agyPrimary[0]
		if len(bgAgy) > 0 {
			cand = bgAgy[0]
		}
		detail := "secondary Flash seat"
		if cand.Active {
			detail = "Flash bucket"
		}
		out.AutopilotState = "flash_mini_fallback"
		out.Background = RoutingTierTarget{
			Tier:     TierBackground,
			Mode:     "flash_mini_fallback",
			Provider: BackendAgy,
			Account:  cand.DisplayName,
			Model:    DefaultAgyFlashModel,
			Detail:   detail,
		}
	}
	return out
}

func extractCodexStreamHeadroom(ev map[string]any) (int, bool) {
	rl, ok := ev["rate_limits"].(map[string]any)
	if !ok {
		rl = ev
	}
	minRem := 100
	found := false
	for _, key := range []string{"primary_window", "secondary_window"} {
		win, ok := rl[key].(map[string]any)
		if !ok {
			continue
		}
		rawUsed, exists := win["used_percent"]
		if !exists {
			continue
		}
		var used float64
		switch v := rawUsed.(type) {
		case float64:
			used = v
		case int:
			used = float64(v)
		default:
			continue
		}
		rem := int(math.Round(100 - used))
		if rem < 0 {
			rem = 0
		} else if rem > 100 {
			rem = 100
		}
		if !found || rem < minRem {
			minRem = rem
			found = true
		}
	}
	return minRem, found
}
