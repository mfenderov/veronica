// Package llmcontrol serves the authenticated /control/v1 HTTP and SSE API.
package llmcontrol

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const (
	defaultHeartbeat    = 15 * time.Second
	maxBodyBytes        = 64 << 10
	defaultRequestLimit = 50
	minRequestLimit     = 1
	maxRequestLimit     = 500

	errUnauthorized            = "unauthorized"
	errMethodNotAllowed        = "method not allowed"
	errNotFound                = "not found"
	errInvalidRequest          = "invalid request"
	errInternalError           = "internal error"
	errEventStreamUnavailable  = "event stream unavailable"
	errCopilotLoginUnavailable = "copilot login unavailable"
	errCopilotLoginStartFailed = "copilot login start failed"
	errCopilotLoginFailed      = "copilot login failed"
	errLimitRange              = "limit must be between 1 and 500"
)

var (
	errMissingToken   = errors.New("llmcontrol: control token is required")
	errMissingRead    = errors.New("llmcontrol: read service is required")
	errMissingControl = errors.New("llmcontrol: control service is required")
	errMissingEvents  = errors.New("llmcontrol: event stream is required")
)

// Config configures the authenticated control API handler.
type Config struct {
	Read      llmdomain.ReadService
	Control   llmdomain.ControlService
	Auth      llmdomain.AuthFlowService // optional; nil -> login endpoints return 503
	Events    llmdomain.EventStream
	Token     string        // required control bearer token
	Heartbeat time.Duration // default 15s for /events comments
	Now       func() time.Time
	Context   context.Context //nolint:containedctx // Optional shutdown context for long-lived SSE handlers.
}

type handler struct {
	read      llmdomain.ReadService
	control   llmdomain.ControlService
	auth      llmdomain.AuthFlowService
	events    llmdomain.EventStream
	token     string
	heartbeat time.Duration
	now       func() time.Time
	ctx       context.Context //nolint:containedctx // Per-request SSE streams derive from this shutdown context.
	mux       *http.ServeMux
}

// New builds the authenticated /control/v1 handler.
func New(cfg Config) (http.Handler, error) {
	if cfg.Token == "" {
		return nil, errMissingToken
	}
	if cfg.Read == nil {
		return nil, errMissingRead
	}
	if cfg.Control == nil {
		return nil, errMissingControl
	}
	if cfg.Events == nil {
		return nil, errMissingEvents
	}
	if cfg.Heartbeat <= 0 {
		cfg.Heartbeat = defaultHeartbeat
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	h := &handler{
		read:      cfg.Read,
		control:   cfg.Control,
		auth:      cfg.Auth,
		events:    cfg.Events,
		token:     cfg.Token,
		heartbeat: cfg.Heartbeat,
		now:       cfg.Now,
		ctx:       cfg.Context,
		mux:       http.NewServeMux(),
	}
	h.routes()
	return h, nil
}

func (h *handler) routes() {
	h.mux.HandleFunc("/control/v1/status", h.handleStatus)
	h.mux.HandleFunc("/control/v1/providers", h.handleProviders)
	h.mux.HandleFunc("/control/v1/models", h.handleModels)
	h.mux.HandleFunc("/control/v1/zones", h.handleZones)
	h.mux.HandleFunc("/control/v1/requests", h.handleRequests)
	h.mux.HandleFunc("/control/v1/doctor", h.handleDoctor)
	h.mux.HandleFunc("/control/v1/events", h.handleEvents)
	h.mux.HandleFunc("/control/v1/providers/{id}/toggle", h.handleToggleProvider)
	h.mux.HandleFunc("/control/v1/providers/{id}/metadata", h.handleUpdateProviderMetadata)
	h.mux.HandleFunc("/control/v1/models/toggle", h.handleToggleModel)
	h.mux.HandleFunc("/control/v1/cooldowns/clear", h.handleClearCooldown)
	h.mux.HandleFunc("/control/v1/login/copilot/start", h.handleCopilotStart)
	h.mux.HandleFunc("/control/v1/login/copilot/poll", h.handleCopilotPoll)
	h.mux.HandleFunc("/", h.handleNotFound)
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeError(w, http.StatusUnauthorized, errUnauthorized)
		return
	}
	h.mux.ServeHTTP(w, r)
}

