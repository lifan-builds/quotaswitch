// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package usage

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/oauth"
)

const (
	DefaultEndpoint       = "https://daily-cloudcode-pa.googleapis.com/v1internal"
	DefaultAICodeEndpoint = "https://aicode.googleapis.com/v1alpha"
	FallbackProjectID     = "default-cli-project"
	DefaultTTL            = 60 * time.Second
	defaultHTTPTimeout    = 15 * time.Second
	maxResponseBytes      = 1 << 20
)

var (
	ErrMissingAuth     = errors.New("missing credential")
	ErrAuth            = errors.New("authentication failed")
	ErrForbidden       = errors.New("quota access forbidden")
	ErrUnsupported     = errors.New("quota unsupported")
	ErrTimeout         = errors.New("quota request timed out")
	ErrNetwork         = errors.New("quota network failure")
	ErrInvalidResponse = errors.New("invalid quota response")
	ErrRefresh         = errors.New("token refresh failed")
	ErrHTTP            = errors.New("quota HTTP error")
	ErrUnavailable     = errors.New("quota provider unavailable")
)

type Window struct {
	BucketID         string     `json:"bucket_id,omitempty"`
	RemainingPercent int        `json:"remaining_percent"`
	ResetsAt         *time.Time `json:"resets_at,omitempty"`
	Group            string     `json:"group,omitempty"`
}

func (s Snapshot) LimitGroup() string {
	switch {
	case s.FiveHour == nil && s.Weekly == nil:
		return ""
	case s.FiveHour == nil:
		return s.Weekly.Group
	case s.Weekly == nil:
		return s.FiveHour.Group
	case s.Weekly.RemainingPercent < s.FiveHour.RemainingPercent:
		return s.Weekly.Group
	case s.FiveHour.RemainingPercent < s.Weekly.RemainingPercent:
		return s.FiveHour.Group
	case s.FiveHour.Group != "":
		return s.FiveHour.Group
	default:
		return s.Weekly.Group
	}
}

type GroupSummary struct {
	ModelGroup  string  `json:"model_group,omitempty"`
	Name        string  `json:"name"`
	Description string  `json:"description,omitempty"`
	FiveHour    *Window `json:"five_hour,omitempty"`
	Weekly      *Window `json:"weekly,omitempty"`
}

type Snapshot struct {
	Sample    *Sample        `json:"sample,omitempty"`
	Plan      string         `json:"-"`
	FiveHour  *Window        `json:"five_hour,omitempty"`
	Weekly    *Window        `json:"weekly,omitempty"`
	Groups    []GroupSummary `json:"groups,omitempty"`
	UpdatedAt time.Time      `json:"updated_at"`
	Stale     bool           `json:"stale,omitempty"`
}

// PrimaryHeadroom ranks the gateway's Gemini 4 route independently of
// whichever model is selected in Desktop.
func (s Snapshot) PrimaryHeadroom() (int, bool) {
	if s.Stale {
		return 0, false
	}
	var pct int
	var found bool
	for _, g := range s.Groups {
		if g.ModelGroup == "gemini-4" && g.FiveHour != nil && g.Weekly != nil {
			remaining := min(g.FiveHour.RemainingPercent, g.Weekly.RemainingPercent)
			if !found || remaining < pct {
				pct, found = remaining, true
			}
		}
	}
	return pct, found
}

type Provider interface {
	Fetch(ctx context.Context, key string, token *agy.TokenFile) (Snapshot, error)
}

type Model struct {
	ModelID          string     `json:"model_id"`
	RemainingPercent int        `json:"remaining_percent"`
	ResetsAt         *time.Time `json:"resets_at,omitempty"`
	TokenType        string     `json:"token_type,omitempty"`
}

type Detail struct {
	Plan      string    `json:"-"`
	Buckets   []Model   `json:"buckets"`
	UpdatedAt time.Time `json:"updated_at"`
	Stale     bool      `json:"stale,omitempty"`
}

func (d Detail) Lowest() *Model {
	if len(d.Buckets) == 0 {
		return nil
	}
	best := 0
	for i := 1; i < len(d.Buckets); i++ {
		if d.Buckets[i].RemainingPercent < d.Buckets[best].RemainingPercent {
			best = i
			continue
		}
		if d.Buckets[i].RemainingPercent == d.Buckets[best].RemainingPercent && d.Buckets[i].ResetsAt != nil {
			if d.Buckets[best].ResetsAt == nil || d.Buckets[i].ResetsAt.Before(*d.Buckets[best].ResetsAt) {
				best = i
			}
		}
	}
	return &d.Buckets[best]
}

