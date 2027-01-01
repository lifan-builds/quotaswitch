// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package probe

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"
)

const (
	tokMatchThreshold    = 0.90
	tokMismatchThreshold = 0.10
	tokDominanceMin      = 0.85
)

var (
	tokExactEps    = []float64{0.02, 0.06, 0.15}
	tokExactWeight = []float64{0.4, 0.4, 0.2}
	tokRelEps      = []float64{0.2, 0.4, 0.7}
	tokRelWeight   = []float64{0.3, 0.4, 0.3}
)

// RunTokenizerProbe sends baseline + deterministic probe prompts and compares
// measured input-token deltas against known tokenizer classes.
func RunTokenizerProbe(ctx context.Context, client *Client, bank *Bank, claimedModel string, maxProbes int) (*TokenizerReport, int, error) {
	if bank == nil || bank.Tokenizer == nil || len(bank.Tokenizer.Probes) == 0 || len(bank.Tokenizer.Classes) == 0 {
		return &TokenizerReport{
			Status: TokenizerStatusUnavailable,
			Reason: "tokenizer reference bank is unavailable",
		}, 0, nil
	}
	tb := bank.Tokenizer
	nProbes := maxProbes
	if nProbes <= 0 || nProbes > len(tb.Probes) {
		nProbes = len(tb.Probes)
	}
	expectedClass := ExpectedTokenizerClass(bank, claimedModel)

	// Opening baseline request cancels any fixed provider/system prompt wrapper.
	basePrompt := tb.WrapperPrefix + tb.WrapperSuffix
	baseStart, err := client.Complete(ctx, claimedModel, basePrompt, tokenizerMaxOutputTokens)
	if err != nil {
		return nil, 1, fmt.Errorf("tokenizer baseline request failed: %w", err)
	}
	calls := 1
	if !baseStart.HasUsage || baseStart.PromptTokens <= 0 {
		return &TokenizerReport{
			Status:        TokenizerStatusUnavailable,
			Reason:        "endpoint did not return usage.prompt_tokens / input_tokens",
			ExpectedClass: expectedClass,
		}, calls, nil
	}

	rawTokens := make([]int, nProbes)
	observations := make([]TokenizerObservation, 0, nProbes)
	for i := 0; i < nProbes; i++ {
		p := tb.Probes[i]
		prompt := tb.WrapperPrefix + p.Text + tb.WrapperSuffix
		t0 := time.Now()
		res, err := client.Complete(ctx, claimedModel, prompt, tokenizerMaxOutputTokens)
		calls++
		if err != nil {
			return nil, calls, fmt.Errorf("tokenizer probe %q failed: %w", p.ID, err)
		}
		if !res.HasUsage || res.PromptTokens <= 0 {
			return &TokenizerReport{
				Status:              TokenizerStatusUnavailable,
				Reason:              fmt.Sprintf("probe %q omitted prompt token usage", p.ID),
				ProbesSent:          i,
				BaselineStartTokens: baseStart.PromptTokens,
				ExpectedClass:       expectedClass,
			}, calls, nil
		}
		rawTokens[i] = res.PromptTokens
		observations = append(observations, TokenizerObservation{
			ProbeID:       p.ID,
			Category:      p.Category,
			PromptTokens:  res.PromptTokens,
			MeasuredDelta: res.PromptTokens - baseStart.PromptTokens,
			LatencyMS:     time.Since(t0).Milliseconds(),
		})
	}

	// Closing baseline detects dynamic hidden prompt injection across requests.
	baseEnd, err := client.Complete(ctx, claimedModel, basePrompt, tokenizerMaxOutputTokens)
	calls++
	if err != nil {
		return nil, calls, fmt.Errorf("tokenizer closing baseline failed: %w", err)
	}
	baseEndTokens := baseStart.PromptTokens
	if baseEnd.HasUsage && baseEnd.PromptTokens > 0 {
		baseEndTokens = baseEnd.PromptTokens
	}
	drift := baseEndTokens - baseStart.PromptTokens

	report := ScoreTokenizerObservations(tb, expectedClass, baseStart.PromptTokens, baseEndTokens, rawTokens, observations)
	if intAbs(drift) > 3 {
		report.Status = TokenizerStatusInconclusive
		report.Reason = fmt.Sprintf("baseline prompt_tokens drifted by %+d tokens (%d -> %d); endpoint may inject variable context", drift, baseStart.PromptTokens, baseEndTokens)
	}
	return report, calls, nil
}

