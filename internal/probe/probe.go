// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package probe

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Run executes the silent-downgrade probe according to cfg.
// When cfg.DryRun is true, zero network requests are sent.
func Run(ctx context.Context, cfg Config) (*Report, error) {
	started := time.Now()
	if strings.TrimSpace(cfg.ClaimedModel) == "" {
		return nil, errors.New("claimed model (--model) is required")
	}
	bank := cfg.Bank
	if bank == nil {
		var err error
		bank, err = DefaultBank()
		if err != nil {
			return nil, fmt.Errorf("load built-in reference bank: %w", err)
		}
	}
	rounds := cfg.Rounds
	if rounds <= 0 {
		rounds = DefaultRounds
	}
	samples := cfg.SamplesPerRound
	if samples <= 0 {
		samples = DefaultSamplesPerRound
	}
	tokProbes := cfg.TokenizerProbes
	if tokProbes <= 0 {
		tokProbes = DefaultTokenizerProbes
	}
	if bank.Tokenizer != nil && tokProbes > len(bank.Tokenizer.Probes) {
		tokProbes = len(bank.Tokenizer.Probes)
	}

	client, err := NewClient(cfg)
	if err != nil {
		return nil, err
	}

	_, claimedInBank := ResolveReferenceModel(bank, cfg.ClaimedModel)
	expectedTok := ExpectedTokenizerClass(bank, cfg.ClaimedModel)

	distRounds := rounds
	if cfg.SkipDistribution {
		distRounds = 0
	}
	tokCalls := 0
	if cfg.RunTokenizer {
		tokCalls = tokProbes + 2 // opening baseline + probes + closing baseline
	}

	if cfg.DryRun {
		return &Report{
			Verdict:      VerdictInconclusive,
			Confidence:   0,
			Reason:       "dry-run: planned probe without sending network requests",
			Target:       client.EndpointURL(),
			Profile:      cfg.ProfileName,
			WireAPI:      client.WireAPI,
			ClaimedModel: cfg.ClaimedModel,
			DryRun:       true,
			RequestsSent: 0,
			ElapsedMS:    time.Since(started).Milliseconds(),
			Plan: &DryRunPlan{
				Endpoint:            client.EndpointURL(),
				WireAPI:             client.WireAPI,
				DistributionRounds:  distRounds,
				SamplesPerRound:     samples,
				TokenizerEnabled:    cfg.RunTokenizer,
				TokenizerCalls:      tokCalls,
				TotalPlannedCalls:   distRounds + tokCalls,
				ClaimedInBank:       claimedInBank,
				ExpectedTokenizer:   expectedTok,
				ReferenceBankModels: len(bank.Models),
			},
		}, nil
	}

	report := &Report{
		Target:       client.EndpointURL(),
		Profile:      cfg.ProfileName,
		WireAPI:      client.WireAPI,
		ClaimedModel: cfg.ClaimedModel,
	}

	var acceptedRuns [][]int
	if !cfg.SkipDistribution {
		dist := &DistributionReport{
			RoundsRequested: rounds,
			SamplesPerRound: samples,
			ClaimedInBank:   claimedInBank,
			Rounds:          make([]RoundDiagnostic, 0, rounds),
		}
		minReq := MinimumNumbers(samples)
		maxTokens := max(1024, samples*5)

		for r := 0; r < rounds; r++ {
			prompt := BuildRandomIntPrompt(r, samples)
			res, err := client.Complete(ctx, cfg.ClaimedModel, prompt, maxTokens)
			report.RequestsSent++
			if err != nil {
				dist.Rounds = append(dist.Rounds, RoundDiagnostic{
					Round:     r + 1,
					Expected:  samples,
					Minimum:   minReq,
					Accepted:  false,
					LatencyMS: res.LatencyMS,
					Error:     err.Error(),
				})
				return nil, fmt.Errorf("distribution round %d/%d failed: %w", r+1, rounds, err)
			}
			if report.ObservedModel == "" && res.ResponseModel != "" {
				report.ObservedModel = res.ResponseModel
			}
			parsed := ParseNumbers(res.Text)
			outOfRange := RawOutOfRangeCount(res.Text)
			accepted := len(parsed) >= minReq
			dist.Rounds = append(dist.Rounds, RoundDiagnostic{
				Round:         r + 1,
				Expected:      samples,
				Parsed:        len(parsed),
				Minimum:       minReq,
				OutOfRange:    outOfRange,
				Accepted:      accepted,
				PromptTokens:  res.PromptTokens,
				ResponseModel: res.ResponseModel,
				LatencyMS:     res.LatencyMS,
			})
			if accepted {
				acceptedRuns = append(acceptedRuns, TruncateRequested(parsed, samples))
			}
		}

		dist.RoundsAccepted = len(acceptedRuns)
		if len(acceptedRuns) > 0 {
			dist.Sequence = EvaluateSequence(acceptedRuns)
			counts := CountIntegers(acceptedRuns)
			dist.Features = ExtractFeatures(counts)
			scored := ScoreDistribution(counts, bank)
			if len(scored) > 0 {
				top := scored[0]
				dist.TopMatch = &top
				topK := min(5, len(scored))
				dist.TopMatches = scored[:topK]
			}
			if refModel, ok := ResolveReferenceModel(bank, cfg.ClaimedModel); ok {
				dist.ClaimedInBank = true
				for i := range scored {
					if scored[i].Model == refModel.ID {
						cs := scored[i]
						dist.ClaimedScore = &cs
						dist.ClaimedRank = cs.Rank
						if dist.TopMatch != nil {
							dist.ZGap = round4(dist.TopMatch.ZScore - cs.ZScore)
						}
						break
					}
				}
			}
		}
		report.Distribution = dist
	}

	if cfg.RunTokenizer {
		tokReport, tokSent, err := RunTokenizerProbe(ctx, client, bank, cfg.ClaimedModel, tokProbes)
		report.RequestsSent += tokSent
		if err != nil {
			return nil, err
		}
		report.Tokenizer = tokReport
	} else {
		report.Tokenizer = &TokenizerReport{
			Status:        TokenizerStatusSkipped,
			ExpectedClass: expectedTok,
		}
	}

	verdict, confidence, distance, reason := DetermineVerdict(bank, report.Distribution, report.Tokenizer, cfg.ClaimedModel)
	report.Verdict = verdict
	report.Confidence = round4(confidence)
	report.Distance = round4(distance)
	report.Reason = reason

	if strings.TrimSpace(cfg.ReferenceSave) != "" {
		if report.Distribution == nil || report.Distribution.Features == nil || report.Distribution.RoundsAccepted == 0 {
			return nil, errors.New("cannot save reference fingerprint: no accepted distribution rounds")
		}
		normID := NormalizeModelName(cfg.ClaimedModel)
		entry := ReferenceModel{
			ID:             normID,
			DisplayName:    normID,
			TokenizerClass: expectedTok,
			ResponseCount:  report.Distribution.RoundsAccepted,
			Counts:         report.Distribution.Features.Counts,
		}
		if err := SaveReferenceModel(cfg.ReferenceSave, entry); err != nil {
			return nil, fmt.Errorf("save reference fingerprint: %w", err)
		}
		report.ReferenceSavedTo = cfg.ReferenceSave
	}

	report.ElapsedMS = time.Since(started).Milliseconds()
	return report, nil
}

