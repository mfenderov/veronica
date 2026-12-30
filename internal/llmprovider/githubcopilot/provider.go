// Package githubcopilot adapts GitHub Copilot's Claude-native Messages API
// to llmdomain.Provider.
package githubcopilot

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mfenderov/veronica/internal/httpkit"
	"github.com/mfenderov/veronica/internal/llmdomain"
)

// Dialect identifies the GitHub Copilot provider dialect.
const Dialect = "githubcopilot"

const (
	defaultGitHubAPIBase  = "https://api.github.com"
	defaultCopilotAPIBase = "https://api.githubcopilot.com"
	defaultGitHubHost     = "github.com"

	integrationIDVSCode    = "vscode-chat"
	integrationIDPat       = "copilot-sdk"
	integrationIDCustomApp = "copilot-developer-cli"

	editorVersion       = "vscode/1.111.0"
	editorPluginVersion = "copilot-chat/0.40.0"
	copilotUserAgent    = "GitHubCopilotChat/0.40.0"
	gitHubAPIVersion    = "2025-04-01"

	maxErrorBodyBytes  = 1 << 20
	maxModelsBodyBytes = 4 << 20
	maxAuthBodyBytes   = 64 << 10
	maxRetryAfter      = 24 * time.Hour

	patCacheTTL     = time.Hour
	oauthDefaultTTL = 30 * time.Minute
	modelsCacheTTL  = 5 * time.Minute
)

var gheHostPattern = regexp.MustCompile(`^[a-z0-9-]+\.ghe\.com$`)

var (
	patPrefix       = []byte("github_pat_")
	oauthUserPrefix = []byte("ghu_")
	oauthAppPrefix  = []byte("gho_")
)

var requestHeaderAllowlist = []string{
	"Content-Type",
	"Accept",
	"Anthropic-Version",
	"Anthropic-Beta",
	"X-Client-Request-Id",
	"Traceparent",
	"Tracestate",
	"B3",
	"X-B3-Traceid",
	"X-B3-Spanid",
	"X-B3-Sampled",
	"X-B3-Flags",
}

var responseHeaderAllowlist = []string{
	"Content-Type",
	"Request-Id",
	"X-Request-Id",
	"Retry-After",
	"X-RateLimit-Reset",
	"X-Ratelimit-Reset",
	"Cache-Control",
}

var restrictedPhrases = [][]byte{
	[]byte("resource not accessible by integration"),
	[]byte("terms of service"),
	[]byte("scraping"),
	[]byte("policy"),
	[]byte("abuse"),
	[]byte("suspended"),
}

// Config configures one GitHub Copilot provider adapter.
type Config struct {
	ID            string
	Zone          llmdomain.Zone
	SecretKey     string
	SecretStore   llmdomain.SecretStore
	OAuthClientID string
	GitHubHost    string
	StreamClient  *http.Client
	UnaryClient   *http.Client
	Now           func() time.Time
}

// Provider adapts one GitHub Copilot provider bound to one zone.
type Provider struct {
	id                  string
	zone                llmdomain.Zone
	secretKey           string
	secretStore         llmdomain.SecretStore
	oauthClientID       string
	githubHost          string
	githubAPIBase       string
	defaultEndpointBase string
	streamClient        *http.Client
	unaryClient         *http.Client
	now                 func() time.Time
	tokens              *tokenCache[authEntry]
	models              *tokenCache[[]catalogModel]
}

var (
	_ llmdomain.Provider           = (*Provider)(nil)
	_ llmdomain.ModelsLister       = (*Provider)(nil)
	_ llmdomain.CredentialDigester = (*Provider)(nil)
	_ llmdomain.TokenRefresher     = (*Provider)(nil)
)

type credentialKind int

const (
	credentialPAT credentialKind = iota
	credentialOAuth
)

type authEntry struct {
	digest        string
	apiBase       string
	bearer        string
	integrationID string
	oauth         bool
}

type catalogModel struct {
	ID                 string
	DisplayName        string
	SupportedEndpoints []string
}

type copilotUserPayload struct {
	CopilotPlan   string `json:"copilot_plan"`
	AccessTypeSKU string `json:"access_type_sku"`
	Endpoints     struct {
		API string `json:"api"`
	} `json:"endpoints"`
}

