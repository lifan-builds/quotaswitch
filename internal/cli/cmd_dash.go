// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

const (
	creditExpiryWarnWindow     = 5 * 24 * time.Hour
	creditExpiryCriticalWindow = 24 * time.Hour
	defaultDashWatchInterval   = 60 * time.Second
	minDashWatchInterval       = 5 * time.Second
	maxDashWatchInterval       = time.Hour
)

type dashReport struct {
	Antigravity       []accountRow                  `json:"antigravity"`
	AntigravityAlerts []string                      `json:"antigravity_alerts,omitempty"`
	CodexSeats        []accountRow                  `json:"codex_seats"`
	Codex             codexSummary                  `json:"codex"`
	CreditGrants      []gateway.AccountCreditStatus `json:"credit_grants"`
	Relays            []gateway.AccountCreditStatus `json:"relays,omitempty"`
	Routing           gateway.RoutingSummary        `json:"routing"`
	Gateway           gatewayStatus                 `json:"gateway"`
	UpdatedAt         time.Time                     `json:"updated_at"`
}

func (a *App) cmdDash(args []string) int {
	fs := a.newFlagSet("quota")
	watch := fs.Bool("watch", false, "redraw the dashboard every refresh interval")
	interval := fs.Duration("interval", defaultDashWatchInterval, "refresh interval for --watch (5s-1h)")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("quota", "quota takes no arguments")
	}
	if *interval < minDashWatchInterval || *interval > maxDashWatchInterval {
		return a.usageFor("quota", "interval must be between %s and %s", minDashWatchInterval, maxDashWatchInterval)
	}
	if !*watch {
		return a.dashOnce(nil)
	}
	if cache, ok := a.Usage.(*usage.Cache); ok {
		cache.SetTTL(*interval / 2)
	}
	var prev []string
	for {
		if code := a.dashOnce(&prev); code != 0 {
			return code
		}
		time.Sleep(*interval)
	}
}

// dashOnce renders one dashboard. A non-nil frame switches text output to an
// in-place ANSI repaint that rewrites only lines that changed since the last frame.
func (a *App) dashOnce(frame *[]string) int {
	report, err := a.collectDash()
	if err != nil {
		return a.failCode("registry_error", "Run `quotaswitch account status` to check storage.", "could not build the dashboard: %v", err)
	}
	if a.JSON {
		return a.okJSON(report)
	}
	lines := a.dashLines(report)
	if frame != nil {
		if height := a.tableHeight(); len(lines) > height {
			lines = append(lines[:height-1], a.dim(fmt.Sprintf("… %d more line(s); enlarge the terminal", len(lines)-height+1)))
		}
	}
	if frame == nil {
		fmt.Fprintln(a.Out, strings.Join(lines, "\n"))
		return 0
	}
	var buf strings.Builder
	if *frame == nil {
		buf.WriteString("\x1b[H\x1b[2J")
	}
	for i, line := range lines {
		if i < len(*frame) && (*frame)[i] == line {
			continue
		}
		fmt.Fprintf(&buf, "\x1b[%d;1H%s\x1b[K", i+1, line)
	}
	for i := len(lines); i < len(*frame); i++ {
		fmt.Fprintf(&buf, "\x1b[%d;1H\x1b[K", i+1)
	}
	fmt.Fprint(a.Out, buf.String())
	*frame = lines
	return 0
}

