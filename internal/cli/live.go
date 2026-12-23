// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/usage"
	"golang.org/x/term"
)

type liveMode int

const (
	liveModeList liveMode = iota
	liveModeSwitch
	liveModeRemove
)

func (m liveMode) command() string {
	switch m {
	case liveModeSwitch:
		return "switch"
	case liveModeRemove:
		return "remove"
	default:
		return "list"
	}
}

func (m liveMode) title() string {
	switch m {
	case liveModeSwitch:
		return "Select an account to activate"
	case liveModeRemove:
		return "Select accounts to remove"
	default:
		return "Accounts (live)"
	}
}

func (m liveMode) help() string {
	switch m {
	case liveModeSwitch:
		return "up/down move · 0-9 jump · pgup/pgdn page · enter switch · q quit"
	case liveModeRemove:
		return "up/down move · 0-9 jump · space toggle · enter remove · q quit"
	default:
		return "up/down move · 0-9 jump · pgup/pgdn page · q quit"
	}
}

type liveState struct {
	switchOptions switchOptions
	logout        bool

	rows         []accountRow
	selectedID   string
	checked      map[string]bool
	offset       int
	action       string
	source       string
	refreshErr   string
	refreshing   bool
	lastRefresh  time.Time
	nextRefresh  time.Time
	interval     time.Duration
	gen          int
	autoSwitched bool
	digits       string
	digitAt      time.Time
	prevFrame    []string
	painted      bool
}

type liveRefreshResult struct {
	gen    int
	rows   []accountRow
	source string
	err    error
}

func liveVisibleRows(height int) int {
	visible := height - 6
	if visible < 3 {
		visible = 3
	}
	return visible
}

func (s *liveState) clearTypeahead() {
	s.digits = ""
	s.digitAt = time.Time{}
}

func (s *liveState) typeDigit(r rune, now time.Time) {
	if !s.digitAt.IsZero() && now.Sub(s.digitAt) > typeaheadTimeout {
		s.digits = ""
	}
	s.digits += string(r)
	s.digitAt = now
	if rows := s.matchNumber(s.digits); rows != nil {
		s.selectedID = rows.ID
	}
}

func (s *liveState) expireTypeahead(now time.Time) {
	if !s.digitAt.IsZero() && now.Sub(s.digitAt) > typeaheadTimeout {
		s.clearTypeahead()
	}
}

func (s *liveState) matchNumber(value string) *accountRow {
	index := matchRowNumber(s.rows, value)
	if index < 0 {
		return nil
	}
	return &s.rows[index]
}

func (s *liveState) selectedIndex() int {
	if len(s.rows) == 0 {
		return 0
	}
	for i := range s.rows {
		if s.rows[i].ID == s.selectedID {
			return i
		}
	}
	return 0
}

func (s *liveState) selectedRow() *accountRow {
	if len(s.rows) == 0 {
		return nil
	}
	index := s.selectedIndex()
	return &s.rows[index]
}

func (s *liveState) move(delta int) {
	s.moveTo(s.selectedIndex() + delta)
}

func (s *liveState) moveTo(index int) {
	if len(s.rows) == 0 {
		return
	}
	if index < 0 {
		index = 0
	}
	if index >= len(s.rows) {
		index = len(s.rows) - 1
	}
	s.selectedID = s.rows[index].ID
}

func (s *liveState) page(delta, pageSize int) {
	if pageSize < 1 {
		pageSize = 1
	}
	s.move(delta * pageSize)
}

func (s *liveState) toggleChecked() {
	row := s.selectedRow()
	if row == nil || row.ID == "" {
		return
	}
	if s.checked == nil {
		s.checked = map[string]bool{}
	}
	if s.checked[row.ID] {
		delete(s.checked, row.ID)
	} else {
		s.checked[row.ID] = true
	}
}

func (s *liveState) checkedIDs() []string {
	if len(s.checked) == 0 {
		return nil
	}
	result := make([]string, 0, len(s.checked))
	for _, row := range s.rows {
		if s.checked[row.ID] {
			result = append(result, row.ID)
		}
	}
	return result
}

