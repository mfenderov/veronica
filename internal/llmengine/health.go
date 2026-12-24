package llmengine

import (
	"encoding/json"
	"maps"
	"net/http"
)

// Readiness is the health snapshot served by /readyz.
type Readiness struct {
	Version          string         `json:"version"`
	LLM              string         `json:"llm"`
	KeyStore         string         `json:"keystore"`
	DB               string         `json:"db"`
	LogWriteFailures uint64         `json:"log_write_failures"`
	ProvidersByZone  map[string]int `json:"providers_by_zone"`
}

// Readiness returns the configured readiness snapshot or the default healthy one.
func (e *Engine) Readiness() Readiness {
	if e.readinessFn != nil {
		return e.readinessFn()
	}
	counts := make(map[string]int, len(e.providerCounts))
	maps.Copy(counts, e.providerCounts)
	return Readiness{
		Version:          e.version,
		LLM:              "ok",
		KeyStore:         "unlocked",
		DB:               "ok",
		LogWriteFailures: e.logs.LogWriteFailures(),
		ProvidersByZone:  counts,
	}
}

func (e *Engine) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if apiErr := e.checkHealthAuth(r); apiErr != nil {
		writeAnthropicError(w, apiErr.status, apiErr.kind, apiErr.message)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (e *Engine) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if apiErr := e.checkHealthAuth(r); apiErr != nil {
		writeAnthropicError(w, apiErr.status, apiErr.kind, apiErr.message)
		return
	}
	readiness := e.Readiness()
	status := http.StatusOK
	if readiness.LLM != "ok" || readiness.DB != "ok" {
		status = http.StatusServiceUnavailable
	}
	body, _ := json.Marshal(readiness)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (e *Engine) checkHealthAuth(r *http.Request) *apiError {
	if e.loopback {
		return nil
	}
	cred := extractAuthCredential(r)
	if cred.malformed {
		return authenticationError("invalid authentication token")
	}
	if cred.value == "" {
		return authenticationError("authentication required")
	}
	if !e.matchesGatewayToken(cred) {
		return authenticationError("invalid authentication token")
	}
	return nil
}