func (a *App) collectDash() (dashReport, error) {
	now := a.now()
	report := dashReport{UpdatedAt: now.UTC(), CreditGrants: []gateway.AccountCreditStatus{}}
	var agyErr, codexErr error
	var codexRows []accountRow
	var store *codex.Store
	if a.CodexStore != nil && a.CodexStore.Exists() {
		store = a.CodexStore
	}
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		report.Antigravity, agyErr = a.agyAccountRows(true)
	}()
	go func() {
		defer wg.Done()
		if store != nil {
			data, err := store.LoadSynced(now)
			if err != nil {
				codexErr = err
				return
			}
			codexRows = a.buildCodexAccountRows(store, data, now, true)
		}
	}()
	go func() {
		defer wg.Done()
		sPath := a.gatewaySettingsPath("")
		listen := strings.TrimSpace(a.GatewayListenAddr)
		if listen == "" {
			listen = gateway.DefaultListenAddr
		}
		if s, err := gateway.LoadAntigravitySettings(sPath); err == nil && s.Gateway != nil && s.Gateway.Enabled {
			if custom := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s.Gateway.URL), "http://"), "https://"); custom != "" {
				listen = strings.TrimRight(custom, "/")
			}
		}
		report.Gateway = gatewayStatusFor(listen, sPath)
		report.Gateway.CodexPooling = codex.CodexPoolEnabled(a.gatewayCodexHome())
	}()
	wg.Wait()
	if agyErr != nil {
		return report, agyErr
	}
	if codexErr != nil {
		return report, codexErr
	}
	pool := gateway.NewPool(store, a.Store, a.Storage, nil)
	pool.Now = a.now
	// A cold routing lookup may import live credentials. The dashboard
	// shows the pre-import roster and must surface ledger errors first.
	var initial *gateway.CreditsReport
	if store != nil && len(codexRows) == 0 {
		var err error
		initial, err = pool.CreditsSummary()
		if err != nil {
			return report, err
		}
	}
	for _, row := range report.Antigravity {
		if pct, ok := agyRowHeadroomPct(row); ok {
			pool.UpdateSeatHeadroom(gateway.BackendAgy, row.ID, pct)
		}
	}
	seats := []accountRow{}
	for _, row := range codexRows {
		if row.AuthMethod != codex.AuthModeChatGPT {
			continue
		}
		seats = append(seats, row)
		if pct, ok := minRowRemainingPct(row); ok {
			pool.UpdateCodexSeatHeadroom(row.ID, pct, row.Usage != nil && row.Usage.FiveHour != nil)
		}
	}
	routing, credits, creditsErr := pool.RoutingSummary(a.gatewayCodexHome(), nil)
	if initial != nil {
		credits, creditsErr = initial, nil
	}
	if creditsErr != nil {
		return report, creditsErr
	}
	report.CodexSeats = seats
	report.Codex = summarizeCodex(codexRows, credits, now)
	report.Codex.UsageFetched = true
	officialGrants := make([]gateway.AccountCreditStatus, 0, len(credits.Accounts))
	var relays []gateway.AccountCreditStatus
	for _, st := range credits.Accounts {
		if st.IsRelay {
			relays = append(relays, st)
		} else {
			officialGrants = append(officialGrants, st)
		}
	}
	report.CreditGrants = officialGrants
	report.Relays = relays
	report.Routing = routing
	mergeLiveRoutingStats(&report.Routing, report.Gateway.Health)
	report.AntigravityAlerts = a.collectDashAntigravityAlerts()
	return report, nil
}

func agyRowHeadroomPct(row accountRow) (int, bool) {
	if row.Usage == nil || row.UsageError != "" {
		return 0, false
	}
	return row.Usage.PrimaryHeadroom()
}

func (a *App) collectDashAntigravityAlerts() []string {
	var alerts []string
	if a.Store != nil {
		if reg, err := a.Store.Load(); err == nil {
			if proc, ok := a.inspectAgyProcesses(reg); ok {
				if warn := staleAgyWarningText(proc); warn != "" {
					alerts = append(alerts, "WARNING: "+warn)
				}
			}
		}
	}
	return alerts
}

func minRowRemainingPct(row accountRow) (int, bool) {
	if row.Usage == nil {
		return 0, false
	}
	pct := 100
	has := false
	if row.Usage.FiveHour != nil {
		pct = row.Usage.FiveHour.RemainingPercent
		has = true
	}
	if row.Usage.Weekly != nil && (!has || row.Usage.Weekly.RemainingPercent < pct) {
		pct = row.Usage.Weekly.RemainingPercent
		has = true
	}
	return pct, has
}