func (s *liveState) viewport(height int) (int, int) {
	if len(s.rows) == 0 {
		return 0, 0
	}
	visible := liveVisibleRows(height)
	index := s.selectedIndex()
	if index < s.offset {
		s.offset = index
	}
	if index >= s.offset+visible {
		s.offset = index - visible + 1
	}
	maxOffset := len(s.rows) - visible
	if maxOffset < 0 {
		maxOffset = 0
	}
	if s.offset > maxOffset {
		s.offset = maxOffset
	}
	if s.offset < 0 {
		s.offset = 0
	}
	end := s.offset + visible
	if end > len(s.rows) {
		end = len(s.rows)
	}
	return s.offset, end
}

func (s *liveState) apply(rows []accountRow, source string, err error, now time.Time, interval time.Duration) {
	s.refreshing = false
	s.lastRefresh = now
	s.nextRefresh = now.Add(interval)
	if err != nil {
		s.refreshErr = "refresh failed"
		return
	}
	s.refreshErr = ""
	s.source = source
	s.rows = rows
	if s.checked == nil {
		s.checked = map[string]bool{}
	}
	valid := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row.ID != "" {
			valid[row.ID] = true
		}
	}
	for id := range s.checked {
		if !valid[id] {
			delete(s.checked, id)
		}
	}
	if s.selectedID == "" || !valid[s.selectedID] {
		if len(rows) > 0 {
			s.selectedID = rows[0].ID
		} else {
			s.selectedID = ""
		}
	}
}

func (s *liveState) statusLine(now time.Time) string {
	source := s.source
	if source == "" {
		source = "none"
	}
	refresh := "Refresh due"
	if s.refreshing {
		refresh = "Refresh running"
	} else if !s.nextRefresh.IsZero() {
		remaining := int(s.nextRefresh.Sub(now).Seconds())
		if remaining < 0 {
			remaining = 0
		}
		refresh = fmt.Sprintf("Refresh in %ds", remaining)
	}
	line := fmt.Sprintf("Live refresh: %s | %s", source, refresh)
	if s.refreshErr != "" {
		line += " | Error: " + s.refreshErr
	}
	if failures := s.quotaErrors(); failures > 0 {
		line += fmt.Sprintf(" | Quota errors: %d", failures)
	}
	return line
}

func (s *liveState) quotaErrors() int {
	count := 0
	for i := range s.rows {
		if s.rows[i].UsageError != "" {
			count++
		}
	}
	return count
}

func (a *App) loadLiveRows(mode liveMode, withUsage bool) ([]accountRow, string, error) {
	reg, err := a.Store.Load()
	if err != nil {
		return nil, "", err
	}
	source := ""
	read, readErr := a.Storage.Read()
	if readErr == nil {
		source = string(read.Source)
	} else if !errors.Is(readErr, agy.ErrNoCredentials) {
		source = "unavailable"
	}

	activeID := ""
	if readErr == nil {
		if matched, _ := reg.Match(read.Raw); matched != nil {
			activeID = matched.ID
		}
	}
	rows := a.pickerRows(reg.Accounts, activeID, accountNumbers(reg))
	if mode == liveModeList && readErr == nil && activeID == "" {
		if tf, err := agy.ParseTokenFile(read.Raw); err == nil {
			row := accountRow{
				Active:     true,
				Stored:     false,
				Email:      tf.Email(),
				AuthMethod: tf.AuthMethod,
				Source:     source,
				token:      tf,
			}
			if expiry, ok := tf.ExpiryTime(); ok {
				value := expiry
				row.ExpiresAt = &value
				row.Expired = !expiry.After(a.now())
			}
			rows = append([]accountRow{row}, rows...)
		}
	}
	if withUsage {
		a.enrichUsageFull(rows, "")
	}
	return rows, source, nil
}

func (s *liveState) setActive(id string) {
	for i := range s.rows {
		s.rows[i].Active = s.rows[i].ID == id
	}
}

func (s *liveState) activeRow() *accountRow {
	for i := range s.rows {
		if s.rows[i].Active {
			return &s.rows[i]
		}
	}
	return nil
}

