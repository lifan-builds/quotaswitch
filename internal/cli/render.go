// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func (a *App) emitJSON(data any) error {
	return a.writeJSON(Envelope{
		SchemaVersion: jsonSchemaVersion,
		Command:       a.commandName(),
		Data:          data,
	})
}

func (a *App) emitJSONExit(exit int, data any) int {
	if err := a.emitJSON(data); err != nil {
		return a.failCode("output_error", "", "could not write JSON output")
	}
	return exit
}

func (a *App) okJSON(data any) int {
	return a.emitJSONExit(0, data)
}

func (a *App) emitJSONError(exit int, doc ErrorDoc) int {
	envelope := Envelope{
		SchemaVersion: jsonSchemaVersion,
		Command:       a.commandName(),
		Error:         &doc,
	}
	if err := a.writeJSON(envelope); err != nil {
		fmt.Fprintf(a.Err, "error: %s\n", doc.Message)
	}
	return exit
}

func (a *App) writeJSON(value any) error {
	encoder := json.NewEncoder(a.Out)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}

func (a *App) commandName() string {
	if a.Command == "" {
		return "unknown"
	}
	return a.Command
}

type accountRow struct {
	Number        int                 `json:"number"`
	ID            string              `json:"id,omitempty"`
	Active        bool                `json:"active"`
	Stored        bool                `json:"stored"`
	Email         string              `json:"email,omitempty"`
	Alias         string              `json:"alias,omitempty"`
	AuthMethod    string              `json:"auth_method,omitempty"`
	ExpiresAt     *time.Time          `json:"expires_at,omitempty"`
	Expired       bool                `json:"expired"`
	AddedAt       *time.Time          `json:"added_at,omitempty"`
	LastUsedAt    *time.Time          `json:"last_used_at,omitempty"`
	Source        string              `json:"source,omitempty"`
	Plan          string              `json:"plan,omitempty"`
	Usage         *usage.Snapshot     `json:"usage,omitempty"`
	ResetCredits  *codex.ResetCredits `json:"reset_credits,omitempty"`
	UsageError    string              `json:"usage_error,omitempty"`
	AuthStatus    string              `json:"auth_status,omitempty"`
	AuthReason    string              `json:"auth_reason,omitempty"`
	AuthCheckedAt *time.Time          `json:"auth_checked_at,omitempty"`
	AuthRetryAt   *time.Time          `json:"auth_retry_at,omitempty"`

	token  *agy.TokenFile
	detail *usage.Detail
	groups *usage.Groups
}

func (r accountRow) displayName() string {
	switch {
	case r.Alias != "" && r.Email != "":
		return r.Alias + " (" + r.Email + ")"
	case r.Email != "":
		return r.Email
	case r.Alias != "":
		return r.Alias
	case r.ID != "":
		return shortID(r.ID)
	default:
		return "(unknown)"
	}
}

func (r accountRow) groupLabel() string {
	switch {
	case r.Alias != "":
		return r.Alias
	case r.ID != "":
		return shortID(r.ID)
	default:
		return "(unknown)"
	}
}

type displayAccountRow struct {
	Header string
	Row    *accountRow
	Index  int
	Indent bool
}

func groupDisplayRows(rows []accountRow) []displayAccountRow {
	result := make([]displayAccountRow, 0, len(rows))
	for i := 0; i < len(rows); {
		end := i + 1
		email := rows[i].Email
		if email != "" {
			for end < len(rows) && strings.EqualFold(rows[end].Email, email) {
				end++
			}
		}
		if end-i > 1 {
			result = append(result, displayAccountRow{Header: email})
			for j := i; j < end; j++ {
				result = append(result, displayAccountRow{Row: &rows[j], Index: j, Indent: true})
			}
		} else {
			result = append(result, displayAccountRow{Row: &rows[i], Index: i})
		}
		i = end
	}
	return result
}

func renderSeatSamples(out io.Writer, rows []accountRow) {
	for _, row := range rows {
		if row.Usage != nil {
			prefix := fmt.Sprintf("%02d  ", row.Number)
			if row.Usage.Stale {
				prefix += "stale "
			}
			renderSample(out, prefix, row.Usage.Sample)
		}
	}
}

func (a *App) renderAccountRows(rows []accountRow, now time.Time) {
	renderSeatSamples(a.Out, rows)
	a.renderAccountTable(rows, now, -1, "\n")
}