func mergeLiveRoutingStats(dst *gateway.RoutingSummary, health map[string]any) {
	if dst == nil || health == nil {
		return
	}
	rm, ok := health["routing"].(map[string]any)
	if !ok {
		return
	}
	// Use live targets so transient gateway cooldowns are visible.
	live := *dst
	if raw, err := json.Marshal(rm); err == nil && json.Unmarshal(raw, &live) == nil {
		*dst = live
	}
}

func (a *App) dashLines(r dashReport) []string {
	now := a.now()
	width := a.tableWidth()
	var buf bytes.Buffer
	section := func(title, detail string) {
		line := a.bold(title)
		if detail != "" {
			line += "  " + a.dim(detail)
		}
		fmt.Fprintf(&buf, "\n%s\n", line)
	}
	fmt.Fprintln(&buf, a.bold("quotaswitch quota")+"  "+a.dim(now.Local().Format("2006-01-02 15:04:05")))

	section("Antigravity", fmt.Sprintf("%d account(s)%s", len(r.Antigravity), activeSuffix(r.Antigravity)))
	for _, alert := range r.AntigravityAlerts {
		fmt.Fprintln(&buf, a.bold(a.yellow(alert)))
	}
	if len(r.Antigravity) > 0 {
		renderSeatSamples(&buf, r.Antigravity)
		a.renderDashSeats(&buf, width, r.Antigravity, now)
	}

	o := r.Codex.OAuth
	detail := fmt.Sprintf("%d/%d with headroom · %.2f seat-equivalents", o.SeatsWithHeadroom, o.Seats, o.HeadroomSeats)
	if o.SeatsExhausted > 0 {
		detail += fmt.Sprintf(" · %d exhausted", o.SeatsExhausted)
	}
	if o.SeatsInvalid > 0 {
		detail += fmt.Sprintf(" · %d invalid", o.SeatsInvalid)
	}
	if o.SeatsTransient > 0 {
		detail += fmt.Sprintf(" · %d transient", o.SeatsTransient)
	}
	if o.SeatsUnknown > 0 {
		detail += fmt.Sprintf(" · %d unknown", o.SeatsUnknown)
	}
	if o.NextResetAt != nil {
		detail += " · next reset " + humanUntil(*o.NextResetAt, now)
	}
	section("Codex OAuth", detail)
	if warn := a.dashResetExpiryWarning(r.CodexSeats, now); warn != "" {
		fmt.Fprintln(&buf, warn)
	}
	if len(r.CodexSeats) > 0 {
		a.renderDashSeats(&buf, width, r.CodexSeats, now)
	}

	c := r.Codex.APICredits
	detail = fmt.Sprintf("$%.2f across %d/%d active org(s)", c.TotalRemainingUSD, c.ActiveOrgs, c.Orgs)
	if e := c.EarliestExpiry; e != nil {
		detail += fmt.Sprintf(" · next expiry %s %s", e.Name, humanUntil(e.ExpiresAt, now))
	}
	if c.Orgs > 0 && c.SafetyFloorUSD > 0 {
		detail += fmt.Sprintf(" · $%.2f usable ($%.0f/org floor)", c.TotalUsableUSD, c.SafetyFloorUSD)
	}
	section("API credits", detail)
	if forecast := a.dashCreditForecastLine(c); forecast != "" {
		fmt.Fprintln(&buf, forecast)
	}
	if warn := a.dashCreditExpiryWarning(r.CreditGrants, now); warn != "" {
		fmt.Fprintln(&buf, warn)
	}
	if len(r.CreditGrants) > 0 {
		a.renderDashCredits(&buf, width, r.CreditGrants, now)
	}

	if len(r.Relays) > 0 {
		activeRelays := 0
		if r.Codex.Relays != nil {
			activeRelays = r.Codex.Relays.Active
		}
		section("Relays", fmt.Sprintf("%d/%d active fallback relay(s)", activeRelays, len(r.Relays)))
		a.renderDashRelays(&buf, width, r.Relays)
	}

	fmt.Fprintf(&buf, "\n%s  %s\n", a.bold("Routing"), a.dashRoutingLine(r.Routing))
	if r.Gateway.CodexPooling {
		fmt.Fprintf(&buf, "%s  %s\n", a.bold("Codex"), codexRouteLine(r.Routing))
	}
	if r.Routing.PrimaryRequests+r.Routing.BackgroundRequests > 0 {
		fmt.Fprintf(&buf, "%s  %s\n", a.bold("Traffic"), a.dashTrafficLine(r.Routing))
	}
	fmt.Fprintf(&buf, "%s  %s\n", a.bold("Gateway"), a.dashGatewayLine(r.Gateway))
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	for i := range lines {
		lines[i] = truncateStyled(lines[i], width)
	}
	return lines
}

