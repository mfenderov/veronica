package llmengine

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const (
	defaultTTFTTimeoutValue         = 60 * time.Second
	maxCooldownDuration             = 24 * time.Hour
	defaultRateLimitCooldown        = time.Minute
	modelUnsupportedCooldown        = 6 * time.Hour
	authLapsedCooldown              = time.Hour
	defaultRestrictedCooldown       = time.Hour
	minRestrictedCooldown           = time.Minute
	maxBodyDrainBytes         int64 = 64 << 10
)

func ttftTimeoutOrDefault(timeout time.Duration) time.Duration {
	if timeout == 0 {
		return defaultTTFTTimeoutValue
	}
	return timeout
}

func maxTransientRetriesOrDefault(retries int) int {
	switch {
	case retries > 0:
		return retries
	case retries == 0:
		return 1
	default:
		return 0
	}
}

type attemptRecord struct {
	index        int
	fallbackFrom string
	providerID   string
	model        string
	started      time.Time
}

type attemptLoop struct {
	attemptIndex int
	hasLast      bool
	lastTarget   Target
	retained     *attemptResult
}

func (l *attemptLoop) retainFailure(res *attemptResult) {
	l.clearRetained()
	l.retained = res
}

func (l *attemptLoop) clearRetained() {
	if l.retained == nil {
		return
	}
	l.retained.cleanup()
	l.retained = nil
}

func (l *attemptLoop) takeRetained() *attemptResult {
	res := l.retained
	l.retained = nil
	return res
}

func (l *attemptLoop) nextRecord(target Target) attemptRecord {
	rec := attemptRecord{
		index:      l.attemptIndex,
		providerID: target.ProviderID,
		model:      target.Model,
	}
	if l.hasLast && l.lastTarget != target {
		rec.fallbackFrom = l.lastTarget.ProviderID + "/" + l.lastTarget.Model
	}
	l.attemptIndex++
	l.lastTarget = target
	l.hasLast = true
	return rec
}

type targetState struct {
	transientRetries int
	refreshed        bool
}

type targetOutcome int

const (
	targetFinished targetOutcome = iota
	targetFallback
)

type stepResult int

const (
	stepRetry stepResult = iota
	stepFallback
	stepDone
)

type failureAction int

const (
	actionTerminal failureAction = iota
	actionRetrySame
	actionFallback
)

type attemptResult struct {
	rec            attemptRecord
	response       *llmdomain.UpstreamResponse
	body           io.ReadCloser
	failure        *llmdomain.FailureInfo
	transport      bool
	callerCanceled bool
	cancel         context.CancelFunc
	attemptDone    <-chan struct{}
	ttft           *ttftTimer
	streamFailure  *streamPrecommitFailure
	logged         bool
}

func (r *attemptResult) cleanup() {
	r.stopTTFT()
	if r.body != nil {
		discardAndClose(r.body)
	}
	if r.cancel != nil {
		r.cancel()
	}
}

func (r *attemptResult) stopTTFT() bool {
	if r.ttft == nil {
		return false
	}
	stopTTFTTimer(r.ttft, r.attemptDone)
	fired := r.ttft.fired.Load()
	r.ttft = nil
	return fired
}

func (r *attemptResult) attemptCanceled() bool {
	if r.attemptDone == nil {
		return false
	}
	select {
	case <-r.attemptDone:
		return true
	default:
		return false
	}
}

func (r *attemptResult) closeBody() {
	if r.body == nil {
		return
	}
	_ = r.body.Close()
	r.body = nil
}

func discardAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxBodyDrainBytes))
	_ = body.Close()
}

func (e *Engine) executeAttempts(w http.ResponseWriter, r *http.Request, req *preparedRequest) {
	loop := &attemptLoop{}
	var skippedKind llmdomain.CooldownKind
	for i := range req.targets {
		spec := req.targets[i]
		digest := credentialDigest(r.Context(), spec.provider)
		if kind, blocked := e.targetBlocked(r.Context(), req.zone, spec.target, digest); blocked {
			if skippedKind == "" {
				skippedKind = kind
			}
			continue
		}
		loop.clearRetained()
		if e.runTarget(w, r, req, spec, digest, i+1 < len(req.targets), loop) == targetFinished {
			return
		}
	}
	e.writeUnreachedTerminal(w, r, req, loop, skippedKind)
}

func (e *Engine) writeUnreachedTerminal(w http.ResponseWriter, r *http.Request, req *preparedRequest, loop *attemptLoop, skippedKind llmdomain.CooldownKind) {
	if res := loop.takeRetained(); res != nil {
		e.writeTerminalFailure(w, r, req, res)
		res.cleanup()
		return
	}
	// No target was attempted: every target was skipped by an active cooldown.
	// Write a terminal mapped error so the client never receives an empty 200.
	writeCooldownError(w, skippedKind)
}