type copilotTokenPayload struct {
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expires_at"`
	Endpoints struct {
		API string `json:"api"`
	} `json:"endpoints"`
}

// New validates cfg and builds a Provider.
func New(cfg Config) (*Provider, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	githubHost := cfg.GitHubHost
	if githubHost == "" {
		githubHost = defaultGitHubHost
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	p := &Provider{
		id:                  cfg.ID,
		zone:                cfg.Zone,
		secretKey:           cfg.SecretKey,
		secretStore:         cfg.SecretStore,
		oauthClientID:       cfg.OAuthClientID,
		githubHost:          githubHost,
		githubAPIBase:       githubAPIBaseFor(githubHost),
		defaultEndpointBase: defaultEndpointBaseFor(githubHost),
		streamClient:        cfg.StreamClient,
		unaryClient:         cfg.UnaryClient,
		now:                 now,
	}
	p.tokens = newTokenCache[authEntry](now, tokenCacheMargin, patCacheTTL)
	p.models = newTokenCache[[]catalogModel](now, 0, modelsCacheTTL)
	return p, nil
}

func validateConfig(cfg Config) error {
	if err := validateIdentity(cfg); err != nil {
		return err
	}
	if err := validateClients(cfg); err != nil {
		return err
	}
	_, err := normalizeGitHubHost(cfg.GitHubHost)
	return err
}

func validateIdentity(cfg Config) error {
	if cfg.ID == "" {
		return errors.New("githubcopilot: ID must not be empty")
	}
	if err := cfg.Zone.Validate(); err != nil {
		return fmt.Errorf("githubcopilot: invalid zone: %w", err)
	}
	if cfg.SecretKey == "" {
		return errors.New("githubcopilot: SecretKey must not be empty")
	}
	return nil
}

func validateClients(cfg Config) error {
	if cfg.SecretStore == nil {
		return errors.New("githubcopilot: SecretStore must not be nil")
	}
	if cfg.StreamClient == nil {
		return errors.New("githubcopilot: StreamClient must not be nil")
	}
	if cfg.UnaryClient == nil {
		return errors.New("githubcopilot: UnaryClient must not be nil")
	}
	return nil
}

func normalizeGitHubHost(raw string) (string, error) {
	if raw == "" {
		return defaultGitHubHost, nil
	}
	if raw == defaultGitHubHost || gheHostPattern.MatchString(raw) {
		return raw, nil
	}
	return "", errors.New("githubcopilot: GitHubHost is not supported")
}

func githubAPIBaseFor(githubHost string) string {
	if githubHost == defaultGitHubHost {
		return defaultGitHubAPIBase
	}
	return "https://api." + githubHost
}

func defaultEndpointBaseFor(githubHost string) string {
	if githubHost == defaultGitHubHost {
		return defaultCopilotAPIBase
	}
	return "https://copilot-api." + githubHost
}

// ID returns the configured provider ID.
func (p *Provider) ID() string { return p.id }

// Dialect returns the provider dialect.
func (p *Provider) Dialect() string { return Dialect }

// Zone returns the zone this provider is bound to.
func (p *Provider) Zone() llmdomain.Zone { return p.zone }

// RefreshToken invalidates the cached auth exchange so the next request re-mints.
func (p *Provider) RefreshToken(ctx context.Context) error {
	raw, kind, failure, err := p.resolveCredential(ctx)
	if err != nil {
		return err
	}
	if failure != nil {
		return failureError(failure)
	}
	digest := llmdomain.DigestToken(raw)
	p.tokens.invalidate(authCacheKey(kind, digest))
	p.models.invalidateFailuresPrefix("models:" + digest + ":")
	clear(raw)
	return nil
}

// CredentialDigest returns a stable non-reversible digest of the credential.
func (p *Provider) CredentialDigest(ctx context.Context) (string, error) {
	raw, _, failure, err := p.resolveCredential(ctx)
	if err != nil {
		return "", err
	}
	if failure != nil {
		return "", failureError(failure)
	}
	digest := llmdomain.DigestToken(raw)
	clear(raw)
	return digest, nil
}

func (p *Provider) resolveCredential(ctx context.Context) ([]byte, credentialKind, *llmdomain.UpstreamResponse, error) {
	secret, err := p.secretStore.GetSecret(ctx, p.id, p.secretKey)
	if err != nil {
		clear(secret)
		if errors.Is(err, llmdomain.ErrSecretNotFound) {
			return nil, 0, credentialFailure("credential missing for provider " + p.id), nil
		}
		return nil, 0, nil, fmt.Errorf("githubcopilot: load credential for provider %s: %w", p.id, err)
	}
	if len(secret) == 0 {
		clear(secret)
		return nil, 0, credentialFailure("credential missing for provider " + p.id), nil
	}
	kind, ok := classifyCredential(secret)
	if !ok {
		clear(secret)
		return nil, 0, credentialFailure("unsupported GitHub token type"), nil
	}
	return secret, kind, nil, nil
}

func classifyCredential(secret []byte) (credentialKind, bool) {
	switch {
	case bytes.HasPrefix(secret, patPrefix):
		return credentialPAT, true
	case bytes.HasPrefix(secret, oauthUserPrefix), bytes.HasPrefix(secret, oauthAppPrefix):
		return credentialOAuth, true
	default:
		return 0, false
	}
}

func (p *Provider) authEntry(ctx context.Context) (authEntry, *llmdomain.UpstreamResponse, error) {
	raw, kind, failure, err := p.resolveCredential(ctx)
	if err != nil {
		return authEntry{}, nil, err
	}
	if failure != nil {
		return authEntry{}, failure, nil
	}
	defer clear(raw)
	digest := llmdomain.DigestToken(raw)
	key := authCacheKey(kind, digest)
	entry, err := p.tokens.get(ctx, key, func(mintCtx context.Context) (authEntry, time.Time, error) {
		return p.mintAuth(mintCtx, kind, raw, digest)
	})
	if err != nil {
		if failure := failureFromError(err); failure != nil {
			return authEntry{}, failure, nil
		}
		return authEntry{}, nil, err
	}
	return entry, nil, nil
}

type upstreamFailureError struct {
	failure *llmdomain.UpstreamResponse
}

func (e *upstreamFailureError) Error() string {
	return "githubcopilot: " + e.failure.Failure.Hint
}

func newUpstreamFailureError(failure *llmdomain.UpstreamResponse) error {
	return &upstreamFailureError{failure: failure}
}

func failureFromError(err error) *llmdomain.UpstreamResponse {
	var failureErr *upstreamFailureError
	if !errors.As(err, &failureErr) {
		return nil
	}
	return cloneFailure(failureErr.failure)
}

func cloneFailure(failure *llmdomain.UpstreamResponse) *llmdomain.UpstreamResponse {
	cloned := *failure
	cloned.Header = failure.Header.Clone()
	cloned.Body = io.NopCloser(strings.NewReader(""))
	if failure.Failure != nil {
		info := *failure.Failure
		cloned.Failure = &info
	}
	return &cloned
}

func authCacheKey(kind credentialKind, digest string) string {
	if kind == credentialPAT {
		return "pat:" + digest
	}
	return "oauth:" + digest
}

func (p *Provider) mintAuth(ctx context.Context, kind credentialKind, raw []byte, digest string) (authEntry, time.Time, error) {
	if kind == credentialPAT {
		return p.mintPAT(ctx, raw, digest)
	}
	return p.mintOAuth(ctx, raw, digest)
}

func (p *Provider) mintPAT(ctx context.Context, raw []byte, digest string) (authEntry, time.Time, error) {
	body, header, failure := p.fetchAuthPayload(ctx, p.githubAPIBase+"/copilot_internal/user", "Bearer "+string(raw), integrationIDPat, false)
	if failure != nil {
		return authEntry{}, time.Time{}, newUpstreamFailureError(failure)
	}
	var payload *copilotUserPayload
	if err := json.Unmarshal(body, &payload); err != nil || payload == nil {
		return authEntry{}, time.Time{}, newUpstreamFailureError(transientFailureResponse(header))
	}
	apiBase, err := p.resolveEndpoint(payload.Endpoints.API)
	if err != nil {
		return authEntry{}, time.Time{}, newUpstreamFailureError(transientFailureResponse(header))
	}
	entry := authEntry{
		digest:        digest,
		apiBase:       apiBase,
		bearer:        string(raw),
		integrationID: integrationIDPat,
	}
	return entry, p.now().Add(patCacheTTL), nil
}

func (p *Provider) mintOAuth(ctx context.Context, raw []byte, digest string) (authEntry, time.Time, error) {
	integrationID := p.oauthIntegrationID()
	body, header, failure := p.fetchAuthPayload(ctx, p.githubAPIBase+"/copilot_internal/v2/token", "token "+string(raw), integrationID, true)
	if failure != nil {
		return authEntry{}, time.Time{}, newUpstreamFailureError(failure)
	}
	var payload *copilotTokenPayload
	if err := json.Unmarshal(body, &payload); err != nil || payload == nil || payload.Token == "" {
		return authEntry{}, time.Time{}, newUpstreamFailureError(transientFailureResponse(header))
	}
	apiBase, err := p.resolveEndpoint(payload.Endpoints.API)
	if err != nil {
		return authEntry{}, time.Time{}, newUpstreamFailureError(transientFailureResponse(header))
	}
	expiresAt := p.now().Add(oauthDefaultTTL)
	if payload.ExpiresAt > 0 {
		expiresAt = time.Unix(payload.ExpiresAt, 0)
	}
	entry := authEntry{
		digest:        digest,
		apiBase:       apiBase,
		bearer:        payload.Token,
		integrationID: integrationID,
		oauth:         true,
	}
	return entry, expiresAt, nil
}

func (p *Provider) oauthIntegrationID() string {
	if p.oauthClientID != "" {
		return integrationIDCustomApp
	}
	return integrationIDVSCode
}

func (p *Provider) resolveEndpoint(raw string) (string, error) {
	if raw == "" {
		return p.defaultEndpointBase, nil
	}
	return validateEndpointAPI(raw, p.githubHost)
}

func (p *Provider) fetchAuthPayload(ctx context.Context, rawURL, authorization, integrationID string, oauth bool) ([]byte, http.Header, *llmdomain.UpstreamResponse) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return nil, nil, transientFailureResponse(nil)
	}
	req.Header.Set("Authorization", authorization)
	applyCopilotHeaders(req.Header, integrationID, newRequestID(), "agent", false)
	resp, err := p.unaryClient.Do(req)
	if err != nil {
		return nil, nil, transientFailureResponse(nil)
	}
	defer resp.Body.Close()
	if !isSuccessStatus(resp.StatusCode) {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxAuthBodyBytes))
		return nil, nil, p.exchangeFailureResponse(resp.StatusCode, body, resp.Header, oauth)
	}
	body, err := readLimitedBody(resp.Body, maxAuthBodyBytes)
	if err != nil {
		return nil, nil, transientFailureResponse(resp.Header)
	}
	return body, resp.Header, nil
}

