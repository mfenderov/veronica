// Package anthropiccompat adapts the HelloFresh AI Model Router's
// Anthropic-compatible API to llmdomain.Provider.
package anthropiccompat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mfenderov/veronica/internal/httpkit"
	"github.com/mfenderov/veronica/internal/llmdomain"
)

// Dialect identifies the Anthropic-compatible router dialect.
const Dialect = "anthropiccompat"

const (
	maxErrorBodyBytes            = 1 << 20
	maxCountTokensErrorBodyBytes = 4 << 10
	maxModelsBodyBytes           = 4 << 20
	maxCountTokensBodyBytes      = 1 << 20
	maxRetryAfter                = 24 * time.Hour
)

var requestHeaderAllowlist = []string{
	"Content-Type",
	"Accept",
	"Anthropic-Version",
	"Anthropic-Beta",
	"X-Session-Affinity",
	"X-Client-Request-Id",
	"Traceparent",
	"Tracestate",
	"B3",
	"X-B3-Traceid",
	"X-B3-Spanid",
	"X-B3-Sampled",
	"X-B3-Flags",
	"User-Agent",
}

var responseHeaderAllowlist = []string{
	"Content-Type",
	"Request-Id",
	"X-Request-Id",
	"Retry-After",
	"Cache-Control",
}

// Config configures one anthropiccompat provider adapter.
type Config struct {
	ID           string
	Zone         llmdomain.Zone
	BaseURL      string
	SecretKey    string
	SecretStore  llmdomain.SecretStore
	StreamClient *http.Client
	UnaryClient  *http.Client
	Now          func() time.Time
}

// Provider adapts one HelloFresh AI Model Router provider bound to one zone.
type Provider struct {
	id           string
	zone         llmdomain.Zone
	baseURL      string
	secretKey    string
	secretStore  llmdomain.SecretStore
	streamClient *http.Client
	unaryClient  *http.Client
	now          func() time.Time
}

var (
	_ llmdomain.Provider           = (*Provider)(nil)
	_ llmdomain.ModelsLister       = (*Provider)(nil)
	_ llmdomain.CountTokensHandler = (*Provider)(nil)
	_ llmdomain.CredentialDigester = (*Provider)(nil)
)

// New validates cfg and builds a Provider.
func New(cfg Config) (*Provider, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Provider{
		id:           cfg.ID,
		zone:         cfg.Zone,
		baseURL:      strings.TrimRight(cfg.BaseURL, "/"),
		secretKey:    cfg.SecretKey,
		secretStore:  cfg.SecretStore,
		streamClient: cfg.StreamClient,
		unaryClient:  cfg.UnaryClient,
		now:          now,
	}, nil
}

func validateConfig(cfg Config) error {
	if cfg.ID == "" {
		return errors.New("anthropiccompat: ID must not be empty")
	}
	if err := cfg.Zone.Validate(); err != nil {
		return fmt.Errorf("anthropiccompat: invalid zone: %w", err)
	}
	if err := validateBaseURL(cfg.BaseURL); err != nil {
		return fmt.Errorf("anthropiccompat: %w", err)
	}
	if cfg.SecretKey == "" {
		return errors.New("anthropiccompat: SecretKey must not be empty")
	}
	if cfg.SecretStore == nil {
		return errors.New("anthropiccompat: SecretStore must not be nil")
	}
	if cfg.StreamClient == nil {
		return errors.New("anthropiccompat: StreamClient must not be nil")
	}
	if cfg.UnaryClient == nil {
		return errors.New("anthropiccompat: UnaryClient must not be nil")
	}
	return nil
}

func validateBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("base_url is not a valid absolute URL")
	}
	if u.User != nil {
		return errors.New("base_url must not include credentials")
	}
	if hasQueryOrFragment(u, raw) {
		return errors.New("base_url must not include a query or fragment")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return fmt.Errorf("base_url scheme %q is not supported (supported: https, or http for loopback hosts)", scheme)
	}
	host := u.Hostname()
	if host == "" {
		return errors.New("base_url must include a host")
	}
	if scheme == "http" && !isLoopbackHost(host) {
		return fmt.Errorf("base_url scheme %q requires https except for loopback hosts", scheme)
	}
	return nil
}

