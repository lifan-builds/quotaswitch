// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
)

var errCodexPreludeEOF = errors.New("Codex stream ended before response.completed")

type codexResponseOutcome struct {
	committed   bool
	complete    bool
	cancelled   bool
	sawOutput   bool
	outputBytes int
	usage       *ChatCompletionUsage
	err         error
}

type codexBodies struct {
	oauth, platform, relay []byte
}

type codexCandidateLoopConfig struct {
	candidates              []CodexCandidate
	decision                RouteDecision
	requestedModel          string
	bodies                  codexBodies
	oauthModel              string
	apiModel                string
	meterAPIModel           bool
	native                  bool
	promoFallback           bool
	hadAPIKeyConfigured     bool
	logAttempt              bool
	handleResponse          func(resp *http.Response, cand CodexCandidate, candModel string, hasNext bool) codexResponseOutcome
	relayChatRequest        func(r *http.Request, cand CodexCandidate, candModel string, sessionOv codexSessionOverrides) (*http.Response, int, error)
	handleRelayChatResponse func(resp *http.Response, cand CodexCandidate, candModel string) codexResponseOutcome
}

func candidateModes(candidates []CodexCandidate) (oauth, platform, relay bool) {
	for i := range candidates {
		switch {
		case candidates[i].AuthMode != codex.AuthModeAPIKey:
			oauth = true
		case candidates[i].Account.IsRelay():
			relay = true
		default:
			platform = true
		}
	}
	return oauth, platform, relay
}

