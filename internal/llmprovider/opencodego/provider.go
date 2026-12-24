// Package opencodego adapts the OpenCode Go Anthropic-compatible API to
// llmdomain.Provider.
package opencodego

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/mfenderov/veronica/internal/httpkit"
	"github.com/mfenderov/veronica/internal/llmdomain"
)

// Dialect identifies the OpenCode Go provider dialect.
const Dialect = "opencodego"

// DefaultBaseURL is the default OpenCode Go Anthropic-compatible API base URL.
const DefaultBaseURL = "https://opencode.ai/inference/go/anthropic"

const (
	defaultVersionValue          = "dev"
	messagesPath                 = "/v1/messages"
	countTokensPath              = "/v1/messages/count_tokens"
	modelsPath                   = "/v1/models"
	maxErrorBodyBytes            = 1 << 20
	maxCountTokensErrorBodyBytes = 4 << 10
	maxModelsBodyBytes           = 4 << 20
	maxCountTokensBodyBytes      = 1 << 20
	maxCommandOutputBytes        = 4 << 10
	maxRetryAfter                = 24 * time.Hour
	commandWaitDelay             = 5 * time.Second
)

var (
	requestHeaderAllowlist = []string{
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
	}
	responseHeaderAllowlist = []string{
		"Content-Type",
		"Request-Id",
		"X-Request-Id",
		"Retry-After",
		"Cache-Control",
	}
)

// Config configures one OpenCode Go provider adapter.
type Config struct {
	ID                string
	Zone              llmdomain.Zone
	BaseURL           string
	SecretKey         string
	CredentialCommand []string
	SecretStore       llmdomain.SecretStore
	StreamClient      *http.Client
	UnaryClient       *http.Client
	MetadataClient    *http.Client
	Now               func() time.Time
	Version           string
	FetchMetadata     bool
	RunCommand        func(ctx context.Context, argv []string) ([]byte, error)
}

// Provider adapts one OpenCode Go provider bound to one zone.
type Provider struct {
	id                string
	zone              llmdomain.Zone
	baseURL           string
	secretKey         string
	credentialCommand []string
	secretStore       llmdomain.SecretStore
	streamClient      *http.Client
	unaryClient       *http.Client
	metadataClient    *http.Client
	runCommand        func(ctx context.Context, argv []string) ([]byte, error)
	now               func() time.Time
	version           string
	fetchMetadata     bool
}

var (
	_ llmdomain.Provider           = (*Provider)(nil)
	_ llmdomain.ModelsLister       = (*Provider)(nil)
	_ llmdomain.CountTokensHandler = (*Provider)(nil)
	_ llmdomain.CredentialDigester = (*Provider)(nil)
	_ llmdomain.TokenRefresher     = (*Provider)(nil)
)

// New validates cfg and builds a Provider.
func New(cfg Config) (*Provider, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	baseURL, err := normalizedBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("opencodego: %w", err)
	}
	if cfg.FetchMetadata && baseURL != DefaultBaseURL {
		return nil, errors.New("opencodego: FetchMetadata requires the default OpenCode Go base URL")
	}
	return &Provider{
		id:                cfg.ID,
		zone:              cfg.Zone,
		baseURL:           baseURL,
		secretKey:         cfg.SecretKey,
		credentialCommand: append([]string(nil), cfg.CredentialCommand...),
		secretStore:       cfg.SecretStore,
		streamClient:      cfg.StreamClient,
		unaryClient:       cfg.UnaryClient,
		metadataClient:    defaultMetadataClient(cfg.MetadataClient, cfg.UnaryClient),
		runCommand:        resolveRunCommand(cfg.RunCommand),
		now:               defaultNow(cfg.Now),
		version:           defaultVersion(cfg.Version),
		fetchMetadata:     cfg.FetchMetadata,
	}, nil
}

