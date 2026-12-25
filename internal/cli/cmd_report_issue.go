// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	reportIssueRepo     = "lifan-builds/quotaswitch"
	reportIssueNewURL   = "https://github.com/lifan-builds/quotaswitch/issues/new"
	reportIssueMaxBytes = 16 * 1024

	reportIssueTitleMin = 3
	reportIssueTitleMax = 160
	reportIssueDescMin  = 10
	reportIssueDescMax  = 4000
	reportIssueToolMax  = 120
)

var validIssueCategories = map[string]bool{
	"bug":             true,
	"wrong_behavior":  true,
	"missing_feature": true,
	"compatibility":   true,
	"docs":            true,
	"other":           true,
}

type reportIssueInput struct {
	Category           string
	Title              string
	Description        string
	ToolName           string
	IncludeDiagnostics bool
	Confirm            bool
}

type reportIssueResult struct {
	Status          string `json:"status"`
	Confirmed       bool   `json:"confirmed"`
	Repo            string `json:"repo"`
	Category        string `json:"category"`
	Title           string `json:"title"`
	ToolName        string `json:"tool_name,omitempty"`
	Body            string `json:"body"`
	BodyBytes       int    `json:"body_bytes"`
	Diagnostics     string `json:"diagnostics,omitempty"`
	GitHubIssueURL  string `json:"githubIssueUrl"`
	CreatedIssueURL string `json:"createdIssueUrl,omitempty"`
	Message         string `json:"message,omitempty"`
}

type boundaryViolation struct {
	Field   string
	Class   string
	Message string
}

func (v *boundaryViolation) Error() string {
	return fmt.Sprintf("rejected --%s: contains %s; remove sensitive data before drafting an issue", v.Field, v.Message)
}

type boundaryRule struct {
	class   string
	message string
	re      *regexp.Regexp
}

var (
	rePrivateKeyBlock = regexp.MustCompile(`(?is)-----\s*BEGIN [A-Z0-9 ]*PRIVATE KEY\s*-----[\s\S]*?-----\s*END [A-Z0-9 ]*PRIVATE KEY\s*-----`)
	reHomePathSlash   = regexp.MustCompile(`(?:/Users/[A-Za-z0-9._-]+|/home/[A-Za-z0-9._-]+|[A-Za-z]:\\Users\\[A-Za-z0-9._-]+)[/\\]`)
	reHomePathBare    = regexp.MustCompile(`(?:/Users/[A-Za-z0-9._-]+|/home/[A-Za-z0-9._-]+|[A-Za-z]:\\Users\\[A-Za-z0-9._-]+)`)
	reCardCandidate   = regexp.MustCompile(`\b\d(?:[\s-]?\d){12,18}\b`)

	issueBoundaryRules = []boundaryRule{
		{
			class:   "private_key",
			message: "private key material",
			re:      regexp.MustCompile(`(?i)-----\s*BEGIN [A-Z0-9 ]*PRIVATE KEY\s*-----`),
		},
		{
			class:   "auth_header",
			message: "Authorization or Cookie header",
			re:      regexp.MustCompile(`(?i)\bAuthorization\s*:\s*(?:Bearer|Basic|Token)\s+\S+`),
		},
		{
			class:   "auth_header",
			message: "Authorization or Cookie header",
			re:      regexp.MustCompile(`(?i)(?:^|[\s,;{("'])(?:Set-)?Cookie\s*:\s*[^\r\n]+`),
		},
		{
			class:   "api_key",
			message: "API key or personal access token",
			re:      regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{12,}|gh[pousr]_[A-Za-z0-9_]{20,}|github_pat_[A-Za-z0-9_]{20,}|(?:AKIA|ASIA)[0-9A-Z]{16}|GOCSPX-[A-Za-z0-9_-]{10,}|AIza[0-9A-Za-z_-]{30,}|npm_[A-Za-z0-9]{20,}|xox[baprs]-[A-Za-z0-9-]{10,})\b`),
		},
		{
			class:   "jwt",
			message: "JWT token",
			re:      regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]{6,}(?:\.[A-Za-z0-9_-]{6,})?\b`),
		},
		{
			class:   "oauth_token",
			message: "OAuth token",
			re:      regexp.MustCompile(`\bya29\.[A-Za-z0-9._-]{16,}|1//0[A-Za-z0-9_-]{16,}|[0-9]{10,}-[a-z0-9]{20,}\.apps\.googleusercontent\.com|\bsess-[A-Za-z0-9_-]{16,}\b`),
		},
		{
			class:   "oauth_token",
			message: "OAuth token",
			re:      regexp.MustCompile(`(?i)\b(?:access_token|refresh_token|id_token|oauth_token|client_secret)\b\s*[:=]\s*["']?[A-Za-z0-9._~+/=-]{8,}["']?`),
		},
		{
			class:   "email",
			message: "email address",
			re:      regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`),
		},
		{
			class:   "uuid",
			message: "UUID",
			re:      regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`),
		},
		{
			class:   "account_id",
			message: "account ID",
			re:      regexp.MustCompile(`\b(?:acct_[A-Za-z0-9_-]{6,}|(?:org|user)-[A-Za-z0-9]{16,})\b`),
		},
		{
			class:   "phone_number",
			message: "phone number",
			re:      regexp.MustCompile(`(?:^|[\s(,:;])(?:\+[1-9]\d{0,2}[\s.-]?)?(?:\(\d{3}\)|\d{3})[\s.-]\d{3}[\s.-]\d{4}\b`),
		},
		{
			class:   "phone_number",
			message: "phone number",
			re:      regexp.MustCompile(`(?:^|[\s(,:;])\+[1-9](?:[\s.-]?\d){7,14}\b`),
		},
		{
			class:   "phone_number",
			message: "phone number",
			re:      regexp.MustCompile(`\b(?:\+?86[\s.-]?)?1[3-9]\d[\s.-]?\d{4}[\s.-]?\d{4}\b`),
		},
		{
			class:   "home_path",
			message: "raw user home path",
			re:      reHomePathBare,
		},
	}
)