func (s *Server) runCodexCandidateLoop(w http.ResponseWriter, r *http.Request, cfg codexCandidateLoopConfig) (bool, int, error) {
	ctx := r.Context()
	var lastStatus int
	var lastErr error
	var lastRetryAfter time.Duration
	var oauthOnlyAfterEOF bool
	var skippedAPIForCredit bool
	var skippedRelayForModel bool
	capture, _ := w.(*statusCaptureWriter)
	infoBody := cfg.bodies.oauth
	infoEnc := ""
	if len(infoBody) > 0 && cfg.native {
		infoEnc = r.Header.Get("Content-Encoding")
	} else if len(infoBody) == 0 {
		infoBody = cfg.bodies.platform
		if len(infoBody) == 0 {
			infoBody = cfg.bodies.relay
		}
	}
	sessionInfo := extractRequestSessionInfo(r, infoBody, infoEnc)
	var boundSession sessionAffinityBinding
	cfg.candidates, boundSession = s.Pool.applyCodexSessionAffinity(cfg.candidates, sessionInfo)
	cfg.candidates = s.Pool.reorderCodexCandidatesForAvailability(cfg.candidates, boundSession)
	attemptedSeats := make(map[string]bool, len(cfg.candidates))
	deferredBusySeats := make(map[string]bool, len(cfg.candidates))
	retriedQuotaCheck := false
	hasOtherReadyOAuth := func(cur int) bool {
		now := s.Pool.now()
		for j := cur + 1; j < len(cfg.candidates); j++ {
			other := cfg.candidates[j]
			if other.AuthMode != codex.AuthModeChatGPT {
				continue
			}
			if s.Pool.codexQuotaBlocked(other.Account, cfg.native) || s.Pool.isCoolingDown(BackendCodex, other.ID, now) {
				continue
			}
			return true
		}
		return false
	}
	for i := 0; i < len(cfg.candidates); i++ {
		if ctx.Err() != nil {
			return true, 0, ctx.Err()
		}
		cand := cfg.candidates[i]
		// Selection is a snapshot. Another request can exhaust or bench a seat,
		// or trip the OAuth circuit breaker, while this request is trying an earlier candidate.
		if rem := s.Pool.codexRateLimitRemaining(cand.ID, s.Pool.now()); rem > 0 {
			if lastRetryAfter == 0 || rem < lastRetryAfter {
				lastRetryAfter = rem
			}
			if lastErr == nil {
				lastStatus = http.StatusTooManyRequests
				lastErr = fmt.Errorf("Codex account %s is rate-limited for %s", cand.DisplayName, rem.Round(time.Second))
			}
			continue
		}
		if cand.AuthMode == codex.AuthModeChatGPT {
			if s.Pool.CodexOAuthDisabled() {
				lastErr = codex.ErrCodexOAuthDisabled
				continue
			}
			if s.Pool.isCodexBenched(cand.ID, s.Pool.now()) || s.Pool.codexQuotaBlocked(cand.Account, cfg.native) {
				continue
			}
		}
		rawBody := cfg.bodies.oauth
		candModel := cfg.oauthModel
		useRelayChat := false
		var creditRes *creditReservation
		if cand.AuthMode == codex.AuthModeAPIKey {
			if oauthOnlyAfterEOF {
				continue
			}
			rawBody = cfg.bodies.platform
			candModel = cfg.apiModel
			if cand.Account.IsRelay() {
				rawBody = cfg.bodies.relay
				relayModel, allowed := relayModelFor(cfg.decision, cfg.requestedModel, cand.Account)
				if !allowed {
					skippedRelayForModel = true
					continue
				}
				candModel = relayModel
				if cfg.relayChatRequest != nil && cand.Account.RelayWireAPI() == codex.WireAPIChatCompletions {
					useRelayChat = true
				}
			}
			var ok bool
			creditRes, ok = s.Pool.reserveAPIKeyCredit(cand.Account, creditReserveForRequest(candModel, cfg.decision.Tier, rawBody), cfg.native)
			if !ok {
				skippedAPIForCredit = true
				continue
			}
			if !cand.Account.IsRelay() && creditRes != nil && creditRes.reservedUSD > 0 {
				bounded, fits := boundAPIKeyOutputTokens(rawBody, candModel, creditRes.reservedUSD)
				if !fits {
					creditRes.Release()
					skippedAPIForCredit = true
					continue
				}
				rawBody = bounded
			}
		}

		done, handled, retStatus, retErr := func() (bool, bool, int, error) {
			defer creditRes.Release()
			if err := s.Pool.EnsureCodexToken(ctx, &cand, false); err != nil {
				if requestCanceled(ctx, err) {
					return true, true, 0, ctx.Err()
				}
				if writeCodexEvidenceError(w, err) {
					return true, true, http.StatusInternalServerError, codex.ErrAuthEvidence
				}
				if cfg.logAttempt {
					s.logf("attempt model=%q candidate=%d status=token_unavailable", cfg.oauthModel, i+1)
				}
				lastErr = err
				s.Pool.MarkCooldown(BackendCodex, cand.ID, defaultCooldown)
				return false, false, 0, nil
			}
			if cfg.native && cand.AuthMode == codex.AuthModeChatGPT {
				if status, err := s.verifyNativeCodexQuota(ctx, cand, len(cfg.bodies.platform) > 0 || len(cfg.bodies.relay) > 0); err != nil {
					if requestCanceled(ctx, err) {
						return true, true, 0, ctx.Err()
					}
					if writeCodexEvidenceError(w, err) {
						return true, true, http.StatusInternalServerError, codex.ErrAuthEvidence
					}
					if capture != nil {
						capture.quotaSkips++
					}
					// Retry one failed metadata read after trying the other seats.
					// No inference request has been sent on this candidate.
					if !retriedQuotaCheck && transientQuotaCheck(err) {
						retriedQuotaCheck = true
						cfg.candidates = append(cfg.candidates, cand)
						return false, false, 0, nil
					}
					if lastErr == nil || status != http.StatusTooManyRequests {
						lastStatus, lastErr = status, err
					}
					return false, false, 0, nil
				}
			}

			resetAttempted := false
			transientRetries := 0
			var transientWait time.Duration
			for {
				if cand.AuthMode == codex.AuthModeChatGPT && (s.Pool.isCodexBenched(cand.ID, s.Pool.now()) || s.Pool.codexQuotaBlocked(cand.Account, cfg.native) || (hasOtherReadyOAuth(i) && s.Pool.isCoolingDown(BackendCodex, cand.ID, s.Pool.now()))) {
					return false, false, 0, nil
				}
				scarceOAuth := cand.AuthMode == codex.AuthModeChatGPT && !hasOtherReadyOAuth(i)
				releaseSlot := func() {}
				if cand.AuthMode == codex.AuthModeChatGPT {
					if !attemptedSeats[cand.ID] && !deferredBusySeats[cand.ID] && boundSession.seatID != cand.ID && s.Pool.shouldDeferBusyCodexSeat(cand.ID, cfg.candidates[i+1:], deferredBusySeats) {
						deferredBusySeats[cand.ID] = true
						cfg.candidates = append(cfg.candidates, cand)
						return false, false, 0, nil
					}
					var slotErr error
					releaseSlot, slotErr = s.Pool.acquireCodexSeatSlot(ctx, cand.ID, scarceOAuth, s.sleep)
					if slotErr != nil {
						return true, true, 0, slotErr
					}
					if s.Pool.isCodexBenched(cand.ID, s.Pool.now()) || s.Pool.codexQuotaBlocked(cand.Account, cfg.native) || (hasOtherReadyOAuth(i) && s.Pool.isCoolingDown(BackendCodex, cand.ID, s.Pool.now())) {
						releaseSlot()
						return false, false, 0, nil
					}
				}
				attemptStart := s.Pool.now()
				if cfg.native && capture != nil {
					capture.seat = registry.SafeAlias(cand.Account.Name, cand.ID)
				}
				bodyEncoding := ""
				if cfg.native && cand.AuthMode == codex.AuthModeChatGPT {
					bodyEncoding = r.Header.Get("Content-Encoding")
				}
				sessionOv, seatBody := s.Pool.prepareCodexSeatSession(cand, sessionInfo, boundSession, attemptedSeats, rawBody, bodyEncoding)
				attemptedSeats[cand.ID] = true
				var resp *http.Response
				var status int
				var doErr error
				if useRelayChat {
					resp, status, doErr = cfg.relayChatRequest(r, cand, candModel, sessionOv)
				} else {
					resp, status, doErr = s.doCodexResponsesRequestWithSession(r, cand, seatBody, sessionOv)
				}
				if cfg.logAttempt {
					s.logf("attempt model=%q effort=%s tier=%s candidate=%d status=%d payload_bytes=%d", candModel, codex.GPTEffort, cfg.decision.Tier, i+1, status, len(seatBody))
				}
				if cand.AuthMode == codex.AuthModeChatGPT && healthClass(doErr) == "refresh_failed" {
					releaseSlot()
					s.Pool.observeCodexSeat(cand.Account, doErr, false, "gateway_responses")
					lastStatus, lastErr = status, errors.New("OAuth seat refresh failed")
					return false, false, 0, nil
				}
				recordAuthCircuit := true
				failure, _ := doErr.(*codexFailure)
				if status == http.StatusUnauthorized && (failure == nil || !failure.deactivated) && cand.AuthMode != codex.AuthModeAPIKey && !requestCanceled(ctx, doErr) {
					refreshErr := s.Pool.EnsureCodexToken(ctx, &cand, true)
					if requestCanceled(ctx, refreshErr) {
						releaseSlot()
						return true, true, 0, ctx.Err()
					}
					if writeCodexEvidenceError(w, refreshErr) {
						releaseSlot()
						return true, true, http.StatusInternalServerError, codex.ErrAuthEvidence
					}
					recordAuthCircuit = !refreshRecordedAuthFailure(refreshErr)
					if refreshErr == nil && !s.Pool.codexQuotaBlocked(cand.Account, cfg.native) {
						attemptStart = s.Pool.now()
						resp, status, doErr = s.doCodexResponsesRequestWithSession(r, cand, seatBody, sessionOv)
					}
				}
				if doErr != nil {
					releaseSlot()
					if requestCanceled(ctx, doErr) {
						return true, true, 0, ctx.Err()
					}
					if writeCodexEvidenceError(w, doErr) {
						return true, true, http.StatusInternalServerError, doErr
					}
					if status == 0 {
						// No upstream status: never bill another seat for local I/O.
						writeOpenAIError(w, http.StatusBadGateway, "upstream_error", "Codex request failed")
						return true, true, http.StatusBadGateway, doErr
					}
					if capture != nil && status == http.StatusTooManyRequests {
						capture.upstream429++
					}
					if !cfg.native && !resetAttempted && cand.AuthMode != codex.AuthModeAPIKey && isCodexHardQuotaError(doErr) {
						resetAttempted = true
						redeemed, err := s.tryRedeemCodexReset(ctx, &cand)
						if writeCodexEvidenceError(w, err) {
							return true, true, http.StatusInternalServerError, codex.ErrAuthEvidence
						}
						if redeemed {
							continue
						}
					}
					lastStatus, lastErr = status, doErr
					if isUnsupportedModelError(status, doErr.Error()) {
						return false, false, 0, nil
					}
					if shouldFailoverStatus(status, doErr.Error()) {
						retryWait, transient := s.coolCodexCandidateWithAuth(cand, status, doErr, attemptStart, recordAuthCircuit)
						if transient && !hasOtherReadyOAuth(i) && s.canRetryTransientCodexSeat(cand, transientRetries, transientWait, retryWait) {
							transientRetries++
							transientWait += retryWait
							if err := s.sleep(ctx, retryWait); err != nil {
								return true, true, 0, err
							}
							continue
						}
						return false, false, 0, nil
					}
					writeOpenAIError(w, nonZeroStatus(status, http.StatusBadGateway), "upstream_error", codex.RedactSecret(doErr.Error(), cand.APIKey))
					return true, true, status, doErr
				}
				if ctx.Err() != nil {
					_ = resp.Body.Close()
					releaseSlot()
					return true, true, 0, ctx.Err()
				}

				canRetryStream := i+1 < len(cfg.candidates) || (cand.AuthMode == codex.AuthModeChatGPT && !hasOtherReadyOAuth(i) && s.canRetryTransientCodexSeat(cand, transientRetries, transientWait, time.Millisecond))
				var outcome codexResponseOutcome
				if useRelayChat {
					outcome = cfg.handleRelayChatResponse(resp, cand, candModel)
				} else {
					outcome = cfg.handleResponse(resp, cand, candModel, canRetryStream)
				}
				_ = resp.Body.Close()
				releaseSlot()
				if outcome.err != nil {
					if cand.AuthMode == codex.AuthModeAPIKey {
						meterModel := ""
						if cfg.meterAPIModel {
							meterModel = candModel
						}
						s.settleAPIKeyTurn(creditRes, cand.Account, meterModel, outcome.usage, outcome.sawOutput, len(seatBody), outcome.outputBytes, false)
					}
					if requestCanceled(ctx, outcome.err) || errors.Is(outcome.err, errDownstreamWrite) {
						return true, true, 0, outcome.err
					}
					// A local decoder or transport error is not a provider denial.
					// Preserve the existing OAuth prelude EOF handoff only.
					var failure *codexFailure
					if !errors.As(outcome.err, &failure) {
						if !outcome.committed {
							clearQuotaswitchRouteHeaders(w)
							if errors.Is(outcome.err, errCodexPreludeEOF) && cand.AuthMode == codex.AuthModeChatGPT && hasOtherReadyOAuth(i) {
								// Never let a skipped or newly benched peer turn this EOF into a paid retry.
								oauthOnlyAfterEOF = true
								lastStatus, lastErr = http.StatusBadGateway, outcome.err
								return false, false, 0, nil
							}
							writeOpenAIError(w, http.StatusBadGateway, "upstream_error", "Could not read Codex response")
						}
						return true, true, http.StatusBadGateway, outcome.err
					}
					lastStatus = failure.status
					retryable := failure.retryable
					if capture != nil && lastStatus == http.StatusTooManyRequests {
						capture.upstream429++
					}
					if cfg.logAttempt {
						s.logf("stream model=%q candidate=%d status=%d committed=%t error_type=%s", candModel, i+1, lastStatus, outcome.committed, fmt.Sprintf("%T", outcome.err))
					}
					lastErr = outcome.err
					s.Pool.alertCodex(cand, lastStatus, outcome.err)
					streamRecordedAuthFailure := false
					if cand.AuthMode == codex.AuthModeChatGPT && healthClass(outcome.err) == "refresh_failed" {
						s.Pool.observeCodexSeat(cand.Account, outcome.err, false, "gateway_responses")
						streamRecordedAuthFailure = true
					}
					if !cfg.native && !outcome.committed && !resetAttempted && cand.AuthMode != codex.AuthModeAPIKey && isCodexHardQuotaError(outcome.err) {
						resetAttempted = true
						redeemed, err := s.tryRedeemCodexReset(ctx, &cand)
						if writeCodexEvidenceError(w, err) {
							return true, true, http.StatusInternalServerError, codex.ErrAuthEvidence
						}
						if redeemed {
							continue
						}
					}
					var retryWait time.Duration
					var transient bool
					if (retryable && !isUnsupportedModelError(lastStatus, outcome.err.Error())) || lastStatus == http.StatusTooManyRequests {
						retryWait, transient = s.coolCodexCandidateWithAuth(cand, lastStatus, outcome.err, attemptStart, !streamRecordedAuthFailure)
					}
					if outcome.committed {
						return true, true, lastStatus, outcome.err
					}
					clearQuotaswitchRouteHeaders(w)
					if transient && !hasOtherReadyOAuth(i) && s.canRetryTransientCodexSeat(cand, transientRetries, transientWait, retryWait) {
						transientRetries++
						transientWait += retryWait
						if err := s.sleep(ctx, retryWait); err != nil {
							return true, true, 0, err
						}
						continue
					}
					if retryable {
						return false, false, 0, nil
					}
					writeOpenAIError(w, lastStatus, "upstream_error", codex.RedactSecret(outcome.err.Error(), cand.APIKey))
					return true, true, lastStatus, outcome.err
				}

				if outcome.complete {
					if capture != nil {
						capture.complete = true
						capture.usage = outcome.usage
						if !cand.Account.IsRelay() {
							capture.codexModel = candModel
							capture.subscription = cand.AuthMode != codex.AuthModeAPIKey
						}
					}
					if cand.AuthMode == codex.AuthModeChatGPT {
						s.Pool.recordCodexSeatSuccess(cand.ID, attemptStart)
						s.Pool.recordCodexCanarySuccess(cand.ID)
					}
					s.Pool.markHealthy(BackendCodex, cand.ID, cfg.decision.Tier != TierBackground && cand.AuthMode != codex.AuthModeAPIKey)
				}
				creditFirst := cfg.candidates[0].AuthMode == codex.AuthModeAPIKey
				if !cfg.native || cand.AuthMode == codex.AuthModeAPIKey || creditFirst {
					usedFallback := cfg.promoFallback || (cand.AuthMode != codex.AuthModeAPIKey && (creditFirst || cfg.hadAPIKeyConfigured))
					s.Stats.Record(cfg.decision.Tier, authHeaderValueForAccount(cand.Account), usedFallback)
				}
				if cand.AuthMode == codex.AuthModeAPIKey {
					meterModel := ""
					if cfg.meterAPIModel {
						meterModel = candModel
					}
					s.settleAPIKeyTurn(creditRes, cand.Account, meterModel, outcome.usage, outcome.sawOutput, len(seatBody), outcome.outputBytes, !outcome.cancelled)
				}
				return true, true, http.StatusOK, nil
			}
		}()
		if done {
			return handled, retStatus, retErr
		}
	}

	if lastRetryAfter > 0 && lastStatus == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(lastRetryAfter.Seconds())))))
	}
	if lastErr == nil {
		if skippedRelayForModel {
			lastStatus, lastErr = http.StatusBadRequest, fmt.Errorf("%w: %s", ErrModelNotAllowed, strings.TrimSpace(cfg.requestedModel))
		} else if skippedAPIForCredit {
			lastStatus, lastErr = http.StatusTooManyRequests, ErrAPIKeyCreditsExhausted
		} else {
			lastErr = errors.New("all Codex accounts exhausted or unavailable")
		}
	}
	return false, lastStatus, lastErr
}

