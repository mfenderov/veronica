package llmcli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mfenderov/veronica/internal/httpkit"
	"github.com/mfenderov/veronica/internal/llmconfig"
	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/llmprovider/githubcopilot"
)

const copilotOAuthTimeout = 15 * time.Second

var (
	_                         llmdomain.AuthFlowService = (*copilotAuthFlow)(nil)
	errUnsupportedGitHubToken                           = errors.New("unsupported GitHub token type")
)

type copilotAuthFlow struct {
	cfg     *llmconfig.Config
	store   llmdomain.SecretStore
	newFlow func(clientID string) githubcopilot.DeviceFlow
}

func newCopilotAuthFlow(cfg *llmconfig.Config, store llmdomain.SecretStore) *copilotAuthFlow {
	return &copilotAuthFlow{
		cfg:   cfg,
		store: store,
		newFlow: func(clientID string) githubcopilot.DeviceFlow {
			return githubcopilot.DeviceFlow{
				ClientID:   clientID,
				HTTPClient: newHTTPClient(copilotOAuthTimeout, httpkit.NewPublicTransport()),
			}
		},
	}
}

func (f *copilotAuthFlow) StartCopilotLogin(ctx context.Context, providerID string) (llmdomain.CopilotLoginStart, error) {
	pc, err := f.copilotProvider(providerID)
	if err != nil {
		return llmdomain.CopilotLoginStart{}, err
	}
	login, err := f.newFlow(pc.OAuth.ClientID).Start(ctx)
	if err != nil {
		return llmdomain.CopilotLoginStart{}, fmt.Errorf("copilot login start failed: %w", err)
	}
	return llmdomain.CopilotLoginStart{
		Provider:        providerID,
		DeviceCode:      login.DeviceCode,
		UserCode:        login.UserCode,
		VerificationURI: login.VerificationURI,
		Interval:        login.Interval,
		ExpiresIn:       login.ExpiresIn,
	}, nil
}

func (f *copilotAuthFlow) PollCopilotLogin(ctx context.Context, providerID, deviceCode string) (llmdomain.CopilotLoginPoll, error) {
	pc, err := f.copilotProvider(providerID)
	if err != nil {
		return llmdomain.CopilotLoginPoll{}, err
	}
	if deviceCode == "" {
		return llmdomain.CopilotLoginPoll{}, fmt.Errorf("%w: device_code is required", llmdomain.ErrInvalidControlRequest)
	}
	token, err := f.newFlow(pc.OAuth.ClientID).Poll(ctx, githubcopilot.DeviceLogin{DeviceCode: deviceCode})
	if err != nil {
		return copilotPollError(providerID, err)
	}
	if !validGitHubTokenType(token) {
		return llmdomain.CopilotLoginPoll{}, errUnsupportedGitHubToken
	}
	return f.storeCopilotToken(ctx, providerID, pc.Credential.Secret, token)
}

func (f *copilotAuthFlow) copilotProvider(providerID string) (llmconfig.ProviderConfig, error) {
	pc, ok := f.cfg.Providers[providerID]
	if !ok {
		return llmconfig.ProviderConfig{}, fmt.Errorf("%w: %s", llmdomain.ErrProviderNotFound, providerID)
	}
	if pc.Dialect != githubcopilot.Dialect || pc.OAuth == nil || pc.OAuth.ClientID == "" {
		return llmconfig.ProviderConfig{}, fmt.Errorf("%w: %s", llmdomain.ErrCopilotLoginUnsupported, providerID)
	}
	return pc, nil
}

func copilotPollError(providerID string, err error) (llmdomain.CopilotLoginPoll, error) {
	if status, ok := copilotPollStatus(err); ok {
		return llmdomain.CopilotLoginPoll{Provider: providerID, Status: status}, nil
	}
	return llmdomain.CopilotLoginPoll{}, fmt.Errorf("copilot login poll failed: %w", err)
}

func copilotPollStatus(err error) (string, bool) {
	switch {
	case errors.Is(err, githubcopilot.ErrAuthorizationPending):
		return llmdomain.CopilotLoginPending, true
	case errors.Is(err, githubcopilot.ErrSlowDown):
		return llmdomain.CopilotLoginSlowDown, true
	case errors.Is(err, githubcopilot.ErrExpiredToken):
		return llmdomain.CopilotLoginExpired, true
	case errors.Is(err, githubcopilot.ErrAccessDenied):
		return llmdomain.CopilotLoginDenied, true
	default:
		return "", false
	}
}

func validGitHubTokenType(token string) bool {
	return strings.HasPrefix(token, "ghu_") || strings.HasPrefix(token, "gho_")
}

func (f *copilotAuthFlow) storeCopilotToken(ctx context.Context, providerID, keyName, token string) (llmdomain.CopilotLoginPoll, error) {
	raw := []byte(token)
	defer clear(raw)
	if err := f.store.PutSecret(ctx, providerID, keyName, raw); err != nil {
		return llmdomain.CopilotLoginPoll{}, fmt.Errorf("copilot login store secret: %w", err)
	}
	return llmdomain.CopilotLoginPoll{
		Provider: providerID,
		Status:   llmdomain.CopilotLoginComplete,
		KeyName:  keyName,
	}, nil
}
