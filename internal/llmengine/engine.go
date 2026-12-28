// Package llmengine routes Anthropic-compatible requests across trust zones,
// streams upstream responses, records content-free attempt logs, and exposes
// health endpoints.
package llmengine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mfenderov/veronica/internal/httpkit"
	"github.com/mfenderov/veronica/internal/llmdomain"
)

const (
	defaultMaxBodyBytes int64 = 32 << 20
	statusClientClosed        = 499
	pathCountTokens           = "/v1/messages/count_tokens"
)

var errUpstreamResponseTooLarge = errors.New("upstream response too large")

// Config configures an Engine.
type Config struct {
	Version             string
	ConfigPath          string
	DefaultZone         llmdomain.Zone
	Zones               []llmdomain.Zone
	Providers           []llmdomain.Provider
	Aliases             map[llmdomain.Zone]map[string]Alias
	Logs                llmdomain.RequestLogStore
	ModelCache          llmdomain.ModelCacheStore
	Cooldowns           llmdomain.CooldownStore
	RuntimeState        llmdomain.RuntimeStateStore
	ProviderMetadata    llmdomain.ProviderMetadataStore
	Now                 func() time.Time
	MaxBodyBytes        int64
	TTFTTimeout         time.Duration
	MaxTransientRetries int
	IdleTimeout         time.Duration
	DrainGrace          time.Duration
	PreambleMaxEvents   int
	PreambleMaxBytes    int
	Readiness           func() Readiness
	ZoneTokens          llmdomain.ZoneTokenStore
	GatewayToken        string
	Loopback            bool
}

// Engine routes requests, forwards upstream responses, and records attempt logs.
type Engine struct {
	version             string
	configPath          string
	defaultZone         llmdomain.Zone
	zones               map[llmdomain.Zone]struct{}
	providers           map[string]llmdomain.Provider
	providerCounts      map[string]int
	aliases             map[llmdomain.Zone]map[string]Alias
	logs                llmdomain.RequestLogStore
	modelCache          llmdomain.ModelCacheStore
	cooldowns           llmdomain.CooldownStore
	runtimeState        llmdomain.RuntimeStateStore
	providerMetadata    llmdomain.ProviderMetadataStore
	metadataMu          sync.Mutex
	events              *eventHub
	now                 func() time.Time
	maxBodyBytes        int64
	ttftTimeout         time.Duration
	maxTransientRetries int
	idleTimeout         time.Duration
	drainGrace          time.Duration
	preambleMaxEvents   int
	preambleMaxBytes    int
	readinessFn         func() Readiness
	zoneTokens          llmdomain.ZoneTokenStore
	gatewayToken        string
	loopback            bool
	draining            atomic.Bool
	streams             *streamRegistry
}

// New validates cfg and builds an Engine.
func New(cfg Config) (*Engine, error) {
	if err := validateStores(cfg); err != nil {
		return nil, err
	}
	zones, err := buildZoneSet(cfg.Zones)
	if err != nil {
		return nil, err
	}
	providers, counts, err := buildProviderMap(cfg.Providers, zones)
	if err != nil {
		return nil, err
	}
	if err := validateAliases(cfg.Aliases, zones, providers); err != nil {
		return nil, err
	}
	return &Engine{
		version:             cfg.Version,
		configPath:          cfg.ConfigPath,
		defaultZone:         cfg.DefaultZone,
		zones:               zones,
		providers:           providers,
		providerCounts:      counts,
		aliases:             cfg.Aliases,
		logs:                cfg.Logs,
		modelCache:          cfg.ModelCache,
		cooldowns:           cfg.Cooldowns,
		runtimeState:        cfg.RuntimeState,
		providerMetadata:    cfg.ProviderMetadata,
		events:              newEventHub(),
		now:                 defaultNow(cfg.Now),
		maxBodyBytes:        defaultMaxBodyBytesValue(cfg.MaxBodyBytes),
		ttftTimeout:         ttftTimeoutOrDefault(cfg.TTFTTimeout),
		maxTransientRetries: maxTransientRetriesOrDefault(cfg.MaxTransientRetries),
		idleTimeout:         idleTimeoutOrDefault(cfg.IdleTimeout),
		drainGrace:          drainGraceOrDefault(cfg.DrainGrace),
		preambleMaxEvents:   preambleMaxEventsOrDefault(cfg.PreambleMaxEvents),
		preambleMaxBytes:    preambleMaxBytesOrDefault(cfg.PreambleMaxBytes),
		readinessFn:         cfg.Readiness,
		zoneTokens:          cfg.ZoneTokens,
		gatewayToken:        cfg.GatewayToken,
		loopback:            cfg.Loopback,
		streams:             newStreamRegistry(),
	}, nil
}