func (d Detail) Exhausted() bool {
	for _, bucket := range d.Buckets {
		if bucket.RemainingPercent <= 0 {
			return true
		}
	}
	return false
}

type Full struct {
	Snapshot Snapshot
	Detail   Detail
	Groups   Groups
	Err      error
}

type FullProvider interface {
	FetchFull(ctx context.Context, key string, token *agy.TokenFile) (Full, error)
}

type cachedAccessToken struct {
	accessToken string
	expiry      time.Time
}

type Client struct {
	Endpoint       string
	AICodeEndpoint string
	ProjectID      string
	UserAgent      string
	HTTPClient     *http.Client
	Now            func() time.Time
	RefreshToken   func(ctx context.Context, refreshToken string) (string, time.Time, error)

	tokenMu    sync.Mutex
	tokenCache map[string]cachedAccessToken
}

func NewClient(version string) *Client {
	return &Client{
		Endpoint:       DefaultEndpoint,
		AICodeEndpoint: DefaultAICodeEndpoint,
		ProjectID:      DefaultProjectID(),
		UserAgent:      DefaultUserAgent(version),
		HTTPClient:     &http.Client{Timeout: defaultHTTPTimeout},
		Now:            time.Now,
	}
}

func DefaultProjectID() string {
	for _, key := range []string{"QUOTASWITCH_PROJECT_ID", "GEMINI_DEFAULT_PROJECT"} {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value
		}
	}
	home, err := os.UserHomeDir()
	if err == nil {
		path := filepath.Join(home, ".gemini", "antigravity-cli", "cache", "default_project_id.txt")
		if raw, readErr := os.ReadFile(path); readErr == nil {
			if value := strings.TrimSpace(string(raw)); value != "" {
				return value
			}
		}
	}
	return FallbackProjectID
}

func DefaultUserAgent(version string) string {
	client := "quotaswitch"
	if version != "" {
		client += "/" + version
	}
	return fmt.Sprintf("antigravity/cli/1.4.5 (%s; os_type=%s; arch=%s; auth_method=consumer)", client, runtime.GOOS, runtime.GOARCH)
}

func (c *Client) Fetch(ctx context.Context, _ string, token *agy.TokenFile) (Snapshot, error) {
	full, err := c.fetch(ctx, token, false, false)
	return full.Snapshot, err
}

func (c *Client) FetchFull(ctx context.Context, _ string, token *agy.TokenFile) (Full, error) {
	return c.fetch(ctx, token, true, true)
}

// FetchSummaryFull returns the complete group and window snapshot without the
// legacy per-model retrieveUserQuota detail call.
func (c *Client) FetchSummaryFull(ctx context.Context, _ string, token *agy.TokenFile) (Full, error) {
	return c.fetch(ctx, token, false, true)
}

type summaryFullProvider struct{ client *Client }

func (p summaryFullProvider) FetchFull(ctx context.Context, key string, token *agy.TokenFile) (Full, error) {
	return p.client.FetchSummaryFull(ctx, key, token)
}

// SummaryProvider adapts Client as a FullProvider that skips legacy detail calls.
func (c *Client) SummaryProvider() FullProvider {
	return summaryFullProvider{client: c}
}

func (c *Client) fetch(ctx context.Context, token *agy.TokenFile, withDetail, verifyAllGroups bool) (Full, error) {
	for attempt := 0; ; attempt++ {
		accessToken, err := c.accessToken(ctx, token)
		if err != nil {
			return Full{}, err
		}
		full, err := c.fetchQuota(ctx, accessToken, withDetail, verifyAllGroups)
		if attempt == 0 && (errors.Is(err, ErrAuth) || errors.Is(full.Err, ErrAuth)) && token.HasRefreshToken() {
			c.evictCachedAccessToken(token)
			continue
		}
		return full, err
	}
}

