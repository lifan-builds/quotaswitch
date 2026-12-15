// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package usage

import (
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
	Name        string  `json:"name"`
	Description string  `json:"description,omitempty"`
	FiveHour    *Window `json:"five_hour,omitempty"`
	Weekly      *Window `json:"weekly,omitempty"`
}

func (g GroupSummary) MinRemainingPercent() (int, bool) {
	pct := 100
	has := false
	if g.FiveHour != nil {
		pct = g.FiveHour.RemainingPercent
		has = true
	}
	if g.Weekly != nil && (!has || g.Weekly.RemainingPercent < pct) {
		pct = g.Weekly.RemainingPercent
		has = true
	}
	return pct, has
}

type Snapshot struct {
	Plan      string         `json:"-"`
	FiveHour  *Window        `json:"five_hour,omitempty"`
	Weekly    *Window        `json:"weekly,omitempty"`
	Groups    []GroupSummary `json:"groups,omitempty"`
	UpdatedAt time.Time      `json:"updated_at"`
	Stale     bool           `json:"stale,omitempty"`
}

// BestPrimaryHeadroom returns the best remaining quota percentage across usable
// model groups so an account with 0% Claude weekly and 88% Gemini weekly still
// reports 88% Gemini headroom instead of 0%.
func (s Snapshot) BestPrimaryHeadroom() (int, bool) {
	if len(s.Groups) > 0 {
		freePlan := strings.EqualFold(strings.TrimSpace(s.Plan), "Free")
		best := -1
		for _, g := range s.Groups {
			lower := strings.ToLower(strings.TrimSpace(g.Name))
			if freePlan && (strings.Contains(lower, "claude") || strings.Contains(lower, "gpt")) {
				continue
			}
			if pct, ok := g.MinRemainingPercent(); ok && pct > best {
				best = pct
			}
		}
		if best >= 0 {
			return best, true
		}
	}
	pct := 100
	has := false
	if s.FiveHour != nil {
		pct = s.FiveHour.RemainingPercent
		has = true
	}
	if s.Weekly != nil && (!has || s.Weekly.RemainingPercent < pct) {
		pct = s.Weekly.RemainingPercent
		has = true
	}
	return pct, has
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
	for _, key := range []string{"QUOTASWITCH_PROJECT_ID", "AGY_AUTH_PROJECT_ID", "GEMINI_DEFAULT_PROJECT"} {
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
	accessToken, err := c.accessToken(ctx, token)
	if err != nil {
		return Snapshot{}, err
	}
	project, assist, err := c.loadCodeAssist(ctx, accessToken)
	if errors.Is(err, ErrAuth) && token != nil && token.HasRefreshToken() {
		c.evictCachedAccessToken(token)
		accessToken, err = c.accessToken(ctx, token)
		if err != nil {
			return Snapshot{}, err
		}
		project, assist, err = c.loadCodeAssist(ctx, accessToken)
	}
	if err != nil {
		if token != nil && token.Unified && c.aicodeEndpoint() != "" {
			if aiFull, ok := c.fetchAICodeFull(ctx, accessToken, ""); ok {
				return aiFull.Snapshot, nil
			}
		}
		return Snapshot{}, err
	}

	snapshot := Snapshot{Plan: planLabel(assist), UpdatedAt: c.now().UTC()}
	var summary quotaSummaryResponse
	status, err := c.post(ctx, "retrieveUserQuotaSummary", quotaSummaryRequest{Project: project}, accessToken, &summary)
	if err != nil {
		if token != nil && token.Unified && c.aicodeEndpoint() != "" {
			if aiFull, ok := c.fetchAICodeFull(ctx, accessToken, snapshot.Plan); ok {
				return aiFull.Snapshot, nil
			}
		}
		return snapshot, err
	}
	if status < http.StatusOK || status > 299 {
		if token != nil && token.Unified && c.aicodeEndpoint() != "" {
			if aiFull, ok := c.fetchAICodeFull(ctx, accessToken, snapshot.Plan); ok {
				return aiFull.Snapshot, nil
			}
		}
		return snapshot, statusError(status)
	}
	applySummary(&snapshot, summary)
	if snapshotNeedsAICodeFallback(snapshot) && c.aicodeEndpoint() != "" {
		if aiFull, ok := c.fetchAICodeFull(ctx, accessToken, snapshot.Plan); ok {
			return aiFull.Snapshot, nil
		}
	}
	return snapshot, nil
}

func (c *Client) FetchFull(ctx context.Context, _ string, token *agy.TokenFile) (Full, error) {
	accessToken, err := c.accessToken(ctx, token)
	if err != nil {
		if token != nil && token.Unified && c.aicodeEndpoint() != "" {
			if aiFull, ok := c.fetchAICodeFull(ctx, accessToken, ""); ok {
				return aiFull, nil
			}
		}
		return Full{}, err
	}
	project, assist, err := c.loadCodeAssist(ctx, accessToken)
	if errors.Is(err, ErrAuth) && token != nil && token.HasRefreshToken() {
		c.evictCachedAccessToken(token)
		if refreshed, rErr := c.accessToken(ctx, token); rErr == nil {
			accessToken = refreshed
			project, assist, err = c.loadCodeAssist(ctx, accessToken)
		}
	}
	if err != nil {
		if token != nil && token.Unified && c.aicodeEndpoint() != "" {
			if aiFull, ok := c.fetchAICodeFull(ctx, accessToken, ""); ok {
				return aiFull, nil
			}
		}
		return Full{}, err
	}

	now := c.now().UTC()
	full := Full{
		Snapshot: Snapshot{Plan: planLabel(assist), UpdatedAt: now},
		Detail:   Detail{Plan: planLabel(assist), Buckets: []Model{}, UpdatedAt: now},
		Groups:   Groups{Groups: []Group{}, UpdatedAt: now},
	}

	var (
		wg            sync.WaitGroup
		summary       quotaSummaryResponse
		summaryStatus int
		summaryErr    error
		quota         quotaResponse
		quotaStatus   int
		quotaErr      error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		summaryStatus, summaryErr = c.post(ctx, "retrieveUserQuotaSummary", quotaSummaryRequest{Project: project}, accessToken, &summary)
	}()
	go func() {
		defer wg.Done()
		quotaStatus, quotaErr = c.post(ctx, "retrieveUserQuota", quotaRequest{Project: project}, accessToken, &quota)
	}()
	wg.Wait()

	switch {
	case summaryErr != nil:
		full.Err = summaryErr
	case summaryStatus < http.StatusOK || summaryStatus > 299:
		full.Err = statusError(summaryStatus)
	default:
		applySummary(&full.Snapshot, summary)
		full.Groups = groupsFromSummary(summary, now)
	}

	switch {
	case quotaErr != nil:
		if full.Err == nil {
			full.Err = quotaErr
		}
	case quotaStatus < http.StatusOK || quotaStatus > 299:
		if full.Err == nil {
			full.Err = statusError(quotaStatus)
		}
	default:
		full.Detail = detailFromQuota(assist, quota, now)
	}
	if (snapshotNeedsAICodeFallback(full.Snapshot) || !groupsHasWindowedBuckets(full.Groups)) && c.aicodeEndpoint() != "" {
		if aiFull, ok := c.fetchAICodeFull(ctx, accessToken, full.Snapshot.Plan); ok {
			if !snapshotNeedsAICodeFallback(aiFull.Snapshot) || full.Snapshot.Plan == "" {
				full.Snapshot = aiFull.Snapshot
			}
			if groupsHasWindowedBuckets(aiFull.Groups) {
				full.Groups = aiFull.Groups
			}
			if len(aiFull.Detail.Buckets) > 0 && len(full.Detail.Buckets) == 0 {
				full.Detail = aiFull.Detail
			} else if full.Detail.Plan == "" && aiFull.Detail.Plan != "" {
				full.Detail.Plan = aiFull.Detail.Plan
			}
			full.Err = nil
		}
	}
	return full, nil
}

func detailFromQuota(assist codeAssistResponse, quota quotaResponse, now time.Time) Detail {
	detail := Detail{Plan: planLabel(assist), Buckets: []Model{}, UpdatedAt: now}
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
	status, err := c.post(ctx, "loadCodeAssist", codeAssistRequest{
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
	if status < http.StatusOK || status > 299 {
		return project, codeAssistResponse{}, statusError(status)
	}
	if project == FallbackProjectID {
		if resolved := strings.TrimSpace(assist.CloudAICompanionProject); resolved != "" {
			project = resolved
		}
	}
	return project, assist, nil
}

func (c *Client) post(ctx context.Context, method string, body any, accessToken string, out any) (int, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, ErrInvalidResponse
	}
	endpoint := strings.TrimRight(c.Endpoint, "/")
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+":"+method, strings.NewReader(string(raw)))
	if err != nil {
		return 0, ErrNetwork
	}
	request.Header.Set("Authorization", "Bearer "+accessToken)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	if c.UserAgent != "" {
		request.Header.Set("User-Agent", c.UserAgent)
	}

	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, transportError(err)
	}
	defer response.Body.Close()
	bodyBytes, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if err != nil {
		return response.StatusCode, ErrNetwork
	}
	if response.StatusCode < http.StatusOK || response.StatusCode > 299 {
		return response.StatusCode, nil
	}
	if err := json.Unmarshal(bodyBytes, out); err != nil {
		return response.StatusCode, ErrInvalidResponse
	}
	return response.StatusCode, nil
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

func (c *Client) getAICode(ctx context.Context, method, accessToken string, out any) (int, error) {
	endpoint := c.aicodeEndpoint()
	if endpoint == "" {
		return 0, ErrUnavailable
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+":"+method, nil)
	if err != nil {
		return 0, ErrNetwork
	}
	request.Header.Set("Authorization", "Bearer "+accessToken)
	request.Header.Set("Accept", "application/json")
	if c.UserAgent != "" {
		request.Header.Set("User-Agent", c.UserAgent)
	}

	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, transportError(err)
	}
	defer response.Body.Close()
	bodyBytes, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if err != nil {
		return response.StatusCode, ErrNetwork
	}
	if response.StatusCode < http.StatusOK || response.StatusCode > 299 {
		return response.StatusCode, nil
	}
	if err := json.Unmarshal(bodyBytes, out); err != nil {
		return response.StatusCode, ErrInvalidResponse
	}
	return response.StatusCode, nil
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
	QuotaSummary *struct {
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
				Disabled           bool     `json:"disabled"`
			} `json:"buckets"`
		} `json:"groups"`
	} `json:"quotaSummary"`
}