func truncateStyled(value string, width int) string {
	if width <= 0 {
		return ""
	}
	if visibleWidth(value) <= width {
		return value
	}
	var b strings.Builder
	visible := 0
	inEscape := false
	for _, r := range value {
		switch {
		case r == '\x1b':
			inEscape = true
		case inEscape:
			inEscape = !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'))
		case visible == width-1:
			b.WriteString("…")
			if strings.Contains(value, "\x1b[") {
				b.WriteString("\x1b[0m")
			}
			return b.String()
		default:
			visible++
		}
		b.WriteRune(r)
	}
	return b.String()
}

func activeSuffix(rows []accountRow) string {
	for _, row := range rows {
		if row.Active {
			return " · active " + row.displayName()
		}
	}
	return ""
}

func (a *App) renderDashSeats(buf *bytes.Buffer, width int, rows []accountRow, now time.Time) {
	withResets := false
	withGroups := false
	for _, row := range rows {
		if row.ResetCredits != nil {
			withResets = true
		}
		if row.Usage != nil && len(row.Usage.Groups) > 0 {
			withGroups = true
		}
	}
	columns := []tableColumn{
		{Header: "#", Min: 2, Max: 2, Right: true, Required: true},
		{Header: "", Min: 1, Max: 1, Required: true},
		{Header: "ACCOUNT", Min: 12, Max: 48, Required: true, Flex: true},
		{Header: "PLAN", Min: 4, Max: 12, Priority: 3},
	}
	withStatus := rowsHaveStatusColumn(rows)
	if withStatus {
		columns = append(columns[:3], append([]tableColumn{{Header: "STATUS", Min: 12, Max: 54, Priority: 2, Required: true, Flex: true}}, columns[3:]...)...)
	}
	if withGroups {
		columns = append(columns, tableColumn{Header: "GROUP", Min: 6, Max: 18, Required: true})
	}
	columns = append(columns,
		tableColumn{Header: "5H", Min: 4, Max: 5, Right: true, Required: true},
		tableColumn{Header: "WEEKLY", Min: 6, Max: 6, Right: true, Required: true},
	)
	if withResets {
		columns = append(columns, tableColumn{Header: "RESETS", Min: 6, Max: 11, Right: true, Priority: 1})
	}
	columns = append(columns, tableColumn{Header: "RESET", Min: 5, Max: 24, Priority: 2})

	if !withGroups {
		table := make([]tableRow, len(rows))
		for i, row := range rows {
			base := a.accountTableRow(row, now, nil, false, withStatus, false, false, false)
			cells := append([]string{}, base.Cells...)
			cells = append(cells, a.planCell(row), a.usageCell(row, false), a.usageCell(row, true))
			if withResets {
				cells = append(cells, a.resetCreditsCell(row))
			}
			cells = append(cells, a.dashResetCell(row, now))
			table[i] = tableRow{Cells: cells}
		}
		a.renderTable(buf, width, columns, table, "\n")
		return
	}

	table := make([]tableRow, 0, len(rows)*2)
	for _, row := range rows {
		base := a.accountTableRow(row, now, nil, false, withStatus, false, false, false)
		if row.Usage == nil || len(row.Usage.Groups) == 0 {
			cells := append(base.Cells, a.planCell(row), "-", a.usageCell(row, false), a.usageCell(row, true))
			if withResets {
				cells = append(cells, a.resetCreditsCell(row))
			}
			cells = append(cells, a.dashResetCell(row, now))
			table = append(table, tableRow{Cells: cells})
			continue
		}
		for gi, g := range row.Usage.Groups {
			var cells []string
			if gi == 0 {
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
				shortQuotaGroupName(quotaGroupLabel(g.Name, g.ModelGroup)),
				a.windowUsageCell(g.FiveHour, row.Usage.Stale),
				a.windowUsageCell(g.Weekly, row.Usage.Stale),
			)
			if withResets {
				if gi == 0 {
					cells = append(cells, a.resetCreditsCell(row))
				} else {
					cells = append(cells, "")
				}
			}
			cells = append(cells, a.dashGroupResetCell(g, row.UsageError, now))
			table = append(table, tableRow{Cells: cells})
		}
	}
	a.renderTable(buf, width, columns, table, "\n")
}