func (c *Client) fetchQuota(ctx context.Context, accessToken string, withDetail, verifyAllGroups bool) (Full, error) {
	plan, ai := c.fetchAICode(ctx, accessToken)
	var aiFull Full
	var aiCandidate bool
	var aiUnverified3P bool
	if ai.QuotaSummary != nil {
		catalog, has3P := aiCodeCatalog(ai)
		now := c.now().UTC()
		aiFull = parseSummary(ctx, *ai.QuotaSummary, plan, now, aiCodeSource, catalog)
		t := modelTarget(ctx)
		expected := aiFull.Snapshot.Sample.ExpectedGroup
		legacyOnly := catalog == "gemini-3" || (hasModelGroup(aiFull.Groups.Groups, "gemini-3") && !hasGemini4Group(aiFull.Groups.Groups))
		explicitLegacy := legacyOnly && t.source == "explicit" && expected == "gemini-3"
		aiUnverified3P = !has3P && ((expected == "3p" && isUnverifiedFull3P(aiFull.Snapshot)) || (verifyAllGroups && hasUnverifiedFull3PGroup(aiFull.Snapshot.Groups)))
		hasModernGemini4 := hasCompleteGemini4(aiFull.Snapshot.Groups)

		if aiFull.Snapshot.Sample.Complete() && !aiUnverified3P && (explicitLegacy || (!legacyOnly && hasModernGemini4)) {
			if plan == "" {
				_, assist, _ := c.loadCodeAssist(ctx, accessToken)
				plan = planLabel(assist)
				aiFull.Snapshot.Plan, aiFull.Groups.Plan = plan, plan
			}
			if withDetail {
				aiFull.Detail = detailFromAICode(plan, ai, now)
			}
			return aiFull, nil
		}
		if (aiFull.Snapshot.FiveHour != nil || aiFull.Snapshot.Weekly != nil) && (!legacyOnly || explicitLegacy) {
			aiCandidate = true
		}
	}

	project, assist, err := c.loadCodeAssist(ctx, accessToken)
	if err != nil {
		if aiCandidate && !errors.Is(err, ErrAuth) {
			if withDetail {
				aiFull.Detail = detailFromAICode(aiFull.Snapshot.Plan, ai, aiFull.Snapshot.UpdatedAt)
			}
			return aiFull, nil
		}
		return Full{}, err
	}
	plan = cmp.Or(plan, planLabel(assist))
	full := Full{Snapshot: Snapshot{Plan: plan}}
	var wg sync.WaitGroup
	var quota quotaResponse
	var quotaErr error
	if withDetail {
		wg.Add(1)
		go func() {
			defer wg.Done()
			quotaErr = c.post(ctx, "retrieveUserQuota", quotaRequest{Project: project}, accessToken, &quota)
		}()
	}
	var summary quotaSummaryResponse
	full.Err = c.post(ctx, "retrieveUserQuotaSummary", quotaSummaryRequest{Project: project}, accessToken, &summary)
	now := c.now().UTC()
	full.Snapshot.UpdatedAt = now
	wg.Wait()
	if full.Err == nil {
		full = parseSummary(ctx, summary, plan, now, cloudCodeSource, "unknown")
	}
	if aiCandidate && !errors.Is(full.Err, ErrAuth) && preferAICodeOverCloudCode(aiFull, full, aiUnverified3P) {
		aiFull.Snapshot.Plan, aiFull.Groups.Plan = plan, plan
		if withDetail {
			aiFull.Detail = detailFromAICode(plan, ai, aiFull.Snapshot.UpdatedAt)
		}
		return aiFull, nil
	}
	if !withDetail {
		return full, full.Err
	}
	if quotaErr == nil {
		full.Detail = detailFromQuota(plan, quota, now)
	} else if full.Err == nil {
		full.Err = quotaErr
	}
	return full, nil
}

func aiCodeCatalog(ai aiCodeQuotaStatusResponse) (geminiCatalog string, has3P bool) {
	var hasGemini4, hasGemini3 bool
	for _, b := range ai.Buckets {
		switch modelGroup(b.Model.ModelID) {
		case "gemini-4", "gemini-4-argon":
			hasGemini4 = true
		case "gemini-3":
			hasGemini3 = true
		case "3p":
			has3P = true
		}
	}
	switch {
	case hasGemini4:
		return "gemini-4", has3P
	case hasGemini3:
		return "gemini-3", has3P
	default:
		return "unknown", has3P
	}
}

func hasModelGroup(groups []Group, target string) bool {
	for _, g := range groups {
		if g.ModelGroup == target {
			return true
		}
	}
	return false
}

func hasGemini4Group(groups []Group) bool {
	return hasModelGroup(groups, "gemini-4") || hasModelGroup(groups, "gemini-4-argon")
}

func hasCompleteGemini4(groups []GroupSummary) bool {
	for _, g := range groups {
		if g.ModelGroup == "gemini-4" && g.FiveHour != nil && g.Weekly != nil {
			return true
		}
	}
	return false
}

func isUnverifiedFull3PWindow(five, weekly *Window) bool {
	return five != nil && five.RemainingPercent == 100 && five.ResetsAt == nil &&
		weekly != nil && weekly.RemainingPercent == 100 && weekly.ResetsAt == nil
}

func isUnverifiedFull3P(s Snapshot) bool {
	return isUnverifiedFull3PWindow(s.FiveHour, s.Weekly)
}