func validateStores(cfg Config) error {
	if cfg.Logs == nil {
		return errors.New("llmengine: Logs is required")
	}
	if cfg.ModelCache == nil {
		return errors.New("llmengine: ModelCache is required")
	}
	if cfg.MaxBodyBytes < 0 {
		return fmt.Errorf("llmengine: MaxBodyBytes must not be negative: %d", cfg.MaxBodyBytes)
	}
	return nil
}

func defaultNow(now func() time.Time) func() time.Time {
	if now == nil {
		return time.Now
	}
	return now
}

func defaultMaxBodyBytesValue(limit int64) int64 {
	if limit == 0 {
		return defaultMaxBodyBytes
	}
	return limit
}

// Handler returns the HTTP routes for the engine.
func (e *Engine) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", e.handleHealthz)
	mux.HandleFunc("GET /readyz", e.handleReadyz)
	mux.HandleFunc("POST /v1/messages", e.handleMessages)
	mux.HandleFunc("POST /z/{zone}/v1/messages", e.handleMessages)
	mux.HandleFunc("POST /v1/messages/count_tokens", e.handleCountTokens)
	mux.HandleFunc("POST /z/{zone}/v1/messages/count_tokens", e.handleCountTokens)
	mux.HandleFunc("GET /v1/models", e.handleModels)
	mux.HandleFunc("GET /z/{zone}/v1/models", e.handleModels)
	return mux
}

type preparedTarget struct {
	provider llmdomain.Provider
	target   Target
	body     []byte
}

type preparedRequest struct {
	zone      llmdomain.Zone
	requestID string
	path      string
	header    http.Header
	targets   []preparedTarget
}

func (p *preparedRequest) attemptRequest(spec preparedTarget, rec attemptRecord) llmdomain.AttemptRequest {
	return llmdomain.AttemptRequest{
		ProviderID:   spec.target.ProviderID,
		Model:        spec.target.Model,
		Zone:         p.zone,
		Method:       http.MethodPost,
		Path:         p.path,
		Header:       p.header.Clone(),
		Body:         spec.body,
		RequestID:    p.requestID,
		AttemptIndex: rec.index,
	}
}

func (e *Engine) prepareRequest(w http.ResponseWriter, r *http.Request, path string) (*preparedRequest, *apiError) {
	zone, apiErr := e.resolveZone(r)
	if apiErr != nil {
		return nil, apiErr
	}
	body, apiErr := e.readBody(w, r)
	if apiErr != nil {
		return nil, apiErr
	}
	parsed, apiErr := parseMessagesBody(body)
	if apiErr != nil {
		return nil, apiErr
	}
	targets, apiErr := e.resolveTargets(r.Context(), zone, parsed.model)
	if apiErr != nil {
		return nil, apiErr
	}
	preparedTargets, apiErr := buildPreparedTargets(parsed.fields, targets, e.providers)
	if apiErr != nil {
		return nil, apiErr
	}
	return &preparedRequest{
		zone:      zone,
		requestID: requestID(r),
		path:      path,
		header:    r.Header.Clone(),
		targets:   preparedTargets,
	}, nil
}

