// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package devin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/filelock"
)

const (
	// DefaultHardModel is the canonical Devin CLI model UID preferred for
	// hard-task routing on Devin Max weekly subscriptions.
	DefaultHardModel = "claude-opus-5-5-high"

	// EnvModel is the Devin CLI environment variable for launch-time model override.
	EnvModel = "DEVIN_MODEL"
)

var modelAliases = map[string]string{
	"claude-opus-5-5-high":   "claude-opus-5-5-high",
	"claude-opus-5.5-high":   "claude-opus-5-5-high",
	"claude-opus-5-5":        "claude-opus-5-5-high",
	"claude-opus-5.5":        "claude-opus-5-5-high",
	"opus-5-5-high":          "claude-opus-5-5-high",
	"opus-5.5-high":          "claude-opus-5-5-high",
	"opus55-high":            "claude-opus-5-5-high",
	"opus-55-high":           "claude-opus-5-5-high",
	"opus5.5-high":           "claude-opus-5-5-high",
	"opus55":                 "claude-opus-5-5-high",
	"opus-5.5":               "claude-opus-5-5-high",
	"opus-5-5":               "claude-opus-5-5-high",
	"claude-opus-5-5-xhigh":  "claude-opus-5-5-xhigh",
	"claude-opus-5.5-xhigh":  "claude-opus-5-5-xhigh",
	"opus-5-5-xhigh":         "claude-opus-5-5-xhigh",
	"opus-5.5-xhigh":         "claude-opus-5-5-xhigh",
	"opus55-xhigh":           "claude-opus-5-5-xhigh",
	"opus-55-xhigh":          "claude-opus-5-5-xhigh",
	"claude-opus-5-5-max":    "claude-opus-5-5-max",
	"claude-opus-5.5-max":    "claude-opus-5-5-max",
	"opus-5-5-max":           "claude-opus-5-5-max",
	"opus-5.5-max":           "claude-opus-5-5-max",
	"opus55-max":             "claude-opus-5-5-max",
	"opus-55-max":            "claude-opus-5-5-max",
	"claude-opus-5-5-medium": "claude-opus-5-5-medium",
	"claude-opus-5.5-medium": "claude-opus-5-5-medium",
	"opus-5-5-medium":        "claude-opus-5-5-medium",
	"opus-5.5-medium":        "claude-opus-5-5-medium",
	"opus55-medium":          "claude-opus-5-5-medium",
	"opus-55-medium":         "claude-opus-5-5-medium",
	"claude-opus-5-5-low":    "claude-opus-5-5-low",
	"claude-opus-5.5-low":    "claude-opus-5-5-low",
	"opus-5-5-low":           "claude-opus-5-5-low",
	"opus-5.5-low":           "claude-opus-5-5-low",
	"opus55-low":             "claude-opus-5-5-low",
	"opus-55-low":            "claude-opus-5-5-low",
}

// NormalizeModel resolves friendly Devin model aliases (such as opus-5.5-high
// and opus55-high) to canonical Devin CLI model UIDs and validates generic
// model slugs. Empty input returns ("", nil).
func NormalizeModel(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	lower := strings.ToLower(trimmed)
	if mapped, ok := modelAliases[lower]; ok {
		return mapped, nil
	}
	if len(lower) > 128 {
		return "", fmt.Errorf("model ID exceeds 128 characters")
	}
	if strings.HasPrefix(lower, "-") || strings.HasPrefix(lower, ".") || strings.Contains(lower, "..") {
		return "", fmt.Errorf("invalid model ID format")
	}
	for _, r := range lower {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '.' || r == ':' || r == '/':
		default:
			return "", fmt.Errorf("contains unsupported character %q", r)
		}
	}
	return lower, nil
}

// DefaultConfigPath returns the Devin CLI user config.json path following XDG
// conventions ($XDG_CONFIG_HOME/devin/config.json or ~/.config/devin/config.json).
func DefaultConfigPath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "devin", "config.json")
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".config", "devin", "config.json")
}

// ModelConfigUpdate records an atomic update to Devin's `agent.model` setting
// so callers can safely compare-and-swap roll back failed launches.
type ModelConfigUpdate struct {
	Path        string
	Previous    string
	Current     string
	HadPrevious bool
	Changed     bool
}