func validateConfig(cfg Config) error {
	if cfg.ID == "" {
		return errors.New("opencodego: ID must not be empty")
	}
	if err := cfg.Zone.Validate(); err != nil {
		return fmt.Errorf("opencodego: invalid zone: %w", err)
	}
	if err := validateCredentialConfig(cfg); err != nil {
		return err
	}
	if cfg.SecretStore == nil {
		return errors.New("opencodego: SecretStore must not be nil")
	}
	if cfg.StreamClient == nil {
		return errors.New("opencodego: StreamClient must not be nil")
	}
	if cfg.UnaryClient == nil {
		return errors.New("opencodego: UnaryClient must not be nil")
	}
	return nil
}

func validateCredentialConfig(cfg Config) error {
	hasSecret := cfg.SecretKey != ""
	hasCommand := len(cfg.CredentialCommand) > 0
	if hasSecret == hasCommand {
		return errors.New("opencodego: exactly one of SecretKey or CredentialCommand must be set")
	}
	if !hasCommand {
		return nil
	}
	if cfg.CredentialCommand[0] == "" {
		return errors.New("opencodego: CredentialCommand program must not be empty")
	}
	if containsUnsafeCommandArg(cfg.CredentialCommand) {
		return errors.New("opencodego: CredentialCommand contains unsupported characters")
	}
	return nil
}

func containsUnsafeCommandArg(argv []string) bool {
	for _, arg := range argv {
		if strings.ContainsAny(arg, "\x00\r\n") {
			return true
		}
	}
	return false
}