func buildPreparedTargets(fields map[string]json.RawMessage, targets []Target, providers map[string]llmdomain.Provider) ([]preparedTarget, *apiError) {
	out := make([]preparedTarget, 0, len(targets))
	for _, target := range targets {
		rewritten, err := rewriteModel(fields, target.Model)
		if err != nil {
			return nil, &apiError{
				status:  http.StatusBadRequest,
				kind:    errorTypeInvalidRequest,
				message: "invalid request body",
			}
		}
		out = append(out, preparedTarget{
			provider: providers[target.ProviderID],
			target:   target,
			body:     rewritten,
		})
	}
	return out, nil
}

func (e *Engine) handleMessages(w http.ResponseWriter, r *http.Request) {
	if e.rejectWhileDraining(w) {
		return
	}
	req, apiErr := e.prepareRequest(w, r, pathMessages)
	if apiErr != nil {
		writeAnthropicError(w, apiErr.status, apiErr.kind, apiErr.message)
		return
	}
	e.executeAttempts(w, r, req)
}

func responseBody(resp *llmdomain.UpstreamResponse) io.ReadCloser {
	if resp.Body == nil {
		return http.NoBody
	}
	return resp.Body
}

func (e *Engine) handleTransportFailure(w http.ResponseWriter, r *http.Request, req *preparedRequest, rec attemptRecord) {
	if r.Context().Err() != nil {
		e.logUnreportedFailure(r.Context(), req, rec, statusClientClosed, llmdomain.FailureClientCanceled)
		return
	}
	e.logUnreportedFailure(r.Context(), req, rec, http.StatusBadGateway, llmdomain.FailureTransient)
	writeTransportFailureResponse(w, r)
}

func writeTransportFailureResponse(w http.ResponseWriter, r *http.Request) {
	if r.Context().Err() != nil {
		return
	}
	writeAnthropicError(w, http.StatusBadGateway, errorTypeAPI, "upstream request failed")
}

func (e *Engine) logUnreportedFailure(ctx context.Context, req *preparedRequest, rec attemptRecord, status int, class llmdomain.FailureClass) {
	durationMs := e.now().Sub(rec.started).Milliseconds()
	entry := e.newLogEntry(req, rec, durationMs)
	entry.StatusCode = status
	entry.FailureClass = class
	entry.InputUnreported = true
	entry.OutputUnreported = true
	e.logAttempt(ctx, entry)
}

func (e *Engine) writeBoundedReadFailure(w http.ResponseWriter, r *http.Request, req *preparedRequest, rec attemptRecord, err error) {
	if errors.Is(err, errUpstreamResponseTooLarge) {
		e.logUnreportedFailure(r.Context(), req, rec, http.StatusBadGateway, llmdomain.FailureTransient)
		writeAnthropicError(w, http.StatusBadGateway, errorTypeAPI, "upstream response too large")
		return
	}
	e.handleTransportFailure(w, r, req, rec)
}

func writeBoundedReadFailureResponse(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errUpstreamResponseTooLarge) {
		writeAnthropicError(w, http.StatusBadGateway, errorTypeAPI, "upstream response too large")
		return
	}
	writeTransportFailureResponse(w, r)
}

func readBoundedBody(body io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errUpstreamResponseTooLarge
	}
	return data, nil
}

func (e *Engine) newLogEntry(req *preparedRequest, rec attemptRecord, durationMs int64) llmdomain.RequestLog {
	return llmdomain.RequestLog{
		RequestID:    req.requestID,
		AttemptIndex: rec.index,
		FallbackFrom: rec.fallbackFrom,
		Timestamp:    rec.started,
		Zone:         req.zone,
		Provider:     rec.providerID,
		Model:        rec.model,
		DurationMs:   durationMs,
		TTFTMs:       durationMs,
	}
}

func (e *Engine) logAttempt(ctx context.Context, entry llmdomain.RequestLog) {
	if err := e.logs.InsertRequestLog(context.WithoutCancel(ctx), entry); err != nil {
		slog.Error("llm request log write failed", "error", err)
	}
	e.events.publish(llmdomain.RequestEventFromLog(entry))
}