func hasUnverifiedFull3PGroup(groups []GroupSummary) bool {
	for _, g := range groups {
		if g.ModelGroup == "3p" && isUnverifiedFull3PWindow(g.FiveHour, g.Weekly) {
			return true
		}
	}
	return false
}

func sampleWindowCount(s Snapshot) int {
	n := 0
	if s.FiveHour != nil {
		n++
	}
	if s.Weekly != nil {
		n++
	}
	return n
}

func preferAICodeOverCloudCode(aiFull, ccFull Full, aiUnverified3P bool) bool {
	if ccFull.Err != nil {
		return true
	}
	aiWins := sampleWindowCount(aiFull.Snapshot)
	ccWins := sampleWindowCount(ccFull.Snapshot)
	if ccWins > aiWins {
		return false
	}
	if ccWins < aiWins {
		return true
	}
	if aiUnverified3P {
		return false
	}
	if !hasCompleteGemini4(aiFull.Snapshot.Groups) && hasCompleteGemini4(ccFull.Snapshot.Groups) {
		return false
	}
	return true
}

func detailFromQuota(plan string, quota quotaResponse, now time.Time) Detail {
	detail := Detail{Plan: plan, Buckets: []Model{}, UpdatedAt: now}
	for _, bucket := range quota.Buckets {
		if strings.TrimSpace(bucket.ModelID) == "" || bucket.RemainingFraction == nil {
			continue
		}
		model := Model{
			ModelID:          bucket.ModelID,
			RemainingPercent: percent(*bucket.RemainingFraction),
			TokenType:        bucket.TokenType,
		}
		if reset, ok := parseReset(bucket.ResetTime); ok {
			model.ResetsAt = &reset
		}
		detail.Buckets = append(detail.Buckets, model)
	}
	sort.Slice(detail.Buckets, func(i, j int) bool {
		if detail.Buckets[i].ModelID != detail.Buckets[j].ModelID {
			return detail.Buckets[i].ModelID < detail.Buckets[j].ModelID
		}
		return detail.Buckets[i].TokenType < detail.Buckets[j].TokenType
	})
	return detail
}

func (c *Client) evictCachedAccessToken(token *agy.TokenFile) {
	if token == nil {
		return
	}
	token.Token.AccessToken = ""
	refreshToken := strings.TrimSpace(token.Token.RefreshToken)
	if refreshToken == "" {
		return
	}
	c.tokenMu.Lock()
	delete(c.tokenCache, refreshToken)
	c.tokenMu.Unlock()
}

func (c *Client) EvictAccessToken(token *agy.TokenFile) {
	c.evictCachedAccessToken(token)
}

func (c *Client) AccessToken(ctx context.Context, token *agy.TokenFile) (string, error) {
	return c.accessToken(ctx, token)
}

func (c *Client) ResolveProject(ctx context.Context, token *agy.TokenFile) (string, string, error) {
	accessToken, err := c.accessToken(ctx, token)
	if err != nil {
		return "", "", err
	}
	project, _, err := c.loadCodeAssist(ctx, accessToken)
	if errors.Is(err, ErrAuth) && token != nil && token.HasRefreshToken() {
		c.evictCachedAccessToken(token)
		accessToken, err = c.accessToken(ctx, token)
		if err != nil {
			return "", "", err
		}
		project, _, err = c.loadCodeAssist(ctx, accessToken)
	}
	if err != nil {
		return "", "", err
	}
	return accessToken, project, nil
}

func (c *Client) RefreshIfNeeded(ctx context.Context, token *agy.TokenFile) error {
	_, err := c.accessToken(ctx, token)
	return err
}

func (c *Client) accessToken(ctx context.Context, token *agy.TokenFile) (string, error) {
	if token == nil {
		return "", ErrMissingAuth
	}
	cutoff := c.now().Add(30 * time.Second)
	accessToken := strings.TrimSpace(token.Token.AccessToken)
	if accessToken != "" && !token.Expired(cutoff) {
		return accessToken, nil
	}
	refreshToken := strings.TrimSpace(token.Token.RefreshToken)
	if refreshToken != "" {
		c.tokenMu.Lock()
		cached, ok := c.tokenCache[refreshToken]
		c.tokenMu.Unlock()
		if ok && cached.accessToken != "" && (cached.expiry.IsZero() || cached.expiry.After(cutoff)) {
			token.Token.AccessToken = cached.accessToken
			if !cached.expiry.IsZero() {
				token.Token.Expiry = cached.expiry.UTC().Format(time.RFC3339Nano)
			}
			return cached.accessToken, nil
		}
	}
	refreshed, expiry, err := c.refresh(ctx, token)
	if err != nil {
		return "", err
	}
	accessToken = strings.TrimSpace(refreshed)
	if accessToken == "" {
		return "", ErrMissingAuth
	}
	token.Token.AccessToken = accessToken
	if !expiry.IsZero() {
		token.Token.Expiry = expiry.UTC().Format(time.RFC3339Nano)
	}
	if refreshToken != "" {
		c.tokenMu.Lock()
		if c.tokenCache == nil {
			c.tokenCache = map[string]cachedAccessToken{}
		}
		c.tokenCache[refreshToken] = cachedAccessToken{
			accessToken: accessToken,
			expiry:      expiry.Round(0),
		}
		c.tokenMu.Unlock()
	}
	return accessToken, nil
}

