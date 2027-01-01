// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package probe

import (
	"net/http"
	"time"
)

const (
	ValueMin  = 1
	ValueMax  = 355
	Dimension = ValueMax - ValueMin + 1

	DefaultRounds          = 3
	DefaultSamplesPerRound = 300
	DefaultTokenizerProbes = 12
	DefaultTimeout         = 45 * time.Second

	WireAPIChatCompletions = "chat_completions"
	WireAPIResponses       = "responses"

	VerdictMatch              = "match"
	VerdictSuspectedDowngrade = "suspected_downgrade"
	VerdictInconclusive       = "inconclusive"
	VerdictSkipped            = "skipped"

	TokenizerStatusMatch        = "match"
	TokenizerStatusMismatch     = "mismatch"
	TokenizerStatusInconclusive = "inconclusive"
	TokenizerStatusUnavailable  = "unavailable"
	TokenizerStatusSkipped      = "skipped"
)

// Bank stores reference integer distributions and tokenizer probe signatures.
type Bank struct {
	SchemaVersion int              `json:"schema_version"`
	Source        string           `json:"source,omitempty"`
	ValueMin      int              `json:"value_min"`
	ValueMax      int              `json:"value_max"`
	Models        []ReferenceModel `json:"models"`
	Tokenizer     *TokenizerBank   `json:"tokenizer,omitempty"`
}

// ReferenceModel stores an empirical 1..355 integer distribution for a model.
type ReferenceModel struct {
	ID             string `json:"id"`
	DisplayName    string `json:"display_name,omitempty"`
	Family         string `json:"family,omitempty"`
	TokenizerClass string `json:"tokenizer_class,omitempty"`
	ResponseCount  int    `json:"response_count,omitempty"`
	Counts         []int  `json:"counts"`
}

// TokenizerBank stores deterministic tokenizer probe prompts and expected token counts.
type TokenizerBank struct {
	WrapperPrefix string           `json:"wrapper_prefix"`
	WrapperSuffix string           `json:"wrapper_suffix"`
	Probes        []TokenizerProbe `json:"probes"`
	Classes       []TokenizerClass `json:"classes"`
}

// TokenizerProbe is a single short multilingual/structural text snippet.
type TokenizerProbe struct {
	ID       string `json:"id"`
	Category string `json:"category"`
	Text     string `json:"text"`
}

// TokenizerClass is a known tokenizer family with expected token counts per probe.
type TokenizerClass struct {
	ID     string `json:"id"`
	Lab    string `json:"lab,omitempty"`
	Series string `json:"series,omitempty"`
	Counts []int  `json:"counts"`
}

// Config specifies a silent-downgrade probe execution.
type Config struct {
	BaseURL          string
	APIKey           string
	ExtraHeaders     map[string]string
	WireAPI          string
	ClaimedModel     string
	ProfileName      string
	Rounds           int
	SamplesPerRound  int
	RunTokenizer     bool
	TokenizerProbes  int
	DryRun           bool
	ReferenceSave    string
	Timeout          time.Duration
	Bank             *Bank
	HTTPClient       *http.Client
	SkipDistribution bool
}

// FavoriteInteger highlights a disproportionately frequent integer in 1..355.
type FavoriteInteger struct {
	Value int     `json:"value"`
	Count int     `json:"count"`
	Ratio float64 `json:"ratio_vs_uniform"`
}

// RoundDiagnostic records extraction quality for one random-integer round.
type RoundDiagnostic struct {
	Round         int    `json:"round"`
	Expected      int    `json:"expected"`
	Parsed        int    `json:"parsed"`
	Minimum       int    `json:"minimum"`
	OutOfRange    int    `json:"out_of_range"`
	Accepted      bool   `json:"accepted"`
	PromptTokens  int    `json:"prompt_tokens,omitempty"`
	ResponseModel string `json:"response_model,omitempty"`
	LatencyMS     int64  `json:"latency_ms"`
	Error         string `json:"error,omitempty"`
}

// SequenceMetrics checks whether the number order looks like an LLM reply
// rather than a sorted list or external RNG tool output.
type SequenceMetrics struct {
	Autocorrelation float64 `json:"autocorrelation"`
	SmallStepShare  float64 `json:"small_step_share"`
	NearbyPairShare float64 `json:"nearby_pair_share"`
	ModelLike       bool    `json:"model_like"`
}

// DistributionFeatures summarizes statistical habits of observed integers.
type DistributionFeatures struct {
	TotalNumbers   int               `json:"total_numbers"`
	UniqueNumbers  int               `json:"unique_numbers"`
	EntropyBits    float64           `json:"entropy_bits"`
	MaxEntropyBits float64           `json:"max_entropy_bits"`
	RangeBuckets   []float64         `json:"range_buckets"`
	FinalDigits    []float64         `json:"final_digits"`
	TopFavorites   []FavoriteInteger `json:"top_favorites"`
	Counts         []int             `json:"-"`
}