func (e *Engine) writeUpstreamFailure(w http.ResponseWriter, r *http.Request, req *preparedRequest, res *attemptResult) {
	responseBodyBytes, err := readBoundedBody(res.body, e.maxBodyBytes)
	if err != nil {
		e.writeTerminalReadFailure(w, r, req, res, err)
		return
	}
	writeUpstreamFailureResponse(w, res.response, responseBodyBytes)
	e.logTerminalUpstreamFailure(r.Context(), req, res)
}

func (e *Engine) writeTerminalReadFailure(w http.ResponseWriter, r *http.Request, req *preparedRequest, res *attemptResult, err error) {
	if res.logged {
		writeBoundedReadFailureResponse(w, r, err)
		return
	}
	res.logged = true
	e.writeBoundedReadFailure(w, r, req, res.rec, err)
}

func writeUpstreamFailureResponse(w http.ResponseWriter, resp *llmdomain.UpstreamResponse, responseBodyBytes []byte) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	if retryAfter := resp.Header.Get("Retry-After"); retryAfter != "" {
		w.Header().Set("Retry-After", httpkit.SanitizeHeaderValue(retryAfter))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	if isNonEmptyJSON(responseBodyBytes) {
		_, _ = w.Write(responseBodyBytes)
	} else {
		_, _ = w.Write(anthropicErrorJSON(failureErrorType(resp.Failure.Class), "upstream error"))
	}
}

func (e *Engine) logTerminalUpstreamFailure(ctx context.Context, req *preparedRequest, res *attemptResult) {
	if res.logged {
		return
	}
	res.logged = true
	e.logUpstreamFailure(ctx, req, res.rec, res.response)
}

func (e *Engine) logUpstreamFailure(ctx context.Context, req *preparedRequest, rec attemptRecord, resp *llmdomain.UpstreamResponse) {
	durationMs := e.now().Sub(rec.started).Milliseconds()
	entry := e.newLogEntry(req, rec, durationMs)
	entry.StatusCode = resp.StatusCode
	entry.FailureClass = resp.Failure.Class
	entry.UpstreamRequestID = upstreamRequestID(resp.Header)
	entry.InputUnreported = true
	entry.OutputUnreported = true
	e.logAttempt(ctx, entry)
}

func isNonEmptyJSON(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	return len(trimmed) > 0 && json.Valid(trimmed)
}

func upstreamRequestID(header http.Header) string {
	if id := header.Get("X-Request-Id"); id != "" {
		return id
	}
	return header.Get("Request-Id")
}

func (e *Engine) writeUpstreamSuccess(w http.ResponseWriter, r *http.Request, req *preparedRequest, rec attemptRecord, resp *llmdomain.UpstreamResponse, body io.ReadCloser) {
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Content-Type", contentType)
	e.writeBufferedResponse(w, r, req, rec, body)
}

