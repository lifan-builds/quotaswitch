// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func isOpenAIPlatformRoute(method, path string) bool {
	norm := path
	if !strings.HasPrefix(norm, "/v1/") {
		norm = "/v1" + norm
	}
	if tail, ok := strings.CutPrefix(norm, "/v1/responses/"); ok {
		id, action, nested := strings.Cut(tail, "/")
		return id != "" && ((!nested && (method == http.MethodGet || method == http.MethodDelete)) ||
			(nested && action == "cancel" && method == http.MethodPost))
	}
	for _, prefix := range []string{
		"/v1/images/",
		"/v1/audio/",
		"/v1/embeddings",
		"/v1/files",
		"/v1/batches",
		"/v1/moderations",
		"/v1/videos",
	} {
		if strings.HasPrefix(norm, prefix) {
			return true
		}
	}
	return false
}

func (s *Server) handleOpenAIPlatformPassthrough(w http.ResponseWriter, r *http.Request) {
	const maxPlatformBodyBytes = 128 * 1024 * 1024
	var bodyBytes []byte
	if r.Body != nil {
		var ok bool
		bodyBytes, ok = readRequestBody(w, r, maxPlatformBodyBytes)
		if !ok {
			return
		}
	}

	// Batch files are opaque here. Never enqueue inference whose wire policy cannot be verified.
	if r.Method == http.MethodPost && strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1"), "/") == "/batches" {
		var batch struct {
			Endpoint string `json:"endpoint"`
		}
		if json.Unmarshal(bodyBytes, &batch) != nil || (batch.Endpoint != "/v1/embeddings" && batch.Endpoint != "/v1/moderations" && batch.Endpoint != "/v1/images/generations") {
			writeOpenAIError(w, 400, "unsupported_batch", "GPT batch model and reasoning cannot be verified")
			return
		}
	}
	baseURL := strings.TrimRight(strings.TrimSpace(s.OpenAIBaseURL), "/")
	if baseURL == "" {
		baseURL = "https://api.openai.com"
	}
	upPath := r.URL.Path
	if !strings.HasPrefix(upPath, "/v1/") {
		upPath = "/v1" + upPath
	}
	reserveUSD := platformCreditReserve(r.Method, upPath, r.Header.Get("Content-Type"), bodyBytes)
	acctFilter := r.Header.Get(HeaderAccount)
	candidates, err := s.Pool.OpenAIAPIKeyCandidatesWithReserve(acctFilter, reserveUSD)
	if err != nil || len(candidates) == 0 {
		if errors.Is(err, ErrAPIKeyCreditsExhausted) {
			writeOpenAIError(w, http.StatusTooManyRequests, "credit_balance_exhausted", err.Error())
			return
		}
		writeOpenAIError(w, http.StatusServiceUnavailable, "no_api_key_accounts", fmt.Sprintf("no OpenAI API key accounts available: %v", err))
		return
	}

	collection := strings.TrimSuffix(upPath, "/")
	creatingJob := r.Method == http.MethodPost && (collection == "/v1/batches" || collection == "/v1/videos")
	targetURL := baseURL + upPath
	if r.URL.RawQuery != "" {
		targetURL += "?" + r.URL.RawQuery
	}

	client := s.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}

	var lastStatus int
	var lastErr error
	var lastRetryAfter time.Duration
	var skippedForCredit bool
	for i := range candidates {
		if r.Context().Err() != nil {
			return
		}
		cand := candidates[i]
		if rem := s.Pool.codexRateLimitRemaining(cand.ID, s.Pool.now()); rem > 0 {
			lastStatus = http.StatusTooManyRequests
			lastErr = errors.New("API key account is cooling down after Retry-After rate limit")
			if lastRetryAfter == 0 || rem < lastRetryAfter {
				lastRetryAfter = rem
			}
			continue
		}
		var creditRes *creditReservation
		if r.Method == http.MethodPost {
			var ok bool
			creditRes, ok = s.Pool.reserveAPIKeyCredit(cand.Account, reserveUSD, false)
			if !ok {
				skippedForCredit = true
				continue
			}
		} else if s.Pool.codexCreditBlocked(cand.Account, false, 0) {
			skippedForCredit = true
			continue
		}

		handled := func() bool {
			defer creditRes.Release()
			var reqReader io.Reader
			if len(bodyBytes) > 0 {
				reqReader = bytes.NewReader(bodyBytes)
			}
			candTargetURL := targetURL
			if cand.Account.IsRelay() {
				candTargetURL = cand.Account.RelayEndpoint(strings.TrimPrefix(upPath, "/v1"))
				if r.URL.RawQuery != "" {
					candTargetURL += "?" + r.URL.RawQuery
				}
			}
			upReq, reqErr := http.NewRequestWithContext(r.Context(), r.Method, candTargetURL, reqReader)
			if reqErr != nil {
				writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", reqErr.Error())
				return true
			}
			for k, vals := range r.Header {
				lk := strings.ToLower(k)
				if lk == "authorization" || lk == "x-api-key" || lk == "host" || lk == "content-length" ||
					lk == "openai-organization" || lk == "openai-project" ||
					strings.HasPrefix(lk, "x-quotaswitch-") {
					continue
				}
				for _, v := range vals {
					upReq.Header.Add(k, v)
				}
			}
			upReq.Header.Set("Authorization", "Bearer "+cand.APIKey)
			if cand.Account.IsRelay() {
				for k, v := range cand.Account.AuthData.ExtraHeaders {
					upReq.Header.Set(k, v)
				}
			}

			resp, doErr := client.Do(upReq)
			if doErr != nil {
				if requestCanceled(r.Context(), doErr) {
					return true
				}
				redactedErr := codex.RedactError(doErr, cand.APIKey)
				if r.Method == http.MethodPost || creatingJob || acctFilter != "" {
					setQuotaswitchHeaders(w, "openai-api-key", cand.DisplayName, cand.Account.Name)
					writeOpenAIError(w, http.StatusBadGateway, "upstream_error", redactedErr.Error())
					return true
				}
				lastErr = redactedErr
				s.Pool.MarkCooldown(BackendCodex, cand.ID, defaultCooldown)
				return false
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				errBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
				_ = resp.Body.Close()
				if requestCanceled(r.Context(), readErr) {
					return true
				}
				errMsg := strings.TrimSpace(string(errBytes))
				if errMsg == "" {
					errMsg = fmt.Sprintf("HTTP %d", resp.StatusCode)
				}
				errMsg = codex.RedactSecret(errMsg, cand.APIKey)
				lastStatus = resp.StatusCode
				failure := &codexFailure{
					status:     resp.StatusCode,
					message:    fmt.Sprintf("OpenAI Platform HTTP %d: %s", resp.StatusCode, errMsg),
					retryAfter: resp.Header.Get("Retry-After"),
					exhausted:  isQuotaHardExhausted(errMsg),
				}
				lastErr = failure
				s.Pool.alertCodex(cand, lastStatus, lastErr)
				s.logf("platform method=%s path=%q candidate=%d status=%d", r.Method, upPath, i+1, resp.StatusCode)
				if isCodexTrueExhaustion(failure) {
					s.Pool.MarkAPIKeyExhausted(cand.Account)
				}
				retry := shouldFailoverStatus(resp.StatusCode, errMsg)
				if creatingJob {
					retry = resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
						resp.StatusCode == http.StatusTooManyRequests ||
						(resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout && isCodexTrueExhaustion(failure))
				}
				if isCodexTransientThrottle(resp.StatusCode, failure) {
					s.Pool.recordCodexShortCooldown(cand.ID, s.Pool.now(), failure)
					if acctFilter == "" && retry {
						return false
					}
				} else if acctFilter == "" && retry {
					s.Pool.MarkCooldown(BackendCodex, cand.ID, cooldownForError(resp.StatusCode, errMsg))
					return false
				}
				w.Header().Set("Content-Type", "application/json")
				if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
					w.Header().Set("Retry-After", ra)
				}
				setQuotaswitchRouteHeaders(w, "openai-api-key", cand.DisplayName, cand.Account.Name, authHeaderValueForAccount(cand.Account), "", "")
				w.WriteHeader(resp.StatusCode)
				_, _ = w.Write([]byte(codex.RedactSecret(string(errBytes), cand.APIKey)))
				return true
			}

			s.Pool.markHealthy(BackendCodex, cand.ID, false)
			platTier := TierBackground
			if d, dErr := ClassifyRequest("", r.Header.Get(HeaderTier), r.Header.Get(HeaderTask)); dErr == nil && d.Explicit {
				platTier = d.Tier
			}
			s.Stats.Record(platTier, authHeaderValueForAccount(cand.Account), false)
			defer resp.Body.Close()
			for k, vals := range resp.Header {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			setQuotaswitchRouteHeaders(w, "openai-api-key", cand.DisplayName, cand.Account.Name, authHeaderValueForAccount(cand.Account), platTier, "")
			w.WriteHeader(resp.StatusCode)

			if r.Method == http.MethodGet && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
				copyPlatformEventStream(w, resp.Body)
				return true
			}
			var embedBuf bytes.Buffer
			var bodyReader io.Reader = resp.Body
			if r.Method == http.MethodPost && strings.HasPrefix(upPath, "/v1/embeddings") {
				bodyReader = io.TeeReader(resp.Body, &embedBuf)
			}
			_, _ = io.Copy(w, bodyReader)
			if r.Method == http.MethodPost {
				if delta, ok := buildPlatformCreditDelta(upPath, r.Header.Get("Content-Type"), bodyBytes, embedBuf.Bytes()); ok {
					if creditRes != nil {
						creditRes.Complete(delta)
					} else {
						s.Pool.RecordAPIKeyUsage(cand.Account, delta)
					}
				}
			}
			return true
		}()
		if handled {
			return
		}
	}

	if lastErr == nil && skippedForCredit {
		writeOpenAIError(w, http.StatusTooManyRequests, "credit_balance_exhausted", ErrAPIKeyCreditsExhausted.Error())
		return
	}
	if lastStatus == http.StatusTooManyRequests && lastRetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(lastRetryAfter.Seconds()))))
		writeOpenAIError(w, http.StatusTooManyRequests, "rate_limit_exceeded", lastErr.Error())
		return
	}
	writeOpenAIError(w, nonZeroStatus(lastStatus, http.StatusTooManyRequests), "quota_exhausted", fmt.Sprintf("OpenAI API key pool exhausted: %v", lastErr))
}