func (a *App) maybeAutoSwitch(state *liveState, mode liveMode) string {
	if mode != liveModeSwitch || state.autoSwitched || a.gatewayManagesAntigravity() {
		return ""
	}
	active := state.activeRow()
	if active == nil || active.ID == "" || !quotaDataFresh(active) {
		return ""
	}
	storeDir := ""
	if a.Store != nil {
		storeDir = a.Store.Dir
	}
	deskDir := ""
	if a.Desktop != nil {
		deskDir = a.Desktop.ConfigDir
	}
	if !quotaExhausted(active) {
		if state.switchOptions.Target == "cli" {
			return ""
		}
		switchedModel, resumed := reconcileActiveAccountModelAndContinue(storeDir, deskDir, a.AntigravityDataDir, active, a.now(), state.switchOptions.NoAutoContinue)
		if switchedModel != "" {
			if len(resumed) > 0 {
				return fmt.Sprintf("Switched model to %s and continued %d conversation(s).", switchedModel, len(resumed))
			}
			return fmt.Sprintf("Switched model to %s.", switchedModel)
		}
		return ""
	}
	state.autoSwitched = true
	// Like Codex Switcher: only switch into accounts with confirmed quota.
	// Unactivated (403 VALIDATION_REQUIRED) accounts need a manual sign-in.
	candidate := autoSwitchCandidate(state.rows)
	if candidate == nil {
		return "Active account is out of quota; no activated account has quota left."
	}
	action := a.liveSwitch(candidate, state.switchOptions)
	if strings.HasPrefix(action, "Switched to") {
		state.setActive(candidate.ID)
		return fmt.Sprintf("Auto-switched to %s (quota exhausted).", candidate.displayName())
	}
	return action
}

func autoSwitchCandidate(rows []accountRow) *accountRow {
	var active *accountRow
	for i := range rows {
		if rows[i].Active {
			active = &rows[i]
			break
		}
	}
	if active == nil || active.ID == "" || !quotaDataFresh(active) || !quotaExhausted(active) {
		return nil
	}

	return selectRotateCandidate(rows, active.ID)
}

func groupDataUsable(row *accountRow) bool {
	if row == nil || row.groups == nil || row.groups.Stale {
		return false
	}
	for _, group := range row.groups.Groups {
		if len(group.Buckets) > 0 {
			return true
		}
	}
	return false
}

func quotaDataFresh(row *accountRow) bool {
	if row == nil || row.UsageError != "" {
		return false
	}
	if row.Usage != nil && row.Usage.Stale {
		return false
	}
	return groupDataUsable(row) ||
		(row.Usage != nil && (row.Usage.FiveHour != nil || row.Usage.Weekly != nil)) ||
		(row.detail != nil && !row.detail.Stale && len(row.detail.Buckets) > 0)
}

func isClaudeGroup(g usage.Group) bool {
	if strings.Contains(strings.ToLower(g.Name), "claude") {
		return true
	}
	for _, b := range g.Buckets {
		if strings.HasPrefix(strings.ToLower(b.ID), "3p-") {
			return true
		}
	}
	return false
}

func isArgonGroup(g usage.Group) bool {
	if strings.Contains(strings.ToLower(g.Name), "argon") {
		return true
	}
	for _, b := range g.Buckets {
		if strings.Contains(strings.ToLower(b.ID), "argon") {
			return true
		}
	}
	return false
}

func groupMinRemaining(g usage.Group) (int, bool) {
	if len(g.Buckets) == 0 {
		return 0, false
	}
	min := 100
	for _, b := range g.Buckets {
		if b.RemainingPercent < min {
			min = b.RemainingPercent
		}
	}
	return min, true
}

func isGeminiModelsGroup(g usage.Group) bool {
	if g.ModelGroup != "" {
		return g.ModelGroup == "gemini-4"
	}
	name := strings.ToLower(strings.TrimSpace(g.Name))
	return name == "gemini models" || (strings.Contains(name, "gemini") && !strings.Contains(name, "argon"))
}

func shouldIgnoreClaudeQuota(row *accountRow) bool {
	if row == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(row.Plan), "Free")
}

// priorityGroupQuotas returns the effective remaining percent of the two quota
// groups that drive rotation: Claude Family and Gemini 4 Argon.
func priorityGroupQuotas(row *accountRow) (claudePct int, hasClaude bool, argonPct int, hasArgon bool) {
	if !groupDataUsable(row) {
		return 0, false, 0, false
	}
	ignoreClaude := shouldIgnoreClaudeQuota(row)
	var geminiPct int
	var hasGemini bool
	for _, g := range row.groups.Groups {
		if isClaudeGroup(g) {
			if !ignoreClaude {
				if rem, ok := groupMinRemaining(g); ok && (!hasClaude || rem < claudePct) {
					claudePct, hasClaude = rem, true
				}
			}
		} else if isArgonGroup(g) {
			if rem, ok := groupMinRemaining(g); ok && (!hasArgon || rem < argonPct) {
				argonPct, hasArgon = rem, true
			}
		} else if isGeminiModelsGroup(g) {
			if rem, ok := groupMinRemaining(g); ok && (!hasGemini || rem < geminiPct) {
				geminiPct, hasGemini = rem, true
			}
		}
	}
	if !hasArgon && hasGemini {
		argonPct, hasArgon = geminiPct, true
	}
	return claudePct, hasClaude, argonPct, hasArgon
}