// ScoreTokenizerObservations computes Bayesian posterior probabilities over
// tokenizer classes from raw baseline and probe prompt_tokens measurements.
func ScoreTokenizerObservations(tb *TokenizerBank, expectedClass string, baseStart, baseEnd int, rawTokens []int, observations []TokenizerObservation) *TokenizerReport {
	nProbes := len(rawTokens)
	nClasses := len(tb.Classes)
	baselines := []int{baseStart, baseEnd}
	baseMean := int(math.Round(0.5 * float64(baseStart+baseEnd)))

	exactLogLik := make([]float64, nClasses)
	relLogLik := make([]float64, nClasses)
	l1ByClass := make([]int, nClasses)

	// Precompute per-probe median across classes for the unrelated-tokenizer model.
	probeMedians := make([]float64, nProbes)
	vals := make([]float64, nClasses)
	for j := 0; j < nProbes; j++ {
		for c := 0; c < nClasses; c++ {
			vals[c] = float64(tb.Classes[c].Counts[j])
		}
		probeMedians[j] = medianFloat(vals)
	}

	logUnrelated := math.Inf(-1)
	for c, cls := range tb.Classes {
		l1 := 0
		for j := 0; j < nProbes; j++ {
			l1 += intAbs((rawTokens[j] - baseStart) - cls.Counts[j])
		}
		l1ByClass[c] = l1
		exactLogLik[c] = classMarginalLogLik(baselines, rawTokens, cls.Counts[:nProbes], tokExactEps, tokExactWeight)
		relLogLik[c] = classMarginalLogLik(baselines, rawTokens, cls.Counts[:nProbes], tokRelEps, tokRelWeight)
	}
	logUnrelated = unrelatedMarginalLogLik(baselines, rawTokens, probeMedians, baseMean)

	// Priors: 0.8 exact classes, 0.1 relative classes, 0.1 unrelated.
	logPriorExact := math.Log(0.8 / float64(nClasses))
	logPriorRel := math.Log(0.1 / float64(nClasses))
	logPriorUnrel := math.Log(0.1)

	logJointExact := make([]float64, nClasses)
	logJointRel := make([]float64, nClasses)
	allLogs := make([]float64, 0, 2*nClasses+1)
	for c := 0; c < nClasses; c++ {
		logJointExact[c] = logPriorExact + exactLogLik[c]
		logJointRel[c] = logPriorRel + relLogLik[c]
		allLogs = append(allLogs, logJointExact[c], logJointRel[c])
	}
	logJointUnrel := logPriorUnrel + logUnrelated
	allLogs = append(allLogs, logJointUnrel)
	logNorm := logSumExp(allLogs)

	scores := make([]TokenizerClassScore, nClasses)
	var expectedProb float64
	var expectedL1 int
	expectedIdx := -1
	for c, cls := range tb.Classes {
		// Combine exact + relative posterior mass for class identification.
		pExact := math.Exp(logJointExact[c] - logNorm)
		pRel := math.Exp(logJointRel[c] - logNorm)
		pTotal := pExact + pRel
		scores[c] = TokenizerClassScore{
			Class:       cls.ID,
			Series:      cls.Series,
			Probability: pTotal,
			L1Distance:  l1ByClass[c],
		}
		if expectedClass != "" && cls.ID == expectedClass {
			expectedProb = pTotal
			expectedL1 = l1ByClass[c]
			expectedIdx = c
		}
	}

	sort.SliceStable(scores, func(i, j int) bool {
		if scores[i].Probability != scores[j].Probability {
			return scores[i].Probability > scores[j].Probability
		}
		return scores[i].L1Distance < scores[j].L1Distance
	})

	// Annotate observations with expected deltas when expectedClass is known.
	obsCopy := append([]TokenizerObservation(nil), observations...)
	if expectedIdx >= 0 {
		expCounts := tb.Classes[expectedIdx].Counts
		for j := range obsCopy {
			if j < len(expCounts) {
				obsCopy[j].ExpectedDelta = expCounts[j]
				obsCopy[j].AbsError = intAbs(obsCopy[j].MeasuredDelta - expCounts[j])
			}
		}
	}

	top := scores[0]
	unrelProb := math.Exp(logJointUnrel - logNorm)

	status := TokenizerStatusInconclusive
	reason := ""
	switch {
	case expectedClass == "":
		if top.Probability >= tokDominanceMin && top.Probability >= unrelProb {
			reason = fmt.Sprintf("claimed model has no listed open tokenizer reference; observed tokenizer matches %s (p=%.2f, L1=%d)", top.Class, top.Probability, top.L1Distance)
		} else {
			reason = "claimed model uses an unlisted/proprietary tokenizer; no open tokenizer mismatch detected"
		}
	case expectedProb >= tokMatchThreshold:
		status = TokenizerStatusMatch
		reason = fmt.Sprintf("tokenizer matches expected class %s (p=%.3f, L1=%d)", expectedClass, expectedProb, expectedL1)
	case expectedProb <= tokMismatchThreshold && top.Class != expectedClass && top.Probability >= tokDominanceMin:
		status = TokenizerStatusMismatch
		reason = fmt.Sprintf("expected tokenizer %s (p=%.3f, L1=%d), but usage matches %s (p=%.3f, L1=%d)", expectedClass, expectedProb, expectedL1, top.Class, top.Probability, top.L1Distance)
	case expectedProb <= tokMismatchThreshold && unrelProb >= tokDominanceMin:
		status = TokenizerStatusMismatch
		reason = fmt.Sprintf("expected tokenizer %s (p=%.3f, L1=%d), but usage matches an unlisted tokenizer (p=%.3f)", expectedClass, expectedProb, expectedL1, unrelProb)
	default:
		status = TokenizerStatusInconclusive
		reason = fmt.Sprintf("tokenizer evidence undecided for %s (p=%.3f, top=%s p=%.3f)", expectedClass, expectedProb, top.Class, top.Probability)
	}

	topK := min(5, len(scores))
	for i := 0; i < topK; i++ {
		scores[i].Probability = round4(scores[i].Probability)
	}

	return &TokenizerReport{
		Status:              status,
		Reason:              reason,
		ProbesSent:          nProbes,
		BaselineStartTokens: baseStart,
		BaselineEndTokens:   baseEnd,
		BaselineDrift:       baseEnd - baseStart,
		ExpectedClass:       expectedClass,
		PredictedClass:      top.Class,
		ExpectedProbability: round4(expectedProb),
		PredictedProb:       round4(top.Probability),
		ExpectedL1Distance:  expectedL1,
		PredictedL1Distance: top.L1Distance,
		TopClasses:          scores[:topK],
		Observations:        obsCopy,
	}
}