func platformCreditReserve(method, upPath, contentType string, reqBody []byte) float64 {
	if method != http.MethodPost {
		return 0
	}
	switch {
	case strings.HasPrefix(upPath, "/v1/images/generations"), strings.HasPrefix(upPath, "/v1/images/edits"):
		reserve := creditReserveImageUSD
		if delta, ok := buildPlatformCreditDelta(upPath, contentType, reqBody, nil); ok && delta.CostUSD > reserve {
			reserve = delta.CostUSD
		}
		return reserve
	case strings.HasPrefix(upPath, "/v1/audio/speech"):
		reserve := creditReservePlatformUSD
		if delta, ok := buildPlatformCreditDelta(upPath, contentType, reqBody, nil); ok {
			if delta.CostUSD > reserve {
				reserve = delta.CostUSD
			}
		} else if len(reqBody) > 0 {
			if est := codex.EstimateAudioSpeechCostUSD("tts-1-hd", len(reqBody)); est > reserve {
				reserve = est
			}
		}
		return reserve
	case strings.HasPrefix(upPath, "/v1/embeddings"):
		reserve := creditReservePlatformUSD
		var reqObj struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(reqBody, &reqObj)
		model := strings.TrimSpace(reqObj.Model)
		if model == "" {
			model = "text-embedding-3-large"
		}
		estTokens := (len(reqBody) + 2) / 3
		if est := codex.EstimateEmbeddingCostUSD(model, estTokens); est > reserve {
			reserve = est
		}
		return reserve
	case strings.HasPrefix(upPath, "/v1/audio/transcriptions"), strings.HasPrefix(upPath, "/v1/audio/translations"):
		reserve := creditReservePlatformUSD
		if est := (float64(len(reqBody)) / float64(1024*1024)) * 0.06; est > reserve {
			reserve = est
		}
		return reserve
	case strings.HasPrefix(upPath, "/v1/batches"), strings.HasPrefix(upPath, "/v1/videos"):
		return creditReserveJobUSD
	default:
		return creditReservePlatformUSD
	}
}