func (p *Provider) exchangeFailureResponse(status int, body []byte, header http.Header, oauth bool) *llmdomain.UpstreamResponse {
	class := exchangeFailureClass(status, bytes.ToLower(body), oauth)
	return classifiedFailureResponse(header, class, p.failureRetryAfter(class, header))
}

func (p *Provider) failureRetryAfter(class llmdomain.FailureClass, header http.Header) time.Duration {
	if class != llmdomain.FailureRestricted && class != llmdomain.FailureRateLimit {
		return 0
	}
	return retryAfterFromHeaders(header, p.now())
}

func (p *Provider) loadModels(ctx context.Context, entry authEntry) ([]catalogModel, *llmdomain.UpstreamResponse, error) {
	key := "models:" + entry.digest + ":" + llmdomain.DigestToken([]byte(entry.bearer)) + ":" + entry.apiBase
	models, err := p.models.get(ctx, key, func(mintCtx context.Context) ([]catalogModel, time.Time, error) {
		fetched, failure := p.fetchModels(mintCtx, entry)
		if failure != nil {
			return nil, time.Time{}, newUpstreamFailureError(failure)
		}
		return fetched, time.Time{}, nil
	})
	if err != nil {
		if failure := failureFromError(err); failure != nil {
			return nil, failure, nil
		}
		return nil, nil, err
	}
	return models, nil, nil
}