func quotaExhausted(row *accountRow) bool {
	if row == nil {
		return false
	}
	if claudePct, hasClaude, argonPct, hasArgon := priorityGroupQuotas(row); hasClaude || hasArgon {
		return !(hasClaude && claudePct > 0) && !(hasArgon && argonPct > 0)
	}
	if groupDataUsable(row) {
		for _, group := range row.groups.Groups {
			for _, bucket := range group.Buckets {
				if bucket.RemainingPercent <= 0 {
					return true
				}
			}
		}
		return false
	}
	if row.Usage != nil && !row.Usage.Stale {
		if row.Usage.FiveHour != nil && row.Usage.FiveHour.RemainingPercent <= 0 {
			return true
		}
		if row.Usage.Weekly != nil && row.Usage.Weekly.RemainingPercent <= 0 {
			return true
		}
	}
	return row.detail != nil && !row.detail.Stale && row.detail.Exhausted()
}

const minCandidateQuotaPercent = 2

func quotaAvailable(row *accountRow) bool {
	if row == nil || row.UsageError != "" {
		return false
	}
	if row.groups != nil {
		if row.groups.Stale || (row.groups.Sample != nil && !row.groups.Sample.Complete()) {
			return false
		}
	} else if row.Usage != nil && row.Usage.Sample != nil && !row.Usage.Sample.Complete() {
		return false
	}
	if row.Usage != nil && row.Usage.Stale {
		return false
	}
	if claudePct, hasClaude, argonPct, hasArgon := priorityGroupQuotas(row); hasClaude || hasArgon {
		return (hasClaude && claudePct >= minCandidateQuotaPercent) || (hasArgon && argonPct >= minCandidateQuotaPercent)
	}
	if groupDataUsable(row) {
		hasData := false
		for _, group := range row.groups.Groups {
			for _, bucket := range group.Buckets {
				hasData = true
				if bucket.RemainingPercent < minCandidateQuotaPercent {
					return false
				}
			}
		}
		return hasData
	}
	hasData := false
	if row.Usage != nil && !row.Usage.Stale {
		hasData = true
		if row.Usage.FiveHour != nil && row.Usage.FiveHour.RemainingPercent < minCandidateQuotaPercent {
			return false
		}
		if row.Usage.Weekly != nil && row.Usage.Weekly.RemainingPercent < minCandidateQuotaPercent {
			return false
		}
	}
	if row.detail != nil && !row.detail.Stale && len(row.detail.Buckets) > 0 {
		hasData = true
		if row.detail.Exhausted() {
			return false
		}
	}
	return hasData
}

func quotaNextReset(row *accountRow) time.Time {
	if row == nil {
		return time.Time{}
	}
	var next time.Time
	if groupDataUsable(row) {
		for _, group := range row.groups.Groups {
			for _, bucket := range group.Buckets {
				reset, ok := bucket.ResetAt()
				if !ok {
					continue
				}
				if next.IsZero() || reset.Before(next) {
					next = reset
				}
			}
		}
		if !next.IsZero() {
			return next
		}
	}
	if row.Usage != nil && !row.Usage.Stale {
		for _, window := range []*usage.Window{row.Usage.FiveHour, row.Usage.Weekly} {
			if window == nil || window.ResetsAt == nil {
				continue
			}
			if next.IsZero() || window.ResetsAt.Before(next) {
				next = *window.ResetsAt
			}
		}
	}
	if row.detail != nil && !row.detail.Stale {
		if lowest := row.detail.Lowest(); lowest != nil && lowest.ResetsAt != nil {
			if next.IsZero() || lowest.ResetsAt.Before(next) {
				next = *lowest.ResetsAt
			}
		}
	}
	return next
}