func (s *Server) coolCodexCandidate(cand CodexCandidate, status int, err error) (time.Duration, bool) {
	return s.coolCodexCandidateAt(cand, status, err, s.Pool.now())
}

func (s *Server) coolCodexCandidateAt(cand CodexCandidate, status int, err error, attemptStartedAt time.Time) (time.Duration, bool) {
	return s.coolCodexCandidateWithAuth(cand, status, err, attemptStartedAt, true)
}

// EnsureCodexToken observes a forced refresh rejection before it returns.
func refreshRecordedAuthFailure(err error) bool {
	return err != nil && (codex.IsPermanentAuthError(err) || healthClass(err) == "refresh_failed")
}

func (s *Server) coolCodexCandidateWithAuth(cand CodexCandidate, status int, err error, attemptStartedAt time.Time, recordAuthCircuit bool) (time.Duration, bool) {
	if err != nil && isCodexBenignError(err) {
		return 0, false
	}
	now := s.Pool.now()
	if cand.AuthMode == codex.AuthModeAPIKey {
		if status == http.StatusForbidden && cand.Account.IsRelay() {
			// Relay permission failures are account-level and remain forbidden
			// across retries. Quarantine the relay for one sampler window so
			// fallback requests do not create a 403 retry storm.
			s.Pool.MarkCooldown(BackendCodex, cand.ID, 24*time.Hour)
			return 0, false
		}
		if isCodexTrueExhaustion(err) {
			s.Pool.MarkAPIKeyExhausted(cand.Account)
			s.Pool.MarkCooldown(BackendCodex, cand.ID, 6*time.Hour)
			return 0, false
		}
		if isCodexTransientThrottle(status, err) {
			s.Pool.recordCodexShortCooldown(cand.ID, now, err)
			return 0, false
		}
		errMsg := ""
		if err != nil {
			errMsg = err.Error()
		}
		s.Pool.MarkCooldown(BackendCodex, cand.ID, cooldownForError(status, errMsg))
		return 0, false
	}
	if isCodexTrueExhaustion(err) {
		explicitWait, hasExplicit := codexExplicitRetryWait(now, err)
		benchDur := unknownResetBenchDuration
		var expectedReset time.Time
		if hasExplicit && explicitWait > 0 {
			benchDur = explicitWait
			expectedReset = now.Add(explicitWait)
		}
		s.Pool.markCodexBenchedWithReset(cand.ID, benchDur, benchOwner(cand.Account), hasExplicit && explicitWait > 0, expectedReset)
		entry := seatHeadroomEntry{retryAt: now.Add(benchDur)}
		if cand.Account.ID != "" {
			entry.owner = cand.Account.SeatDigest()
		}
		s.Pool.updateSeatHeadroom(BackendCodex, cand.ID, entry)
		errMsg := ""
		if err != nil {
			errMsg = err.Error()
		}
		if tripped, reason := s.Pool.recordCodexOAuthCircuitEventWithReset(codex.OAuthCircuitEvent429, cand.ID, status, errMsg, expectedReset); tripped {
			s.logf("codex_oauth_circuit_breaker tripped=true reason=%q", reason)
		}
		return 0, false
	}
	if isCodexTransientThrottle(status, err) {
		s.Pool.recordCodexShortCooldown(cand.ID, now, err)
		return 0, false
	}
	if recordAuthCircuit && status == http.StatusUnauthorized {
		errMsg := ""
		if err != nil {
			errMsg = err.Error()
		}
		if tripped, reason := s.Pool.recordCodexOAuthCircuitEvent(codex.OAuthCircuitEvent401, cand.ID, status, errMsg); tripped {
			s.logf("codex_oauth_circuit_breaker tripped=true reason=%q", reason)
		}
	}
	errMsg := ""
	if err != nil {
		errMsg = err.Error()
	}
	s.Pool.MarkCooldown(BackendCodex, cand.ID, cooldownForError(status, errMsg))
	return 0, false
}