func (p *Provider) fetchModels(ctx context.Context, entry authEntry) ([]catalogModel, *llmdomain.UpstreamResponse) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, entry.apiBase+"/models", http.NoBody)
	if err != nil {
		return nil, transientFailureResponse(nil)
	}
	req.Header.Set("Authorization", "Bearer "+entry.bearer)
	applyCopilotHeaders(req.Header, entry.integrationID, newRequestID(), "agent", false)
	resp, err := p.unaryClient.Do(req)
	if err != nil {
		return nil, transientFailureResponse(nil)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return nil, p.modelsFailureResponse(resp.StatusCode, body, resp.Header, entry.oauth)
	}
	body, err := readLimitedBody(resp.Body, maxModelsBodyBytes)
	if err != nil {
		return nil, transientFailureResponse(resp.Header)
	}
	models, err := decodeModels(body)
	if err != nil {
		return nil, transientFailureResponse(resp.Header)
	}
	return models, nil
}

func (p *Provider) modelsFailureResponse(status int, body []byte, header http.Header, oauth bool) *llmdomain.UpstreamResponse {
	class := modelFetchFailureClass(status, bytes.ToLower(body), oauth)
	return classifiedFailureResponse(header, class, p.failureRetryAfter(class, header))
}

func decodeModels(body []byte) ([]catalogModel, error) {
	var payload struct {
		Data []struct {
			ID                 string   `json:"id"`
			DisplayName        string   `json:"display_name"`
			SupportedEndpoints []string `json:"supported_endpoints"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, errors.New("githubcopilot: decode models response")
	}
	models := make([]catalogModel, 0, len(payload.Data))
	for _, entry := range payload.Data {
		models = append(models, catalogModel{
			ID:                 entry.ID,
			DisplayName:        entry.DisplayName,
			SupportedEndpoints: entry.SupportedEndpoints,
		})
	}
	return models, nil
}

// Messages sends an Anthropic Messages API request to GitHub Copilot.
func (p *Provider) Messages(ctx context.Context, req llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
	entry, failure, err := p.authEntry(ctx)
	if err != nil {
		return nil, err
	}
	if failure != nil {
		return failure, nil
	}
	models, failure, err := p.loadModels(ctx, entry)
	if err != nil {
		return nil, err
	}
	if failure != nil {
		return failure, nil
	}
	if !hasSupportedModel(models, req.Model) {
		return failureResponse(http.StatusBadRequest, llmdomain.FailureModelUnsupported), nil
	}
	return p.sendMessages(ctx, entry, req)
}

func (p *Provider) sendMessages(ctx context.Context, entry authEntry, req llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, entry.apiBase+"/v1/messages", bytes.NewReader(req.Body))
	if err != nil {
		return nil, err
	}
	copyRequestHeaders(httpReq.Header, req.Header)
	if httpReq.Header.Get("Content-Type") == "" {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	applyCopilotHeaders(httpReq.Header, entry.integrationID, newRequestID(), initiatorFromBody(req.Body), hasVisionContent(req.Body))
	httpReq.Header.Set("Authorization", "Bearer "+entry.bearer)
	resp, err := p.streamClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	return p.upstreamResponse(resp, entry.oauth), nil
}

func hasSupportedModel(models []catalogModel, modelID string) bool {
	for _, model := range models {
		if model.ID == modelID && supportsMessages(model) {
			return true
		}
	}
	return false
}

func supportsMessages(model catalogModel) bool {
	return slices.Contains(model.SupportedEndpoints, "/v1/messages")
}

func (p *Provider) upstreamResponse(resp *http.Response, oauth bool) *llmdomain.UpstreamResponse {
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
		Failure:    classify(resp.StatusCode, limited, resp.Header, oauth, p.now()),
	}
}

// ListModels lists the models available to this provider.
func (p *Provider) ListModels(ctx context.Context) ([]llmdomain.ModelInfo, error) {
	entry, failure, err := p.authEntry(ctx)
	if err != nil {
		return nil, fmt.Errorf("githubcopilot: list models for provider %s: %w", p.id, err)
	}
	if failure != nil {
		return nil, listModelsFailure(p.id, failure)
	}
	models, failure, err := p.loadModels(ctx, entry)
	if err != nil {
		return nil, fmt.Errorf("githubcopilot: list models for provider %s: %w", p.id, err)
	}
	if failure != nil {
		return nil, listModelsFailure(p.id, failure)
	}
	return filterMessagesModels(models), nil
}

func listModelsFailure(providerID string, failure *llmdomain.UpstreamResponse) error {
	return errors.New("githubcopilot: list models for provider " + providerID + ": " + failure.Failure.Hint)
}

func filterMessagesModels(models []catalogModel) []llmdomain.ModelInfo {
	result := make([]llmdomain.ModelInfo, 0, len(models))
	for _, model := range models {
		if model.ID == "" || !supportsMessages(model) {
			continue
		}
		displayName := model.DisplayName
		if displayName == "" {
			displayName = model.ID
		}
		result = append(result, llmdomain.ModelInfo{ID: model.ID, DisplayName: displayName})
	}
	return result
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
	seen := make(map[string]struct{}, len(responseHeaderAllowlist))
	for _, name := range responseHeaderAllowlist {
		canonical := http.CanonicalHeaderKey(name)
		if _, ok := seen[canonical]; ok {
			continue
		}
		seen[canonical] = struct{}{}
		for _, value := range src.Values(name) {
			filtered.Add(name, httpkit.SanitizeHeaderValue(value))
		}
	}
	return filtered
}

func failureError(failure *llmdomain.UpstreamResponse) error {
	return errors.New("githubcopilot: " + failure.Failure.Hint)
}

func credentialFailure(hint string) *llmdomain.UpstreamResponse {
	return &llmdomain.UpstreamResponse{
		StatusCode: http.StatusUnauthorized,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("")),
		Failure: &llmdomain.FailureInfo{
			Class: llmdomain.FailureAuthInvalid,
			Hint:  hint,
		},
	}
}

func failureResponse(status int, class llmdomain.FailureClass) *llmdomain.UpstreamResponse {
	return &llmdomain.UpstreamResponse{
		StatusCode: status,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("")),
		Failure:    &llmdomain.FailureInfo{Class: class},
	}
}

func transientFailureResponse(header http.Header) *llmdomain.UpstreamResponse {
	return classifiedFailureResponse(header, llmdomain.FailureTransient, 0)
}

func classifiedFailureResponse(header http.Header, class llmdomain.FailureClass, retryAfter time.Duration) *llmdomain.UpstreamResponse {
	return &llmdomain.UpstreamResponse{
		StatusCode: failureStatusForClass(class),
		Header:     filterResponseHeaders(header),
		Body:       io.NopCloser(strings.NewReader("")),
		Failure: &llmdomain.FailureInfo{
			Class:      class,
			RetryAfter: retryAfter,
			Hint:       failureHint(class),
		},
	}
}

func failureStatusForClass(class llmdomain.FailureClass) int {
	switch class {
	case llmdomain.FailureAuthInvalid, llmdomain.FailureAuthExpired:
		return http.StatusUnauthorized
	case llmdomain.FailureRestricted:
		return http.StatusForbidden
	case llmdomain.FailureRateLimit:
		return http.StatusTooManyRequests
	default:
		return http.StatusBadGateway
	}
}

func failureHint(class llmdomain.FailureClass) string {
	switch class {
	case llmdomain.FailureAuthInvalid:
		return "github credential is invalid"
	case llmdomain.FailureAuthExpired:
		return "github credential expired"
	case llmdomain.FailureRestricted:
		return "github copilot access is restricted"
	case llmdomain.FailureRateLimit:
		return "github copilot rate limited"
	default:
		return "github copilot upstream request failed"
	}
}

func exchangeFailureClass(status int, lowerBody []byte, oauth bool) llmdomain.FailureClass {
	switch status {
	case http.StatusUnauthorized:
		return authFailureClass(oauth)
	case http.StatusForbidden:
		if containsRestrictedPhrase(lowerBody) {
			return llmdomain.FailureRestricted
		}
		return llmdomain.FailureAuthInvalid
	case http.StatusTooManyRequests:
		return llmdomain.FailureRateLimit
	case http.StatusRequestTimeout:
		return llmdomain.FailureTransient
	}
	if status >= http.StatusInternalServerError {
		return llmdomain.FailureTransient
	}
	if status >= http.StatusBadRequest && status < http.StatusInternalServerError {
		return llmdomain.FailureAuthInvalid
	}
	return llmdomain.FailureTransient
}

func modelFetchFailureClass(status int, lowerBody []byte, oauth bool) llmdomain.FailureClass {
	switch status {
	case http.StatusUnauthorized:
		return authFailureClass(oauth)
	case http.StatusForbidden:
		if containsRestrictedPhrase(lowerBody) {
			return llmdomain.FailureRestricted
		}
		return llmdomain.FailureAuthInvalid
	case http.StatusTooManyRequests:
		return llmdomain.FailureRateLimit
	default:
		return llmdomain.FailureTransient
	}
}

func isSuccessStatus(status int) bool {
	return status >= http.StatusOK && status < http.StatusMultipleChoices
}

func classify(status int, body []byte, header http.Header, oauth bool, now time.Time) *llmdomain.FailureInfo {
	class := failureClass(status, bytes.ToLower(body), oauth)
	info := &llmdomain.FailureInfo{Class: class}
	switch class {
	case llmdomain.FailureRestricted:
		info.RetryAfter = retryAfterFromHeaders(header, now)
	case llmdomain.FailureRateLimit:
		info.RetryAfter = parseRetryAfter(header.Get("Retry-After"), now)
	}
	return info
}

func failureClass(status int, lowerBody []byte, oauth bool) llmdomain.FailureClass {
	if status == http.StatusBadRequest && bytes.Contains(lowerBody, []byte("model_not_supported")) {
		return llmdomain.FailureModelUnsupported
	}
	if class, ok := authOrLimitFailure(status, lowerBody, oauth); ok {
		return class
	}
	if status == http.StatusRequestTimeout || status >= http.StatusInternalServerError {
		return llmdomain.FailureTransient
	}
	return llmdomain.FailureCallerFault
}

func authOrLimitFailure(status int, lowerBody []byte, oauth bool) (llmdomain.FailureClass, bool) {
	if status == http.StatusUnauthorized {
		return authFailureClass(oauth), true
	}
	if status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return "", false
	}
	if containsRestrictedPhrase(lowerBody) {
		return llmdomain.FailureRestricted, true
	}
	if status == http.StatusForbidden {
		return llmdomain.FailureAuthInvalid, true
	}
	return llmdomain.FailureRateLimit, true
}

func authFailureClass(oauth bool) llmdomain.FailureClass {
	if oauth {
		return llmdomain.FailureAuthExpired
	}
	return llmdomain.FailureAuthInvalid
}

func containsRestrictedPhrase(lowerBody []byte) bool {
	for _, phrase := range restrictedPhrases {
		if bytes.Contains(lowerBody, phrase) {
			return true
		}
	}
	return false
}

func retryAfterFromHeaders(header http.Header, now time.Time) time.Duration {
	if delay, ok := parseRetryAfterHeader(header.Get("Retry-After"), now); ok {
		return delay
	}
	return parseResetHeader(header.Get("X-RateLimit-Reset"), now)
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	delay, _ := parseRetryAfterHeader(value, now)
	return delay
}

func parseRetryAfterHeader(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if seconds, ok := parseRetryAfterSeconds(value); ok {
		return seconds, true
	}
	deadline, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	return clampRetryAfter(deadline.Sub(now)), true
}

func parseRetryAfterSeconds(value string) (time.Duration, bool) {
	seconds, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return maxRetryAfter, true
		}
		return 0, false
	}
	return cappedRetryAfterSeconds(seconds), true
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

func parseResetHeader(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || seconds <= 0 {
		return 0
	}
	return clampRetryAfter(time.Unix(seconds, 0).Sub(now))
}

func newRequestID() string {
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	return "req_" + hex.EncodeToString(nonce[:])
}

func readLimitedBody(body io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, errors.New("githubcopilot: read upstream response body")
	}
	if int64(len(data)) > limit {
		return nil, errors.New("githubcopilot: upstream response body exceeds limit")
	}
	return data, nil
}