func snapshotNeedsAICodeFallback(s Snapshot) bool {
	return s.FiveHour == nil && s.Weekly == nil && len(s.Groups) == 0
}

func groupsHasWindowedBuckets(g Groups) bool {
	for _, group := range g.Groups {
		for _, bucket := range group.Buckets {
			if bucketWindow(bucket.Window, bucket.ID) != "" {
				return true
			}
		}
	}
	return false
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

func quotaSummaryFromAICode(resp aiCodeQuotaStatusResponse) quotaSummaryResponse {
	if resp.QuotaSummary == nil {
		return quotaSummaryResponse{}
	}
	out := quotaSummaryResponse{
		Description: resp.QuotaSummary.Description,
	}
	for _, g := range resp.QuotaSummary.Groups {
		group := struct {
			DisplayName string `json:"displayName"`
			Description string `json:"description"`
			Buckets     []struct {
				BucketID          string   `json:"bucketId"`
				DisplayName       string   `json:"displayName"`
				Description       string   `json:"description"`
				Window            string   `json:"window"`
				RemainingFraction *float64 `json:"remainingFraction"`
				ResetTime         string   `json:"resetTime"`
			} `json:"buckets"`
		}{
			DisplayName: g.DisplayName,
			Description: g.Description,
		}
		for _, b := range g.Buckets {
			win := strings.TrimSpace(b.Window)
			if win == "" {
				win = strings.TrimSpace(b.RefreshWindowLabel)
			}
			frac := b.RemainingFraction
			// Proto3 JSON omits remainingFraction when its value is 0 (exhausted).
			if frac == nil && bucketWindow(win, b.BucketID) != "" {
				zero := 0.0
				frac = &zero
			}
			group.Buckets = append(group.Buckets, struct {
				BucketID          string   `json:"bucketId"`
				DisplayName       string   `json:"displayName"`
				Description       string   `json:"description"`
				Window            string   `json:"window"`
				RemainingFraction *float64 `json:"remainingFraction"`
				ResetTime         string   `json:"resetTime"`
			}{
				BucketID:          b.BucketID,
				DisplayName:       b.DisplayName,
				Description:       b.Description,
				Window:            win,
				RemainingFraction: frac,
				ResetTime:         b.ResetTime,
			})
		}
		out.Groups = append(out.Groups, group)
	}
	return out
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

func (c *Client) fetchAICodeFull(ctx context.Context, accessToken, fallbackPlan string) (Full, bool) {
	if c.aicodeEndpoint() == "" || strings.TrimSpace(accessToken) == "" {
		return Full{}, false
	}
	var (
		wg          sync.WaitGroup
		licResp     aiCodeLicensesResponse
		licStatus   int
		licErr      error
		quotaResp   aiCodeQuotaStatusResponse
		quotaStatus int
		quotaErr    error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		licStatus, licErr = c.getAICode(ctx, "fetchLicenses", accessToken, &licResp)
	}()
	go func() {
		defer wg.Done()
		quotaStatus, quotaErr = c.getAICode(ctx, "fetchQuotaStatus", accessToken, &quotaResp)
	}()
	wg.Wait()

	plan := fallbackPlan
	if licErr == nil && licStatus >= http.StatusOK && licStatus <= 299 {
		if parsed := planLabelFromLicenses(licResp); parsed != "" {
			plan = parsed
		}
	}
	if quotaErr != nil || quotaStatus < http.StatusOK || quotaStatus > 299 {
		return Full{}, false
	}
	now := c.now().UTC()
	summary := quotaSummaryFromAICode(quotaResp)
	snap := Snapshot{Plan: plan, UpdatedAt: now}
	applySummary(&snap, summary)
	groups := groupsFromSummary(summary, now)
	detail := detailFromAICode(plan, quotaResp, now)
	if snapshotNeedsAICodeFallback(snap) && !groupsHasWindowedBuckets(groups) && plan == "" {
		return Full{}, false
	}
	return Full{
		Snapshot: snap,
		Detail:   detail,
		Groups:   groups,
	}, true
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
	Status int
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

type Cache struct {
	Provider Provider
	TTL      time.Duration
	Now      func() time.Time

	mu      sync.Mutex
	entries map[string]cacheEntry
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
	entry, found := c.entries[key]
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
		c.entries = map[string]cacheEntry{}
	}
	c.entries[key] = cacheEntry{Snapshot: snapshot, Fetched: now}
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
	entries map[string]fullCacheEntry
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
	entry, found := c.entries[key]
	c.mu.Unlock()
	if found && now.Sub(entry.Fetched) < c.ttl() {
		return entry.Full, entry.Err
	}

	full, err := c.Provider.FetchFull(ctx, key, token)
	if err != nil {
		if errors.Is(err, ErrForbidden) {
			c.mu.Lock()
			if c.entries == nil {
				c.entries = map[string]fullCacheEntry{}
			}
			c.entries[key] = fullCacheEntry{Full: full, Err: err, Fetched: now}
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
		c.entries = map[string]fullCacheEntry{}
	}
	c.entries[key] = fullCacheEntry{Full: full, Fetched: now}
	c.mu.Unlock()
	return full, nil
}

func (c *FullCache) SetTTL(ttl time.Duration) {
	c.mu.Lock()
	c.TTL = ttl
	c.mu.Unlock()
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
			BucketID          string   `json:"bucketId"`
			DisplayName       string   `json:"displayName"`
			Description       string   `json:"description"`
			Window            string   `json:"window"`
			RemainingFraction *float64 `json:"remainingFraction"`
			ResetTime         string   `json:"resetTime"`
		} `json:"buckets"`
	} `json:"groups"`
}

func applySummary(snapshot *Snapshot, summary quotaSummaryResponse) {
	for _, group := range summary.Groups {
		var gFive, gWeek *Window
		for _, bucket := range group.Buckets {
			if bucket.RemainingFraction == nil {
				continue
			}
			window := bucketWindow(bucket.Window, bucket.BucketID)
			if window == "" {
				continue
			}
			candidate := Window{RemainingPercent: percent(*bucket.RemainingFraction), Group: group.DisplayName}
			if reset, ok := parseReset(bucket.ResetTime); ok {
				candidate.ResetsAt = &reset
			}
			switch window {
			case "5h":
				snapshot.FiveHour = lowerWindow(snapshot.FiveHour, candidate)
				gFive = lowerWindow(gFive, candidate)
			case "weekly":
				snapshot.Weekly = lowerWindow(snapshot.Weekly, candidate)
				gWeek = lowerWindow(gWeek, candidate)
			}
		}
		if strings.TrimSpace(group.DisplayName) != "" && (gFive != nil || gWeek != nil) {
			snapshot.Groups = append(snapshot.Groups, GroupSummary{
				Name:        group.DisplayName,
				Description: group.Description,
				FiveHour:    gFive,
				Weekly:      gWeek,
			})
		}
	}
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