func (s *Server) canRetryTransientCodexSeat(cand CodexCandidate, retries int, totalWait, nextWait time.Duration) bool {
	// Item 633 anti-clustering: never run a retry loop on a rate-limited/capacity-errored seat.
	return false
}

type resolvedAPIKeyUsage struct {
	inputTokens  int
	cachedTokens int
	outputTokens int
	reconciled   bool
	hasActivity  bool
}

// resolveAPIKeyUsage resolves reported upstream usage with field presence so
// explicit zeros are preserved, missing components are derived only from
// consistent trustworthy totals (and priced with the full token tier), and any
// unpriced remainder retains a hold without double counting.
func resolveAPIKeyUsage(usage *ChatCompletionUsage, sawOutput bool, inputBytes, outputBytes int) resolvedAPIKeyUsage {
	estIn := 0
	if inputBytes > 0 {
		estIn = max(1, (inputBytes+3)/4)
	}
	estOut := 0
	if sawOutput {
		estOut = max(1, (outputBytes+3)/4)
	}
	if usage == nil {
		if sawOutput {
			return resolvedAPIKeyUsage{
				inputTokens:  estIn,
				outputTokens: estOut,
				reconciled:   false,
				hasActivity:  true,
			}
		}
		return resolvedAPIKeyUsage{}
	}

	hasIn := usage.HasPromptTokens
	hasOut := usage.HasCompletionTokens
	hasTot := usage.HasTotalTokens
	if !hasIn && !hasOut && !hasTot {
		// Support direct Go struct literals constructed without parser flags.
		hasIn = usage.PromptTokens > 0
		hasOut = usage.CompletionTokens > 0
		hasTot = usage.TotalTokens > 0
	}
	if !hasIn && !hasOut && !hasTot {
		if sawOutput {
			return resolvedAPIKeyUsage{
				inputTokens:  estIn,
				outputTokens: estOut,
				reconciled:   false,
				hasActivity:  true,
			}
		}
		return resolvedAPIKeyUsage{}
	}

	inTok := max(0, usage.PromptTokens)
	outTok := max(0, usage.CompletionTokens)
	totTok := max(0, usage.TotalTokens)
	cachedTok := max(0, usage.CachedTokens)

	switch {
	case hasIn && hasOut:
		missingOut := sawOutput && outTok == 0
		unaccountedTotal := hasTot && totTok > inTok+outTok
		inconsistentCached := cachedTok > inTok
		if !missingOut && !unaccountedTotal && !inconsistentCached {
			return resolvedAPIKeyUsage{
				inputTokens:  inTok,
				cachedTokens: cachedTok,
				outputTokens: outTok,
				reconciled:   true,
				hasActivity:  inTok > 0 || outTok > 0 || sawOutput,
			}
		}
		finalIn := max(inTok, cachedTok)
		finalOut := outTok
		if missingOut {
			finalOut = estOut
			if hasTot && totTok > finalIn && totTok-finalIn > finalOut {
				finalOut = totTok - finalIn
			}
		}
		return resolvedAPIKeyUsage{
			inputTokens:  finalIn,
			cachedTokens: cachedTok,
			outputTokens: finalOut,
			reconciled:   false,
			hasActivity:  true,
		}

	case hasIn && !hasOut:
		if hasTot && totTok >= inTok && cachedTok <= inTok {
			derivedOut := totTok - inTok
			if !(sawOutput && derivedOut == 0) {
				return resolvedAPIKeyUsage{
					inputTokens:  inTok,
					cachedTokens: cachedTok,
					outputTokens: derivedOut,
					reconciled:   true,
					hasActivity:  inTok > 0 || derivedOut > 0 || sawOutput,
				}
			}
		}
		return resolvedAPIKeyUsage{
			inputTokens:  max(inTok, cachedTok),
			cachedTokens: cachedTok,
			outputTokens: estOut,
			reconciled:   false,
			hasActivity:  true,
		}

	case !hasIn && hasOut:
		if hasTot && totTok >= outTok && !(sawOutput && outTok == 0) {
			derivedIn := totTok - outTok
			if cachedTok <= derivedIn && !(derivedIn == 0 && inputBytes > 0) {
				return resolvedAPIKeyUsage{
					inputTokens:  derivedIn,
					cachedTokens: cachedTok,
					outputTokens: outTok,
					reconciled:   true,
					hasActivity:  derivedIn > 0 || outTok > 0 || sawOutput,
				}
			}
		}
		finalOut := outTok
		if sawOutput && finalOut == 0 {
			finalOut = estOut
		}
		return resolvedAPIKeyUsage{
			inputTokens:  max(cachedTok, estIn),
			cachedTokens: cachedTok,
			outputTokens: finalOut,
			reconciled:   false,
			hasActivity:  true,
		}

	default:
		if totTok == 0 && !sawOutput && inputBytes == 0 && cachedTok == 0 {
			return resolvedAPIKeyUsage{reconciled: true}
		}
		finalOut := estOut
		finalIn := max(cachedTok, estIn)
		if rem := totTok - finalOut; rem > finalIn {
			finalIn = rem
		}
		return resolvedAPIKeyUsage{
			inputTokens:  finalIn,
			cachedTokens: cachedTok,
			outputTokens: finalOut,
			reconciled:   false,
			hasActivity:  true,
		}
	}
}

func (s *Server) settleAPIKeyTurn(
	res *creditReservation,
	acct codex.StoredAccount,
	model string,
	usage *ChatCompletionUsage,
	sawOutput bool,
	inputBytes int,
	outputBytes int,
	recordZeroOnEmpty bool,
) {
	resolved := resolveAPIKeyUsage(usage, sawOutput, inputBytes, outputBytes)
	if !resolved.hasActivity {
		if recordZeroOnEmpty {
			s.recordAPIKeyCreditDelta(res, acct, codex.CreditCallDelta{Model: model, Requests: 1}, true)
			return
		}
		if res != nil {
			res.Release()
		}
		return
	}
	delta := codex.CreditCallDelta{
		Model:        model,
		CostUSD:      codex.EstimateTokenCostUSD(model, resolved.inputTokens, resolved.cachedTokens, resolved.outputTokens, false),
		Requests:     1,
		InputTokens:  int64(resolved.inputTokens),
		CachedTokens: int64(resolved.cachedTokens),
		OutputTokens: int64(resolved.outputTokens),
	}
	s.recordAPIKeyCreditDelta(res, acct, delta, resolved.reconciled)
}

func (s *Server) recordAPIKeyCreditDelta(res *creditReservation, acct codex.StoredAccount, delta codex.CreditCallDelta, reconciled bool) {
	if res != nil {
		if reconciled {
			res.Complete(delta)
		} else {
			res.CompleteUnreconciled(delta)
		}
		return
	}
	s.Pool.RecordAPIKeyUsage(acct, delta)
}