func (e *Engine) runTarget(w http.ResponseWriter, r *http.Request, req *preparedRequest, spec preparedTarget, digest string, hasFallback bool, loop *attemptLoop) targetOutcome {
	if spec.provider.Zone() != req.zone {
		writeAnthropicError(w, http.StatusForbidden, errorTypePermission, "provider is not in this zone")
		return targetFinished
	}
	state := &targetState{}
	for {
		res := e.runAttempt(r.Context(), req, spec, loop.nextRecord(spec.target))
		switch e.handleAttempt(w, r, req, spec, digest, state, res, hasFallback, loop) {
		case stepFallback:
			return targetFallback
		case stepDone:
			return targetFinished
		}
	}
}

func (e *Engine) runAttempt(ctx context.Context, req *preparedRequest, spec preparedTarget, rec attemptRecord) *attemptResult {
	rec.started = e.now()
	attemptCtx, cancel := context.WithCancel(ctx)
	timer := startTTFTTimer(e.ttftTimeout, cancel)
	resp, err := spec.provider.Messages(attemptCtx, req.attemptRequest(spec, rec))
	streamingSuccess := isStreamingSuccess(ctx, resp, err)
	if !streamingSuccess {
		stopTTFTTimer(timer, attemptCtx.Done())
	}
	res := &attemptResult{rec: rec, response: resp, cancel: cancel, attemptDone: attemptCtx.Done()}
	if resp != nil {
		res.body = responseBody(resp)
	}
	if ctx.Err() != nil {
		res.callerCanceled = true
		res.failure = &llmdomain.FailureInfo{Class: llmdomain.FailureClientCanceled}
		return res
	}
	if attemptCtx.Err() != nil || err != nil || resp == nil {
		res.transport = true
		res.failure = &llmdomain.FailureInfo{Class: llmdomain.FailureTransient}
		return res
	}
	if streamingSuccess {
		res.ttft = timer
		return res
	}
	res.failure = resp.Failure
	return res
}

func isStreamingSuccess(ctx context.Context, resp *llmdomain.UpstreamResponse, err error) bool {
	return ctx.Err() == nil && err == nil && resp != nil && resp.Failure == nil &&
		isEventStream(resp.Header.Get("Content-Type"))
}

type ttftTimer struct {
	timer *time.Timer
	fired atomic.Bool
}

func startTTFTTimer(timeout time.Duration, cancel context.CancelFunc) *ttftTimer {
	if timeout <= 0 {
		return nil
	}
	guard := &ttftTimer{}
	guard.timer = time.AfterFunc(timeout, func() {
		guard.fired.Store(true)
		cancel()
	})
	return guard
}

func stopTTFTTimer(timer *ttftTimer, done <-chan struct{}) {
	if timer == nil || timer.timer == nil {
		return
	}
	if !timer.timer.Stop() && done != nil {
		<-done
	}
}

type handledAttempt struct {
	step     stepResult
	retained *attemptResult
}

func (e *Engine) handleAttempt(w http.ResponseWriter, r *http.Request, req *preparedRequest, spec preparedTarget, digest string, state *targetState, res *attemptResult, hasFallback bool, loop *attemptLoop) stepResult {
	handled := e.processAttempt(w, r, req, spec, digest, state, res, hasFallback)
	if handled.retained != nil {
		loop.retainFailure(handled.retained)
	} else {
		res.cleanup()
	}
	return handled.step
}

func (e *Engine) processAttempt(w http.ResponseWriter, r *http.Request, req *preparedRequest, spec preparedTarget, digest string, state *targetState, res *attemptResult, hasFallback bool) handledAttempt {
	if res.callerCanceled {
		e.logUnreportedFailure(r.Context(), req, res.rec, statusClientClosed, llmdomain.FailureClientCanceled)
		return handledAttempt{step: stepDone}
	}
	if res.failure == nil {
		return e.handleSuccessAttempt(w, r, req, spec, digest, state, res, hasFallback)
	}
	return e.decideAndHandleFailure(w, r, req, spec, digest, state, res, hasFallback)
}