type issueBoundary struct {
	homeDir          string
	registrySecrets  []string
	registryIdentity []string
}

func (a *App) newIssueBoundary() *issueBoundary {
	b := &issueBoundary{}
	if home, err := os.UserHomeDir(); err == nil {
		home = strings.TrimSpace(home)
		if home != "" && home != "/" {
			b.homeDir = home
		}
	}

	seenIdentity := map[string]bool{}
	seenSecret := map[string]bool{}
	addIdentity := func(v string) {
		v = strings.TrimSpace(v)
		if len(v) < 4 {
			return
		}
		key := strings.ToLower(v)
		if !seenIdentity[key] {
			seenIdentity[key] = true
			b.registryIdentity = append(b.registryIdentity, v)
		}
	}
	addSecret := func(v string) {
		v = strings.TrimSpace(v)
		if len(v) < 8 {
			return
		}
		if !seenSecret[v] {
			seenSecret[v] = true
			b.registrySecrets = append(b.registrySecrets, v)
		}
	}

	if a.Store != nil {
		if reg, err := a.Store.Load(); err == nil {
			for _, acc := range reg.Accounts {
				addIdentity(acc.ID)
				addIdentity(acc.Email)
				addIdentity(acc.Subject)
				addIdentity(acc.Fingerprint)
			}
		}
	}
	if a.CodexStore != nil {
		if store, err := a.CodexStore.Load(); err == nil {
			for _, acc := range store.Accounts {
				addIdentity(acc.ID)
				addIdentity(acc.EmailString())
				if acc.AuthData.AccountID != nil {
					addIdentity(*acc.AuthData.AccountID)
				}
				if acc.AuthData.Key != nil {
					addSecret(*acc.AuthData.Key)
				}
				if acc.AuthData.AdminKey != nil {
					addSecret(*acc.AuthData.AdminKey)
				}
				addSecret(acc.AuthData.AccessToken)
				addSecret(acc.AuthData.RefreshToken)
				addSecret(acc.AuthData.IDToken)
			}
		}
	}

	sort.Slice(b.registryIdentity, func(i, j int) bool {
		return len(b.registryIdentity[i]) > len(b.registryIdentity[j])
	})
	sort.Slice(b.registrySecrets, func(i, j int) bool {
		return len(b.registrySecrets[i]) > len(b.registrySecrets[j])
	})
	return b
}

