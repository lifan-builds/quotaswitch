// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package probe

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

//go:embed builtin_bank.json
var builtinBankRaw []byte

// DefaultBank returns a fresh copy of the embedded reference bank.
func DefaultBank() (*Bank, error) {
	return parseBankJSON(builtinBankRaw)
}

// LoadBankFile reads and validates a custom reference bank JSON file.
// Supports both full Bank JSON and a standalone single ReferenceModel JSON object.
func LoadBankFile(path string) (*Bank, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read reference bank %s: %w", path, err)
	}
	return parseBankJSON(raw)
}

func parseBankJSON(raw []byte) (*Bank, error) {
	var bank Bank
	if err := json.Unmarshal(raw, &bank); err != nil {
		return nil, fmt.Errorf("parse reference bank JSON: %w", err)
	}
	if len(bank.Models) == 0 {
		// Allow single ReferenceModel files written directly by users.
		var single ReferenceModel
		if err := json.Unmarshal(raw, &single); err == nil && strings.TrimSpace(single.ID) != "" && len(single.Counts) == Dimension {
			bank = Bank{
				SchemaVersion: 1,
				ValueMin:      ValueMin,
				ValueMax:      ValueMax,
				Models:        []ReferenceModel{single},
			}
		}
	}
	if err := validateBank(&bank); err != nil {
		return nil, err
	}
	return &bank, nil
}

func validateBank(bank *Bank) error {
	if bank == nil {
		return errors.New("reference bank is nil")
	}
	if bank.ValueMin == 0 {
		bank.ValueMin = ValueMin
	}
	if bank.ValueMax == 0 {
		bank.ValueMax = ValueMax
	}
	if bank.ValueMin != ValueMin || bank.ValueMax != ValueMax {
		return fmt.Errorf("unsupported reference range %d..%d (expected %d..%d)", bank.ValueMin, bank.ValueMax, ValueMin, ValueMax)
	}
	for i := range bank.Models {
		m := &bank.Models[i]
		m.ID = strings.TrimSpace(m.ID)
		if m.ID == "" {
			return fmt.Errorf("reference model #%d has empty id", i)
		}
		if len(m.Counts) != Dimension {
			return fmt.Errorf("reference model %q has %d counts (expected %d)", m.ID, len(m.Counts), Dimension)
		}
		total := 0
		for _, c := range m.Counts {
			if c < 0 {
				return fmt.Errorf("reference model %q has negative count %d", m.ID, c)
			}
			total += c
		}
		if total == 0 {
			return fmt.Errorf("reference model %q has zero total count", m.ID)
		}
	}
	if bank.Tokenizer != nil {
		nProbes := len(bank.Tokenizer.Probes)
		for _, cls := range bank.Tokenizer.Classes {
			if strings.TrimSpace(cls.ID) == "" {
				return errors.New("tokenizer class has empty id")
			}
			if len(cls.Counts) != nProbes {
				return fmt.Errorf("tokenizer class %q has %d counts (expected %d)", cls.ID, len(cls.Counts), nProbes)
			}
		}
	}
	return nil
}

// MergeBank overlays custom models and optional tokenizer overrides onto base.
// Matching model IDs (case-insensitive) replace the base entry.
func MergeBank(base, overlay *Bank) (*Bank, error) {
	if base == nil && overlay == nil {
		return DefaultBank()
	}
	if base == nil {
		return overlay, nil
	}
	if overlay == nil {
		return base, nil
	}
	out := &Bank{
		SchemaVersion: base.SchemaVersion,
		Source:        base.Source,
		ValueMin:      ValueMin,
		ValueMax:      ValueMax,
		Models:        make([]ReferenceModel, len(base.Models)),
		Tokenizer:     base.Tokenizer,
	}
	copy(out.Models, base.Models)
	idxByKey := make(map[string]int, len(out.Models))
	for i, m := range out.Models {
		idxByKey[normalizeModelKey(m.ID)] = i
	}
	for _, m := range overlay.Models {
		key := normalizeModelKey(m.ID)
		if idx, exists := idxByKey[key]; exists {
			out.Models[idx] = m
		} else {
			idxByKey[key] = len(out.Models)
			out.Models = append(out.Models, m)
		}
	}
	if overlay.Tokenizer != nil && len(overlay.Tokenizer.Probes) > 0 && len(overlay.Tokenizer.Classes) > 0 {
		out.Tokenizer = overlay.Tokenizer
	}
	if err := validateBank(out); err != nil {
		return nil, err
	}
	return out, nil
}

