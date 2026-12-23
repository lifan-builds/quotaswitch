// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

const NativePoolPath = "/quotaswitch/codex"

type codexRoutingSettings struct {
	Provider string  `toml:"model_provider"`
	BaseURL  *string `toml:"openai_base_url"`
}

func readCodexRouting(home string) ([]byte, codexRoutingSettings, error) {
	var settings codexRoutingSettings
	if home == "" {
		return nil, settings, errors.New("Codex home is unavailable")
	}
	raw, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, settings, nil
	}
	if err == nil {
		err = toml.Unmarshal(raw, &settings)
	}
	return raw, settings, err
}

func isCodexPoolURL(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && u.Scheme == "http" && u.User == nil && u.Path == NativePoolPath &&
		u.RawQuery == "" && u.Fragment == "" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback())
}

func CodexPoolURL(home string) string {
	_, settings, err := readCodexRouting(home)
	if err != nil || (settings.Provider != "" && settings.Provider != "openai") || settings.BaseURL == nil || !isCodexPoolURL(*settings.BaseURL) {
		return ""
	}
	return strings.TrimSuffix(*settings.BaseURL, NativePoolPath)
}

func CodexPoolEnabled(home string) bool {
	return CodexPoolURL(home) != ""
}

func codexPoolConfig(home, gatewayURL string) ([]byte, error) {
	endpoint := strings.TrimRight(gatewayURL, "/") + NativePoolPath
	if !isCodexPoolURL(endpoint) {
		return nil, errors.New("Codex requires a loopback gateway address")
	}
	raw, settings, err := readCodexRouting(home)
	if err != nil {
		return nil, err
	}
	if settings.Provider != "" && settings.Provider != "openai" {
		return nil, fmt.Errorf("Codex uses provider %q; select the OpenAI provider to pool its accounts", settings.Provider)
	}
	if settings.BaseURL != nil {
		if *settings.BaseURL == endpoint {
			return nil, nil
		}
		return nil, errors.New("openai_base_url is already configured in the Codex config; clear it before enabling this gateway")
	}
	line := "openai_base_url = " + strconv.Quote(endpoint) + "\n"
	return append([]byte(line), raw...), nil
}

func CheckCodexPoolSettings(home, gatewayURL string) error {
	_, err := codexPoolConfig(home, gatewayURL)
	return err
}

func EnableCodexPool(home, gatewayURL string) error {
	config, err := codexPoolConfig(home, gatewayURL)
	if err != nil || config == nil {
		return err
	}
	return backup.WriteFileAtomic(filepath.Join(home, "config.toml"), config, 0o600)
}

func DisableCodexPool(home string) error {
	raw, settings, err := readCodexRouting(home)
	if err != nil || settings.BaseURL == nil || !isCodexPoolURL(*settings.BaseURL) {
		return err
	}
	var parser unstable.Parser
	parser.Reset(raw)
	for parser.NextExpression() {
		expr := parser.Expression()
		if expr.Kind == unstable.Table || expr.Kind == unstable.ArrayTable {
			break
		}
		if expr.Kind != unstable.KeyValue {
			continue
		}
		key := expr.Key()
		key.Next()
		if !key.IsLast() || string(key.Node().Data) != "openai_base_url" {
			continue
		}
		start := key.Node().Raw.Offset
		value := expr.Value().Raw
		end := value.Offset + value.Length
		if int(end) < len(raw) && raw[end] == '\n' {
			end++
		}
		return backup.WriteFileAtomic(filepath.Join(home, "config.toml"), append(raw[:start], raw[end:]...), 0o600)
	}
	return errors.New("could not locate openai_base_url in Codex config")
}