func (c *Client) loadCodeAssist(ctx context.Context, accessToken string) (string, codeAssistResponse, error) {
	project := strings.TrimSpace(c.ProjectID)
	if project == "" {
		project = FallbackProjectID
	}
	var assist codeAssistResponse
	err := c.post(ctx, "loadCodeAssist", codeAssistRequest{
		CloudAICompanionProject: project,
		Metadata: codeAssistMetadata{
			IDEType:     "IDE_UNSPECIFIED",
			Platform:    "PLATFORM_UNSPECIFIED",
			PluginType:  "GEMINI",
			DuetProject: project,
		},
	}, accessToken, &assist)
	if err != nil {
		return project, codeAssistResponse{}, err
	}
	if project == FallbackProjectID {
		if resolved := strings.TrimSpace(assist.CloudAICompanionProject); resolved != "" {
			project = resolved
		}
	}
	return project, assist, nil
}

func (c *Client) post(ctx context.Context, method string, body any, accessToken string, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return ErrInvalidResponse
	}
	endpoint := strings.TrimRight(c.Endpoint, "/")
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+":"+method, strings.NewReader(string(raw)))
	if err != nil {
		return ErrNetwork
	}
	request.Header.Set("Content-Type", "application/json")
	return c.do(request, method, accessToken, out)
}

func (c *Client) aicodeEndpoint() string {
	if ep := strings.TrimRight(strings.TrimSpace(c.AICodeEndpoint), "/"); ep != "" {
		return ep
	}
	ep := strings.TrimRight(strings.TrimSpace(c.Endpoint), "/")
	if ep == "" || ep == DefaultEndpoint {
		return DefaultAICodeEndpoint
	}
	return ""
}

func (c *Client) getAICode(ctx context.Context, method, accessToken string, out any) error {
	endpoint := c.aicodeEndpoint()
	if endpoint == "" {
		return ErrUnavailable
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+":"+method, nil)
	if err != nil {
		return ErrNetwork
	}
	return c.do(request, method, accessToken, out)
}

func (c *Client) do(request *http.Request, method, accessToken string, out any) (err error) {
	request.Header.Set("Authorization", "Bearer "+accessToken)
	// Unified consumer accounts otherwise get an unwindowed "All Models" response.
	request.Header.Set("X-Aicode-Account-Track", "consumer")
	request.Header.Set("Accept", "application/json")
	if c.UserAgent != "" {
		request.Header.Set("User-Agent", c.UserAgent)
	}

	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	switch method {
	case "fetchQuotaStatus":
		defer func() { agyStatus.Record(err) }()
	case "retrieveUserQuotaSummary":
		defer func() { agySummary.Record(err) }()
	case "retrieveUserQuota":
		defer func() { agyDetail.Record(err) }()
	}
	response, err := client.Do(request)
	if err != nil {
		return transportError(err)
	}
	defer response.Body.Close()
	bodyBytes, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if err != nil {
		return ErrNetwork
	}
	if response.StatusCode < http.StatusOK || response.StatusCode > 299 {
		return statusError(response.StatusCode)
	}
	if err := json.Unmarshal(bodyBytes, out); err != nil {
		return ErrInvalidResponse
	}
	return nil
}

type aiCodeLicensesResponse struct {
	Licenses []struct {
		UserTier        string `json:"userTier"`
		TierDisplayName string `json:"tierDisplayName"`
	} `json:"licenses"`
}

type aiCodeQuotaStatusResponse struct {
	Buckets []struct {
		RemainingFraction *float64 `json:"remainingFraction"`
		ResetTime         string   `json:"resetTime"`
		Model             struct {
			ModelID string `json:"modelId"`
		} `json:"model"`
	} `json:"buckets"`
	QuotaSummary *quotaSummaryResponse `json:"quotaSummary"`
}