func (s *Server) handleCodexResponsesPassthrough(w http.ResponseWriter, r *http.Request) {
	bodyBytes, ok := readRequestBody(w, r, maxJSONRequestBytes)
	if !ok {
		return
	}
	native := strings.HasPrefix(r.URL.Path, nativeCodexPath+"/")
	if native {
		decoded, err := decodeNativeRequest(bodyBytes, r.Header.Get("Content-Encoding"))
		if err != nil {
			writeOpenAIError(w, 400, "invalid_request_error", err.Error())
			return
		}
		bodyBytes = decoded
		r.Header.Del("Content-Encoding")
	}
	var fields map[string]json.RawMessage
	var requestedModel string
	if json.Unmarshal(bodyBytes, &fields) != nil || fields == nil {
		writeOpenAIError(w, 400, "invalid_request_error", "expected a JSON object")
		return
	}
	if raw, ok := fields["model"]; ok && json.Unmarshal(raw, &requestedModel) != nil {
		writeOpenAIError(w, 400, "invalid_request_error", "expected a model string")
		return
	}
	decision := RouteDecision{Tier: TierPrimary}
	if !native {
		var err error
		decision, err = ClassifyRequest(requestedModel, r.Header.Get(HeaderTier), r.Header.Get(HeaderTask))
		if err != nil {
			writeOpenAIError(w, 400, "invalid_routing_tier", err.Error())
			return
		}
		if _, err = normalizeAuthPref(r.Header.Get(HeaderAuth)); err != nil {
			writeOpenAIError(w, 400, "invalid_request_error", err.Error())
			return
		}
	}
	if err := pinResponses(fields); err != nil {
		writeOpenAIError(w, 400, "invalid_request_error", err.Error())
		return
	}
	if s.Pool == nil {
		writeCodexPoolError(w, 0, errors.New("Codex account store is not configured"))
		return
	}
	acctFilter, authPref := r.Header.Get(HeaderAccount), r.Header.Get(HeaderAuth)
	var candidates []CodexCandidate
	var err error
	if native {
		// A client can opt out of credits but cannot force a key, account or tier.
		mode := nativePoolAuth
		if strings.EqualFold(strings.TrimSpace(authPref), "oauth") {
			mode = "oauth"
		}
		reqReserve := creditReserveForRequest(DefaultCodexModel, TierPrimary, bodyBytes)
		candidates, err = s.Pool.codexCandidatesForRequest("", mode, TierPrimary, reqReserve, "", true)
	} else {
		normAuth, _ := normalizeAuthPref(authPref)
		reqReserve := creditReserveForRequest(DefaultCodexModel, decision.Tier, bodyBytes)
		candidates, err = s.Pool.codexCandidatesForRequest(acctFilter, normAuth, decision.Tier, reqReserve, requestedModel, true)
	}
	if err != nil || len(candidates) == 0 {
		if !native || !s.writeCodexQuotaError(w, 0, err) {
			writeCodexPoolError(w, 0, err)
		}
		return
	}
	bodies, err := responsesBodies(fields, native, candidates)
	if err != nil {
		writeOpenAIError(w, 400, "invalid_request_error", err.Error())
		return
	}
	handled, lastStatus, lastErr := s.runCodexCandidateLoop(w, r, codexCandidateLoopConfig{
		candidates:          candidates,
		decision:            decision,
		requestedModel:      requestedModel,
		bodies:              bodies,
		oauthModel:          DefaultCodexModel,
		apiModel:            DefaultCodexModel,
		meterAPIModel:       true,
		native:              native,
		logAttempt:          true,
		hadAPIKeyConfigured: decision.Tier == TierBackground && s.Pool.hasMatchingCodexAPIKey(acctFilter, authPref),
		handleResponse: func(resp *http.Response, cand CodexCandidate, candModel string, hasNext bool) codexResponseOutcome {
			// Count only explicit final responses, once after successful forwarding.
			capture, _ := w.(*statusCaptureWriter)
			count := capture != nil && cand.AuthMode == codex.AuthModeChatGPT &&
				r.Header.Get("X-Quotaswitch-Probe") == "" && r.Header.Get("X-Quotaswitch-Test") == ""
			if strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
				return s.forwardResponsesStreamOutcome(r.Context(), w, resp, cand, decision.Tier, candModel, hasNext, count)
			}
			writeCodexResponsesHeaders(w, resp, cand, decision.Tier, candModel)
			// Native Responses Lite can send SSE without a Content-Type.
			// Observe only delivered bytes, leaving forwarding and retries unchanged.
			var meter liteMeter
			var dst io.Writer = w
			if native && r.Header.Get("X-OpenAI-Internal-Codex-Responses-Lite") != "" {
				meter.onFailure = func(err *codexFailure) { s.observeCodexStreamFailure(cand, err) }
				dst = io.MultiWriter(&meter, w)
			}
			complete, usage, explicit, sawOutput, outputBytes, jsonFailure := streamResponsesJSONDetailed(dst, resp.Body)
			meter.Flush()
			if jsonFailure != nil {
				s.observeCodexStreamFailure(cand, jsonFailure)
			}
			if usage == nil && meter.usage != nil {
				usage = meter.usage
			}
			if meter.sawOutput {
				sawOutput = true
				if meter.outputBytes > outputBytes {
					outputBytes = meter.outputBytes
				}
			}
			if meter.failed {
				complete = false
			}
			if count && (explicit || meter.completed) {
				capture.oauthResponse = true
			}
			return codexResponseOutcome{committed: true, complete: complete, cancelled: meter.cancelled, sawOutput: sawOutput, outputBytes: outputBytes, usage: usage}
		},
	})
	if !handled && (!native || !s.writeCodexQuotaError(w, lastStatus, lastErr)) {
		writeCodexPoolError(w, lastStatus, lastErr)
	}
}

// Apply policy at the wire boundary. Keep opaque fields and numeric IDs intact.
func pinReasoning(fields map[string]json.RawMessage) error {
	var reasoning map[string]json.RawMessage
	if raw, ok := fields["reasoning"]; ok && json.Unmarshal(raw, &reasoning) != nil {
		return errors.New("expected a reasoning object")
	}
	if reasoning == nil {
		reasoning = make(map[string]json.RawMessage)
	}
	reasoning["effort"], _ = json.Marshal(codex.GPTEffort)
	fields["reasoning"], _ = json.Marshal(reasoning)
	delete(fields, "reasoning_effort")
	return nil
}