// ReadConfiguredModel returns the `agent.model` string from Devin's config.json
// without modifying the file. Missing files or unset keys return ("", nil).
func ReadConfiguredModel(configPath string) (string, error) {
	if strings.TrimSpace(configPath) == "" {
		return "", nil
	}
	raw, err := os.ReadFile(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	root, err := decodeObject(raw)
	if err != nil {
		return "", err
	}
	agentRaw, ok := root["agent"]
	if !ok || isJSONNull(agentRaw) {
		return "", nil
	}
	agentObj, err := decodeObject(agentRaw)
	if err != nil {
		return "", err
	}
	modelRaw, ok := agentObj["model"]
	if !ok || isJSONNull(modelRaw) {
		return "", nil
	}
	var model string
	if err := json.Unmarshal(modelRaw, &model); err != nil {
		return "", fmt.Errorf("devin config agent.model is not a string: %w", err)
	}
	return strings.TrimSpace(model), nil
}

// SetConfiguredModel atomically updates ONLY `agent.model` in Devin's
// config.json while preserving all other fields, hooks, org metadata, and 0600
// permissions. Passing an empty model clears `agent.model`.
func SetConfiguredModel(configPath, model string) (ModelConfigUpdate, error) {
	configPath = strings.TrimSpace(configPath)
	if configPath == "" {
		return ModelConfigUpdate{}, fmt.Errorf("devin config path is empty")
	}
	normalized, err := NormalizeModel(model)
	if err != nil {
		return ModelConfigUpdate{}, err
	}
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		return ModelConfigUpdate{}, fmt.Errorf("create devin config directory: %w", err)
	}
	unlock, err := filelock.Acquire(configPath + ".quotaswitch.lock")
	if err != nil {
		return ModelConfigUpdate{}, fmt.Errorf("lock devin config: %w", err)
	}
	defer unlock()

	root, err := loadOrInitDevinConfig(configPath)
	if err != nil {
		return ModelConfigUpdate{}, err
	}
	agentObj, err := loadAgentObject(root)
	if err != nil {
		return ModelConfigUpdate{}, err
	}
	prev, hadPrev, err := readModelField(agentObj)
	if err != nil {
		return ModelConfigUpdate{}, err
	}

	if normalized == "" && !hadPrev {
		return ModelConfigUpdate{Path: configPath}, nil
	}
	if normalized != "" && hadPrev && prev == normalized {
		return ModelConfigUpdate{
			Path:        configPath,
			Previous:    prev,
			Current:     normalized,
			HadPrevious: true,
			Changed:     false,
		}, nil
	}

	if err := applyModelField(root, agentObj, normalized); err != nil {
		return ModelConfigUpdate{}, err
	}
	encoded, err := encodeConfigObject(root)
	if err != nil {
		return ModelConfigUpdate{}, err
	}
	if err := backup.WriteFileAtomic(configPath, encoded, 0o600); err != nil {
		return ModelConfigUpdate{}, fmt.Errorf("write devin config: %w", err)
	}
	return ModelConfigUpdate{
		Path:        configPath,
		Previous:    prev,
		Current:     normalized,
		HadPrevious: hadPrev,
		Changed:     true,
	}, nil
}

// RestoreConfiguredModel performs a compare-and-swap rollback of a previous
// SetConfiguredModel mutation. If another process changed `agent.model` in the
// meantime, RestoreConfiguredModel leaves the newer setting intact.
func RestoreConfiguredModel(update ModelConfigUpdate) error {
	if !update.Changed || strings.TrimSpace(update.Path) == "" {
		return nil
	}
	unlock, err := filelock.Acquire(update.Path + ".quotaswitch.lock")
	if err != nil {
		return fmt.Errorf("lock devin config for rollback: %w", err)
	}
	defer unlock()

	raw, err := os.ReadFile(update.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	root, err := decodeObject(raw)
	if err != nil {
		return err
	}
	agentObj, err := loadAgentObject(root)
	if err != nil {
		return err
	}
	current, hadCurrent, err := readModelField(agentObj)
	if err != nil {
		return err
	}
	if update.Current == "" {
		if hadCurrent {
			return nil
		}
	} else if !hadCurrent || current != update.Current {
		return nil
	}

	target := ""
	if update.HadPrevious {
		target = update.Previous
	}
	if err := applyModelField(root, agentObj, target); err != nil {
		return err
	}
	encoded, err := encodeConfigObject(root)
	if err != nil {
		return err
	}
	return backup.WriteFileAtomic(update.Path, encoded, 0o600)
}

func loadOrInitDevinConfig(configPath string) (map[string]json.RawMessage, error) {
	raw, err := os.ReadFile(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]json.RawMessage{
			"version": json.RawMessage("1"),
		}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read devin config: %w", err)
	}
	return decodeObject(raw)
}

func decodeObject(raw []byte) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, fmt.Errorf("parse devin config JSON object: %w", err)
	}
	if obj == nil {
		return nil, fmt.Errorf("devin config root must be a JSON object")
	}
	return obj, nil
}

func loadAgentObject(root map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	agentRaw, ok := root["agent"]
	if !ok || isJSONNull(agentRaw) {
		return map[string]json.RawMessage{}, nil
	}
	agentObj, err := decodeObject(agentRaw)
	if err != nil {
		return nil, fmt.Errorf("devin config agent section must be a JSON object: %w", err)
	}
	return agentObj, nil
}

func readModelField(agentObj map[string]json.RawMessage) (string, bool, error) {
	raw, ok := agentObj["model"]
	if !ok || isJSONNull(raw) {
		return "", false, nil
	}
	var model string
	if err := json.Unmarshal(raw, &model); err != nil {
		return "", false, fmt.Errorf("devin config agent.model must be a string: %w", err)
	}
	return strings.TrimSpace(model), true, nil
}

func applyModelField(root, agentObj map[string]json.RawMessage, model string) error {
	if model == "" {
		delete(agentObj, "model")
		if len(agentObj) == 0 {
			delete(root, "agent")
			return nil
		}
	} else {
		rawModel, err := json.Marshal(model)
		if err != nil {
			return err
		}
		agentObj["model"] = json.RawMessage(rawModel)
	}
	rawAgent, err := json.Marshal(agentObj)
	if err != nil {
		return err
	}
	root["agent"] = json.RawMessage(rawAgent)
	return nil
}

func encodeConfigObject(root map[string]json.RawMessage) ([]byte, error) {
	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}