func hasQueryOrFragment(u *url.URL, raw string) bool {
	return u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#")
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	return host == "127.0.0.1" || host == "::1"
}

// ID returns the configured provider ID.
func (p *Provider) ID() string { return p.id }

// Dialect returns the provider dialect.
func (p *Provider) Dialect() string { return Dialect }

// Zone returns the zone this provider is bound to.
func (p *Provider) Zone() llmdomain.Zone { return p.zone }

// Messages sends an Anthropic Messages API request through the router.
func (p *Provider) Messages(ctx context.Context, req llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
	authValue, err := p.authValue(ctx)
	if err != nil {
		if errors.Is(err, llmdomain.ErrSecretNotFound) {
			return missingCredentialResponse(p.id), nil
		}
		return nil, fmt.Errorf("anthropiccompat: load credential for provider %s: %w", p.id, err)
	}
	outReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+req.Path, bytes.NewReader(req.Body))
	if err != nil {
		return nil, err
	}
	copyRequestHeaders(outReq.Header, req.Header)
	outReq.Header.Set("Authorization", authValue)
	resp, err := p.streamClient.Do(outReq)
	if err != nil {
		return nil, err
	}
	return p.upstreamResponse(resp), nil
}

// CredentialDigest returns a stable non-reversible digest of the stored credential.
func (p *Provider) CredentialDigest(ctx context.Context) (string, error) {
	secret, err := p.secretStore.GetSecret(ctx, p.id, p.secretKey)
	if err != nil {
		return "", err
	}
	digest := llmdomain.DigestToken(secret)
	clear(secret)
	return digest, nil
}

func (p *Provider) authValue(ctx context.Context) (string, error) {
	secret, err := p.secretStore.GetSecret(ctx, p.id, p.secretKey)
	if err != nil {
		return "", err
	}
	value := "Bearer " + string(secret)
	clear(secret)
	return value, nil
}

func copyRequestHeaders(dst, src http.Header) {
	for _, name := range requestHeaderAllowlist {
		for _, value := range src.Values(name) {
			dst.Add(name, httpkit.SanitizeHeaderValue(value))
		}
	}
}

func missingCredentialResponse(providerID string) *llmdomain.UpstreamResponse {
	return &llmdomain.UpstreamResponse{
		StatusCode: http.StatusUnauthorized,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("")),
		Failure: &llmdomain.FailureInfo{
			Class: llmdomain.FailureAuthInvalid,
			Hint:  "credential missing for provider " + providerID,
		},
	}
}

func (p *Provider) upstreamResponse(resp *http.Response) *llmdomain.UpstreamResponse {
	header := filterResponseHeaders(resp.Header)
	if isSuccessStatus(resp.StatusCode) {
		return &llmdomain.UpstreamResponse{
			StatusCode: resp.StatusCode,
			Header:     header,
			Body:       resp.Body,
		}
	}
	limited, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	_ = resp.Body.Close()
	return &llmdomain.UpstreamResponse{
		StatusCode: resp.StatusCode,
		Header:     header,
		Body:       io.NopCloser(bytes.NewReader(limited)),
		Failure:    classify(resp.StatusCode, limited, resp.Header.Get("Retry-After"), p.now()),
	}
}

func filterResponseHeaders(src http.Header) http.Header {
	filtered := make(http.Header)
	for _, name := range responseHeaderAllowlist {
		for _, value := range src.Values(name) {
			filtered.Add(name, httpkit.SanitizeHeaderValue(value))
		}
	}
	return filtered
}

func isSuccessStatus(status int) bool {
	return status >= 200 && status < 300
}

func classify(status int, body []byte, retryAfterHeader string, now time.Time) *llmdomain.FailureInfo {
	if isSuccessStatus(status) {
		return nil
	}
	class := failureClass(status, body)
	if class != llmdomain.FailureRateLimit && class != llmdomain.FailureTransient {
		return &llmdomain.FailureInfo{Class: class}
	}
	return &llmdomain.FailureInfo{Class: class, RetryAfter: parseRetryAfter(retryAfterHeader, now)}
}