func (a *App) dashGroupResetCell(g usage.GroupSummary, usageError string, now time.Time) string {
	if usageError != "" {
		return a.red(usageError)
	}
	return bindingWindowReset(g.FiveHour, g.Weekly, now)
}

func (a *App) dashResetExpiryWarning(rows []accountRow, now time.Time) string {
	var (
		totalExpiring int
		seatCount     int
		earliestName  string
		earliestUntil time.Duration
		earliestAt    time.Time
	)
	for _, row := range rows {
		if row.ResetCredits == nil || !row.ResetCredits.HasAvailable(now) {
			continue
		}
		seatExpiring := 0
		var seatSoonest *time.Time
		for _, c := range row.ResetCredits.Credits {
			if !strings.EqualFold(strings.TrimSpace(c.Status), "available") || c.ExpiresAt == nil {
				continue
			}
			until := c.ExpiresAt.Sub(now)
			if until <= 0 || until >= creditExpiryWarnWindow {
				continue
			}
			seatExpiring++
			if seatSoonest == nil || c.ExpiresAt.Before(*seatSoonest) {
				t := *c.ExpiresAt
				seatSoonest = &t
			}
		}
		if seatExpiring == 0 && len(row.ResetCredits.Credits) == 0 && row.ResetCredits.NextExpiresAt != nil {
			until := row.ResetCredits.NextExpiresAt.Sub(now)
			if until > 0 && until < creditExpiryWarnWindow {
				seatExpiring = row.ResetCredits.AvailableCount
				t := *row.ResetCredits.NextExpiresAt
				seatSoonest = &t
			}
		}
		if seatExpiring == 0 || seatSoonest == nil {
			continue
		}
		seatCount++
		totalExpiring += seatExpiring
		until := seatSoonest.Sub(now)
		if seatCount == 1 || until < earliestUntil {
			earliestUntil = until
			earliestAt = *seatSoonest
			earliestName = row.displayName()
		}
	}
	if totalExpiring == 0 {
		return ""
	}
	var msg string
	if seatCount == 1 {
		msg = fmt.Sprintf("WARNING: %d reset credit(s) expiring <5d (%s %s)", totalExpiring, earliestName, humanUntil(earliestAt, now))
	} else {
		msg = fmt.Sprintf("WARNING: %d reset credit(s) expiring <5d (%d seats; next %s %s)", totalExpiring, seatCount, earliestName, humanUntil(earliestAt, now))
	}
	if earliestUntil <= creditExpiryCriticalWindow {
		return a.bold(a.red(msg))
	}
	return a.bold(a.yellow(msg))
}

// dashResetCell shows when the most constrained quota window refills, or the
// fetch error when quota could not be read.
func (a *App) dashResetCell(row accountRow, now time.Time) string {
	if row.UsageError != "" {
		return a.red(row.UsageError)
	}
	if row.Usage == nil {
		return "-"
	}
	return bindingWindowReset(row.Usage.FiveHour, row.Usage.Weekly, now)
}

func creditExpiryUntil(g gateway.AccountCreditStatus, now time.Time) (time.Duration, bool) {
	if g.ExpiresAt == nil || g.Expired || g.Exhausted || g.RemainingUSD <= 0 {
		return 0, false
	}
	until := g.ExpiresAt.Sub(now)
	if until <= 0 || until >= creditExpiryWarnWindow {
		return 0, false
	}
	return until, true
}