func (b *issueBoundary) validateUserText(field, text string) error {
	if text == "" {
		return nil
	}
	for _, rule := range issueBoundaryRules {
		if rule.re.MatchString(text) {
			return &boundaryViolation{Field: field, Class: rule.class, Message: rule.message}
		}
	}
	if b.homeDir != "" && strings.Contains(text, b.homeDir) {
		return &boundaryViolation{Field: field, Class: "home_path", Message: "raw user home path"}
	}
	if hasPaymentCardNumber(text) {
		return &boundaryViolation{Field: field, Class: "payment_card", Message: "payment card number"}
	}
	for _, secret := range b.registrySecrets {
		if strings.Contains(text, secret) {
			return &boundaryViolation{Field: field, Class: "oauth_token", Message: "stored credential token"}
		}
	}
	lower := strings.ToLower(text)
	for _, id := range b.registryIdentity {
		if matchesRegistryIdentifier(lower, strings.ToLower(id)) {
			return &boundaryViolation{Field: field, Class: "account_id", Message: "QuotaSwitch registry account identifier"}
		}
	}
	return nil
}

func (b *issueBoundary) redactDiagnostics(raw string) (string, error) {
	out := raw
	if b.homeDir != "" {
		out = strings.ReplaceAll(out, b.homeDir+"/", "~/")
		out = strings.ReplaceAll(out, b.homeDir+`\`, "~/")
		out = strings.ReplaceAll(out, b.homeDir, "~")
	}
	out = reHomePathSlash.ReplaceAllString(out, "~/")
	out = reHomePathBare.ReplaceAllString(out, "~")

	out = rePrivateKeyBlock.ReplaceAllString(out, "[REDACTED]")
	for _, secret := range b.registrySecrets {
		out = strings.ReplaceAll(out, secret, "[REDACTED]")
	}
	for _, id := range b.registryIdentity {
		if len(id) >= 6 {
			out = replaceCaseInsensitive(out, id, "[REDACTED]")
		} else {
			out = replaceCaseInsensitiveWord(out, id, "[REDACTED]")
		}
	}
	for _, rule := range issueBoundaryRules {
		if rule.class == "home_path" {
			continue
		}
		out = rule.re.ReplaceAllStringFunc(out, func(m string) string {
			if rule.class == "auth_header" || rule.class == "phone_number" {
				if len(m) > 0 && (m[0] == ' ' || m[0] == '\t' || m[0] == '\n' || m[0] == '(' || m[0] == ',' || m[0] == ':' || m[0] == ';') {
					return m[:1] + "[REDACTED]"
				}
			}
			return "[REDACTED]"
		})
	}
	out = reCardCandidate.ReplaceAllStringFunc(out, func(m string) string {
		if isPaymentCardCandidate(m) {
			return "[REDACTED]"
		}
		return m
	})
	if err := b.validateUserText("diagnostics", out); err != nil {
		return "", fmt.Errorf("internal invariant violation: diagnostics redaction incomplete: %w", err)
	}
	return out, nil
}

func matchesRegistryIdentifier(lowerText, lowerID string) bool {
	if lowerID == "" {
		return false
	}
	if len(lowerID) >= 6 {
		return strings.Contains(lowerText, lowerID)
	}
	idx := 0
	for {
		pos := strings.Index(lowerText[idx:], lowerID)
		if pos < 0 {
			return false
		}
		start := idx + pos
		end := start + len(lowerID)
		leftOK := start == 0 || !isIdentRune(rune(lowerText[start-1]))
		rightOK := end == len(lowerText) || !isIdentRune(rune(lowerText[end]))
		if leftOK && rightOK {
			return true
		}
		idx = start + 1
	}
}

func isIdentRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'
}

func replaceCaseInsensitive(s, needle, replacement string) string {
	if needle == "" {
		return s
	}
	re := regexp.MustCompile("(?i)" + regexp.QuoteMeta(needle))
	return re.ReplaceAllString(s, replacement)
}

func replaceCaseInsensitiveWord(s, needle, replacement string) string {
	if needle == "" {
		return s
	}
	re := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(needle) + `\b`)
	return re.ReplaceAllString(s, replacement)
}

func hasPaymentCardNumber(text string) bool {
	for _, match := range reCardCandidate.FindAllString(text, -1) {
		if isPaymentCardCandidate(match) {
			return true
		}
	}
	return false
}

func isPaymentCardCandidate(candidate string) bool {
	var digits strings.Builder
	for i := 0; i < len(candidate); i++ {
		c := candidate[i]
		if c >= '0' && c <= '9' {
			digits.WriteByte(c)
		}
	}
	d := digits.String()
	if len(d) < 13 || len(d) > 19 {
		return false
	}
	return hasPaymentCardPrefix(d) && luhnValid(d)
}

func hasPaymentCardPrefix(d string) bool {
	switch d[0] {
	case '4': // Visa
		return len(d) == 13 || len(d) == 16 || len(d) == 19
	case '5': // Mastercard 51-55
		return len(d) == 16 && d[1] >= '1' && d[1] <= '5'
	case '2': // Mastercard 2221-2720
		return len(d) == 16 && d[:4] >= "2221" && d[:4] <= "2720"
	case '3': // Amex 34/37, Diners 300-305/36/38, JCB 3528-3589
		if (d[:2] == "34" || d[:2] == "37") && len(d) == 15 {
			return true
		}
		if len(d) == 14 && ((d[:3] >= "300" && d[:3] <= "305") || d[:2] == "36" || d[:2] == "38") {
			return true
		}
		return len(d) == 16 && d[:4] >= "3528" && d[:4] <= "3589"
	case '6': // Discover 6011/65/644-649, UnionPay 62
		if d[:2] == "62" && len(d) >= 16 && len(d) <= 19 {
			return true
		}
		return len(d) == 16 && (d[:4] == "6011" || d[:2] == "65" || (d[:3] >= "644" && d[:3] <= "649"))
	default:
		return false
	}
}

func luhnValid(digits string) bool {
	sum := 0
	double := false
	for i := len(digits) - 1; i >= 0; i-- {
		n := int(digits[i] - '0')
		if double {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		sum += n
		double = !double
	}
	return sum%10 == 0
}

func validateReportIssueSchema(in *reportIssueInput) error {
	in.Category = strings.TrimSpace(in.Category)
	if !validIssueCategories[in.Category] {
		return errors.New("--category must be one of: bug, wrong_behavior, missing_feature, compatibility, docs, other")
	}

	if strings.ContainsAny(in.Title, "\r\n") {
		return errors.New("--title must be single-line")
	}
	in.Title = strings.TrimSpace(in.Title)
	titleRunes := utf8.RuneCountInString(in.Title)
	if titleRunes < reportIssueTitleMin || titleRunes > reportIssueTitleMax {
		return fmt.Errorf("--title must be %d..%d characters (got %d)", reportIssueTitleMin, reportIssueTitleMax, titleRunes)
	}

	in.Description = strings.TrimSpace(in.Description)
	descRunes := utf8.RuneCountInString(in.Description)
	if descRunes < reportIssueDescMin || descRunes > reportIssueDescMax {
		return fmt.Errorf("--description must be %d..%d characters (got %d)", reportIssueDescMin, reportIssueDescMax, descRunes)
	}

	if strings.ContainsAny(in.ToolName, "\r\n") {
		return errors.New("--tool-name must be single-line")
	}
	in.ToolName = strings.TrimSpace(in.ToolName)
	if utf8.RuneCountInString(in.ToolName) > reportIssueToolMax {
		return fmt.Errorf("--tool-name must be at most %d characters", reportIssueToolMax)
	}

	if len(in.Category)+len(in.Title)+len(in.Description)+len(in.ToolName) > reportIssueMaxBytes {
		return fmt.Errorf("total issue payload exceeds %d bytes (16 KiB)", reportIssueMaxBytes)
	}
	return nil
}

func buildReportIssueBody(in reportIssueInput, diagnostics string) string {
	var body strings.Builder
	fmt.Fprintf(&body, "**Category:** %s\n", in.Category)
	if in.ToolName != "" {
		fmt.Fprintf(&body, "**Tool:** %s\n", in.ToolName)
	}
	fmt.Fprintf(&body, "\n## Description\n\n%s\n", in.Description)
	if diagnostics != "" {
		fmt.Fprintf(&body, "\n## Diagnostics\n\n```text\n%s\n```\n", strings.TrimSpace(diagnostics))
	}
	return body.String()
}

func buildGitHubIssueURL(title, body string) string {
	params := url.Values{}
	params.Set("title", title)
	params.Set("body", body)
	return reportIssueNewURL + "?" + params.Encode()
}

func (a *App) defaultCollectDiagnostics() (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "version: %s\n", Version)
	fmt.Fprintf(&b, "platform: %s/%s (%s)\n", runtime.GOOS, runtime.GOARCH, runtime.Version())
	if runtime.GOOS != "darwin" {
		fmt.Fprintf(&b, "services: unsupported on %s\n", runtime.GOOS)
		return b.String(), nil
	}
	domain := launchctlDomain()
	loaded := 0
	for _, svc := range []struct {
		role  string
		label string
	}{
		{"autoswitch", autoswitchLaunchAgentLabel},
		{"autoswitch", "com.quotaswitch.autoswitch"},
		{"gateway", gatewayLaunchAgentLabel},
		{"gateway", "com.quotaswitch.gateway"},
	} {
		target := domain + "/" + svc.label
		out, err := exec.Command("launchctl", "print", target).Output()
		if err != nil {
			if e, ok := err.(*exec.ExitError); ok && e.ExitCode() == 113 {
				continue
			}
			fmt.Fprintf(&b, "service %s (%s): status error: %v\n", svc.label, svc.role, err)
			continue
		}
		loaded++
		info := parseLaunchctlPrint(string(out))
		state := strings.TrimSpace(info.State)
		if state == "" {
			state = "unknown"
		}
		fmt.Fprintf(&b, "service %s (%s): state=%s running=%t pid=%d", svc.label, svc.role, state, info.Running(), info.PID)
		if info.Path != "" {
			fmt.Fprintf(&b, " plist=%s", info.Path)
		}
		if info.LastExitText != "" {
			fmt.Fprintf(&b, " last_exit=%s", info.LastExitText)
		}
		fmt.Fprintln(&b)
	}
	if loaded == 0 {
		fmt.Fprintln(&b, "services: none loaded")
	}
	return b.String(), nil
}

func (a *App) runGH(args ...string) (string, string, int, error) {
	if a.GHExec != nil {
		return a.GHExec(args)
	}
	path, err := exec.LookPath("gh")
	if err != nil {
		return "", "", 127, exec.ErrNotFound
	}
	cmd := exec.Command(path, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			return stdout.String(), stderr.String(), e.ExitCode(), err
		}
		return stdout.String(), stderr.String(), 1, err
	}
	return stdout.String(), stderr.String(), 0, nil
}

func (a *App) cmdReportIssue(args []string) int {
	fs := a.newFlagSet("report-issue")
	var in reportIssueInput
	fs.StringVar(&in.Category, "category", "", "issue category")
	fs.StringVar(&in.Title, "title", "", "single-line issue title (3..160 chars)")
	fs.StringVar(&in.Description, "description", "", "issue description (10..4000 chars)")
	fs.StringVar(&in.ToolName, "tool-name", "", "optional tool or subcommand name")
	fs.BoolVar(&in.IncludeDiagnostics, "include-diagnostics", false, "include auto-sanitized diagnostics")
	fs.BoolVar(&in.Confirm, "confirm", false, "submit via gh issue create when authenticated")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("report-issue", "report-issue takes no positional arguments")
	}

	// Single external boundary validation + sanitization.
	if err := validateReportIssueSchema(&in); err != nil {
		return a.usageFor("report-issue", "%s", err.Error())
	}
	boundary := a.newIssueBoundary()
	for _, field := range []struct {
		name  string
		value string
	}{
		{"title", in.Title},
		{"description", in.Description},
		{"tool-name", in.ToolName},
	} {
		if err := boundary.validateUserText(field.name, field.value); err != nil {
			return a.failCode("sensitive_data_rejected", "Remove secrets, emails, account IDs, phone/card numbers, and raw home paths, then retry.", "%s", err.Error())
		}
	}

	diagnostics := ""
	if in.IncludeDiagnostics {
		collect := a.defaultCollectDiagnostics
		if a.CollectDiagnostics != nil {
			collect = a.CollectDiagnostics
		}
		rawDiag, err := collect()
		if err != nil {
			return a.failCode("diagnostics_failed", "", "collect diagnostics: %v", err)
		}
		sanitized, err := boundary.redactDiagnostics(rawDiag)
		if err != nil {
			return a.failCode("diagnostics_sanitize_failed", "", "%v", err)
		}
		diagnostics = sanitized
	}

	body := buildReportIssueBody(in, diagnostics)
	if len(body) > reportIssueMaxBytes {
		return a.usageFor("report-issue", "assembled issue body exceeds %d bytes (16 KiB)", reportIssueMaxBytes)
	}
	issueURL := buildGitHubIssueURL(in.Title, body)

	res := reportIssueResult{
		Status:         "draft_ready",
		Confirmed:      in.Confirm,
		Repo:           reportIssueRepo,
		Category:       in.Category,
		Title:          in.Title,
		ToolName:       in.ToolName,
		Body:           body,
		BodyBytes:      len(body),
		Diagnostics:    diagnostics,
		GitHubIssueURL: issueURL,
		Message:        "Draft validated locally. Review the exact draft and re-run with --confirm to submit via gh, or open githubIssueUrl.",
	}

	if in.Confirm {
		_, _, authCode, authErr := a.runGH("auth", "status")
		switch {
		case errors.Is(authErr, exec.ErrNotFound):
			res.Status = "gh_unavailable"
			res.Message = "gh CLI is not installed; open githubIssueUrl in your browser to submit the reviewed draft."
		case authErr != nil || authCode != 0:
			res.Status = "gh_unauthenticated"
			res.Message = "gh CLI is not authenticated; run `gh auth login` or open githubIssueUrl in your browser."
		default:
			stdout, stderr, createCode, createErr := a.runGH(
				"issue", "create",
				"--repo", reportIssueRepo,
				"--title", in.Title,
				"--body", body,
			)
			if createErr != nil || createCode != 0 {
				detail := strings.TrimSpace(stderr)
				if detail == "" && createErr != nil {
					detail = createErr.Error()
				}
				return a.failCode("gh_submit_failed", "You can submit manually via: "+issueURL, "gh issue create failed: %s", detail)
			}
			res.Status = "submitted"
			res.CreatedIssueURL = strings.TrimSpace(stdout)
			res.Message = "GitHub issue created."
		}
	}

	if a.JSON {
		return a.okJSON(res)
	}
	fmt.Fprintf(a.Out, "Status: %s\n", res.Status)
	fmt.Fprintf(a.Out, "Category: %s\n", res.Category)
	fmt.Fprintf(a.Out, "Title: %s\n", res.Title)
	if res.ToolName != "" {
		fmt.Fprintf(a.Out, "Tool: %s\n", res.ToolName)
	}
	if res.CreatedIssueURL != "" {
		fmt.Fprintf(a.Out, "Created Issue URL: %s\n", res.CreatedIssueURL)
	} else {
		fmt.Fprintf(a.Out, "GitHub Issue URL: %s\n", res.GitHubIssueURL)
	}
	if res.Status == "draft_ready" {
		fmt.Fprintf(a.Out, "\n--- Draft Body ---\n%s------------------\n", res.Body)
	}
	if res.Message != "" {
		fmt.Fprintln(a.Out, res.Message)
	}
	return 0
}