func failureClass(status int, body []byte) llmdomain.FailureClass {
	if status == http.StatusBadRequest && bytes.Contains(body, []byte("model_not_supported")) {
		return llmdomain.FailureModelUnsupported
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return llmdomain.FailureAuthInvalid
	}
	if status == http.StatusTooManyRequests {
		return llmdomain.FailureRateLimit
	}
	if isTransientStatus(status) {
		return llmdomain.FailureTransient
	}
	return llmdomain.FailureCallerFault
}

func isTransientStatus(status int) bool {
	return status == http.StatusRequestTimeout || status >= http.StatusInternalServerError
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, ok := parseRetryAfterSeconds(value); ok {
		return seconds
	}
	deadline, err := http.ParseTime(value)
	if err != nil {
		return 0
	}
	return clampRetryAfter(deadline.Sub(now))
}

func parseRetryAfterSeconds(value string) (time.Duration, bool) {
	seconds, err := strconv.ParseUint(value, 10, 64)
	if err == nil {
		return cappedRetryAfterSeconds(seconds), true
	}
	if errors.Is(err, strconv.ErrRange) {
		return maxRetryAfter, true
	}
	return 0, false
}

func cappedRetryAfterSeconds(seconds uint64) time.Duration {
	maxSeconds := uint64(maxRetryAfter / time.Second)
	if seconds > maxSeconds {
		return maxRetryAfter
	}
	return time.Duration(seconds) * time.Second
}

func clampRetryAfter(delay time.Duration) time.Duration {
	if delay < 0 {
		return 0
	}
	if delay > maxRetryAfter {
		return maxRetryAfter
	}
	return delay
}

type modelsPayload struct {
	Data []struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
	} `json:"data"`
}

// ListModels lists the router models available to this provider.
func (p *Provider) ListModels(ctx context.Context) ([]llmdomain.ModelInfo, error) {
	authValue, err := p.authValue(ctx)
	if err != nil {
		return nil, fmt.Errorf("anthropiccompat: load credential for provider %s: %w", p.id, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/v1/models", http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", authValue)
	resp, err := p.unaryClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("anthropiccompat: list models for provider %s: upstream status %d", p.id, resp.StatusCode)
	}
	body, err := readLimitedBody(resp.Body, maxModelsBodyBytes, resp.StatusCode)
	if err != nil {
		return nil, fmt.Errorf("anthropiccompat: list models for provider %s: %w", p.id, err)
	}
	return decodeModels(bytes.NewReader(body))
}

func readLimitedBody(body io.Reader, limit int64, status int) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read upstream response body: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("upstream status %d response body exceeds limit of %d bytes", status, limit)
	}
	return data, nil
}

func decodeModels(body io.Reader) ([]llmdomain.ModelInfo, error) {
	var payload modelsPayload
	if err := json.NewDecoder(body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("anthropiccompat: decode models response: %w", err)
	}
	models := make([]llmdomain.ModelInfo, 0, len(payload.Data))
	for _, entry := range payload.Data {
		displayName := entry.DisplayName
		if displayName == "" {
			displayName = entry.ID
		}
		models = append(models, llmdomain.ModelInfo{ID: entry.ID, DisplayName: displayName})
	}
	return models, nil
}

// CountTokens forwards a request body to the router's count_tokens endpoint.
func (p *Provider) CountTokens(ctx context.Context, body []byte) ([]byte, error) {
	authValue, err := p.authValue(ctx)
	if err != nil {
		return nil, fmt.Errorf("anthropiccompat: load credential for provider %s: %w", p.id, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/messages/count_tokens", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", authValue)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.unaryClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, countTokensStatusError(p.id, resp)
	}
	result, err := readLimitedBody(resp.Body, maxCountTokensBodyBytes, resp.StatusCode)
	if err != nil {
		return nil, fmt.Errorf("anthropiccompat: count tokens for provider %s: %w", p.id, err)
	}
	return result, nil
}

func countTokensStatusError(providerID string, resp *http.Response) error {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxCountTokensErrorBodyBytes))
	return fmt.Errorf("anthropiccompat: count tokens for provider %s: upstream status %d",
		providerID, resp.StatusCode)
}