func (a *App) runLive(mode liveMode, state *liveState) int {
	command := mode.command()
	if a.JSON {
		return a.usageFor(command, "--live cannot be used with --json")
	}
	if !a.TTY || !a.OutTTY || a.StdinFile == nil || a.StdoutFile == nil {
		return a.usageFor(command, "--live requires an interactive terminal")
	}

	fd := int(a.StdinFile.Fd())
	rawState, err := term.MakeRaw(fd)
	if err != nil {
		return a.usageFor(command, "interactive terminal unavailable for --live")
	}
	defer term.Restore(fd, rawState)
	fmt.Fprint(a.Out, "\x1b[?1049h\x1b[?25l")
	defer fmt.Fprint(a.Out, "\x1b[?25h\x1b[?1049l")

	interval := a.liveInterval()
	if cache, ok := a.Usage.(*usage.Cache); ok {
		cache.SetTTL(interval)
	}
	if cache, ok := a.UsageFull.(*usage.FullCache); ok {
		cache.SetTTL(interval)
	}
	state.interval = interval
	rows, source, loadErr := a.loadLiveRows(mode, false)
	state.apply(rows, source, loadErr, a.now(), state.interval)
	state.gen = 1

	keys := make(chan keyEvent, 8)
	go readKeyEvents(a.StdinFile, keys)
	refreshCh := make(chan liveRefreshResult, 4)
	startRefresh := func() {
		if state.refreshing {
			return
		}
		state.refreshing = true
		gen := state.gen
		go func() {
			rows, source, err := a.loadLiveRows(mode, true)
			refreshCh <- liveRefreshResult{gen: gen, rows: rows, source: source, err: err}
		}()
	}

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	resizeTicker := time.NewTicker(250 * time.Millisecond)
	defer resizeTicker.Stop()
	lastWidth, lastHeight := a.tableWidth(), a.tableHeight()
	startRefresh()
	a.renderLiveFrame(state, mode)

	for {
		select {
		case key, ok := <-keys:
			if !ok {
				return 0
			}
			quit, refresh := a.handleLiveKey(state, key, mode)
			if quit {
				return 0
			}
			if refresh {
				state.gen++
				state.refreshing = false
				startRefresh()
			}
			a.renderLiveFrame(state, mode)
		case result := <-refreshCh:
			if result.gen == state.gen {
				state.apply(result.rows, result.source, result.err, a.now(), state.interval)
				if action := a.maybeAutoSwitch(state, mode); action != "" {
					state.action = action
					if strings.HasPrefix(action, "Auto-switched") {
						state.gen++
						startRefresh()
					}
				}
			}
			a.renderLiveFrame(state, mode)
		case now := <-ticker.C:
			state.expireTypeahead(now)
			if !state.refreshing && (state.nextRefresh.IsZero() || !now.Before(state.nextRefresh)) {
				state.gen++
				startRefresh()
			}
			a.renderLiveFrame(state, mode)
		case <-resizeTicker.C:
			width, height := a.tableWidth(), a.tableHeight()
			if width != lastWidth || height != lastHeight {
				lastWidth, lastHeight = width, height
				state.prevFrame = nil
				state.painted = false
				a.renderLiveFrame(state, mode)
			}
		}
	}
}

func (a *App) handleLiveKey(state *liveState, key keyEvent, mode liveMode) (bool, bool) {
	if key.kind == keyCtrlC || (key.kind == keyRune && key.r == 'q') {
		return true, false
	}
	if digit, ok := key.digit(); ok {
		state.typeDigit(digit, a.now())
		return false, false
	}
	state.clearTypeahead()
	switch key.kind {
	case keyEsc:
		return true, false
	case keyUp:
		state.move(-1)
	case keyDown:
		state.move(1)
	case keyPageUp:
		state.page(-1, liveVisibleRows(a.tableHeight()))
	case keyPageDown:
		state.page(1, liveVisibleRows(a.tableHeight()))
	case keyHome:
		state.moveTo(0)
	case keyEnd:
		state.moveTo(len(state.rows) - 1)
	case keySpace:
		if mode == liveModeRemove {
			state.toggleChecked()
		}
	case keyEnter:
		switch mode {
		case liveModeSwitch:
			if row := state.selectedRow(); row != nil {
				action := a.liveSwitch(row, state.switchOptions)
				state.action = action
				if strings.HasPrefix(action, "Switched to") {
					state.autoSwitched = true
					state.setActive(row.ID)
				}
				return false, true
			}
		case liveModeRemove:
			ids := state.checkedIDs()
			if len(ids) == 0 {
				state.action = "No accounts checked."
				return false, false
			}
			state.action = a.liveRemove(ids, state.logout)
			return false, true
		}
	case keyRune:
		switch key.r {
		case 'k':
			state.move(-1)
		case 'j':
			state.move(1)
		case 'g':
			state.moveTo(0)
		case 'G':
			state.moveTo(len(state.rows) - 1)
		}
	}
	return false, false
}