func pinResponses(fields map[string]json.RawMessage) error {
	fields["model"], _ = json.Marshal(DefaultCodexModel)
	if err := pinReasoning(fields); err != nil {
		return err
	}
	if !bytes.HasPrefix(fields["input"], []byte("[")) || !bytes.Contains(fields["input"], []byte("configuration_update")) && !bytes.Contains(fields["input"], []byte(`\u`)) {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(fields["input"], &items); err != nil {
		return err
	}
	changed := false
	for i, item := range items {
		var update map[string]json.RawMessage
		var kind string
		if json.Unmarshal(item, &update) != nil || json.Unmarshal(update["type"], &kind) != nil || kind != "configuration_update" {
			continue
		}
		if _, ok := update["model"]; ok {
			update["model"] = fields["model"]
		}
		if err := pinReasoning(update); err != nil {
			return err
		}
		items[i], _ = json.Marshal(update)
		changed = true
	}
	if changed {
		fields["input"], _ = json.Marshal(items)
	}
	return nil
}

// Codex OAuth uses omission for Standard. OpenAI API projects can inherit
// Fast on omission or auto, so the platform needs an explicit default.
func codexServiceTiers(raw json.RawMessage) (oauth, platform json.RawMessage) {
	var tier string
	if len(raw) > 0 && json.Unmarshal(raw, &tier) != nil {
		return raw, raw
	}
	switch tier {
	case "", "auto", "default":
		return nil, json.RawMessage(`"default"`)
	case "fast":
		return json.RawMessage(`"priority"`), raw
	default:
		return raw, raw
	}
}

func responsesBodies(fields map[string]json.RawMessage, native bool, candidates []CodexCandidate) (b codexBodies, err error) {
	useOAuth, useAPI, useRelay := candidateModes(candidates)
	oauthTier, platformTier := codexServiceTiers(fields["service_tier"])
	if useAPI || useRelay {
		platform := maps.Clone(fields)
		if native {
			delete(platform, "service_tier")
			delete(platform, "client_metadata")
		}
		if useRelay {
			b.relay, err = json.Marshal(platform)
			if err != nil {
				return
			}
		}
		if useAPI {
			platform["service_tier"] = platformTier
			b.platform, err = json.Marshal(platform)
			if err != nil {
				return
			}
		}
	}
	if !useOAuth {
		return
	}
	if oauthTier == nil {
		delete(fields, "service_tier")
	} else {
		fields["service_tier"] = oauthTier
	}
	if !native {
		if _, ok := fields["store"]; !ok {
			fields["store"] = json.RawMessage("false")
		}
		if _, ok := fields["instructions"]; !ok {
			fields["instructions"], _ = json.Marshal(defaultDirectInstructions)
		}
		fields["stream"] = json.RawMessage("true")
	}
	b.oauth, err = json.Marshal(fields)
	return
}

func writeCodexResponsesHeaders(w http.ResponseWriter, resp *http.Response, cand CodexCandidate, tier, model string) {
	if capture, ok := w.(*statusCaptureWriter); ok {
		capture.committed = true
	}
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	setQuotaswitchRouteHeaders(w, BackendCodex, cand.DisplayName, cand.Account.Name, authHeaderValueForAccount(cand.Account), tier, model)
	w.WriteHeader(resp.StatusCode)
}

// Once the client owns the stream we can only change the next selection.
// Record the denial before writing the terminal event (the client may disconnect).
func (s *Server) observeCodexStreamFailure(cand CodexCandidate, failure *codexFailure) bool {
	if failure == nil {
		return false
	}
	if failure.benign {
		return true
	}
	if isCodexTrueExhaustion(failure) || isCodexTransientThrottle(failure.status, failure) {
		s.coolCodexCandidate(cand, failure.status, failure)
		return true
	}
	return false
}

func responsesAnyOutputBytes(v any) int {
	if v == nil {
		return 0
	}
	var total int
	hasItems := false
	var walk func(x any)
	walk = func(x any) {
		switch val := x.(type) {
		case []any:
			if len(val) > 0 {
				hasItems = true
			}
			for _, elem := range val {
				walk(elem)
			}
		case map[string]any:
			if len(val) > 0 {
				hasItems = true
			}
			for _, key := range []string{"text", "refusal", "arguments", "output_text"} {
				if s, ok := val[key].(string); ok {
					total += len(s)
				}
			}
			if content, ok := val["content"]; ok {
				walk(content)
			}
			if summary, ok := val["summary"]; ok {
				walk(summary)
			}
		}
	}
	walk(v)
	if total > 0 {
		return total
	}
	if hasItems {
		return 1
	}
	return 0
}

func responseEventOutputBytes(kind string, event map[string]any) (addBytes int, minTotalBytes int, sawOutput bool) {
	if !strings.HasPrefix(kind, "response.") {
		return 0, 0, false
	}
	if strings.HasSuffix(kind, ".delta") {
		if delta, ok := event["delta"].(string); ok {
			return len(delta), 0, true
		}
		return 1, 0, true
	}
	switch kind {
	case "response.output_text.done", "response.refusal.done":
		if text, ok := event["text"].(string); ok {
			return 0, len(text), true
		}
		return 0, 1, true
	case "response.function_call_arguments.done":
		if args, ok := event["arguments"].(string); ok {
			return 0, len(args), true
		}
		return 0, 1, true
	case "response.output_item.added", "response.output_item.done", "response.content_part.added", "response.content_part.done":
		if item, ok := event["item"]; ok {
			if n := responsesAnyOutputBytes(item); n > 0 {
				return 0, n, true
			}
		}
		return 0, 1, true
	}
	if strings.HasPrefix(kind, "response.output_") {
		return 0, 1, true
	}
	if resp, ok := event["response"].(map[string]any); ok {
		if n := responsesAnyOutputBytes(resp["output"]); n > 0 {
			return 0, n, true
		}
	}
	if n := responsesAnyOutputBytes(event["output"]); n > 0 {
		return 0, n, true
	}
	return 0, 0, false
}

func (s *Server) forwardResponsesStream(ctx context.Context, w http.ResponseWriter, resp *http.Response, cand CodexCandidate, tier, model string, hasNext, count bool) (*ChatCompletionUsage, bool, bool, error) {
	out := s.forwardResponsesStreamOutcome(ctx, w, resp, cand, tier, model, hasNext, count)
	return out.usage, out.complete, out.committed, out.err
}

func (s *Server) forwardResponsesStreamOutcome(ctx context.Context, w http.ResponseWriter, resp *http.Response, cand CodexCandidate, tier, model string, hasNext, count bool) codexResponseOutcome {
	reader := bufio.NewReader(resp.Body)
	var usage *ChatCompletionUsage
	var completed, cancelled, failed, committed, sawOutput bool
	var outputBytes int
	var name string
	var prelude bytes.Buffer
	mkOut := func(complete bool, err error) codexResponseOutcome {
		return codexResponseOutcome{
			committed:   committed,
			complete:    complete,
			cancelled:   cancelled,
			sawOutput:   sawOutput,
			outputBytes: outputBytes,
			usage:       usage,
			err:         err,
		}
	}
	for {
		line, readErr := reader.ReadBytes('\n')
		if requestCanceled(ctx, readErr) {
			return mkOut(false, context.Canceled)
		}
		var eventType string
		content := bytes.TrimSpace(line)
		field, value, _ := bytes.Cut(content, []byte(":"))
		switch string(field) {
		case "":
			if len(content) == 0 {
				name = ""
			}
		case "event":
			name = string(bytes.TrimSpace(value))
		case "data":
			data := bytes.TrimSpace(value)
			if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
				break
			}
			var event map[string]any
			if err := json.Unmarshal(data, &event); err != nil {
				failed = true
				break
			}
			eventType, _ = event["type"].(string)
			if eventType == "" {
				eventType = name
			}
			if addB, minB, out := responseEventOutputBytes(eventType, event); out {
				sawOutput = true
				outputBytes += addB
				if minB > outputBytes {
					outputBytes = minB
				}
			}
			switch {
			case eventType == "codex.rate_limits":
				if rem, ok := extractCodexStreamHeadroom(event); ok {
					s.Pool.observeCodexStreamHeadroom(cand, rem, tier != TierBackground)
				}
			case codexFailureEvent(event, eventType):
				failed = true
				if response, ok := event["response"].(map[string]any); ok {
					usage = parseResponsesUsage(response["usage"])
				} else if event["usage"] != nil {
					usage = parseResponsesUsage(event["usage"])
				}
				failure := codexEventFailure(event, eventType)
				if hasNext && !committed && failure.retryable {
					return codexResponseOutcome{committed: false, complete: false, sawOutput: sawOutput, outputBytes: outputBytes, usage: usage, err: failure}
				}
				s.observeCodexStreamFailure(cand, failure)
			case eventType == "response.completed":
				completed = true
				response, _ := event["response"].(map[string]any)
				usage = parseResponsesUsage(response["usage"])
				reasoning, _ := response["reasoning"].(map[string]any)
				s.logf("response.completed astra=%t high=%t model_present=%t effort_present=%t", response["model"] == DefaultCodexModel, reasoning["effort"] == codex.GPTEffort, response["model"] != nil, reasoning["effort"] != nil)
			case eventType == "response.cancelled", eventType == "response.canceled":
				cancelled = true
				if response, ok := event["response"].(map[string]any); ok {
					usage = parseResponsesUsage(response["usage"])
				} else if event["usage"] != nil {
					usage = parseResponsesUsage(event["usage"])
				}
			}
		}
		if !committed {
			if hasNext && readErr != nil && !completed && !cancelled {
				if readErr == io.EOF && !failed {
					return codexResponseOutcome{sawOutput: sawOutput, outputBytes: outputBytes, err: errCodexPreludeEOF}
				}
				return codexResponseOutcome{sawOutput: sawOutput, outputBytes: outputBytes, err: fmt.Errorf("reading Codex stream: %w", readErr)}
			}
			if hasNext && readErr == nil && prelude.Len()+len(line) < maxResponseCaptureBytes &&
				(eventType == "" || eventType == "response.created" || eventType == "response.in_progress" ||
					eventType == "response.metadata" || eventType == "codex.rate_limits") {
				prelude.Write(line)
				continue
			}
			writeCodexResponsesHeaders(w, resp, cand, tier, model)
			committed = true
			if prelude.Len() > 0 {
				prelude.Write(line)
				line = prelude.Bytes()
			}
		}
		if len(line) > 0 {
			if _, err := w.Write(line); err != nil {
				return mkOut(false, errDownstreamWrite)
			}
			if err := flushResponse(w); err != nil {
				return mkOut(false, errDownstreamWrite)
			}
		}
		// A Responses client may close after the terminal SSE event, before
		// upstream EOF. Meter its flushed event separately from transport cleanup.
		if count && completed && !failed && len(line) > 0 && len(content) == 0 {
			w.(*statusCaptureWriter).oauthResponse = true
		}
		if ctx.Err() != nil {
			return mkOut(false, ctx.Err())
		}
		if readErr != nil {
			return mkOut(readErr == io.EOF && completed && !failed, nil)
		}
	}
}