func planLabelFromLicenses(resp aiCodeLicensesResponse) string {
	for _, lic := range resp.Licenses {
		if label := tierLabel(lic.UserTier); label != "" {
			return label
		}
		if name := strings.TrimSpace(lic.TierDisplayName); name != "" {
			return name
		}
		if id := strings.TrimSpace(lic.UserTier); id != "" {
			return id
		}
	}
	return ""
}

func detailFromAICode(plan string, resp aiCodeQuotaStatusResponse, now time.Time) Detail {
	detail := Detail{Plan: plan, Buckets: []Model{}, UpdatedAt: now}
	for _, b := range resp.Buckets {
		if strings.TrimSpace(b.Model.ModelID) == "" {
			continue
		}
		frac := 0.0
		if b.RemainingFraction != nil {
			frac = *b.RemainingFraction
		}
		model := Model{
			ModelID:          b.Model.ModelID,
			RemainingPercent: percent(frac),
		}
		if reset, ok := parseReset(b.ResetTime); ok {
			model.ResetsAt = &reset
		}
		detail.Buckets = append(detail.Buckets, model)
	}
	sort.Slice(detail.Buckets, func(i, j int) bool {
		return detail.Buckets[i].ModelID < detail.Buckets[j].ModelID
	})
	return detail
}

func (c *Client) fetchAICode(ctx context.Context, accessToken string) (string, aiCodeQuotaStatusResponse) {
	if c.aicodeEndpoint() == "" {
		return "", aiCodeQuotaStatusResponse{}
	}
	var licenses aiCodeLicensesResponse
	var plan string
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if c.getAICode(ctx, "fetchLicenses", accessToken, &licenses) == nil {
			plan = planLabelFromLicenses(licenses)
		}
	}()
	var quota aiCodeQuotaStatusResponse
	err := c.getAICode(ctx, "fetchQuotaStatus", accessToken, &quota)
	wg.Wait()
	if err != nil || quota.QuotaSummary == nil {
		return plan, aiCodeQuotaStatusResponse{}
	}
	return plan, quota
}

func (c *Client) refresh(ctx context.Context, token *agy.TokenFile) (string, time.Time, error) {
	refreshToken := strings.TrimSpace(token.Token.RefreshToken)
	if refreshToken == "" {
		return "", time.Time{}, ErrMissingAuth
	}
	if c.RefreshToken != nil {
		accessToken, expiry, err := c.RefreshToken(ctx, refreshToken)
		if err != nil {
			return "", time.Time{}, fmt.Errorf("%w: %w", ErrRefresh, err)
		}
		return accessToken, expiry, nil
	}

	response, err := oauth.RefreshForToken(ctx, refreshToken, token.Unified)
	if errors.Is(err, oauth.ErrServiceUnavailable) {
		return "", time.Time{}, ErrNetwork
	}
	if err != nil {
		return "", time.Time{}, fmt.Errorf("%w: %w", ErrRefresh, err)
	}
	expiresIn := response.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	return response.AccessToken, c.now().Add(time.Duration(expiresIn) * time.Second), nil
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now().Round(0)
	}
	return time.Now().Round(0)
}

func transportError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return ErrTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ErrTimeout
	}
	return ErrNetwork
}

type HTTPError struct {
	Status     int
	RetryAfter time.Duration
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("quota request failed (HTTP %d)", e.Status)
}

func (e *HTTPError) Unwrap() error {
	return ErrHTTP
}

func statusError(status int) error {
	switch status {
	case http.StatusUnauthorized:
		return ErrAuth
	case http.StatusForbidden:
		return ErrForbidden
	case http.StatusNotFound:
		return ErrUnsupported
	default:
		return &HTTPError{Status: status}
	}
}

func ShortError(err error) string {
	if err == nil {
		return ""
	}
	var httpErr *HTTPError
	switch {
	case errors.As(err, &httpErr):
		return fmt.Sprintf("http_%d", httpErr.Status)
	case errors.Is(err, ErrMissingAuth):
		return "missing_auth"
	case errors.Is(err, ErrAuth):
		return "auth"
	case errors.Is(err, ErrForbidden):
		return "forbidden"
	case errors.Is(err, ErrUnsupported):
		return "unsupported"
	case errors.Is(err, ErrTimeout):
		return "timeout"
	case errors.Is(err, ErrNetwork):
		return "network"
	case errors.Is(err, ErrInvalidResponse):
		return "invalid_response"
	case errors.Is(err, ErrRefresh):
		return "refresh_failed"
	case errors.Is(err, ErrUnavailable):
		return "unavailable"
	default:
		return "unavailable"
	}
}

type cacheKey struct {
	account string
	target  target
}