// SaveReferenceModel writes or merges a probed ReferenceModel into a JSON bank file.
func SaveReferenceModel(path string, entry ReferenceModel) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("reference save path is empty")
	}
	if strings.TrimSpace(entry.ID) == "" || len(entry.Counts) != Dimension {
		return errors.New("cannot save incomplete reference fingerprint")
	}
	var existing *Bank
	if raw, err := os.ReadFile(path); err == nil {
		existing, err = parseBankJSON(raw)
		if err != nil {
			return fmt.Errorf("existing reference file %s is invalid: %w", path, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read existing reference file %s: %w", path, err)
	}

	overlay := &Bank{
		SchemaVersion: 1,
		Source:        "quotaswitch ops probe --reference-save",
		ValueMin:      ValueMin,
		ValueMax:      ValueMax,
		Models:        []ReferenceModel{entry},
	}
	merged, err := MergeBank(existing, overlay)
	if err != nil {
		return err
	}
	merged.Tokenizer = nil // keep saved user reference files compact and model-focused
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create parent dir for %s: %w", path, err)
	}
	data, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0o600)
}

// NormalizeModelName strips provider prefixes (e.g. "openai/") and routing suffixes (":flex").
func NormalizeModelName(name string) string {
	s := strings.TrimSpace(name)
	if slash := strings.LastIndexByte(s, '/'); slash >= 0 {
		s = s[slash+1:]
	}
	if colon := strings.IndexByte(s, ':'); colon >= 0 {
		s = s[:colon]
	}
	return strings.TrimSpace(s)
}

func normalizeModelKey(name string) string {
	return strings.ToLower(NormalizeModelName(name))
}

// ResolveReferenceModel looks up a claimed model in the bank by exact normalized ID
// or dated-snapshot prefix match (e.g. "gpt-5.4-2026-03-01" -> "gpt-5.4").
func ResolveReferenceModel(bank *Bank, claimed string) (ReferenceModel, bool) {
	if bank == nil {
		return ReferenceModel{}, false
	}
	key := normalizeModelKey(claimed)
	if key == "" {
		return ReferenceModel{}, false
	}
	for _, m := range bank.Models {
		if normalizeModelKey(m.ID) == key || (m.DisplayName != "" && normalizeModelKey(m.DisplayName) == key) {
			return m, true
		}
	}
	// Fallback: match longest bank ID that is a dash-delimited prefix of a dated snapshot.
	bestIdx := -1
	bestLen := 0
	for i, m := range bank.Models {
		mk := normalizeModelKey(m.ID)
		if strings.HasPrefix(key, mk+"-") && len(mk) > bestLen {
			bestIdx = i
			bestLen = len(mk)
		}
	}
	if bestIdx >= 0 {
		return bank.Models[bestIdx], true
	}
	return ReferenceModel{}, false
}

type tokenizerModelRule struct {
	re    *regexp.Regexp
	class string
}

var tokenizerModelRules = []tokenizerModelRule{
	{regexp.MustCompile(`^(gpt-4o|chatgpt-4o|gpt-4\.[15]|gpt-5|gpt-6|o[134](-|$)|codex-mini|gpt-oss)`), "o200k"},
	{regexp.MustCompile(`^(gpt-4(-|$)|(gpt-3\.5|gpt-35)-turbo)`), "cl100k"},
	{regexp.MustCompile(`^(gemini-(2\.[05]|3|4)|gemini-(flash|pro|helium)|gemma-?[34])`), "gemma3"},
	{regexp.MustCompile(`^(gemini-(1\.[05]|pro-vision)|gemma-?2)`), "gemma2"},
	{regexp.MustCompile(`^(deepseek-(chat|reasoner|flash|v3|v4))`), "deepseek-v3"},
	{regexp.MustCompile(`^(qwen3\.5|qwen3\.8|qwen4)`), "qwen3.5"},
	{regexp.MustCompile(`^(qwen-?2|qwen2\.5|qwen3(-|$))`), "qwen2"},
	{regexp.MustCompile(`^(meta-)?llama-?4`), "llama4"},
	{regexp.MustCompile(`^(meta-)?llama-?3`), "llama3"},
	{regexp.MustCompile(`^glm-?5`), "glm-5"},
	{regexp.MustCompile(`^(kimi|moonshot)`), "kimi"},
	{regexp.MustCompile(`^minimax`), "minimax"},
	{regexp.MustCompile(`^(mistral-5|ministral|mistral-nemo|mistral-large|mistral-small)`), "tekken"},
}

// ExpectedTokenizerClass resolves the expected tokenizer class ID for a claimed model.
// Returns "" if the model uses a proprietary/unlisted tokenizer (e.g. Claude, Grok) or is unknown.
func ExpectedTokenizerClass(bank *Bank, claimed string) string {
	if ref, ok := ResolveReferenceModel(bank, claimed); ok && ref.TokenizerClass != "" {
		return ref.TokenizerClass
	}
	key := normalizeModelKey(claimed)
	if key == "" {
		return ""
	}
	for _, rule := range tokenizerModelRules {
		if rule.re.MatchString(key) {
			return rule.class
		}
	}
	return ""
}
