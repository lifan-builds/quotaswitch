// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"golang.org/x/term"
)

type tableColumn struct {
	Header   string
	Min      int
	Max      int
	Priority int
	Right    bool
	Required bool
	Flex     bool
}

type tableRow struct {
	Cells     []string
	Group     string
	Highlight bool
	Spacer    bool
}

func rowsHaveStatusColumn(rows []accountRow) bool {
	for _, row := range rows {
		if row.AuthMethod == codex.AuthModeChatGPT {
			return true
		}
		if row.AuthStatus != "" && row.AuthStatus != codex.AuthStatusValid && row.AuthStatus != codex.AuthStatusQuotaExhausted {
			return true
		}
	}
	return false
}

func accountTableLayout(rows []accountRow, compactReset bool) ([]tableColumn, bool, bool, bool) {
	base := []tableColumn{
		{Header: "#", Min: 2, Max: 2, Priority: 0, Right: true, Required: true},
		{Header: "", Min: 1, Max: 1, Priority: 0, Required: true},
		{Header: "ACCOUNT", Min: 12, Max: 48, Priority: 1, Required: true, Flex: true},
	}
	withStatus := rowsHaveStatusColumn(rows)
	if withStatus {
		base = append(base, tableColumn{Header: "STATUS", Min: 12, Max: 60, Priority: 2, Required: true, Flex: true})
	}
	withUsage := false
	withResets := false
	multiGroup := false
	for _, row := range rows {
		if row.Plan != "" || row.Usage != nil {
			withUsage = true
		}
		if row.ResetCredits != nil {
			withResets = true
		}
		if row.Usage != nil && len(row.Usage.Groups) > 1 {
			multiGroup = true
		}
	}
	if !withUsage {
		return base, withStatus, false, false
	}
	columns := append(base,
		tableColumn{Header: "PLAN", Min: 4, Max: 8, Priority: 3},
		tableColumn{Header: "5H", Min: 4, Max: 5, Priority: 4, Right: true},
		tableColumn{Header: "WEEKLY", Min: 6, Max: 10, Priority: 5, Right: true},
	)
	nextPriority := 6
	if withResets {
		columns = append(columns, tableColumn{Header: "RESETS", Min: 6, Max: 11, Priority: nextPriority, Right: true})
		nextPriority++
	}
	groupPriority := nextPriority
	if multiGroup {
		groupPriority = 2
	}
	columns = append(columns, tableColumn{Header: "GROUP", Min: 10, Max: 24, Priority: groupPriority})
	if compactReset {
		columns = append(columns, tableColumn{Header: "RESET", Min: 5, Max: 24, Priority: nextPriority + 1})
	} else {
		columns = append(columns,
			tableColumn{Header: "5H RESET", Min: 16, Max: 16, Priority: nextPriority + 1},
			tableColumn{Header: "WEEKLY RESET", Min: 16, Max: 16, Priority: nextPriority + 2},
		)
	}
	return columns, withStatus, true, withResets
}

func tableHasSelectedColumn(columns []tableColumn, selected []int, header string) bool {
	for _, idx := range selected {
		if idx >= 0 && idx < len(columns) && columns[idx].Header == header {
			return true
		}
	}
	return false
}

func (a *App) tableWidth() int {
	if a.Width > 0 {
		return a.Width
	}
	if a.StdoutFile != nil {
		if width, _, err := term.GetSize(int(a.StdoutFile.Fd())); err == nil && width > 0 {
			return width
		}
	}
	return 120
}

func (a *App) tableHeight() int {
	if a.Height > 0 {
		return a.Height
	}
	if a.StdoutFile != nil {
		if _, height, err := term.GetSize(int(a.StdoutFile.Fd())); err == nil && height > 0 {
			return height
		}
	}
	return 24
}

func (a *App) renderTable(out io.Writer, width int, columns []tableColumn, rows []tableRow, newline string) {
	a.renderTableRows(out, width, columns, rows, rows, newline)
}

func (a *App) renderTableRows(out io.Writer, width int, columns []tableColumn, widthRows []tableRow, rows []tableRow, newline string) {
	hasCursor := false
	for _, row := range rows {
		if row.Highlight {
			hasCursor = true
			break
		}
	}
	tableWidth := width
	if hasCursor {
		tableWidth -= 2
		if tableWidth < 1 {
			tableWidth = 1
		}
	}
	widths, selected := fitTableColumns(tableWidth, columns, widthRows)
	headers := make([]string, len(columns))
	for i := range columns {
		headers[i] = columns[i].Header
	}
	headerPrefix := ""
	if hasCursor {
		headerPrefix = "  "
	}
	a.writeTableRow(out, columns, selected, widths, headers, false, headerPrefix, newline)
	for _, row := range rows {
		if row.Spacer {
			fmt.Fprint(out, newline)
			continue
		}
		if row.Group != "" {
			fmt.Fprint(out, headerPrefix+row.Group+newline)
			continue
		}
		rowPrefix := ""
		if hasCursor {
			if row.Highlight {
				rowPrefix = a.green(">") + " "
			} else {
				rowPrefix = "  "
			}
		}
		a.writeTableRow(out, columns, selected, widths, row.Cells, row.Highlight, rowPrefix, newline)
	}
}