func (a *App) liveChild() *App {
	child := *a
	var out, errOut bytes.Buffer
	child.In = strings.NewReader("")
	child.Out = &out
	child.Err = &errOut
	child.JSON = true
	child.TTY = false
	child.OutTTY = false
	child.reader = nil
	return &child
}

func (a *App) liveSwitch(row *accountRow, opts switchOptions) string {
	reg, err := a.Store.Load()
	if err != nil {
		return "Switch failed."
	}
	account := reg.FindByID(row.ID)
	if account == nil {
		return "Switch failed."
	}
	if _, code := a.liveChild().switchAccount(reg, account, opts); code != 0 {
		return "Switch failed."
	}
	return fmt.Sprintf("Switched to %s.", row.displayName())
}

func (a *App) liveRemove(ids []string, logout bool) string {
	args := []string{"remove"}
	args = append(args, ids...)
	if logout {
		args = append(args, "--logout")
	}
	args = append(args, "--yes", "--json")
	child := a.liveChild()
	if code := child.Run(args); code != 0 {
		return "Remove failed."
	}
	return fmt.Sprintf("Removed %d account(s).", len(ids))
}

func (a *App) renderLiveFrame(state *liveState, mode liveMode) {
	a.paintLiveFrame(state, a.liveFrameLines(state, mode))
}

func (a *App) liveFrameLines(state *liveState, mode liveMode) []string {
	width := a.tableWidth()
	now := a.now()
	var buffer bytes.Buffer
	fmt.Fprintf(&buffer, "%s\n", a.bold(truncatePlain(mode.title(), width)))
	fmt.Fprint(&buffer, "\n")
	if len(state.rows) == 0 {
		fmt.Fprint(&buffer, "No accounts stored.\n")
	} else {
		start, end := state.viewport(a.tableHeight())
		selected := state.selectedIndex()
		buildLive := func(compactReset bool) ([]tableColumn, []tableRow, bool) {
			columns, withUsage, withResets := accountTableLayout(state.rows, compactReset)
			allRows := make([]tableRow, len(state.rows))
			for i, row := range state.rows {
				var checked *bool
				if mode == liveModeRemove {
					value := state.checked[row.ID]
					checked = &value
				}
				allRows[i] = a.accountTableRow(row, now, checked, false, withUsage, withResets, compactReset)
			}
			return columns, allRows, withUsage
		}
		columns, allRows, withUsage := buildLive(false)
		if withUsage {
			fitWidth := width - 2
			if fitWidth < 1 {
				fitWidth = 1
			}
			if _, selected := fitTableColumns(fitWidth, columns, allRows); !tableHasSelectedColumn(columns, selected, "WEEKLY RESET") {
				columns, allRows, _ = buildLive(true)
			}
		}
		visible := append([]tableRow(nil), allRows[start:end]...)
		for i := range visible {
			visible[i].Highlight = start+i == selected
		}
		a.renderTableRows(&buffer, width, columns, allRows, visible, "\n")
	}
	fmt.Fprintf(&buffer, "%s\n", truncatePlain(state.statusLine(now), width))
	if mode != liveModeList {
		action := state.action
		if action == "" {
			action = " "
		}
		fmt.Fprintf(&buffer, "%s\n", truncatePlain(action, width))
	}
	fmt.Fprintf(&buffer, "%s\n", truncatePlain(mode.help(), width))
	return strings.Split(strings.TrimRight(buffer.String(), "\n"), "\n")
}

func (a *App) paintLiveFrame(state *liveState, lines []string) {
	if !state.painted {
		fmt.Fprint(a.Out, "\x1b[H\x1b[2J")
	}
	for i, line := range lines {
		if state.painted && i < len(state.prevFrame) && state.prevFrame[i] == line {
			continue
		}
		fmt.Fprintf(a.Out, "\x1b[%d;1H%s\x1b[K", i+1, line)
		if i < len(lines)-1 {
			fmt.Fprint(a.Out, "\r\n")
		}
	}
	for i := len(lines); i < len(state.prevFrame); i++ {
		fmt.Fprintf(a.Out, "\x1b[%d;1H\x1b[K", i+1)
	}
	state.prevFrame = append([]string(nil), lines...)
	state.painted = true
}