// ModelScore compares observed numbers against one reference model in the bank.
type ModelScore struct {
	Model             string  `json:"model"`
	DisplayName       string  `json:"display_name,omitempty"`
	Family            string  `json:"family,omitempty"`
	Rank              int     `json:"rank"`
	CompositeDistance float64 `json:"composite_distance"`
	JSDivergence      float64 `json:"js_divergence"`
	BucketJSD         float64 `json:"bucket_js_divergence"`
	HellingerDistance float64 `json:"hellinger_distance"`
	CosineDistance    float64 `json:"cosine_distance"`
	ZScore            float64 `json:"z_score"`
	Probability       float64 `json:"probability"`
}

// DistributionReport contains the full random-integer fingerprint analysis.
type DistributionReport struct {
	RoundsRequested int                   `json:"rounds_requested"`
	RoundsAccepted  int                   `json:"rounds_accepted"`
	SamplesPerRound int                   `json:"samples_per_round"`
	ClaimedInBank   bool                  `json:"claimed_in_bank"`
	ClaimedRank     int                   `json:"claimed_rank,omitempty"`
	ClaimedScore    *ModelScore           `json:"claimed_score,omitempty"`
	TopMatch        *ModelScore           `json:"top_match,omitempty"`
	ZGap            float64               `json:"z_gap,omitempty"`
	Sequence        *SequenceMetrics      `json:"sequence,omitempty"`
	Features        *DistributionFeatures `json:"features,omitempty"`
	TopMatches      []ModelScore          `json:"top_matches,omitempty"`
	Rounds          []RoundDiagnostic     `json:"rounds,omitempty"`
}

// TokenizerObservation records one deterministic tokenizer probe call.
type TokenizerObservation struct {
	ProbeID       string `json:"probe_id"`
	Category      string `json:"category"`
	PromptTokens  int    `json:"prompt_tokens"`
	MeasuredDelta int    `json:"measured_delta"`
	ExpectedDelta int    `json:"expected_delta,omitempty"`
	AbsError      int    `json:"abs_error,omitempty"`
	LatencyMS     int64  `json:"latency_ms"`
}

// TokenizerClassScore ranks one candidate tokenizer family.
type TokenizerClassScore struct {
	Class       string  `json:"class"`
	Series      string  `json:"series,omitempty"`
	Probability float64 `json:"probability"`
	L1Distance  int     `json:"l1_distance"`
}

// TokenizerReport contains the tokenizer usage probe result.
type TokenizerReport struct {
	Status              string                 `json:"status"`
	Reason              string                 `json:"reason,omitempty"`
	ProbesSent          int                    `json:"probes_sent"`
	BaselineStartTokens int                    `json:"baseline_start_tokens,omitempty"`
	BaselineEndTokens   int                    `json:"baseline_end_tokens,omitempty"`
	BaselineDrift       int                    `json:"baseline_drift,omitempty"`
	ExpectedClass       string                 `json:"expected_class,omitempty"`
	PredictedClass      string                 `json:"predicted_class,omitempty"`
	ExpectedProbability float64                `json:"expected_probability,omitempty"`
	PredictedProb       float64                `json:"predicted_probability,omitempty"`
	ExpectedL1Distance  int                    `json:"expected_l1_distance,omitempty"`
	PredictedL1Distance int                    `json:"predicted_l1_distance,omitempty"`
	TopClasses          []TokenizerClassScore  `json:"top_classes,omitempty"`
	Observations        []TokenizerObservation `json:"observations,omitempty"`
}

// DryRunPlan describes planned requests when --dry-run is active.
type DryRunPlan struct {
	Endpoint            string `json:"endpoint"`
	WireAPI             string `json:"wire_api"`
	DistributionRounds  int    `json:"distribution_rounds"`
	SamplesPerRound     int    `json:"samples_per_round"`
	TokenizerEnabled    bool   `json:"tokenizer_enabled"`
	TokenizerCalls      int    `json:"tokenizer_calls"`
	TotalPlannedCalls   int    `json:"total_planned_calls"`
	ClaimedInBank       bool   `json:"claimed_in_bank"`
	ExpectedTokenizer   string `json:"expected_tokenizer,omitempty"`
	ReferenceBankModels int    `json:"reference_bank_models"`
}

// Report is the top-level structured output of `quotaswitch ops probe`.
type Report struct {
	Verdict           string              `json:"verdict"`
	Confidence        float64             `json:"confidence"`
	Distance          float64             `json:"distance,omitempty"`
	Reason            string              `json:"reason"`
	Target            string              `json:"target"`
	Profile           string              `json:"profile,omitempty"`
	WireAPI           string              `json:"wire_api"`
	ClaimedModel      string              `json:"claimed_model"`
	ObservedModel     string              `json:"observed_model,omitempty"`
	DryRun            bool                `json:"dry_run,omitempty"`
	GuardBlocked      bool                `json:"guard_blocked,omitempty"`
	GuardReason       string              `json:"guard_reason,omitempty"`
	CooldownUntil     string              `json:"cooldown_until,omitempty"`
	RequestsSent      int                 `json:"requests_sent"`
	ElapsedMS         int64               `json:"elapsed_ms"`
	ReferenceSavedTo  string              `json:"reference_saved_to,omitempty"`
	Plan              *DryRunPlan         `json:"plan,omitempty"`
	Distribution      *DistributionReport `json:"distribution,omitempty"`
	Tokenizer         *TokenizerReport    `json:"tokenizer,omitempty"`
	BenchmarkMarkdown string              `json:"benchmark_markdown,omitempty"`
}