func (a *App) dashCreditExpiryWarning(grants []gateway.AccountCreditStatus, now time.Time) string {
	var (
		count         int
		totalUSD      float64
		earliestName  string
		earliestUntil time.Duration
		earliestAt    time.Time
	)
	for _, g := range grants {
		until, ok := creditExpiryUntil(g, now)
		if !ok {
			continue
		}
		count++
		totalUSD += g.RemainingUSD
		if count == 1 || until < earliestUntil {
			earliestUntil = until
			earliestAt = *g.ExpiresAt
			earliestName = g.Alias
			if earliestName == "" {
				earliestName = g.Email
			}
		}
	}
	if count == 0 {
		return ""
	}
	var msg string
	if count == 1 {
		msg = fmt.Sprintf("WARNING: $%.2f expiring <5d (%s %s)", totalUSD, earliestName, humanUntil(earliestAt, now))
	} else {
		msg = fmt.Sprintf("WARNING: $%.2f expiring <5d (%d orgs; next %s %s)", totalUSD, count, earliestName, humanUntil(earliestAt, now))
	}
	if earliestUntil <= creditExpiryCriticalWindow {
		return a.bold(a.red(msg))
	}
	return a.bold(a.yellow(msg))
}

func (a *App) dashCreditForecastLine(c apiCreditSummary) string {
	if c.Orgs == 0 {
		return ""
	}
	if c.TotalRemainingUSD <= 0 {
		return a.dim("Burn $0.00/d · all grants exhausted")
	}
	if c.EarliestExpiry == nil {
		if c.DepletesInDays != nil {
			return a.dim(fmt.Sprintf("Burn $%.2f/d · depletes in %.1fd", c.BurnRateUSDPerDay, *c.DepletesInDays))
		}
		return a.dim(fmt.Sprintf("Burn $%.2f/d · no expiry", c.BurnRateUSDPerDay))
	}
	parts := []string{
		fmt.Sprintf("Burn $%.2f/d", c.BurnRateUSDPerDay),
		fmt.Sprintf("soonest %.1fd", c.EarliestExpiry.ExpiresInDays),
	}
	switch {
	case c.BurnRateUSDPerDay > 0 && c.ProjectedUnspentUSD <= 0.005 && c.DepletesInDays != nil:
		parts = append(parts, a.green(fmt.Sprintf("on track (0 in %.1fd)", *c.DepletesInDays)))
	case c.BurnRateUSDPerDay > 0:
		parts = append(parts, a.yellow(fmt.Sprintf("need $%.2f/d · ~$%.2f at risk", c.RequiredBurnUSDPerDay, c.ProjectedUnspentUSD)))
	default:
		parts = append(parts, fmt.Sprintf("need $%.2f/d · idle ($%.2f unspent)", c.RequiredBurnUSDPerDay, c.ProjectedUnspentUSD))
	}
	return strings.Join(parts, " · ")
}

func (a *App) dashGrantForecastCell(g gateway.AccountCreditStatus) string {
	switch g.ForecastStatus {
	case "expired", "exhausted":
		return a.dim("-")
	case "safety_floor":
		return a.yellow("at floor")
	case "on_track":
		if g.DepletesInDays != nil {
			return a.green(fmt.Sprintf("0 in %.1fd", *g.DepletesInDays))
		}
	case "at_risk":
		if g.DaysUntilExpiry != nil {
			return a.yellow(fmt.Sprintf("%.1fd · -$%.0f", *g.DaysUntilExpiry, math.Ceil(g.ProjectedUnspentUSD)))
		}
	case "idle":
		if g.DaysUntilExpiry != nil && g.RequiredBurnUSDPerDay != nil {
			return a.dim(fmt.Sprintf("%.1fd · $%.0f/d", *g.DaysUntilExpiry, math.Ceil(*g.RequiredBurnUSDPerDay)))
		}
	case "depleting":
		if g.DepletesInDays != nil {
			return fmt.Sprintf("0 in %.1fd", *g.DepletesInDays)
		}
	}
	return "-"
}