func (e *Engine) writeBufferedResponse(w http.ResponseWriter, r *http.Request, req *preparedRequest, rec attemptRecord, body io.ReadCloser) {
	responseBodyBytes, err := readBoundedBody(body, e.maxBodyBytes)
	if err != nil {
		e.writeBoundedReadFailure(w, r, req, rec, err)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(responseBodyBytes)
	durationMs := e.now().Sub(rec.started).Milliseconds()
	entry := e.newLogEntry(req, rec, durationMs)
	entry.StatusCode = http.StatusOK
	usage := parseUsageJSON(responseBodyBytes)
	usage.applyTo(&entry)
	e.logAttempt(r.Context(), entry)
}

func (e *Engine) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	if e.rejectWhileDraining(w) {
		return
	}
	req, apiErr := e.prepareRequest(w, r, pathCountTokens)
	if apiErr != nil {
		writeAnthropicError(w, apiErr.status, apiErr.kind, apiErr.message)
		return
	}
	primary := req.targets[0]
	handler, ok := primary.provider.(llmdomain.CountTokensHandler)
	if !ok {
		writeAnthropicError(w, http.StatusNotImplemented, errorTypeAPI, "count_tokens not supported")
		return
	}
	body, err := handler.CountTokens(r.Context(), primary.body)
	if err != nil {
		writeAnthropicError(w, http.StatusBadGateway, errorTypeAPI, "upstream request failed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

type modelRow struct {
	Type        string `json:"type"`
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
}

type modelListResponse struct {
	Data    []modelRow `json:"data"`
	HasMore bool       `json:"has_more"`
}

func (e *Engine) handleModels(w http.ResponseWriter, r *http.Request) {
	zone, apiErr := e.resolveZone(r)
	if apiErr != nil {
		writeAnthropicError(w, apiErr.status, apiErr.kind, apiErr.message)
		return
	}
	ctx := r.Context()
	rows := make([]modelRow, 0)
	for _, provider := range e.providersInZone(zone) {
		if !e.providerEnabled(ctx, provider.ID()) {
			continue
		}
		entries, err := e.loadModels(ctx, provider)
		if err != nil {
			writeAnthropicError(w, http.StatusBadGateway, errorTypeAPI, "upstream request failed")
			return
		}
		rows = appendProviderModels(rows, provider.ID(), e.enabledModelEntries(ctx, provider.ID(), entries))
	}
	rows = append(rows, e.aliasRows(ctx, zone)...)
	payload, _ := json.Marshal(modelListResponse{Data: rows, HasMore: false})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

func appendProviderModels(rows []modelRow, providerID string, entries []llmdomain.ModelCacheEntry) []modelRow {
	for _, entry := range entries {
		rows = append(rows, modelRow{
			Type:        "model",
			ID:          providerID + "/" + entry.ModelID,
			DisplayName: displayNameOrDefault(entry.DisplayName, entry.ModelID),
		})
	}
	return rows
}

func (e *Engine) providersInZone(zone llmdomain.Zone) []llmdomain.Provider {
	providers := make([]llmdomain.Provider, 0)
	for _, provider := range e.providers {
		if provider.Zone() == zone {
			providers = append(providers, provider)
		}
	}
	slices.SortFunc(providers, func(a, b llmdomain.Provider) int {
		return strings.Compare(a.ID(), b.ID())
	})
	return providers
}

func (e *Engine) loadModels(ctx context.Context, provider llmdomain.Provider) ([]llmdomain.ModelCacheEntry, error) {
	cached, err := e.modelCache.ListModelCache(ctx, provider.ID())
	if err != nil {
		return nil, err
	}
	if len(cached) > 0 {
		return cached, nil
	}
	lister, ok := provider.(llmdomain.ModelsLister)
	if !ok {
		return nil, nil
	}
	models, err := lister.ListModels(ctx)
	if err != nil {
		return nil, err
	}
	entries := make([]llmdomain.ModelCacheEntry, 0, len(models))
	fetchedAt := e.now()
	for _, model := range models {
		entries = append(entries, llmdomain.ModelCacheEntry{
			Provider:    provider.ID(),
			ModelID:     model.ID,
			DisplayName: model.DisplayName,
			FetchedAt:   fetchedAt,
		})
	}
	if err := e.modelCache.ReplaceModelCache(ctx, provider.ID(), entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func (e *Engine) aliasRows(ctx context.Context, zone llmdomain.Zone) []modelRow {
	zoneAliases := e.aliases[zone]
	if len(zoneAliases) == 0 {
		return nil
	}
	names := slices.Sorted(maps.Keys(zoneAliases))
	rows := make([]modelRow, 0, len(names))
	for _, name := range names {
		alias := zoneAliases[name]
		if !e.aliasHasEnabledTarget(ctx, alias) {
			continue
		}
		target := alias.Target.ProviderID + "/" + alias.Target.Model
		rows = append(rows, modelRow{
			Type:        "model",
			ID:          name,
			DisplayName: name + " -> " + target,
		})
	}
	return rows
}

func (e *Engine) aliasHasEnabledTarget(ctx context.Context, alias Alias) bool {
	for _, target := range aliasTargets(alias) {
		if e.targetEnabled(ctx, target) {
			return true
		}
	}
	return false
}