// DetermineVerdict combines distribution and tokenizer signals into a final verdict.
func DetermineVerdict(bank *Bank, dist *DistributionReport, tok *TokenizerReport, claimedModel string) (verdict string, confidence float64, distance float64, reason string) {
	// 1. A confirmed tokenizer-family mismatch is definitive proof of a cross-family swap.
	if tok != nil && tok.Status == TokenizerStatusMismatch {
		conf := math.Max(tok.PredictedProb, 1.0-tok.ExpectedProbability)
		d := 0.0
		if dist != nil && dist.ClaimedScore != nil {
			d = dist.ClaimedScore.CompositeDistance
		}
		return VerdictSuspectedDowngrade, clamp01(conf), d, fmt.Sprintf("tokenizer mismatch: %s", tok.Reason)
	}

	// 2. Tokenizer-only execution.
	if dist == nil {
		if tok != nil && tok.Status == TokenizerStatusMatch {
			return VerdictMatch, clamp01(tok.ExpectedProbability), 0, tok.Reason
		}
		msg := "no distribution probe executed and tokenizer result is undecided"
		if tok != nil && tok.Reason != "" {
			msg = tok.Reason
		}
		return VerdictInconclusive, 0, 0, msg
	}

	// 3. Distribution quality gates.
	if dist.RoundsAccepted == 0 || dist.Features == nil {
		return VerdictInconclusive, 0, 0, fmt.Sprintf("received 0/%d valid integer samples; cannot score distribution", dist.RoundsRequested)
	}
	if dist.Sequence != nil && !dist.Sequence.ModelLike {
		return VerdictInconclusive, 0, 0, fmt.Sprintf(
			"sequence order does not match LLM habits (autocorr=%.3f, small_step=%.3f, nearby=%.3f); endpoint may have used a code/RNG tool or sorted output",
			dist.Sequence.Autocorrelation, dist.Sequence.SmallStepShare, dist.Sequence.NearbyPairShare,
		)
	}
	if !dist.ClaimedInBank || dist.ClaimedScore == nil {
		topHint := ""
		if dist.TopMatch != nil {
			topHint = fmt.Sprintf("; closest reference is %s (distance=%.4f)", dist.TopMatch.Model, dist.TopMatch.CompositeDistance)
		}
		return VerdictInconclusive, 0, 0, fmt.Sprintf("claimed model %q is not in the reference bank%s; capture a trusted baseline with --reference-save", claimedModel, topHint)
	}

	claimed := dist.ClaimedScore
	top := dist.TopMatch
	nModels := 0
	if bank != nil {
		nModels = len(bank.Models)
	}

	// Small custom reference bank (1-2 models): judge by sample-size-adjusted distance
	// and 16-bucket range divergence (which has high SNR even on 900-sample baselines).
	if nModels < 3 {
		scale := smallBankDistanceScale(bank, claimed.Model, dist.Features.TotalNumbers)
		matchMax := 0.23 * scale
		mismatchMin := 0.27 * scale
		jsdMatchMax := 0.08 * scale * scale
		jsdMismatchMin := 0.115 * scale * scale
		bucketMatchMax := 0.006 * scale * scale
		bucketMismatchMin := 0.0082 * scale * scale
		switch {
		case claimed.CompositeDistance >= mismatchMin || claimed.JSDivergence >= jsdMismatchMin || claimed.BucketJSD >= bucketMismatchMin:
			conf := clamp01(math.Max((claimed.CompositeDistance/scale-0.20)*3.0, claimed.BucketJSD/bucketMismatchMin*0.65))
			return VerdictSuspectedDowngrade, conf, claimed.CompositeDistance,
				fmt.Sprintf("distribution diverges strongly from %s reference (distance=%.4f, jsd=%.4f, bucket_jsd=%.4f)", claimed.Model, claimed.CompositeDistance, claimed.JSDivergence, claimed.BucketJSD)
		case claimed.CompositeDistance <= matchMax && claimed.JSDivergence <= jsdMatchMax && claimed.BucketJSD <= bucketMatchMax:
			conf := clamp01(1.0 - (claimed.CompositeDistance/scale)*1.5)
			if tok != nil && tok.Status == TokenizerStatusMatch {
				conf = clamp01(math.Max(conf, 0.85))
			}
			return VerdictMatch, conf, claimed.CompositeDistance,
				fmt.Sprintf("distribution matches %s reference (distance=%.4f, jsd=%.4f, bucket_jsd=%.4f)", claimed.Model, claimed.CompositeDistance, claimed.JSDivergence, claimed.BucketJSD)
		default:
			return VerdictInconclusive, 0.5, claimed.CompositeDistance,
				fmt.Sprintf("distribution distance to %s is borderline (distance=%.4f, jsd=%.4f, bucket_jsd=%.4f); run more rounds or enable --tokenizer", claimed.Model, claimed.CompositeDistance, claimed.JSDivergence, claimed.BucketJSD)
		}
	}

	// Full reference bank (>=3 models): combine rank, bank-wide z-gap, and absolute distance.
	if claimed.Rank == 1 && claimed.CompositeDistance <= 0.28 {
		conf := clamp01(0.55 + 0.35*claimed.Probability + 0.10*clamp01(claimed.ZScore/3.0))
		if tok != nil && tok.Status == TokenizerStatusMatch {
			conf = clamp01(math.Max(conf, 0.90))
		}
		return VerdictMatch, conf, claimed.CompositeDistance,
			fmt.Sprintf("distribution ranks #1 for %s (distance=%.4f, jsd=%.4f, z=%+.2f)", claimed.Model, claimed.CompositeDistance, claimed.JSDivergence, claimed.ZScore)
	}

	if top != nil && top.Model != claimed.Model {
		if dist.ZGap >= 0.70 || (claimed.Rank >= 4 && dist.ZGap >= 0.45) {
			conf := clamp01(0.50 + 0.30*clamp01(dist.ZGap/2.0) + 0.20*top.Probability)
			return VerdictSuspectedDowngrade, conf, claimed.CompositeDistance,
				fmt.Sprintf("claimed %s ranked #%d (distance=%.4f, z=%+.2f), while %s ranked #1 (distance=%.4f, z=%+.2f, z_gap=%.2f)",
					claimed.Model, claimed.Rank, claimed.CompositeDistance, claimed.ZScore,
					top.Model, top.CompositeDistance, top.ZScore, dist.ZGap)
		}
		if claimed.Rank == 2 && claimed.Family != "" && claimed.Family == top.Family && dist.ZGap < 0.45 {
			return VerdictInconclusive, 0.5, claimed.CompositeDistance,
				fmt.Sprintf("close sibling ambiguity between %s (#2) and %s (#1, z_gap=%.2f); re-run with more rounds or --tokenizer", claimed.Model, top.Model, dist.ZGap)
		}
	}

	return VerdictInconclusive, 0.4, claimed.CompositeDistance,
		fmt.Sprintf("insufficient separation to confirm or reject %s (rank=#%d, distance=%.4f, z_gap=%.2f)", claimed.Model, claimed.Rank, claimed.CompositeDistance, dist.ZGap)
}