func (a *App) renderDashCredits(buf *bytes.Buffer, width int, grants []gateway.AccountCreditStatus, now time.Time) {
	columns := []tableColumn{
		{Header: "ORG", Min: 10, Max: 32, Required: true, Flex: true},
		{Header: "LEFT", Min: 7, Max: 10, Right: true, Required: true},
		{Header: "USABLE", Min: 7, Max: 10, Right: true, Priority: 2},
		{Header: "GRANT", Min: 7, Max: 10, Right: true, Priority: 3},
		{Header: "BURN", Min: 8, Max: 10, Right: true, Priority: 1},
		{Header: "EXPIRES", Min: 10, Max: 10, Priority: 2},
		{Header: "IN", Min: 7, Max: 16, Required: true},
		{Header: "FORECAST", Min: 8, Max: 16, Priority: 0},
	}
	table := make([]tableRow, len(grants))
	for i, g := range grants {
		name := g.Alias
		if name == "" {
			name = g.Email
		}
		left := fmt.Sprintf("$%.2f", g.RemainingUSD)
		usable := fmt.Sprintf("$%.2f", g.UsableUSD)
		switch {
		case g.Expired || g.Exhausted:
			left = a.dim(left)
			usable = a.dim(usable)
		case g.AtSafetyFloor:
			left = a.yellow(left)
			usable = a.yellow(usable)
		case g.RemainingPercent <= 20:
			left = a.red(left)
		}
		burn := fmt.Sprintf("$%.2f/d", g.BurnRateUSDPerDay)
		if g.Expired || g.Exhausted || g.BurnRateUSDPerDay <= 0 {
			burn = a.dim(burn)
		}
		expires, in := "-", "-"
		if g.ExpiresAt != nil {
			expires = g.ExpiresAt.UTC().Format("2006-01-02")
			in = humanUntil(*g.ExpiresAt, now)
			until := g.ExpiresAt.Sub(now)
			switch {
			case g.Expired || until <= 0:
				in = a.dim("expired")
			case g.Exhausted:
				in = a.dim("exhausted")
			case g.AtSafetyFloor:
				in = a.yellow("floor")
			case g.RemainingUSD > 0 && until <= creditExpiryCriticalWindow:
				name = a.bold(a.red(name))
				expires = a.red(expires)
				in = a.bold(a.red(in + " !"))
			case g.RemainingUSD > 0 && until < creditExpiryWarnWindow:
				name = a.bold(a.yellow(name))
				expires = a.yellow(expires)
				in = a.bold(a.yellow(in + " !"))
			}
		} else if g.Exhausted && !g.Expired {
			in = a.dim("exhausted")
		} else if g.AtSafetyFloor {
			in = a.yellow("floor")
		}
		table[i] = tableRow{Cells: []string{name, left, usable, fmt.Sprintf("$%.2f", g.GrantUSD), burn, expires, in, a.dashGrantForecastCell(g)}}
	}
	a.renderTable(buf, width, columns, table, "\n")
}

func (a *App) renderDashRelays(buf *bytes.Buffer, width int, relays []gateway.AccountCreditStatus) {
	columns := []tableColumn{
		{Header: "RELAY", Min: 10, Max: 24, Required: true},
		{Header: "BASE URL", Min: 16, Max: 42, Required: true, Flex: true},
		{Header: "WIRE", Min: 6, Max: 16, Priority: 2},
		{Header: "MODELS", Min: 6, Max: 24, Priority: 1},
		{Header: "FLOOR", Min: 6, Max: 8, Right: true, Priority: 2},
		{Header: "USABLE", Min: 7, Max: 10, Right: true, Priority: 1},
		{Header: "STATUS", Min: 6, Max: 14, Required: true},
	}
	table := make([]tableRow, len(relays))
	for i, r := range relays {
		modelsStr := "all"
		if len(r.Models) > 0 {
			modelsStr = strings.Join(r.Models, ",")
		}
		usableStr := "prepaid"
		if r.GrantUSD > 0 {
			usableStr = fmt.Sprintf("$%.2f/$%.0f", r.UsableUSD, r.GrantUSD)
		}
		status := a.green("ready")
		switch {
		case r.Expired:
			status = a.dim("expired")
		case r.Exhausted:
			status = a.red("exhausted")
		case r.AtSafetyFloor:
			status = a.yellow("floor")
		case r.CoolingDown:
			status = a.yellow("cooling")
		}
		table[i] = tableRow{Cells: []string{
			r.Alias,
			r.BaseURL,
			r.WireAPI,
			modelsStr,
			fmt.Sprintf("$%.2f", r.SafetyFloorUSD),
			usableStr,
			status,
		}}
	}
	a.renderTable(buf, width, columns, table, "\n")
}

