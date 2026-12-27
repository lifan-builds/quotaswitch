// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

const (
	claudeURL    = "ANTHROPIC_BASE_URL"
	claudeToken  = "ANTHROPIC_AUTH_TOKEN"
	claudeAPIKey = "ANTHROPIC_API_KEY"
)

func claudeSettingsPath(path string) string {
	if path != "" {
		return path
	}
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".claude")
	}
	return filepath.Join(dir, "settings.json")
}

type claudeSettings struct {
	path string
	root map[string]json.RawMessage
	env  map[string]json.RawMessage
}

func readClaudeSettings(path string) (claudeSettings, error) {
	s := claudeSettings{claudeSettingsPath(path), make(map[string]json.RawMessage), make(map[string]json.RawMessage)}
	raw, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(raw, &s.root); err != nil {
		return s, err
	}
	if s.root == nil {
		return s, errors.New("expected a Claude Code settings object")
	}
	if env, ok := s.root["env"]; ok {
		if err := json.Unmarshal(env, &s.env); err != nil {
			return s, err
		}
		if s.env == nil {
			return s, errors.New("expected a Claude Code env object")
		}
	}
	return s, nil
}

func (s claudeSettings) backupPath() string { return s.path + ".quotaswitch.json" }

func (s claudeSettings) save() error {
	env, err := json.Marshal(s.env)
	if err != nil {
		return err
	}
	s.root["env"] = env
	raw, err := json.MarshalIndent(s.root, "", "  ")
	if err != nil {
		return err
	}
	return backup.WriteFileAtomic(s.path, append(raw, '\n'), 0600)
}

func (s claudeSettings) enable(url, key string) error {
	if !fileExists(s.backupPath()) {
		previous := map[string]json.RawMessage{}
		for _, name := range []string{claudeURL, claudeToken, claudeAPIKey} {
			if v, ok := s.env[name]; ok {
				previous[name] = v
			}
		}
		raw, err := json.Marshal(previous)
		if err != nil {
			return err
		}
		if err := backup.WriteFileAtomic(s.backupPath(), raw, 0600); err != nil {
			return err
		}
	}
	s.env[claudeURL], _ = json.Marshal(url)
	if key == "" {
		key = gateway.DefaultAPIKey
	}
	s.env[claudeToken], _ = json.Marshal(key)
	// Keep the user's provider key out of gateway requests.
	delete(s.env, claudeAPIKey)
	return s.save()
}

func (s claudeSettings) disable() error {
	raw, err := os.ReadFile(s.backupPath())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var previous map[string]json.RawMessage
	if err := json.Unmarshal(raw, &previous); err != nil {
		return err
	}
	for _, name := range []string{claudeURL, claudeToken, claudeAPIKey} {
		if v, ok := previous[name]; ok {
			s.env[name] = v
		} else {
			delete(s.env, name)
		}
	}
	if err := s.save(); err != nil {
		return err
	}
	return os.Remove(s.backupPath())
}

func (a *App) claudeGatewayStatus(path string) int {
	s, err := readClaudeSettings(path)
	if err != nil {
		return a.failCode("gateway_settings_failed", "", "could not read Claude Code settings: %v", err)
	}
	enabled := fileExists(s.backupPath()) && len(s.env[claudeURL]) > 0 && len(s.env[claudeToken]) > 0
	if a.JSON {
		return a.okJSON(map[string]any{"client": "claude-code", "settings_path": s.path, "enabled": enabled})
	}
	fmt.Fprintf(a.Out, "Claude Code gateway enabled: %v (%s)\n", enabled, s.path)
	return 0
}