func (e *Engine) handleSuccessAttempt(w http.ResponseWriter, r *http.Request, req *preparedRequest, spec preparedTarget, digest string, state *targetState, res *attemptResult, hasFallback bool) handledAttempt {
	if !isEventStream(res.response.Header.Get("Content-Type")) {
		e.writeUpstreamSuccess(w, r, req, res.rec, res.response, res.body)
		return handledAttempt{step: stepDone}
	}
	outcome := e.streamResponse(w, r, req, res)
	if outcome.committed {
		return handledAttempt{step: stepDone}
	}
	if outcome.canceled {
		e.logUnreportedFailure(r.Context(), req, res.rec, statusClientClosed, llmdomain.FailureClientCanceled)
		return handledAttempt{step: stepDone}
	}
	res.failure = &llmdomain.FailureInfo{Class: outcome.failure.class}
	res.streamFailure = outcome.failure
	return e.decideAndHandleFailure(w, r, req, spec, digest, state, res, hasFallback)
}

func (e *Engine) decideAndHandleFailure(w http.ResponseWriter, r *http.Request, req *preparedRequest, spec preparedTarget, digest string, state *targetState, res *attemptResult, hasFallback bool) handledAttempt {
	action := e.decideFailure(r.Context(), req, spec, digest, state, res, hasFallback)
	if action == actionTerminal {
		e.writeTerminalFailure(w, r, req, res)
		return handledAttempt{step: stepDone}
	}
	e.logFailureAttempt(r.Context(), req, res)
	if action == actionFallback {
		return handledAttempt{step: stepFallback, retained: res}
	}
	return handledAttempt{step: stepRetry}
}

func (e *Engine) decideFailure(ctx context.Context, req *preparedRequest, spec preparedTarget, digest string, state *targetState, res *attemptResult, hasFallback bool) failureAction {
	if res.failure.Class == llmdomain.FailureAuthExpired {
		return e.handleAuthExpired(ctx, req, spec, digest, state, res)
	}
	policy := llmdomain.PolicyFor(res.failure.Class)
	e.applyCooldown(ctx, req.zone, spec.target, digest, policy, res.failure)
	return e.nextFailureAction(policy, res.failure.Class, state, hasFallback)
}

func (e *Engine) handleAuthExpired(ctx context.Context, req *preparedRequest, spec preparedTarget, digest string, state *targetState, res *attemptResult) failureAction {
	if state.refreshed {
		return e.becomeAuthInvalid(ctx, req, spec, digest, res)
	}
	state.refreshed = true
	refresher, ok := spec.provider.(llmdomain.TokenRefresher)
	if !ok {
		return e.becomeAuthInvalid(ctx, req, spec, digest, res)
	}
	if err := refresher.RefreshToken(ctx); err != nil {
		slog.Warn("llm token refresh failed", "provider", spec.target.ProviderID)
		return e.becomeAuthInvalid(ctx, req, spec, digest, res)
	}
	return actionRetrySame
}

func (e *Engine) becomeAuthInvalid(ctx context.Context, req *preparedRequest, spec preparedTarget, digest string, res *attemptResult) failureAction {
	failure := *res.failure
	failure.Class = llmdomain.FailureAuthInvalid
	res.failure = &failure
	if res.response != nil {
		response := *res.response
		response.Failure = &failure
		res.response = &response
	}
	policy := llmdomain.PolicyFor(llmdomain.FailureAuthInvalid)
	e.applyCooldown(ctx, req.zone, spec.target, digest, policy, res.failure)
	return actionTerminal
}

func (e *Engine) nextFailureAction(policy llmdomain.Policy, class llmdomain.FailureClass, state *targetState, hasFallback bool) failureAction {
	if policy.RetrySame && class == llmdomain.FailureTransient && state.transientRetries < e.maxTransientRetries {
		state.transientRetries++
		return actionRetrySame
	}
	if policy.SameZoneFallback && hasFallback {
		return actionFallback
	}
	return actionTerminal
}

func (e *Engine) applyCooldown(ctx context.Context, zone llmdomain.Zone, target Target, digest string, policy llmdomain.Policy, failure *llmdomain.FailureInfo) {
	if policy.Cooldown == "" {
		return
	}
	modelID := ""
	if policy.ModelScopedCooldown {
		modelID = target.Model
	}
	e.recordCooldown(ctx, llmdomain.Cooldown{
		Zone:        zone,
		Provider:    target.ProviderID,
		TokenDigest: digest,
		ModelID:     modelID,
		Kind:        policy.Cooldown,
		Reason:      string(failure.Class),
	}, failure.RetryAfter)
}

func (e *Engine) recordCooldown(ctx context.Context, cd llmdomain.Cooldown, retryAfter time.Duration) {
	if e.cooldowns == nil {
		return
	}
	duration := cooldownDuration(cd.Kind, retryAfter)
	if duration <= 0 {
		return
	}
	now := e.now()
	cd.Until = now.Add(duration)
	cd.UpdatedAt = now
	if err := e.cooldowns.UpsertCooldown(ctx, cd); err != nil {
		slog.Warn("llm cooldown write failed", "provider", cd.Provider, "error", err)
	}
}