func streamResponsesJSONOutcome(w io.Writer, body io.Reader) (bool, *ChatCompletionUsage, bool, *codexFailure) {
	complete, usage, explicit, _, _, jsonFailure := streamResponsesJSONDetailed(w, body)
	return complete, usage, explicit, jsonFailure
}

func responsesJSONOutputBytes(raw json.RawMessage) int {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("[]")) {
		return 0
	}
	var items []any
	if json.Unmarshal(trimmed, &items) != nil {
		return 0
	}
	return responsesAnyOutputBytes(items)
}

func streamResponsesJSONDetailed(w io.Writer, body io.Reader) (bool, *ChatCompletionUsage, bool, bool, int, *codexFailure) {
	tee := io.TeeReader(body, w)
	dec := json.NewDecoder(tee)
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		_, _ = io.Copy(io.Discard, tee)
		return false, nil, false, false, 0, nil
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		_, _ = io.Copy(io.Discard, tee)
		return false, nil, false, false, 0, nil
	}
	var status string
	var errVal any
	var usageVal any
	var sawOutput bool
	var outputBytes int
	parseOK := true
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			parseOK = false
			break
		}
		key, ok := keyTok.(string)
		if !ok {
			parseOK = false
			break
		}
		switch key {
		case "status":
			if err := dec.Decode(&status); err != nil {
				parseOK = false
			}
		case "error":
			if err := dec.Decode(&errVal); err != nil {
				parseOK = false
			}
		case "usage":
			if err := dec.Decode(&usageVal); err != nil {
				parseOK = false
			}
		case "output":
			var rawOut json.RawMessage
			if err := dec.Decode(&rawOut); err != nil {
				parseOK = false
			} else if n := responsesJSONOutputBytes(rawOut); n > 0 {
				sawOutput = true
				outputBytes += n
			}
		default:
			if err := skipJSONValue(dec); err != nil {
				parseOK = false
			}
		}
		if !parseOK {
			break
		}
	}
	if parseOK {
		if endTok, err := dec.Token(); err != nil {
			parseOK = false
		} else if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
			parseOK = false
		} else if _, err := dec.Token(); err != io.EOF {
			parseOK = false
		}
	}
	_, _ = io.Copy(io.Discard, tee)
	usage := parseResponsesUsage(usageVal)
	if !parseOK {
		return false, usage, false, sawOutput, outputBytes, nil
	}
	var jsonFailure *codexFailure
	if errVal != nil || status == "failed" {
		jsonFailure = codexEventFailure(map[string]any{
			"status": status,
			"error":  errVal,
			"usage":  usageVal,
		}, "response.failed")
	}
	return errVal == nil && status != "incomplete" && status != "failed" && status != "cancelled" && status != "canceled", usage, errVal == nil && status == "completed", sawOutput, outputBytes, jsonFailure
}

func skipJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok || (delim != '{' && delim != '[') {
		return nil
	}
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
	}
	return nil
}

func applyRelayHeaders(req *http.Request, incoming *http.Request, cand CodexCandidate, accept string) {
	req.Header.Set("Authorization", "Bearer "+cand.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", accept)
	ua := codexCLIUserAgent
	if incoming != nil {
		if inUA := strings.TrimSpace(incoming.Header.Get("User-Agent")); strings.Contains(strings.ToLower(inUA), "codex_cli_rs") {
			ua = inUA
		}
	}
	req.Header.Set("User-Agent", ua)
	orig := "codex_cli_rs"
	if incoming != nil {
		if inOrig := strings.TrimSpace(incoming.Header.Get("originator")); inOrig != "" {
			orig = inOrig
		}
	}
	req.Header.Set("originator", orig)
	if incoming != nil {
		for _, name := range []string{
			"session_id", "conversation_id", "session-id", "thread-id", "version",
			"x-client-request-id", "x-codex-beta-features", "x-codex-window-id",
			"x-codex-routing-hint", "x-codex-turn-metadata", "x-codex-turn-state",
			"x-openai-internal-codex-responses-lite",
		} {
			if value := strings.TrimSpace(incoming.Header.Get(name)); value != "" {
				req.Header.Set(name, value)
			}
		}
	}
	for k, v := range cand.Account.AuthData.ExtraHeaders {
		req.Header.Set(k, v)
	}
}

func writeCodexEvidenceError(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, codex.ErrAuthEvidence) {
		return false
	}
	writeOpenAIError(w, http.StatusInternalServerError, "auth_evidence_error", codex.ErrAuthEvidence.Error())
	return true
}

const codexErrorBodyLimit = 64 << 10

// Keep HTTP and WS quota classification identical. Only safe provider identifiers
// may leave the gateway in an OAuth error, even on an incomplete body.
func (p *Pool) readCodexFailure(cand CodexCandidate, resp *http.Response, source string) (*codexFailure, error) {
	prefix, limit := "Codex upstream HTTP", int64(codexErrorBodyLimit)
	if source == "websocket" {
		prefix, limit = "Codex upstream WS HTTP", 16<<10
	}
	authFailure := resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden
	var body []byte
	var readErr error
	if resp.Body != nil {
		defer resp.Body.Close()
		if authFailure && cand.AuthMode == codex.AuthModeChatGPT {
			body, readErr = codex.ReadAuthEvidenceBody(resp, codexErrorBodyLimit)
		} else {
			body, readErr = io.ReadAll(io.LimitReader(resp.Body, limit))
		}
	}
	if errors.Is(readErr, context.Canceled) {
		return nil, readErr
	}
	failure := parseCodexHTTPFailure(resp.StatusCode, resp.Header.Get("Retry-After"), body, prefix, cand.APIKey)
	if authFailure && cand.AuthMode == codex.AuthModeChatGPT {
		e := codex.ParseAuthEvidence(resp, body, cand.AccessToken, cand.Account.AuthData.RefreshToken, cand.Account.AuthData.IDToken)
		if p.CodexStore != nil {
			event := codex.AuthEvent{AccountID: cand.ID, At: p.now().UTC(), Source: source, AuthEvidence: e}
			if err := p.CodexStore.RecordAuthEvent(event); err != nil {
				return nil, codex.ErrAuthEvidence
			}
		}
		failure.deactivated = e.Code == codex.AccountDeactivated
		failure.message = fmt.Sprintf("%s %d: request_id=%s error_code=%s", prefix, e.Status, e.RequestID, e.Code)
	} else if authFailure && source == "websocket" {
		failure.message = fmt.Sprintf("%s %d", prefix, resp.StatusCode)
	}
	// Preserve safe header IDs on short reads, then stop before trying another seat.
	return failure, readErr
}

