// Package llmclient provides a typed HTTP and SSE client for the /control/v1 API.
package llmclient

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

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const (
	// DefaultBaseURL is the default loopback control API base URL.
	DefaultBaseURL = "http://127.0.0.1:9092"

	defaultUnaryTimeout  = 10 * time.Second
	maxResponseBytes     = 4 << 20
	fallbackErrorMessage = "request failed"
)

var (
	errTokenRequired = errors.New("llmclient: token is required")
	errBodyTooLarge  = errors.New("control API: response body too large")
)

// Config configures a control API Client.
type Config struct {
	BaseURL    string       // default DefaultBaseURL
	Token      string       // required
	HTTPClient *http.Client // optional; nil -> unary timeout 10s, streaming timeout 0
}

// Client implements the control API service interfaces over HTTP and SSE.
type Client struct {
	baseURL string
	token   string
	unary   *http.Client
	stream  *http.Client
}

var (
	_ llmdomain.ReadService     = (*Client)(nil)
	_ llmdomain.ControlService  = (*Client)(nil)
	_ llmdomain.AuthFlowService = (*Client)(nil)
	_ llmdomain.EventStream     = (*Client)(nil)
)

// New validates cfg and builds a control API Client.
func New(cfg Config) (*Client, error) {
	if cfg.Token == "" {
		return nil, errTokenRequired
	}
	baseURL, err := normalizeBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	unary := cfg.HTTPClient
	stream := cfg.HTTPClient
	if unary == nil {
		unary = &http.Client{Timeout: defaultUnaryTimeout}
		stream = &http.Client{}
	}
	return &Client{baseURL: baseURL, token: cfg.Token, unary: unary, stream: stream}, nil
}

func normalizeBaseURL(raw string) (string, error) {
	if raw == "" {
		raw = DefaultBaseURL
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("llmclient: invalid base URL: %w", err)
	}
	switch {
	case parsed.Scheme != "http" && parsed.Scheme != "https":
		return "", errors.New("llmclient: base URL scheme must be http or https")
	case parsed.Host == "":
		return "", errors.New("llmclient: base URL host is required")
	case parsed.User != nil:
		return "", errors.New("llmclient: base URL must not include userinfo")
	case parsed.RawQuery != "" || parsed.Fragment != "":
		return "", errors.New("llmclient: base URL must not include query or fragment")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = ""
	return parsed.String(), nil
}

func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, fmt.Errorf("control API: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	return req, nil
}

func encodeRequest(in any) (io.Reader, error) {
	if in == nil {
		return nil, nil
	}
	payload, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("control API: encode request: %w", err)
	}
	return bytes.NewReader(payload), nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, in, out any) error {
	body, err := encodeRequest(in)
	if err != nil {
		return err
	}
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.unary.Do(req)
	if err != nil {
		return fmt.Errorf("control API: %w", err)
	}
	defer resp.Body.Close()
	return decodeResponse(resp, out)
}