type Cache struct {
	Provider Provider
	TTL      time.Duration
	Now      func() time.Time

	mu      sync.Mutex
	entries map[cacheKey]cacheEntry
}

type cacheEntry struct {
	Snapshot Snapshot
	Fetched  time.Time
}

func NewCache(provider Provider) *Cache {
	return &Cache{Provider: provider, TTL: DefaultTTL, Now: time.Now}
}

func (c *Cache) Fetch(ctx context.Context, key string, token *agy.TokenFile) (Snapshot, error) {
	if c == nil || c.Provider == nil {
		return Snapshot{}, ErrUnavailable
	}
	if key == "" {
		return c.Provider.Fetch(ctx, key, token)
	}
	now := c.now()
	c.mu.Lock()
	k := cacheKey{key, modelTarget(ctx)}
	entry, found := c.entries[k]
	c.mu.Unlock()
	if found && now.Sub(entry.Fetched) < c.ttl() {
		return entry.Snapshot, nil
	}

	snapshot, err := c.Provider.Fetch(ctx, key, token)
	if err != nil {
		if found {
			entry.Snapshot.Stale = true
			return entry.Snapshot, err
		}
		return snapshot, err
	}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[cacheKey]cacheEntry{}
	}
	c.entries[k] = cacheEntry{Snapshot: snapshot, Fetched: now}
	c.mu.Unlock()
	return snapshot, nil
}

func (c *Cache) SetTTL(ttl time.Duration) {
	c.mu.Lock()
	c.TTL = ttl
	c.mu.Unlock()
}

func (c *Cache) ttl() time.Duration {
	c.mu.Lock()
	ttl := c.TTL
	c.mu.Unlock()
	if ttl > 0 {
		return ttl
	}
	return DefaultTTL
}

func (c *Cache) now() time.Time {
	if c.Now != nil {
		return c.Now().Round(0)
	}
	return time.Now().Round(0)
}

type FullCache struct {
	Provider FullProvider
	TTL      time.Duration
	Now      func() time.Time

	mu      sync.Mutex
	entries map[cacheKey]fullCacheEntry
}

type fullCacheEntry struct {
	Full    Full
	Err     error
	Fetched time.Time
}

func NewFullCache(provider FullProvider) *FullCache {
	return &FullCache{Provider: provider, TTL: DefaultTTL, Now: time.Now}
}

func (c *FullCache) FetchFull(ctx context.Context, key string, token *agy.TokenFile) (Full, error) {
	if c == nil || c.Provider == nil {
		return Full{}, ErrUnavailable
	}
	if key == "" {
		return c.Provider.FetchFull(ctx, key, token)
	}
	now := c.now()
	c.mu.Lock()
	k := cacheKey{key, modelTarget(ctx)}
	entry, found := c.entries[k]
	c.mu.Unlock()
	if found && now.Sub(entry.Fetched) < c.ttl() {
		return entry.Full, entry.Err
	}

	full, err := c.Provider.FetchFull(ctx, key, token)
	if err != nil {
		if errors.Is(err, ErrForbidden) {
			c.mu.Lock()
			if c.entries == nil {
				c.entries = map[cacheKey]fullCacheEntry{}
			}
			c.entries[k] = fullCacheEntry{Full: full, Err: err, Fetched: now}
			c.mu.Unlock()
			return full, err
		}
		if found && entry.Err == nil {
			entry.Full.Snapshot.Stale = true
			entry.Full.Detail.Stale = true
			entry.Full.Groups.Stale = true
			return entry.Full, err
		}
		return full, err
	}
	if full.Err != nil && !errors.Is(full.Err, ErrForbidden) {
		return full, nil
	}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[cacheKey]fullCacheEntry{}
	}
	c.entries[k] = fullCacheEntry{Full: full, Fetched: now}
	c.mu.Unlock()
	return full, nil
}

func (c *FullCache) SetTTL(ttl time.Duration) {
	c.mu.Lock()
	c.TTL = ttl
	c.mu.Unlock()
}

// CachedFreshGroups returns a fresh cached Groups snapshot for key regardless
// of which model target populated it, avoiding duplicate provider fetches when
// rotation and ignition run in the same watch cycle.
func (c *FullCache) CachedFreshGroups(key string) (Groups, error, bool) {
	if c == nil || key == "" {
		return Groups{}, nil, false
	}
	now := c.now()
	ttl := c.ttl()
	c.mu.Lock()
	defer c.mu.Unlock()
	var best fullCacheEntry
	found := false
	for k, entry := range c.entries {
		if k.account != key || now.Sub(entry.Fetched) >= ttl {
			continue
		}
		err := entry.Err
		if err == nil {
			err = entry.Full.Err
		}
		if err == nil && len(entry.Full.Groups.Groups) == 0 && entry.Full.Groups.Sample == nil {
			continue
		}
		if !found || entry.Fetched.After(best.Fetched) {
			best = entry
			found = true
		}
	}
	if !found {
		return Groups{}, nil, false
	}
	err := best.Err
	if err == nil {
		err = best.Full.Err
	}
	return best.Full.Groups, err, true
}

