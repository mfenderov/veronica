package llmengine

import (
	"encoding/json"
	"net/http"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const (
	errorTypeInvalidRequest = "invalid_request_error"
	errorTypeAuthentication = "authentication_error"
	errorTypePermission     = "permission_error"
	errorTypeNotFound       = "not_found_error"
	errorTypeRateLimit      = "rate_limit_error"
	errorTypeOverloaded     = "overloaded_error"
	errorTypeAPI            = "api_error"
)

type anthropicError struct {
	Type  string               `json:"type"`
	Error anthropicErrorDetail `json:"error"`
}

type anthropicErrorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type apiError struct {
	status  int
	kind    string
	message string
}

func writeAnthropicError(w http.ResponseWriter, status int, typ, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(anthropicErrorJSON(typ, message))
}

func anthropicErrorJSON(typ, message string) []byte {
	payload, _ := json.Marshal(anthropicError{
		Type:  "error",
		Error: anthropicErrorDetail{Type: typ, Message: message},
	})
	return payload
}

func failureErrorType(class llmdomain.FailureClass) string {
	switch class {
	case llmdomain.FailureCallerFault:
		return errorTypeInvalidRequest
	case llmdomain.FailureAuthInvalid:
		return errorTypeAuthentication
	case llmdomain.FailureRateLimit:
		return errorTypeRateLimit
	default:
		return errorTypeAPI
	}
}