func decodeResponse(resp *http.Response, out any) error {
	payload, tooLarge, err := readCappedBody(resp.Body)
	if err != nil {
		return fmt.Errorf("control API: read response: %w", err)
	}
	if tooLarge {
		return errBodyTooLarge
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return statusError(resp.Status, payload)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(payload, out); err != nil {
		return fmt.Errorf("control API: %s: decode response: %w", resp.Status, err)
	}
	return nil
}

func readCappedBody(body io.Reader) ([]byte, bool, error) {
	payload, err := io.ReadAll(io.LimitReader(body, maxResponseBytes+1))
	if err != nil {
		return nil, false, err
	}
	return payload, len(payload) > maxResponseBytes, nil
}

type errorResponse struct {
	Error string `json:"error"`
}

func statusError(status string, payload []byte) error {
	message := fallbackErrorMessage
	var parsed errorResponse
	if json.Unmarshal(payload, &parsed) == nil && parsed.Error != "" {
		message = parsed.Error
	}
	return fmt.Errorf("control API: %s: %s", status, message)
}

// Status returns the gateway status snapshot.
func (c *Client) Status(ctx context.Context) (llmdomain.StatusSnapshot, error) {
	var out llmdomain.StatusSnapshot
	err := c.doJSON(ctx, http.MethodGet, "/control/v1/status", nil, &out)
	return out, err
}

// ListProviders returns configured providers with their runtime enabled state.
func (c *Client) ListProviders(ctx context.Context) ([]llmdomain.ProviderSummary, error) {
	var out []llmdomain.ProviderSummary
	err := c.doJSON(ctx, http.MethodGet, "/control/v1/providers", nil, &out)
	return out, err
}

// ListModels returns discovered models with their runtime enabled state.
func (c *Client) ListModels(ctx context.Context) ([]llmdomain.ModelSummary, error) {
	var out []llmdomain.ModelSummary
	err := c.doJSON(ctx, http.MethodGet, "/control/v1/models", nil, &out)
	return out, err
}

// ListZones returns configured trust zones.
func (c *Client) ListZones(ctx context.Context) ([]llmdomain.ZoneSummary, error) {
	var out []llmdomain.ZoneSummary
	err := c.doJSON(ctx, http.MethodGet, "/control/v1/zones", nil, &out)
	return out, err
}

// RecentRequests returns recent request log entries limited to limit rows.
func (c *Client) RecentRequests(ctx context.Context, limit int) ([]llmdomain.RequestLog, error) {
	query := url.Values{}
	query.Set("limit", strconv.Itoa(limit))
	var out []llmdomain.RequestLog
	err := c.doJSON(ctx, http.MethodGet, "/control/v1/requests?"+query.Encode(), nil, &out)
	return out, err
}

// Doctor returns the gateway health report.
func (c *Client) Doctor(ctx context.Context) (llmdomain.DoctorReport, error) {
	var out llmdomain.DoctorReport
	err := c.doJSON(ctx, http.MethodGet, "/control/v1/doctor", nil, &out)
	return out, err
}

// ToggleProvider enables or disables a provider at runtime.
func (c *Client) ToggleProvider(ctx context.Context, providerID string, enabled bool) (llmdomain.ProviderSummary, error) {
	path := "/control/v1/providers/" + url.PathEscape(providerID) + "/toggle"
	var out llmdomain.ProviderSummary
	err := c.doJSON(ctx, http.MethodPost, path, llmdomain.ToggleProviderRequest{Enabled: enabled}, &out)
	return out, err
}

// UpdateProviderMetadata updates operator-provided metadata for a provider.
func (c *Client) UpdateProviderMetadata(ctx context.Context, providerID string, update llmdomain.ProviderMetadataUpdate) (llmdomain.ProviderMetadata, error) {
	path := "/control/v1/providers/" + url.PathEscape(providerID) + "/metadata"
	var out llmdomain.ProviderMetadata
	err := c.doJSON(ctx, http.MethodPost, path, update, &out)
	return out, err
}

// ToggleModel enables or disables a discovered model at runtime.
func (c *Client) ToggleModel(ctx context.Context, providerID, modelID string, enabled bool) (llmdomain.ModelSummary, error) {
	var out llmdomain.ModelSummary
	req := llmdomain.ToggleModelRequest{Provider: providerID, Model: modelID, Enabled: enabled}
	err := c.doJSON(ctx, http.MethodPost, "/control/v1/models/toggle", req, &out)
	return out, err
}

// ClearCooldown clears matching cooldown rows and returns the cleared count.
func (c *Client) ClearCooldown(ctx context.Context, req llmdomain.ClearCooldownRequest) (int, error) {
	var out llmdomain.ClearCooldownResponse
	if err := c.doJSON(ctx, http.MethodPost, "/control/v1/cooldowns/clear", req, &out); err != nil {
		return 0, err
	}
	return out.Cleared, nil
}

// StartCopilotLogin starts a Copilot device login flow for providerID.
func (c *Client) StartCopilotLogin(ctx context.Context, providerID string) (llmdomain.CopilotLoginStart, error) {
	var out llmdomain.CopilotLoginStart
	req := llmdomain.CopilotLoginStartRequest{Provider: providerID}
	err := c.doJSON(ctx, http.MethodPost, "/control/v1/login/copilot/start", req, &out)
	return out, err
}

// PollCopilotLogin polls an in-progress Copilot device login flow.
func (c *Client) PollCopilotLogin(ctx context.Context, providerID, deviceCode string) (llmdomain.CopilotLoginPoll, error) {
	var out llmdomain.CopilotLoginPoll
	req := llmdomain.CopilotLoginPollRequest{Provider: providerID, DeviceCode: deviceCode}
	err := c.doJSON(ctx, http.MethodPost, "/control/v1/login/copilot/poll", req, &out)
	return out, err
}