func (a *App) renderAccountTable(rows []accountRow, now time.Time, highlight int, newline string) {
	width := a.tableWidth()
	displayRows := groupDisplayRows(rows)
	build := func(compactReset bool) ([]tableColumn, []tableRow, bool) {
		columns, withStatus, withUsage, withResets := accountTableLayout(rows, compactReset)
		tableRows := make([]tableRow, 0, len(displayRows))
		for _, display := range displayRows {
			if display.Header != "" {
				header := display.Header
				if visibleWidth(header) > width {
					header = truncatePlain(header, width)
				}
				tableRows = append(tableRows, tableRow{Group: a.dim(header)})
				continue
			}
			if withUsage && display.Row.Usage != nil && len(display.Row.Usage.Groups) > 1 {
				tableRows = append(tableRows, a.accountGroupTableRows(*display.Row, now, display.Indent, withStatus, withResets, compactReset, display.Index == highlight)...)
				continue
			}
			row := a.accountTableRow(*display.Row, now, nil, display.Indent, withStatus, withUsage, withResets, compactReset)
			row.Highlight = display.Index == highlight
			tableRows = append(tableRows, row)
		}
		return columns, tableRows, withUsage
	}

	columns, tableRows, withUsage := build(false)
	if withUsage {
		fitWidth := width
		if highlight >= 0 {
			fitWidth -= 2
			if fitWidth < 1 {
				fitWidth = 1
			}
		}
		if _, selected := fitTableColumns(fitWidth, columns, tableRows); !tableHasSelectedColumn(columns, selected, "WEEKLY RESET") {
			columns, tableRows, _ = build(true)
		}
	}
	a.renderTable(a.Out, width, columns, tableRows, newline)
}

func (a *App) accountTableRow(row accountRow, now time.Time, checked *bool, indent, withStatus, withUsage, withResets, compactReset bool) tableRow {
	number := "-"
	if row.Number > 0 {
		number = fmt.Sprintf("%02d", row.Number)
	}
	marker := " "
	if row.Active {
		marker = a.green("*")
	}
	account := row.displayName()
	if indent {
		account = "  " + row.groupLabel()
	}
	if checked != nil {
		prefix := "[ ] "
		if *checked {
			prefix = "[x] "
		}
		account = prefix + account
	}
	if !row.Stored {
		account += " (not stored)"
	}
	cells := []string{number, marker, account}
	if withStatus {
		cells = append(cells, a.authStatusCell(row, now))
	}
	if withUsage {
		cells = append(cells,
			a.planCell(row),
			a.usageCell(row, false),
			a.usageCell(row, true),
		)
		if withResets {
			cells = append(cells, a.resetCreditsCell(row))
		}
		cells = append(cells, a.limitGroupCell(row))
		if compactReset {
			var five, weekly *usage.Window
			if row.Usage != nil {
				five, weekly = row.Usage.FiveHour, row.Usage.Weekly
			}
			cells = append(cells, bindingWindowReset(five, weekly, now))
		} else {
			cells = append(cells,
				a.resetCell(row, false),
				a.resetCell(row, true),
			)
		}
	}
	return tableRow{Cells: cells}
}

func compactAuthReason(status, reason string) string {
	reason = strings.TrimSpace(reason)
	if idx := strings.Index(reason, "; retry after "); idx > 0 {
		reason = reason[:idx]
	}
	switch status {
	case codex.AuthStatusQuotaExhausted:
		if strings.EqualFold(reason, "OAuth healthy; quota exhausted") {
			return "OAuth healthy"
		}
	case codex.AuthStatusInvalid:
		if strings.HasPrefix(reason, "relogin required: ") {
			detail := strings.TrimSpace(strings.TrimPrefix(reason, "relogin required: "))
			if detail != "" {
				return detail
			}
			return "relogin required"
		}
	case codex.AuthStatusExpired:
		if strings.EqualFold(reason, "access token expired; refreshable") {
			return "refreshable"
		}
	case codex.AuthStatusTransient:
		if strings.HasPrefix(reason, "rate limited (HTTP 429)") {
			return "HTTP 429"
		}
		if strings.HasPrefix(reason, "refresh temporarily unavailable (") && strings.HasSuffix(reason, ")") {
			return strings.TrimSuffix(strings.TrimPrefix(reason, "refresh temporarily unavailable ("), ")")
		}
	}
	return reason
}

func (a *App) authStatusCell(row accountRow, now time.Time) string {
	status := row.AuthStatus
	if status == "" {
		return "-"
	}
	label := status
	reason := compactAuthReason(status, row.AuthReason)
	if status == codex.AuthStatusTransient && row.AuthRetryAt != nil && row.AuthRetryAt.After(now) {
		if reason != "" {
			label += ": " + reason + " (" + humanUntil(*row.AuthRetryAt, now) + ")"
		} else {
			label += ": retry " + humanUntil(*row.AuthRetryAt, now)
		}
	} else if reason != "" && status != codex.AuthStatusValid {
		label += ": " + reason
	}
	if row.AuthCheckedAt != nil {
		label += " (" + row.AuthCheckedAt.Local().Format("15:04") + ")"
	}
	switch status {
	case codex.AuthStatusValid:
		return a.green(label)
	case codex.AuthStatusInvalid:
		return a.red(label)
	case codex.AuthStatusExpired, codex.AuthStatusTransient, codex.AuthStatusQuotaExhausted:
		return a.yellow(label)
	default:
		return a.yellow(label)
	}
}