func tokGeom(rho float64, errAbs int) float64 {
	return ((1.0 - rho) / (1.0 + rho)) * math.Pow(rho, float64(errAbs))
}

func tokLikelihood(eps float64, diff int) float64 {
	e := intAbs(diff)
	return (1.0-eps)*tokGeom(0.02, e) + eps*tokGeom(0.85, e) + 1e-6
}

func classMarginalLogLik(baselines, rawTokens, expected []int, epsList, weights []float64) float64 {
	bCenter := baselines[0]
	terms := make([]float64, 0, 7*len(epsList))
	logInv7 := -math.Log(7.0)
	for b := bCenter - 3; b <= bCenter+3; b++ {
		baseLL := 0.0
		for _, t0 := range baselines {
			baseLL += math.Log(tokLikelihood(0.02, t0-b))
		}
		for ei, eps := range epsList {
			ll := logInv7 + math.Log(weights[ei]) + baseLL
			for j, tj := range rawTokens {
				ll += math.Log(tokLikelihood(eps, tj-b-expected[j]))
			}
			terms = append(terms, ll)
		}
	}
	return logSumExp(terms)
}

func unrelatedMarginalLogLik(baselines, rawTokens []int, probeMedians []float64, bCenter int) float64 {
	terms := make([]float64, 0, 7)
	logInv7 := -math.Log(7.0)
	for b := bCenter - 3; b <= bCenter+3; b++ {
		ll := logInv7
		for _, t0 := range baselines {
			ll += math.Log(tokLikelihood(0.02, t0-b))
		}
		for j, tj := range rawTokens {
			mj := probeMedians[j]
			scale := math.Max(1.5, 0.15*mj)
			rho := math.Exp(-1.0 / scale)
			diff := int(math.Round(math.Abs(float64(tj-b) - mj)))
			ll += math.Log(tokGeom(rho, diff) + 1e-6)
		}
		terms = append(terms, ll)
	}
	return logSumExp(terms)
}

func logSumExp(vals []float64) float64 {
	if len(vals) == 0 {
		return math.Inf(-1)
	}
	m := vals[0]
	for _, v := range vals[1:] {
		if v > m {
			m = v
		}
	}
	if math.IsInf(m, -1) {
		return m
	}
	sum := 0.0
	for _, v := range vals {
		sum += math.Exp(v - m)
	}
	return m + math.Log(sum)
}

// tokenizerMaxOutputTokens is the smallest output cap OpenAI Responses accepts
// (max_output_tokens >= 16); the probe only reads prompt-token usage.
const tokenizerMaxOutputTokens = 16
