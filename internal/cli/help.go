// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

func (a *App) printHelp() int {
	return a.writeHelp(`QuotaSwitch for Antigravity and Codex
Usage: quotaswitch <command> [options] [--json] [--no-color]

  quota                 See both pools and reset times. Add --watch to refresh.
  login  agy|codex      Sign in and save an account.
  switch agy|codex      Choose an account by name or number.
  gateway               Pool accounts locally. Try gateway status.

Run quotaswitch help all for advanced commands, or help <command> for options.
`)
}

func (a *App) printCommandHelp(command string) int {
	switch command {
	case "all", "account", "ops", "login", "switch":
		var menu strings.Builder
		fmt.Fprintln(&menu, "Usage: quotaswitch <command> --help")
		for _, name := range slices.Sorted(maps.Keys(specIndex)) {
			spec := specIndex[name]
			if command == "all" || strings.HasPrefix(spec.Name, command+" ") {
				fmt.Fprintf(&menu, "  %-21s %s\n", spec.Name, spec.Summary)
			}
		}
		return a.writeHelp(menu.String())
	}
	spec := specForName(command)
	if spec == nil {
		return a.usageTop("unknown help topic %q", command)
	}
	var help strings.Builder
	fmt.Fprintln(&help, "Usage:")
	for _, line := range spec.Usage {
		fmt.Fprintf(&help, "  %s\n", line)
	}
	if spec.Description != "" {
		fmt.Fprintln(&help)
		fmt.Fprintln(&help, spec.Description)
	}
	if len(spec.Options) > 0 {
		fmt.Fprintln(&help)
		fmt.Fprintln(&help, "Options:")
		width := optionWidth(spec.Options)
		for _, option := range spec.Options {
			fmt.Fprintf(&help, "  %-*s  %s\n", width, option.Flag, option.Description)
		}
	}
	if len(spec.Examples) > 0 {
		fmt.Fprintln(&help)
		fmt.Fprintln(&help, "Examples:")
		for _, example := range spec.Examples {
			fmt.Fprintf(&help, "  %s\n", example)
		}
	}
	if len(spec.Notes) > 0 {
		fmt.Fprintln(&help)
		fmt.Fprintln(&help, "Notes:")
		for _, note := range spec.Notes {
			fmt.Fprintf(&help, "  %s\n", note)
		}
	}
	return a.writeHelp(help.String())
}

func (a *App) writeHelp(help string) int {
	if a.JSON {
		return a.okJSON(map[string]string{"help": help})
	}
	fmt.Fprint(a.Out, help)
	return 0
}

func (a *App) usage(spec *CommandSpec, format string, args ...any) int {
	lines := []string{"quotaswitch <command> [options]"}
	hint := "Run `quotaswitch help` for usage."
	if spec != nil {
		lines = spec.Usage
		hint = fmt.Sprintf("Run `quotaswitch %s --help` for help and examples.", spec.Name)
	}
	message := fmt.Sprintf(format, args...)
	if a.JSON {
		return a.emitJSONError(2, ErrorDoc{Code: "usage", Message: message, Hint: hint})
	}
	fmt.Fprintf(a.Err, "error: %s\n\n", message)
	fmt.Fprintln(a.Err, "Usage:")
	for _, line := range lines {
		fmt.Fprintf(a.Err, "  %s\n", line)
	}
	fmt.Fprintln(a.Err)
	fmt.Fprintf(a.Err, "hint: %s\n", hint)
	return 2
}

func (a *App) usageFor(name, format string, args ...any) int {
	return a.usage(specForName(name), format, args...)
}

func (a *App) usageTop(format string, args ...any) int {
	return a.usage(nil, format, args...)
}

func optionWidth(options []OptionSpec) int {
	width := 12
	for _, option := range options {
		if len(option.Flag) > width {
			width = len(option.Flag)
		}
	}
	return width
}