func (a *App) accountGroupTableRows(row accountRow, now time.Time, indent, withStatus, withResets, compactReset, highlighted bool) []tableRow {
	groups := row.Usage.Groups
	out := make([]tableRow, 0, len(groups))
	base := a.accountTableRow(row, now, nil, indent, withStatus, false, false, false)
	for i, g := range groups {
		var cells []string
		if i == 0 {
			cells = append(cells, base.Cells...)
			cells = append(cells, a.planCell(row))
		} else {
			if withStatus {
				cells = append(cells, "", " ", "", "", "")
			} else {
				cells = append(cells, "", " ", "", "")
			}
		}
		cells = append(cells,
			a.windowUsageCell(g.FiveHour, row.Usage.Stale),
			a.windowUsageCell(g.Weekly, row.Usage.Stale),
		)
		if withResets {
			if i == 0 {
				cells = append(cells, a.resetCreditsCell(row))
			} else {
				cells = append(cells, "")
			}
		}
		groupName := quotaGroupLabel(g.Name, g.ModelGroup)
		if groupName == "" {
			groupName = "-"
		}
		cells = append(cells, groupName)
		if compactReset {
			cells = append(cells, bindingWindowReset(g.FiveHour, g.Weekly, now))
		} else {
			cells = append(cells,
				windowResetCell(g.FiveHour),
				windowResetCell(g.Weekly),
			)
		}
		out = append(out, tableRow{Cells: cells, Highlight: i == 0 && highlighted})
	}
	return out
}

func bindingWindowReset(five, weekly *usage.Window, now time.Time) string {
	var binding *usage.Window
	for _, w := range []*usage.Window{five, weekly} {
		if w != nil && w.ResetsAt != nil && (binding == nil || w.RemainingPercent < binding.RemainingPercent) {
			binding = w
		}
	}
	if binding == nil {
		return "-"
	}
	return humanUntil(*binding.ResetsAt, now)
}

func (a *App) windowUsageCell(w *usage.Window, stale bool) string {
	if w == nil {
		return "-"
	}
	return a.quotaPercent(w.RemainingPercent, stale)
}

func windowResetCell(w *usage.Window) string {
	if w == nil || w.ResetsAt == nil {
		return "-"
	}
	return w.ResetsAt.Local().Format("2006-01-02 15:04")
}

func quotaGroupLabel(name, group string) string {
	if strings.EqualFold(name, "Gemini Models") {
		switch group {
		case "gemini-4":
			return "Gemini Models (4)"
		case "gemini-3":
			return "Gemini Models (3)"
		case "unknown":
			return "Gemini Models (?)"
		}
	}
	return name
}

func shortQuotaGroupName(name string) string {
	trimmed := strings.TrimSpace(name)
	lower := strings.ToLower(trimmed)
	switch {
	case lower == "gemini models":
		return "Gemini"
	case strings.Contains(lower, "claude") && strings.Contains(lower, "gpt"):
		return "Claude/GPT"
	case lower == "claude family":
		return "Claude/GPT"
	case trimmed == "":
		return "-"
	default:
		return trimmed
	}
}

func (a *App) resetCreditsCell(row accountRow) string {
	if row.ResetCredits == nil {
		return "-"
	}
	count := row.ResetCredits.AvailableCount
	if count <= 0 {
		return a.dim("0")
	}
	label := fmt.Sprintf("%d", count)
	if row.ResetCredits.NextExpiresAt != nil {
		label = fmt.Sprintf("%d (%s)", count, row.ResetCredits.NextExpiresAt.Local().Format("01-02"))
	}
	return a.green(label)
}

func (a *App) planCell(row accountRow) string {
	if row.Plan == "" {
		return "-"
	}
	return row.Plan
}

func (a *App) limitGroupCell(row accountRow) string {
	if row.Usage == nil {
		return "-"
	}
	if group := row.Usage.LimitGroup(); group != "" {
		return group
	}
	return "-"
}

func (a *App) resetCell(row accountRow, weekly bool) string {
	if row.Usage == nil {
		return "-"
	}
	window := row.Usage.FiveHour
	if weekly {
		window = row.Usage.Weekly
	}
	if window == nil || window.ResetsAt == nil {
		return "-"
	}
	return window.ResetsAt.Local().Format("2006-01-02 15:04")
}

func (a *App) usageCell(row accountRow, weekly bool) string {
	snapshot := row.Usage
	if snapshot == nil {
		return "-"
	}
	window := snapshot.FiveHour
	if weekly {
		window = snapshot.Weekly
	}
	if window == nil {
		return "-"
	}
	return a.quotaPercent(window.RemainingPercent, snapshot.Stale)
}

func (a *App) quotaPercent(percent int, stale bool) string {
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	value := fmt.Sprintf("%d%%", percent)
	if stale {
		value += "*"
	}
	switch {
	case percent <= 20:
		return a.red(value)
	case percent <= 50:
		return a.yellow(value)
	default:
		return a.green(value)
	}
}

// visibleWidth approximates terminal width for the small set of styled cells
// used by quotaswitch. ANSI escape sequences are ignored.
func visibleWidth(value string) int {
	width := 0
	inEscape := false
	for _, r := range value {
		if r == '\x1b' {
			inEscape = true
			continue
		}
		if inEscape {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
				inEscape = false
			}
			continue
		}
		width++
	}
	return width
}
