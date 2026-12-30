package llmengine

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

func TestRewriteModelPreservesFields(t *testing.T) {
	t.Parallel()

	fields := map[string]json.RawMessage{
		"model":      json.RawMessage(`"hf/Smart"`),
		"max_tokens": json.RawMessage(`5`),
		"messages":   json.RawMessage(`[{"role":"user","content":"hi"}]`),
	}
	encoded, err := rewriteModel(fields, "Smart")
	if err != nil {
		t.Fatalf("rewriteModel() error = %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("rewritten body is not JSON: %v", err)
	}
	if string(decoded["model"]) != `"Smart"` {
		t.Errorf("model = %s, want \"Smart\"", decoded["model"])
	}
	if string(decoded["max_tokens"]) != `5` {
		t.Errorf("max_tokens = %s, want 5", decoded["max_tokens"])
	}
	var messages []map[string]string
	if err := json.Unmarshal(decoded["messages"], &messages); err != nil {
		t.Fatalf("messages is not JSON: %v", err)
	}
	if len(messages) != 1 || messages[0]["role"] != "user" || messages[0]["content"] != "hi" {
		t.Errorf("messages = %+v, want user hi", messages)
	}

	if _, err := rewriteModel(map[string]json.RawMessage{"bad": json.RawMessage(`{`)}, "Smart"); err == nil {
		t.Fatal("rewriteModel() with invalid raw field error = nil, want error")
	}
}

func TestRequestID(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodPost, "/z/work/v1/messages", http.NoBody)
	req.Header.Set("X-Request-Id", "incoming-id")
	if got := requestID(req); got != "incoming-id" {
		t.Fatalf("requestID() = %q, want incoming-id", got)
	}

	req2 := httptest.NewRequest(http.MethodPost, "/z/work/v1/messages", http.NoBody)
	req2.Header.Set("Request-Id", "ignored-header")
	generated := requestID(req2)
	if !strings.HasPrefix(generated, "req_") || len(generated) != len("req_")+32 {
		t.Fatalf("requestID() = %q, want req_ prefix plus 32 hex chars", generated)
	}
	if _, err := hex.DecodeString(strings.TrimPrefix(generated, "req_")); err != nil {
		t.Fatalf("requestID() = %q, want valid hex: %v", generated, err)
	}
	if other := requestID(req2); other == generated {
		t.Fatalf("requestID() repeated %q, want distinct IDs", other)
	}
}

func TestWriteAnthropicError(t *testing.T) {
	t.Parallel()

	recorder := httptest.NewRecorder()
	writeAnthropicError(recorder, http.StatusBadRequest, "invalid_request_error", "bad \"quote\"\nline")
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
	if ct := recorder.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	var payload struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if payload.Type != "error" || payload.Error.Type != "invalid_request_error" || payload.Error.Message != "bad \"quote\"\nline" {
		t.Fatalf("payload = %+v", payload)
	}
}

func TestFailureErrorTypes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		class llmdomain.FailureClass
		want  string
	}{
		{llmdomain.FailureCallerFault, "invalid_request_error"},
		{llmdomain.FailureAuthInvalid, "authentication_error"},
		{llmdomain.FailureRateLimit, "rate_limit_error"},
		{llmdomain.FailureTransient, "api_error"},
		{llmdomain.FailureAuthExpired, "api_error"},
		{llmdomain.FailureModelUnsupported, "api_error"},
		{llmdomain.FailureRestricted, "api_error"},
		{llmdomain.FailureStreamTruncated, "api_error"},
		{llmdomain.FailureIdleTimeout, "api_error"},
		{llmdomain.FailureClientCanceled, "api_error"},
		{llmdomain.FailureClass("unknown"), "api_error"},
	}
	for _, tc := range tests {
		if got := failureErrorType(tc.class); got != tc.want {
			t.Errorf("failureErrorType(%q) = %q, want %q", tc.class, got, tc.want)
		}
	}
}

func TestUpstreamRequestID(t *testing.T) {
	t.Parallel()

	if got := upstreamRequestID(http.Header{"X-Request-Id": {"x-id"}, "Request-Id": {"fallback"}}); got != "x-id" {
		t.Errorf("upstreamRequestID(X-Request-Id) = %q, want x-id", got)
	}
	if got := upstreamRequestID(http.Header{"Request-Id": {"fallback"}}); got != "fallback" {
		t.Errorf("upstreamRequestID(Request-Id) = %q, want fallback", got)
	}
	if got := upstreamRequestID(nil); got != "" {
		t.Errorf("upstreamRequestID(nil) = %q, want empty", got)
	}
}

func TestParseMessagesBody(t *testing.T) {
	t.Parallel()

	parsed, apiErr := parseMessagesBody([]byte(`{"model":"hf/Smart","messages":[]}`))
	if apiErr != nil {
		t.Fatalf("parseMessagesBody() error = %+v, want nil", apiErr)
	}
	if parsed.model != "hf/Smart" {
		t.Errorf("model = %q, want hf/Smart", parsed.model)
	}
	if _, ok := parsed.fields["messages"]; !ok {
		t.Error("parsed fields missing messages")
	}

	badBodies := []string{
		`not json`,
		`{}`,
		`[]`,
		`null`,
		`{"model":""}`,
		`{"model":123}`,
		`{"model":null}`,
		`{"model":{}}`,
	}
	for _, body := range badBodies {
		if _, apiErr := parseMessagesBody([]byte(body)); apiErr == nil {
			t.Fatalf("parseMessagesBody(%s) error = nil, want 400", body)
		} else if apiErr.status != http.StatusBadRequest || apiErr.kind != "invalid_request_error" ||
			apiErr.message != "request body must contain a model string" {
			t.Fatalf("parseMessagesBody(%s) error = %+v", body, apiErr)
		}
	}
}

func TestIsEventStream(t *testing.T) {
	t.Parallel()

	if !isEventStream("text/event-stream") || !isEventStream("Text/Event-Stream; charset=utf-8") {
		t.Error("expected event stream content types to match")
	}
	if isEventStream("application/json") || isEventStream("") {
		t.Error("expected non-event-stream content types not to match")
	}
}
