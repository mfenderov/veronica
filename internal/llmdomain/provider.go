package llmdomain

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ErrInvalidTarget is returned when a provider/model target is malformed.
var ErrInvalidTarget = errors.New("invalid provider/model target")

// ParseTarget splits a "<provider>/<model>" target on the first slash so model
// IDs may contain further slashes.
func ParseTarget(target string) (providerID, modelID string, err error) {
	providerID, modelID, ok := strings.Cut(target, "/")
	if !ok || providerID == "" || modelID == "" {
		return "", "", fmt.Errorf("%w: %q", ErrInvalidTarget, target)
	}
	return providerID, modelID, nil
}

// ModelInfo describes one model offered by a provider.
type ModelInfo struct {
	ID          string
	DisplayName string
}

// AttemptRequest is one upstream request attempt against a provider.
type AttemptRequest struct {
	ProviderID   string
	Model        string
	Zone         Zone
	Method       string
	Path         string
	Header       http.Header
	Body         []byte
	RequestID    string
	AttemptIndex int
}

// FailureInfo describes a classified upstream failure.
type FailureInfo struct {
	Class      FailureClass
	RetryAfter time.Duration
	Hint       string
}

// UpstreamResponse is a provider's streaming response or classified failure.
type UpstreamResponse struct {
	StatusCode int
	Header     http.Header
	Body       io.ReadCloser
	Failure    *FailureInfo
}

// Provider is one upstream provider adapter bound to one zone.
type Provider interface {
	ID() string
	Dialect() string
	Zone() Zone
	Messages(ctx context.Context, req AttemptRequest) (*UpstreamResponse, error)
}

// ModelsLister lists the models a provider offers.
type ModelsLister interface {
	ListModels(ctx context.Context) ([]ModelInfo, error)
}

// CountTokensHandler counts tokens for a provider request body.
type CountTokensHandler interface {
	CountTokens(ctx context.Context, body []byte) ([]byte, error)
}