func (s *Server) doCodexResponsesRequest(incoming *http.Request, cand CodexCandidate, rawBody []byte) (*http.Response, int, error) {
	return s.doCodexResponsesRequestWithSession(incoming, cand, rawBody, codexSessionOverrides{})
}

func (s *Server) doCodexResponsesRequestWithSession(incoming *http.Request, cand CodexCandidate, rawBody []byte, sessionOv codexSessionOverrides) (*http.Response, int, error) {
	endpoint := strings.TrimSpace(s.CodexResponsesURL)
	if cand.Account.IsRelay() {
		endpoint = cand.Account.RelayEndpoint("/responses")
	} else if endpoint == "" {
		if cand.AuthMode == codex.AuthModeAPIKey {
			endpoint = DefaultOpenAIResponsesURL
		} else {
			endpoint = DefaultCodexResponsesURL
		}
	}
	req, err := http.NewRequestWithContext(incoming.Context(), http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return nil, 0, err
	}
	if cand.Account.IsRelay() {
		applyRelayHeaders(req, incoming, cand, "text/event-stream, application/json")
	} else {
		token := cand.AccessToken
		if cand.AuthMode == codex.AuthModeAPIKey {
			token = cand.APIKey
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", codexCLIUserAgent)
		if cand.AuthMode == codex.AuthModeAPIKey {
			req.Header.Set("Accept", "application/json, text/event-stream")
		} else {
			req.Header.Set("Accept", "text/event-stream")
			req.Header.Set("originator", "codex_cli_rs")
			headers := []string{"session_id", "conversation_id"}
			if strings.HasPrefix(incoming.URL.Path, nativeCodexPath+"/") {
				headers = append(headers, "session-id", "thread-id", "version", "User-Agent", "Originator",
					"OpenAI-Beta", "x-client-request-id", "x-codex-beta-features", "x-codex-window-id",
					"x-codex-routing-hint", "x-codex-turn-metadata", "x-codex-turn-state",
					"x-openai-internal-codex-responses-lite", "Content-Encoding")
			}
			for _, name := range headers {
				if value := strings.TrimSpace(incoming.Header.Get(name)); value != "" {
					req.Header.Set(name, value)
				}
			}
			applyCodexSessionHeaderOverrides(req, sessionOv)
		}
		if cand.AccountID != "" && cand.AuthMode != codex.AuthModeAPIKey {
			req.Header.Set("ChatGPT-Account-Id", cand.AccountID)
		}
	}
	if cand.Account.IsRelay() {
		applyCodexSessionHeaderOverrides(req, sessionOv)
	}

	client := s.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, codex.RedactError(err, cand.APIKey)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		failure, err := s.Pool.readCodexFailure(cand, resp, "responses")
		if errors.Is(err, codex.ErrAuthEvidence) {
			return nil, http.StatusInternalServerError, err
		}
		if err != nil {
			return nil, 0, err
		}
		s.Pool.alertCodex(cand, resp.StatusCode, failure)
		return nil, resp.StatusCode, failure
	}
	return resp, resp.StatusCode, nil
}

func isCodexBenignError(err error) bool {
	if err == nil {
		return false
	}
	var failure *codexFailure
	if errors.As(err, &failure) && failure.benign {
		return true
	}
	return isBenignCodexWSLimitError("", err.Error())
}

func isCodexTrueExhaustion(err error) bool {
	if err == nil || isCodexBenignError(err) {
		return false
	}
	if errors.Is(err, errNoIncludedQuota) {
		return true
	}
	var failure *codexFailure
	if errors.As(err, &failure) {
		if failure.exhausted {
			return true
		}
		if failure.transient {
			return false
		}
	}
	return isCodexHardQuotaError(err)
}

func isCodexTransientThrottle(status int, err error) bool {
	if isCodexBenignError(err) || isCodexTrueExhaustion(err) {
		return false
	}
	if status == http.StatusTooManyRequests || status == 529 {
		return true
	}
	if err == nil {
		return false
	}
	return isCodexCapacityOrRateLimitError(status, err.Error())
}

func isCodexHardQuotaError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if isQuotaHardExhausted(msg) {
		return true
	}
	for _, tok := range []string{
		"usage_limit",
		"usage limit",
		"usagelimitexceeded",
		"out of credits",
		"out of quota",
		"quota unavailable",
		"quota_exhausted",
		"quota_exceeded",
		"no included subscription quota",
	} {
		if strings.Contains(msg, tok) {
			return true
		}
	}
	return false
}

func isCodexQuotaLimitError(status int, errMsg string) bool {
	if status == http.StatusTooManyRequests {
		return true
	}
	lower := strings.ToLower(errMsg)
	for _, tok := range []string{"usage_limit", "rate_limit", "out of credits", "quota"} {
		if strings.Contains(lower, tok) {
			return true
		}
	}
	return false
}

func isCodexCapacityOrRateLimitError(status int, errMsg string) bool {
	if status == http.StatusTooManyRequests || status == 529 {
		return true
	}
	lower := strings.ToLower(errMsg)
	if status == http.StatusServiceUnavailable {
		for _, tok := range []string{"overloaded", "capacity", "busy", "rate_limit", "too_many", "too many", "unavailable"} {
			if strings.Contains(lower, tok) {
				return true
			}
		}
	}
	for _, tok := range []string{
		"rate_limit",
		"too_many_requests",
		"too many requests",
		"too many concurrent",
		"overloaded",
		"server_overloaded",
		"at capacity",
		"capacity_exceeded",
		"insufficient_capacity",
		"usage_limit",
		"usage limit",
		"quota_exhausted",
		"quota_exceeded",
		"out of quota",
		"out of credits",
		"resource_exhausted",
	} {
		if strings.Contains(lower, tok) {
			return true
		}
	}
	return false
}

func (s *Server) tryRedeemCodexReset(ctx context.Context, cand *CodexCandidate) (bool, error) {
	if s == nil || s.CodexUsage == nil || cand == nil || cand.AuthMode == codex.AuthModeAPIKey || (s.Pool != nil && s.Pool.CodexOAuthDisabled()) {
		return false, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	_, res, err := s.CodexUsage.FetchUsageWithAutoReset(ctx, s.Pool.CodexStore, cand.Account, true)
	if err != nil || !res.Redeemed() {
		return false, err
	}
	s.logf("reset_credit_redeemed seat=%s outcome=%q", registry.SafeAlias(cand.Account.Name, cand.ID), res.Outcome)
	return true, nil
}

func clearQuotaswitchRouteHeaders(w http.ResponseWriter) {
	for _, h := range []string{"X-Quotaswitch-Provider", HeaderAccount, "X-Quotaswitch-Account-ID", HeaderAuth, HeaderTier, HeaderModel} {
		w.Header().Del(h)
	}
}