func normalizedBaseURL(raw string) (string, error) {
	if raw == "" {
		raw = DefaultBaseURL
	}
	trimmed := strings.TrimRight(raw, "/")
	if err := validateBaseURL(trimmed); err != nil {
		return "", err
	}
	return trimmed, nil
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
		return errors.New("base_url scheme is not supported (supported: https, or http for loopback hosts)")
	}
	host := u.Hostname()
	if host == "" {
		return errors.New("base_url must include a host")
	}
	if scheme == "http" && !isLoopbackHost(host) {
		return errors.New("base_url scheme http requires https except for loopback hosts")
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

func defaultNow(now func() time.Time) func() time.Time {
	if now == nil {
		return time.Now
	}
	return now
}

func defaultVersion(version string) string {
	version = httpkit.SanitizeHeaderValue(strings.TrimSpace(version))
	if version == "" {
		return defaultVersionValue
	}
	return version
}

func defaultMetadataClient(client, unary *http.Client) *http.Client {
	if client == nil {
		return unary
	}
	return client
}

func resolveRunCommand(run func(ctx context.Context, argv []string) ([]byte, error)) func(ctx context.Context, argv []string) ([]byte, error) {
	if run == nil {
		return defaultRunCommand
	}
	return run
}

type cappedBuffer struct {
	limit int
	buf   []byte
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if len(b.buf)+len(p) > b.limit {
		return 0, errors.New("opencodego: credential command output exceeds limit")
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func defaultRunCommand(ctx context.Context, argv []string) ([]byte, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("opencodego: credential command is empty")
	}
	stdout := cappedBuffer{limit: maxCommandOutputBytes}
	if err := runCredentialCommand(ctx, argv, &stdout, commandWaitDelay); err != nil {
		clear(stdout.buf)
		return nil, errors.New("opencodego: credential command failed")
	}
	return stdout.buf, nil
}

func runCredentialCommand(ctx context.Context, argv []string, stdout io.Writer, waitDelay time.Duration) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout = stdout
	cmd.WaitDelay = waitDelay
	return cmd.Run()
}

// ID returns the configured provider ID.
func (p *Provider) ID() string { return p.id }

// Dialect returns the provider dialect.
func (p *Provider) Dialect() string { return Dialect }

// Zone returns the zone this provider is bound to.
func (p *Provider) Zone() llmdomain.Zone { return p.zone }

// RefreshToken is a no-op because the credential is resolved per request.
func (p *Provider) RefreshToken(context.Context) error { return nil }

// CredentialDigest returns a stable non-reversible digest of the credential.
func (p *Provider) CredentialDigest(ctx context.Context) (string, error) {
	cred, err := p.credentialOrError(ctx)
	if err != nil {
		return "", err
	}
	digest := llmdomain.DigestToken(cred)
	clear(cred)
	return digest, nil
}

func (p *Provider) userAgent() string {
	return "veronica-llm/" + p.version
}

func (p *Provider) sessionFor(header http.Header, body []byte) string {
	return resolveSession(header, body, p.zone, p.id)
}

func (p *Provider) commandMode() bool {
	return len(p.credentialCommand) > 0
}

// Messages sends an Anthropic Messages API request to OpenCode Go.
func (p *Provider) Messages(ctx context.Context, req llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
	cred, failure, err := p.resolveCredential(ctx)
	if err != nil {
		return nil, err
	}
	if failure != nil {
		return failure, nil
	}
	path := req.Path
	if path == "" {
		path = messagesPath
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+path, bytes.NewReader(req.Body))
	if err != nil {
		clear(cred)
		return nil, err
	}
	copyRequestHeaders(httpReq.Header, req.Header)
	if httpReq.Header.Get("Content-Type") == "" {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	httpReq.Header.Set("Authorization", "Bearer "+string(cred))
	clear(cred)
	httpReq.Header.Set("User-Agent", p.userAgent())
	httpReq.Header.Set("x-opencode-session", p.sessionFor(req.Header, req.Body))
	resp, err := p.streamClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	return p.upstreamResponse(resp), nil
}

func (p *Provider) resolveCredential(ctx context.Context) ([]byte, *llmdomain.UpstreamResponse, error) {
	if p.commandMode() {
		return p.credentialFromCommand(ctx)
	}
	return p.credentialFromStore(ctx)
}

func (p *Provider) credentialFromCommand(ctx context.Context) ([]byte, *llmdomain.UpstreamResponse, error) {
	raw, err := p.runCommand(ctx, p.credentialCommand)
	if err != nil {
		clear(raw)
		return nil, credentialFailure(p.id, "credential command failed for provider "), nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || containsControl(trimmed) {
		clear(raw)
		return nil, credentialFailure(p.id, "credential command failed for provider "), nil
	}
	cred := append([]byte(nil), trimmed...)
	clear(raw)
	return cred, nil, nil
}

func (p *Provider) credentialFromStore(ctx context.Context) ([]byte, *llmdomain.UpstreamResponse, error) {
	secret, err := p.secretStore.GetSecret(ctx, p.id, p.secretKey)
	if err != nil {
		clear(secret)
		if errors.Is(err, llmdomain.ErrSecretNotFound) {
			return nil, credentialFailure(p.id, "credential missing for provider "), nil
		}
		return nil, nil, fmt.Errorf("opencodego: load credential for provider %s: %w", p.id, err)
	}
	if len(secret) == 0 {
		return nil, credentialFailure(p.id, "credential missing for provider "), nil
	}
	return secret, nil, nil
}

func (p *Provider) credentialOrError(ctx context.Context) ([]byte, error) {
	cred, failure, err := p.resolveCredential(ctx)
	if err != nil {
		return nil, err
	}
	if failure != nil {
		return nil, errors.New("opencodego: " + failure.Failure.Hint)
	}
	return cred, nil
}

func credentialFailure(providerID, prefix string) *llmdomain.UpstreamResponse {
	return &llmdomain.UpstreamResponse{
		StatusCode: http.StatusUnauthorized,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("")),
		Failure: &llmdomain.FailureInfo{
			Class: llmdomain.FailureAuthInvalid,
			Hint:  prefix + providerID,
		},
	}
}

func copyRequestHeaders(dst, src http.Header) {
	for _, name := range requestHeaderAllowlist {
		for _, value := range src.Values(name) {
			dst.Add(name, httpkit.SanitizeHeaderValue(value))
		}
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
		Failure:    classify(resp.StatusCode, limited, resp.Header.Get("Retry-After"), p.commandMode(), p.now()),
	}
}

func isSuccessStatus(status int) bool {
	return status >= http.StatusOK && status < http.StatusMultipleChoices
}

func classify(status int, body []byte, retryAfterHeader string, commandMode bool, now time.Time) *llmdomain.FailureInfo {
	if isSuccessStatus(status) {
		return nil
	}
	return &llmdomain.FailureInfo{
		Class:      failureClass(status, body, commandMode),
		RetryAfter: rateLimitRetryAfter(status, retryAfterHeader, now),
	}
}

func rateLimitRetryAfter(status int, header string, now time.Time) time.Duration {
	if status != http.StatusTooManyRequests {
		return 0
	}
	return parseRetryAfter(header, now)
}

func failureClass(status int, body []byte, commandMode bool) llmdomain.FailureClass {
	if status == http.StatusBadRequest {
		return badRequestClass(body)
	}
	if status == http.StatusUnauthorized {
		if commandMode {
			return llmdomain.FailureAuthExpired
		}
		return llmdomain.FailureAuthInvalid
	}
	if status == http.StatusForbidden {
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

func badRequestClass(body []byte) llmdomain.FailureClass {
	if bytes.Contains(body, []byte("model_not_supported")) {
		return llmdomain.FailureModelUnsupported
	}
	if !hasErrorEnvelope(body) {
		return llmdomain.FailureTransient
	}
	return llmdomain.FailureCallerFault
}

func hasErrorEnvelope(body []byte) bool {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return false
	}
	raw, ok := envelope["error"]
	if !ok {
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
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

// ListModels lists the models available to this provider.
func (p *Provider) ListModels(ctx context.Context) ([]llmdomain.ModelInfo, error) {
	cred, err := p.credentialOrError(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+modelsPath, http.NoBody)
	if err != nil {
		clear(cred)
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+string(cred))
	clear(cred)
	req.Header.Set("User-Agent", p.userAgent())
	resp, err := p.unaryClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("opencodego: list models for provider %s: upstream status %d", p.id, resp.StatusCode)
	}
	body, err := readLimitedBody(resp.Body, maxModelsBodyBytes, resp.StatusCode)
	if err != nil {
		return nil, fmt.Errorf("opencodego: list models for provider %s: %w", p.id, err)
	}
	models, err := decodeModels(body)
	if err != nil {
		return nil, fmt.Errorf("opencodego: list models for provider %s: %w", p.id, err)
	}
	if p.fetchMetadata {
		p.applyMetadata(ctx, models)
	}
	finalizeModelNames(models)
	return models, nil
}

func decodeModels(body []byte) ([]llmdomain.ModelInfo, error) {
	var payload modelsPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode models response: %w", err)
	}
	models := make([]llmdomain.ModelInfo, 0, len(payload.Data))
	for _, entry := range payload.Data {
		models = append(models, llmdomain.ModelInfo{ID: entry.ID, DisplayName: entry.DisplayName})
	}
	return models, nil
}

func finalizeModelNames(models []llmdomain.ModelInfo) {
	for i := range models {
		if models[i].DisplayName == "" {
			models[i].DisplayName = models[i].ID
		}
	}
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

// CountTokens forwards a request body to the provider's count_tokens endpoint.
func (p *Provider) CountTokens(ctx context.Context, body []byte) ([]byte, error) {
	cred, err := p.credentialOrError(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+countTokensPath, bytes.NewReader(body))
	if err != nil {
		clear(cred)
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(cred))
	clear(cred)
	req.Header.Set("User-Agent", p.userAgent())
	req.Header.Set("x-opencode-session", p.sessionFor(nil, body))
	resp, err := p.unaryClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxCountTokensErrorBodyBytes))
		return nil, fmt.Errorf("opencodego: count tokens for provider %s: upstream status %d", p.id, resp.StatusCode)
	}
	result, err := readLimitedBody(resp.Body, maxCountTokensBodyBytes, resp.StatusCode)
	if err != nil {
		return nil, fmt.Errorf("opencodego: count tokens for provider %s: %w", p.id, err)
	}
	return result, nil
}