func smallBankDistanceScale(bank *Bank, modelID string, nObs int) float64 {
	if nObs <= 0 {
		return 1.0
	}
	nRef := 10000
	if ref, ok := ResolveReferenceModel(bank, modelID); ok {
		sum := 0
		for _, c := range ref.Counts {
			sum += c
		}
		if sum > 0 {
			nRef = sum
		}
	}
	baseVar := 1.0/900.0 + 1.0/10000.0
	pairVar := 1.0/float64(nObs) + 1.0/float64(nRef)
	scale := math.Sqrt(pairVar / baseVar)
	if scale < 1.0 {
		return 1.0
	}
	if scale > 1.5 {
		return 1.5
	}
	return scale
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// FormatBenchmarkMarkdown renders a crisp, reproducible Markdown benchmark row/table
// ready for release notes or post-cooldown model audit writeups.
func FormatBenchmarkMarkdown(r *Report) string {
	var b strings.Builder
	b.WriteString("| Claimed Model | Verdict | Confidence | Top Match | Distance (JSD) | Tokenizer | Calls | Latency |\n")
	b.WriteString("| --- | --- | ---: | --- | ---: | --- | ---: | ---: |\n")
	topMatch := "-"
	distCell := "-"
	if r.Distribution != nil {
		if r.Distribution.TopMatch != nil {
			topMatch = r.Distribution.TopMatch.Model
		}
		if r.Distribution.ClaimedScore != nil {
			distCell = fmt.Sprintf("%.4f (%.4f)", r.Distribution.ClaimedScore.CompositeDistance, r.Distribution.ClaimedScore.JSDivergence)
		} else if r.Distribution.TopMatch != nil {
			distCell = fmt.Sprintf("%.4f (%.4f)", r.Distribution.TopMatch.CompositeDistance, r.Distribution.TopMatch.JSDivergence)
		}
	}
	tokCell := TokenizerStatusSkipped
	if r.Tokenizer != nil {
		tokCell = r.Tokenizer.Status
		if r.Tokenizer.PredictedClass != "" && r.Tokenizer.Status != TokenizerStatusSkipped {
			tokCell = fmt.Sprintf("%s (%s)", r.Tokenizer.Status, r.Tokenizer.PredictedClass)
		}
	}
	fmt.Fprintf(&b, "| `%s` | `%s` | %.1f%% | `%s` | %s | `%s` | %d | %dms |\n",
		r.ClaimedModel, r.Verdict, r.Confidence*100, topMatch, distCell, tokCell, r.RequestsSent, r.ElapsedMS)
	return b.String()
}
