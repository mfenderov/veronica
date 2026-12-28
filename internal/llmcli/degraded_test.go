package llmcli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mfenderov/veronica/internal/llmengine"
)

func TestDegradedHandlerStatusesAndBodies(t *testing.T) {
	t.Parallel()
	const version = "v9.9.9-degraded"
	handler := DegradedHandler(version)

	t.Run("healthz", func(t *testing.T) {
		rec := serveDegradedRequest(t, handler, http.MethodGet, "/healthz")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		if got := rec.Body.String(); got != `{"status":"ok"}` {
			t.Errorf("body = %q, want %q", got, `{"status":"ok"}`)
		}
		post := serveDegradedRequest(t, handler, http.MethodPost, "/healthz")
		if post.Code != http.StatusOK {
			t.Errorf("POST /healthz status = %d, want 200", post.Code)
		}
	})

	t.Run("readyz", func(t *testing.T) {
		rec := serveDegradedRequest(t, handler, http.MethodGet, "/readyz")
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		if got := rec.Header().Get("X-Accel-Buffering"); got != "no" {
			t.Errorf("X-Accel-Buffering = %q, want no", got)
		}
		var readiness llmengine.Readiness
		if err := json.Unmarshal(rec.Body.Bytes(), &readiness); err != nil {
			t.Fatalf("decode readiness: %v (body=%s)", err, rec.Body.String())
		}
		if readiness.Version != version || readiness.LLM != "degraded" || readiness.KeyStore != "error" ||
			readiness.DB != "error" || readiness.LogWriteFailures != 0 {
			t.Errorf("readiness = %+v", readiness)
		}
		if readiness.ProvidersByZone == nil || len(readiness.ProvidersByZone) != 0 {
			t.Errorf("ProvidersByZone = %#v, want empty map", readiness.ProvidersByZone)
		}
		if !strings.Contains(rec.Body.String(), `"providers_by_zone":{}`) {
			t.Errorf("readyz body = %s, want empty providers_by_zone object", rec.Body.String())
		}
	})

	t.Run("control", func(t *testing.T) {
		rec := serveDegradedRequest(t, handler, http.MethodGet, "/control/v1/status")
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		if got := rec.Header().Get("X-Accel-Buffering"); got != "no" {
			t.Errorf("X-Accel-Buffering = %q, want no", got)
		}
		if got := rec.Body.String(); got != `{"error":"llm unavailable"}` {
			t.Errorf("body = %q, want %q", got, `{"error":"llm unavailable"}`)
		}
	})

	t.Run("inference", func(t *testing.T) {
		for _, path := range []string{
			"/v1/messages",
			"/v1/models",
			"/z/work/v1/messages",
			"/z/personal/v1/messages/count_tokens",
		} {
			rec := serveDegradedRequest(t, handler, http.MethodPost, path)
			if rec.Code != http.StatusServiceUnavailable {
				t.Errorf("%s status = %d, want 503", path, rec.Code)
				continue
			}
			if got := rec.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("%s Content-Type = %q, want application/json", path, got)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("%s Cache-Control = %q, want no-store", path, got)
			}
			if got := rec.Header().Get("X-Accel-Buffering"); got != "no" {
				t.Errorf("%s X-Accel-Buffering = %q, want no", path, got)
			}
			var payload struct {
				Type  string `json:"type"`
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Errorf("%s decode body: %v (body=%s)", path, err, rec.Body.String())
				continue
			}
			if payload.Type != "error" || payload.Error.Type != "api_error" || payload.Error.Message != "llm unavailable" {
				t.Errorf("%s payload = %+v, want api_error llm unavailable", path, payload)
			}
		}
	})

	t.Run("not found", func(t *testing.T) {
		for _, path := range []string{"/", "/unknown", "/mcp", "/healthz/extra"} {
			rec := serveDegradedRequest(t, handler, http.MethodGet, path)
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s status = %d, want 404", path, rec.Code)
				continue
			}
			if got := rec.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("%s Content-Type = %q, want application/json", path, got)
			}
			if got := rec.Body.String(); got != `{"error":"not found"}` {
				t.Errorf("%s body = %q, want %q", path, got, `{"error":"not found"}`)
			}
		}
	})

	t.Run("no secrets", func(t *testing.T) {
		const secretValue = "sk-degraded-secret-marker"
		for _, path := range []string{"/healthz", "/readyz", "/control/v1/status", "/v1/messages", "/z/work/v1/messages", "/unknown"} {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
			req.Header.Set("Authorization", "Bearer "+secretValue)
			req.Header.Set("X-Api-Key", secretValue)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if strings.Contains(rec.Body.String(), secretValue) {
				t.Errorf("%s body leaked secret: %s", path, rec.Body.String())
			}
			for name, values := range rec.Header() {
				for _, value := range values {
					if strings.Contains(value, secretValue) {
						t.Errorf("%s header %s leaked secret: %s", path, name, value)
					}
				}
			}
		}
	})
}

func serveDegradedRequest(t *testing.T, handler http.Handler, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, target, http.NoBody)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}