func copyPlatformEventStream(w http.ResponseWriter, body io.Reader) {
	buf := make([]byte, 32*1024)
	for {
		n, readErr := body.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return
			}
			if err := flushResponse(w); err != nil {
				return
			}
		}
		if readErr != nil {
			return
		}
	}
}

func buildPlatformCreditDelta(upPath, contentType string, reqBody, respBody []byte) (codex.CreditCallDelta, bool) {
	switch {
	case strings.HasPrefix(upPath, "/v1/embeddings"):
		var reqObj struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(reqBody, &reqObj)
		var respObj struct {
			Model string `json:"model"`
			Usage struct {
				PromptTokens int `json:"prompt_tokens"`
				TotalTokens  int `json:"total_tokens"`
			} `json:"usage"`
		}
		_ = json.Unmarshal(respBody, &respObj)
		toks := respObj.Usage.TotalTokens
		if toks == 0 {
			toks = respObj.Usage.PromptTokens
		}
		m := reqObj.Model
		if m == "" {
			m = respObj.Model
		}
		return codex.CreditCallDelta{
			Model:           m,
			CostUSD:         codex.EstimateEmbeddingCostUSD(m, toks),
			Requests:        1,
			EmbeddingTokens: int64(toks),
		}, true
	case strings.HasPrefix(upPath, "/v1/images/generations"), strings.HasPrefix(upPath, "/v1/images/edits"):
		var reqObj struct {
			Model   string `json:"model"`
			Quality string `json:"quality"`
			Size    string `json:"size"`
			N       int    `json:"n"`
		}
		mediaType, params, _ := mime.ParseMediaType(contentType)
		if mediaType == "multipart/form-data" {
			fields, err := multipartImageFields(reqBody, params["boundary"])
			if err != nil {
				return codex.CreditCallDelta{}, false
			}
			reqObj.Model, reqObj.Quality, reqObj.Size = fields["model"], fields["quality"], fields["size"]
			if count, ok := fields["n"]; ok {
				reqObj.N, err = strconv.Atoi(count)
				if err != nil {
					return codex.CreditCallDelta{}, false
				}
			}
		} else if err := json.Unmarshal(reqBody, &reqObj); err != nil {
			return codex.CreditCallDelta{}, false
		}
		n := reqObj.N
		if n <= 0 {
			n = 1
		}
		return codex.CreditCallDelta{
			Model:    reqObj.Model,
			CostUSD:  codex.EstimateImageCostUSD(reqObj.Model, reqObj.Quality, reqObj.Size, n),
			Requests: 1,
			Images:   int64(n),
		}, true
	case strings.HasPrefix(upPath, "/v1/audio/speech"):
		var reqObj struct {
			Model string `json:"model"`
			Input string `json:"input"`
		}
		_ = json.Unmarshal(reqBody, &reqObj)
		chars := utf8.RuneCountInString(reqObj.Input)
		return codex.CreditCallDelta{
			Model:      reqObj.Model,
			CostUSD:    codex.EstimateAudioSpeechCostUSD(reqObj.Model, chars),
			Requests:   1,
			AudioChars: int64(chars),
		}, true
	default:
		return codex.CreditCallDelta{}, false
	}
}

func multipartImageFields(body []byte, boundary string) (map[string]string, error) {
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	fields := make(map[string]string)
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			return fields, nil
		}
		if err != nil {
			return nil, err
		}
		name := part.FormName()
		switch name {
		case "model", "quality", "size", "n":
			value, err := io.ReadAll(part)
			if err != nil {
				return nil, err
			}
			fields[name] = string(value)
		}
	}
}