func (h *handler) authorized(r *http.Request) bool {
	parts := strings.Split(r.Header.Get("Authorization"), " ")
	return len(parts) == 2 &&
		strings.EqualFold(parts[0], "Bearer") &&
		subtle.ConstantTimeCompare([]byte(parts[1]), []byte(h.token)) == 1
}

func requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	writeError(w, http.StatusMethodNotAllowed, errMethodNotAllowed)
	return false
}

type errorResponse struct {
	Error string `json:"error"`
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, errorResponse{Error: message})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	payload, err := json.Marshal(value)
	if err != nil {
		status = http.StatusInternalServerError
		payload = []byte(`{"error":"internal error"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

func nonNilSlice[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

func normalizeZones(zones []llmdomain.ZoneSummary) []llmdomain.ZoneSummary {
	out := make([]llmdomain.ZoneSummary, len(zones))
	for i, zone := range zones {
		zone.Providers = nonNilSlice(zone.Providers)
		zone.Aliases = nonNilSlice(zone.Aliases)
		out[i] = zone
	}
	return out
}

func (h *handler) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	snapshot, err := h.read.Status(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	snapshot.Zones = normalizeZones(snapshot.Zones)
	writeJSON(w, http.StatusOK, snapshot)
}

func (h *handler) handleProviders(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	providers, err := h.read.ListProviders(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, nonNilSlice(providers))
}

func (h *handler) handleModels(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	models, err := h.read.ListModels(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, nonNilSlice(models))
}

func (h *handler) handleZones(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	zones, err := h.read.ListZones(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, normalizeZones(zones))
}

func (h *handler) handleRequests(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	limit, ok := parseLimit(r.URL.Query().Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, errLimitRange)
		return
	}
	requests, err := h.read.RecentRequests(r.Context(), limit)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, nonNilSlice(requests))
}

func parseLimit(raw string) (int, bool) {
	if raw == "" {
		return defaultRequestLimit, true
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < minRequestLimit || limit > maxRequestLimit {
		return 0, false
	}
	return limit, true
}

func (h *handler) handleDoctor(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	report, err := h.read.Doctor(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	normalizeDoctor(&report)
	writeJSON(w, http.StatusOK, report)
}

func normalizeDoctor(report *llmdomain.DoctorReport) {
	report.Zones = normalizeZones(report.Zones)
	report.Providers = nonNilSlice(report.Providers)
	report.ActiveCooldowns = nonNilSlice(report.ActiveCooldowns)
	report.Checks = nonNilSlice(report.Checks)
}

func (h *handler) handleEvents(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, errInternalError)
		return
	}
	streamCtx, cancelStream := h.streamContext(r.Context())
	defer cancelStream()
	events, err := h.events.SubscribeEvents(streamCtx)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, errEventStreamUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte(": connected\n\n")); err != nil {
		return
	}
	flusher.Flush()
	h.streamEvents(streamCtx, w, flusher, events)
}

func (h *handler) streamContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	if h.ctx == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(h.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func (h *handler) streamEvents(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, events <-chan llmdomain.RequestEvent) {
	ticker := time.NewTicker(h.heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-events:
			if !ok {
				return
			}
			if !writeEventFrame(w, flusher, event) {
				return
			}
		case <-ticker.C:
			if !writeSSEFrame(w, flusher, []byte(": ping\n\n")) {
				return
			}
		}
	}
}

func writeEventFrame(w http.ResponseWriter, flusher http.Flusher, event llmdomain.RequestEvent) bool {
	payload, err := json.Marshal(event)
	if err != nil {
		return true
	}
	frame := make([]byte, 0, len(payload)+8)
	frame = append(frame, "data: "...)
	frame = append(frame, payload...)
	frame = append(frame, '\n', '\n')
	return writeSSEFrame(w, flusher, frame)
}

func writeSSEFrame(w http.ResponseWriter, flusher http.Flusher, frame []byte) bool {
	if _, err := w.Write(frame); err != nil {
		return false
	}
	flusher.Flush()
	return true
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		return false
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return false
	}
	return true
}

func sentinelStatus(err error) (int, string, bool) {
	switch {
	case errors.Is(err, llmdomain.ErrProviderNotFound):
		return http.StatusNotFound, "provider not found", true
	case errors.Is(err, llmdomain.ErrModelNotFound):
		return http.StatusNotFound, "model not found", true
	case errors.Is(err, llmdomain.ErrCopilotLoginUnsupported):
		return http.StatusNotFound, "copilot login unsupported", true
	case errors.Is(err, llmdomain.ErrInvalidControlRequest):
		return http.StatusBadRequest, errInvalidRequest, true
	default:
		return 0, "", false
	}
}

func writeServiceError(w http.ResponseWriter, err error) {
	if status, message, ok := sentinelStatus(err); ok {
		writeError(w, status, message)
		return
	}
	writeError(w, http.StatusInternalServerError, errInternalError)
}

func writeAuthFlowError(w http.ResponseWriter, err error, upstreamMessage string) {
	if status, message, ok := sentinelStatus(err); ok {
		writeError(w, status, message)
		return
	}
	writeError(w, http.StatusBadGateway, upstreamMessage)
}

func (h *handler) handleToggleProvider(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req llmdomain.ToggleProviderRequest
	if !decodeJSON(w, r, &req) {
		writeError(w, http.StatusBadRequest, errInvalidRequest)
		return
	}
	summary, err := h.control.ToggleProvider(r.Context(), r.PathValue("id"), req.Enabled)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (h *handler) handleUpdateProviderMetadata(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var update llmdomain.ProviderMetadataUpdate
	if !decodeJSON(w, r, &update) {
		writeError(w, http.StatusBadRequest, errInvalidRequest)
		return
	}
	metadata, err := h.control.UpdateProviderMetadata(r.Context(), r.PathValue("id"), update)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, metadata)
}

func (h *handler) handleToggleModel(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req llmdomain.ToggleModelRequest
	if !decodeJSON(w, r, &req) || req.Provider == "" || req.Model == "" {
		writeError(w, http.StatusBadRequest, errInvalidRequest)
		return
	}
	summary, err := h.control.ToggleModel(r.Context(), req.Provider, req.Model, req.Enabled)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (h *handler) handleClearCooldown(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req llmdomain.ClearCooldownRequest
	if !decodeJSON(w, r, &req) {
		writeError(w, http.StatusBadRequest, errInvalidRequest)
		return
	}
	cleared, err := h.control.ClearCooldown(r.Context(), req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, llmdomain.ClearCooldownResponse{Cleared: cleared})
}

func (h *handler) handleCopilotStart(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if h.auth == nil {
		writeError(w, http.StatusServiceUnavailable, errCopilotLoginUnavailable)
		return
	}
	var req llmdomain.CopilotLoginStartRequest
	if !decodeJSON(w, r, &req) || req.Provider == "" {
		writeError(w, http.StatusBadRequest, errInvalidRequest)
		return
	}
	start, err := h.auth.StartCopilotLogin(r.Context(), req.Provider)
	if err != nil {
		writeAuthFlowError(w, err, errCopilotLoginStartFailed)
		return
	}
	writeJSON(w, http.StatusOK, start)
}

func (h *handler) handleCopilotPoll(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if h.auth == nil {
		writeError(w, http.StatusServiceUnavailable, errCopilotLoginUnavailable)
		return
	}
	var req llmdomain.CopilotLoginPollRequest
	if !decodeJSON(w, r, &req) || req.Provider == "" || req.DeviceCode == "" {
		writeError(w, http.StatusBadRequest, errInvalidRequest)
		return
	}
	poll, err := h.auth.PollCopilotLogin(r.Context(), req.Provider, req.DeviceCode)
	if err != nil {
		writeAuthFlowError(w, err, errCopilotLoginFailed)
		return
	}
	writeJSON(w, http.StatusOK, poll)
}

func (h *handler) handleNotFound(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotFound, errNotFound)
}