func (c *FullCache) ttl() time.Duration {
	c.mu.Lock()
	ttl := c.TTL
	c.mu.Unlock()
	if ttl > 0 {
		return ttl
	}
	return DefaultTTL
}

func (c *FullCache) now() time.Time {
	if c.Now != nil {
		return c.Now().Round(0)
	}
	return time.Now().Round(0)
}

type codeAssistRequest struct {
	CloudAICompanionProject string             `json:"cloudaicompanionProject,omitempty"`
	Metadata                codeAssistMetadata `json:"metadata"`
}

type codeAssistMetadata struct {
	IDEType     string `json:"ideType"`
	Platform    string `json:"platform"`
	PluginType  string `json:"pluginType"`
	DuetProject string `json:"duetProject,omitempty"`
}

type codeAssistResponse struct {
	CurrentTier             *tier  `json:"currentTier"`
	PaidTier                *tier  `json:"paidTier"`
	CloudAICompanionProject string `json:"cloudaicompanionProject"`
}

type tier struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type quotaSummaryRequest struct {
	Project string `json:"project,omitempty"`
}

type quotaRequest struct {
	Project string `json:"project,omitempty"`
}

type quotaResponse struct {
	Buckets []struct {
		TokenType         string   `json:"tokenType"`
		ModelID           string   `json:"modelId"`
		RemainingFraction *float64 `json:"remainingFraction"`
		ResetTime         string   `json:"resetTime"`
	} `json:"buckets"`
}

type quotaSummaryResponse struct {
	Description string `json:"description"`
	Groups      []struct {
		DisplayName string `json:"displayName"`
		Description string `json:"description"`
		Buckets     []struct {
			BucketID           string   `json:"bucketId"`
			DisplayName        string   `json:"displayName"`
			Description        string   `json:"description"`
			Window             string   `json:"window"`
			RefreshWindowLabel string   `json:"refreshWindowLabel"`
			RemainingFraction  *float64 `json:"remainingFraction"`
			ResetTime          string   `json:"resetTime"`
		} `json:"buckets"`
	} `json:"groups"`
}

func percent(fraction float64) int {
	if fraction < 0 {
		fraction = 0
	}
	if fraction > 1 {
		fraction = 1
	}
	if fraction > 0 && fraction < 0.01 {
		return 0
	}
	return int(math.Round(fraction * 100))
}

func bucketWindow(window, bucketID string) string {
	switch strings.ToLower(strings.TrimSpace(window)) {
	case "5h", "5-hour", "five_hour", "five-hour":
		return "5h"
	case "weekly", "week":
		return "weekly"
	}
	id := strings.ToLower(bucketID)
	switch {
	case strings.Contains(id, "weekly"):
		return "weekly"
	case strings.Contains(id, "5h"), strings.Contains(id, "five"):
		return "5h"
	default:
		return ""
	}
}

func lowerWindow(current *Window, candidate Window) *Window {
	if current == nil {
		return &candidate
	}
	if candidate.RemainingPercent < current.RemainingPercent {
		return &candidate
	}
	if candidate.RemainingPercent == current.RemainingPercent && candidate.ResetsAt != nil {
		if current.ResetsAt == nil || candidate.ResetsAt.Before(*current.ResetsAt) {
			return &candidate
		}
	}
	return current
}

func parseReset(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func planLabel(response codeAssistResponse) string {
	for _, candidate := range []*tier{response.PaidTier, response.CurrentTier} {
		if candidate == nil {
			continue
		}
		if label := tierLabel(candidate.ID); label != "" {
			return label
		}
		if name := strings.TrimSpace(candidate.Name); name != "" {
			return name
		}
		if id := strings.TrimSpace(candidate.ID); id != "" {
			return id
		}
	}
	return ""
}

func tierLabel(id string) string {
	switch strings.ToLower(strings.TrimSpace(id)) {
	case "free-tier":
		return "Free"
	case "standard-tier":
		return "Standard"
	case "g1-pro-tier":
		return "Pro"
	case "g1-ultra-tier":
		return "Ultra"
	default:
		return ""
	}
}