func cooldownDuration(kind llmdomain.CooldownKind, retryAfter time.Duration) time.Duration {
	switch kind {
	case llmdomain.CooldownKindRateLimit:
		return rateLimitCooldown(retryAfter)
	case llmdomain.CooldownKindModelUnsupported:
		return modelUnsupportedCooldown
	case llmdomain.CooldownKindLapsed:
		return authLapsedCooldown
	case llmdomain.CooldownKindRestrictedHold:
		return restrictedCooldown(retryAfter)
	default:
		return 0
	}
}

func rateLimitCooldown(retryAfter time.Duration) time.Duration {
	if retryAfter <= 0 {
		return defaultRateLimitCooldown
	}
	return min(retryAfter, maxCooldownDuration)
}

func restrictedCooldown(retryAfter time.Duration) time.Duration {
	if retryAfter <= 0 {
		return defaultRestrictedCooldown
	}
	return min(max(retryAfter, minRestrictedCooldown), maxCooldownDuration)
}

func credentialDigest(ctx context.Context, provider llmdomain.Provider) string {
	digester, ok := provider.(llmdomain.CredentialDigester)
	if !ok {
		return ""
	}
	digest, err := digester.CredentialDigest(ctx)
	if err != nil {
		slog.Warn("llm credential digest failed", "provider", provider.ID())
		return ""
	}
	return digest
}

func (e *Engine) targetBlocked(ctx context.Context, zone llmdomain.Zone, target Target, digest string) (llmdomain.CooldownKind, bool) {
	if e.cooldowns == nil {
		return "", false
	}
	active, err := e.cooldowns.ActiveCooldown(ctx, llmdomain.CooldownQuery{
		Zone:        zone,
		Provider:    target.ProviderID,
		TokenDigest: digest,
		ModelID:     target.Model,
	}, e.now())
	if err != nil {
		slog.Warn("llm cooldown lookup failed", "provider", target.ProviderID, "error", err)
		return "", false
	}
	if active == nil {
		return "", false
	}
	return active.Kind, true
}

func (e *Engine) logFailureAttempt(ctx context.Context, req *preparedRequest, res *attemptResult) {
	if res.logged {
		return
	}
	res.logged = true
	if res.streamFailure != nil {
		e.logStreamFailure(ctx, req, res)
		return
	}
	if res.transport {
		e.logUnreportedFailure(ctx, req, res.rec, http.StatusBadGateway, llmdomain.FailureTransient)
		return
	}
	e.logUpstreamFailure(ctx, req, res.rec, res.response)
}

func (e *Engine) logStreamFailure(ctx context.Context, req *preparedRequest, res *attemptResult) {
	durationMs := e.now().Sub(res.rec.started).Milliseconds()
	entry := e.newLogEntry(req, res.rec, durationMs)
	entry.StatusCode = http.StatusOK
	entry.FailureClass = res.failure.Class
	entry.UpstreamRequestID = upstreamRequestID(res.response.Header)
	res.streamFailure.usage.applyTo(&entry)
	e.logAttempt(ctx, entry)
}

func (e *Engine) writeTerminalFailure(w http.ResponseWriter, r *http.Request, req *preparedRequest, res *attemptResult) {
	if res.streamFailure != nil {
		if !res.logged {
			res.logged = true
			e.logStreamFailure(r.Context(), req, res)
		}
		status, typ, message := streamTerminalError(res.streamFailure)
		writeAnthropicError(w, status, typ, message)
		return
	}
	if res.transport {
		if res.logged {
			writeTransportFailureResponse(w, r)
			return
		}
		res.logged = true
		e.handleTransportFailure(w, r, req, res.rec)
		return
	}
	e.writeUpstreamFailure(w, r, req, res)
}

func writeCooldownError(w http.ResponseWriter, kind llmdomain.CooldownKind) {
	status, typ, message := cooldownErrorMapping(kind)
	writeAnthropicError(w, status, typ, message)
}

func cooldownErrorMapping(kind llmdomain.CooldownKind) (int, string, string) {
	switch kind {
	case llmdomain.CooldownKindModelUnsupported:
		return http.StatusNotFound, errorTypeNotFound, "model not supported"
	case llmdomain.CooldownKindLapsed:
		return http.StatusUnauthorized, errorTypeAuthentication, "provider credential invalid"
	default:
		return http.StatusTooManyRequests, errorTypeRateLimit, "provider temporarily unavailable"
	}
}