func fitTableColumns(width int, columns []tableColumn, rows []tableRow) ([]int, []int) {
	natural := make([]int, len(columns))
	for i, column := range columns {
		natural[i] = visibleWidth(column.Header)
		if natural[i] < column.Min {
			natural[i] = column.Min
		}
		if column.Max > 0 && natural[i] > column.Max {
			natural[i] = column.Max
		}
	}
	for _, row := range rows {
		if row.Group != "" || row.Spacer {
			continue
		}
		for i := range columns {
			if i >= len(row.Cells) {
				continue
			}
			cellWidth := visibleWidth(row.Cells[i])
			if cellWidth > natural[i] {
				natural[i] = cellWidth
			}
			if columns[i].Max > 0 && natural[i] > columns[i].Max {
				natural[i] = columns[i].Max
			}
		}
	}

	chosen := make([]bool, len(columns))
	widths := make([]int, len(columns))
	for i, column := range columns {
		if column.Required {
			chosen[i] = true
			widths[i] = column.Min
			if !column.Flex {
				widths[i] = natural[i]
			}
		}
	}
	optional := make([]int, 0, len(columns))
	for i, column := range columns {
		if !column.Required {
			optional = append(optional, i)
		}
	}
	sort.Slice(optional, func(i, j int) bool {
		return columns[optional[i]].Priority < columns[optional[j]].Priority
	})
	for _, index := range optional {
		trialChosen := append([]bool(nil), chosen...)
		trialWidths := append([]int(nil), widths...)
		trialChosen[index] = true
		trialWidths[index] = natural[index]
		if chosenTotal(trialChosen, trialWidths) <= width {
			chosen = trialChosen
			widths = trialWidths
		}
	}

	var flexIndices []int
	for i, column := range columns {
		if chosen[i] && column.Flex {
			flexIndices = append(flexIndices, i)
		}
	}
	if len(flexIndices) > 0 {
		if total := chosenTotal(chosen, widths); total < width {
			remaining := width - total
			for remaining > 0 {
				grew := false
				for _, idx := range flexIndices {
					if widths[idx] < natural[idx] && remaining > 0 {
						widths[idx]++
						remaining--
						grew = true
					}
				}
				if !grew {
					break
				}
			}
		} else if total > width {
			over := total - width
			for over > 0 {
				shrunk := false
				for _, idx := range flexIndices {
					if widths[idx] > 1 && over > 0 {
						widths[idx]--
						over--
						shrunk = true
					}
				}
				if !shrunk {
					break
				}
			}
		}
	}

	selected := make([]int, 0, len(columns))
	for i := range columns {
		if chosen[i] {
			selected = append(selected, i)
		}
	}
	return widths, selected
}

func chosenTotal(chosen []bool, widths []int) int {
	total := 0
	count := 0
	for i := range chosen {
		if !chosen[i] {
			continue
		}
		if count > 0 {
			total += 2
		}
		total += widths[i]
		count++
	}
	return total
}

func (a *App) writeTableRow(out io.Writer, columns []tableColumn, selected []int, widths []int, cells []string, highlight bool, prefix string, newline string) {
	var builder strings.Builder
	builder.WriteString(prefix)
	for position, index := range selected {
		if position > 0 {
			builder.WriteString("  ")
		}
		cell := ""
		if index < len(cells) {
			cell = cells[index]
		}
		cell = truncateStyled(cell, widths[index])
		if highlight {
			if columns[index].Header == "ACCOUNT" {
				cell = a.bold(a.cyan(cell))
			} else if strings.TrimSpace(cell) != "" {
				cell = a.bold(cell)
			}
		}
		padding := widths[index] - visibleWidth(cell)
		if columns[index].Right {
			if padding > 0 {
				builder.WriteString(strings.Repeat(" ", padding))
			}
			builder.WriteString(cell)
		} else {
			builder.WriteString(cell)
			if padding > 0 {
				builder.WriteString(strings.Repeat(" ", padding))
			}
		}
	}
	line := strings.TrimRight(builder.String(), " ")
	fmt.Fprint(out, line+newline)
}

func truncatePlain(value string, width int) string {
	if width <= 0 {
		return ""
	}
	if visibleWidth(value) <= width {
		return value
	}
	runes := []rune(value)
	if width == 1 {
		return "…"
	}
	return string(runes[:width-1]) + "…"
}