func shortRouteAccount(label string) string {
	if idx := strings.Index(label, " ("); idx > 0 && strings.HasSuffix(label, ")") {
		return label[:idx]
	}
	return label
}

func codexRouteLine(rt gateway.RoutingSummary) string {
	credit := rt.CodexCredit
	relay := rt.CodexRelay
	if credit != nil {
		target := fmt.Sprintf("%s (%s)", credit.Account, credit.Model)
		if rt.OAuthCandidates == 0 {
			return "OAuth exhausted -> " + target
		}
		line := "OAuth first · credit fallback -> " + target
		if relay != nil {
			line += " · relay -> " + relay.Account
		}
		return line
	}
	if relay != nil {
		target := fmt.Sprintf("relay %s (%s)", relay.Account, relay.BaseURL)
		if rt.OAuthCandidates == 0 {
			return "OAuth exhausted -> " + target
		}
		return "OAuth first · relay fallback -> " + relay.Account + " (" + relay.BaseURL + ")"
	}
	if rt.OAuthCandidates > 0 {
		return "OAuth only"
	}
	return "no available seats or credits"
}

func (a *App) dashRoutingLine(rt gateway.RoutingSummary) string {
	prim := "primary -> none"
	if rt.Primary.Account != "" {
		prim = fmt.Sprintf("primary -> %s (%s)", shortRouteAccount(rt.Primary.Account), rt.Primary.Model)
	}
	if rt.Primary.Provider == "openai-api-key" {
		prim = fmt.Sprintf("primary -> %s (credits %s)", shortRouteAccount(rt.Primary.Account), rt.Primary.Model)
	} else if rt.Primary.Provider == "codex-relay" {
		prim = fmt.Sprintf("primary -> %s (relay %s)", shortRouteAccount(rt.Primary.Account), rt.Primary.Model)
	}
	bg := "bg -> none"
	if rt.Background.Account != "" {
		mode := "flash"
		if rt.Background.Provider == "openai-api-key" {
			mode = "credits"
		} else if rt.Background.Provider == "codex-relay" {
			mode = "relay"
		}
		bg = fmt.Sprintf("bg -> %s (%s %s)", shortRouteAccount(rt.Background.Account), mode, rt.Background.Model)
	}
	return prim + " · " + bg
}

func (a *App) dashTrafficLine(rt gateway.RoutingSummary) string {
	return fmt.Sprintf("primary=%d · background=%d · total promo=%d, fallback=%d",
		rt.PrimaryRequests, rt.BackgroundRequests, rt.PromoCreditRequests, rt.PromoFallbackRequests)
}

func (a *App) dashGatewayLine(g gatewayStatus) string {
	state := a.red("down")
	if g.Running {
		state = a.green("running")
	}
	parts := []string{state + " on http://" + g.Listen}
	settings := "desktop settings off"
	if g.SettingsActive {
		settings = "desktop settings on"
	}
	parts = append(parts, settings)
	if g.CodexPooling {
		parts = append(parts, "Codex pooling on")
	}
	if !g.ServiceFile {
		parts = append(parts, "no LaunchAgent")
	}
	if h := g.Health; h != nil {
		parts = append(parts, fmt.Sprintf("codex=%v agy=%v models=%v", h["codex_accounts"], h["agy_accounts"], h["models_count"]))
	}
	return strings.Join(parts, " · ")
}
