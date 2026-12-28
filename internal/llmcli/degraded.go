package llmcli

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/mfenderov/veronica/internal/llmengine"
)

const (
	degradedContentType  = "application/json"
	degradedHealthzBody  = `{"status":"ok"}`
	degradedControlBody  = `{"error":"llm unavailable"}`
	degradedNotFoundBody = `{"error":"not found"}`
	degradedLLMErrorBody = `{"type":"error","error":{"type":"api_error","message":"llm unavailable"}}`
)

// DegradedHandler returns the fail-closed LLM handler used when startup fails.
func DegradedHandler(version string) http.Handler {
	readinessBody, _ := json.Marshal(llmengine.Readiness{
		Version:         version,
		LLM:             "degraded",
		KeyStore:        "error",
		DB:              "error",
		ProvidersByZone: map[string]int{},
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/healthz":
			writeDegradedJSON(w, http.StatusOK, []byte(degradedHealthzBody), false)
		case r.URL.Path == "/readyz":
			writeDegradedJSON(w, http.StatusServiceUnavailable, readinessBody, true)
		case strings.HasPrefix(r.URL.Path, "/control/v1/"):
			writeDegradedJSON(w, http.StatusServiceUnavailable, []byte(degradedControlBody), true)
		case isDegradedInferencePath(r.URL.Path):
			writeDegradedJSON(w, http.StatusServiceUnavailable, []byte(degradedLLMErrorBody), true)
		default:
			writeDegradedJSON(w, http.StatusNotFound, []byte(degradedNotFoundBody), false)
		}
	})
}

func isDegradedInferencePath(path string) bool {
	return strings.HasPrefix(path, "/v1/") || strings.HasPrefix(path, "/z/")
}

func writeDegradedJSON(w http.ResponseWriter, status int, body []byte, noStore bool) {
	w.Header().Set("Content-Type", degradedContentType)
	if noStore {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
