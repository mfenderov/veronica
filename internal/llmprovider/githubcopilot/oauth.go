package githubcopilot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultDeviceCodeURL  = "https://github.com/login/device/code"
	defaultAccessTokenURL = "https://github.com/login/oauth/access_token"
	deviceCodeScope       = "read:user"
	deviceGrantType       = "urn:ietf:params:oauth:grant-type:device_code"
	maxOAuthBodyBytes     = 64 << 10
)

var (
	// ErrAuthorizationPending reports that the user has not completed device login.
	ErrAuthorizationPending = errors.New("githubcopilot: authorization pending")
	// ErrSlowDown reports that polling must wait longer before retrying.
	ErrSlowDown = errors.New("githubcopilot: slow down")
	// ErrExpiredToken reports that the device code expired.
	ErrExpiredToken = errors.New("githubcopilot: device code expired")
	// ErrAccessDenied reports that the user denied the OAuth request.
	ErrAccessDenied = errors.New("githubcopilot: access denied")
)

// DeviceFlow performs GitHub OAuth device authorization.
type DeviceFlow struct {
	ClientID       string
	HTTPClient     *http.Client
	DeviceCodeURL  string
	AccessTokenURL string
	Now            func() time.Time
}

// DeviceLogin is a pending GitHub device authorization.
type DeviceLogin struct {
	DeviceCode      string
	UserCode        string
	VerificationURI string
	Interval        int
	ExpiresIn       int
}

// Start requests a device code and user verification code.
func (f DeviceFlow) Start(ctx context.Context) (DeviceLogin, error) {
	if err := validateDeviceFlowClient(f.ClientID); err != nil {
		return DeviceLogin{}, err
	}
	body, err := f.postForm(ctx, f.deviceCodeURL(), url.Values{
		"client_id": {f.ClientID},
		"scope":     {deviceCodeScope},
	})
	if err != nil {
		return DeviceLogin{}, err
	}
	var payload struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		Interval        int    `json:"interval"`
		ExpiresIn       int    `json:"expires_in"`
		Error           string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return DeviceLogin{}, errors.New("githubcopilot: decode device code response")
	}
	if payload.Error != "" {
		return DeviceLogin{}, errors.New("githubcopilot: device code request failed")
	}
	if payload.DeviceCode == "" {
		return DeviceLogin{}, errors.New("githubcopilot: device code response missing device code")
	}
	return DeviceLogin{
		DeviceCode:      payload.DeviceCode,
		UserCode:        payload.UserCode,
		VerificationURI: payload.VerificationURI,
		Interval:        payload.Interval,
		ExpiresIn:       payload.ExpiresIn,
	}, nil
}

// Poll exchanges a device code for an OAuth access token. Callers must add
// five seconds to DeviceLogin.Interval when ErrSlowDown is returned.
func (f DeviceFlow) Poll(ctx context.Context, login DeviceLogin) (string, error) {
	if err := validateDeviceFlowClient(f.ClientID); err != nil {
		return "", err
	}
	if login.DeviceCode == "" {
		return "", errors.New("githubcopilot: device code must not be empty")
	}
	body, err := f.postForm(ctx, f.accessTokenURL(), url.Values{
		"client_id":   {f.ClientID},
		"device_code": {login.DeviceCode},
		"grant_type":  {deviceGrantType},
	})
	if err != nil {
		return "", err
	}
	var payload struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", errors.New("githubcopilot: decode access token response")
	}
	if payload.Error != "" {
		return "", oauthTokenError(payload.Error)
	}
	if payload.AccessToken == "" {
		return "", errors.New("githubcopilot: access token response missing token")
	}
	return payload.AccessToken, nil
}

func validateDeviceFlowClient(clientID string) error {
	if clientID == "" {
		return errors.New("githubcopilot: device flow client ID must not be empty")
	}
	return nil
}

func oauthTokenError(code string) error {
	switch code {
	case "authorization_pending":
		return ErrAuthorizationPending
	case "slow_down":
		return ErrSlowDown
	case "expired_token":
		return ErrExpiredToken
	case "access_denied":
		return ErrAccessDenied
	default:
		return errors.New("githubcopilot: oauth access token request failed")
	}
}

func (f DeviceFlow) client() *http.Client {
	if f.HTTPClient != nil {
		return f.HTTPClient
	}
	return http.DefaultClient
}

func (f DeviceFlow) deviceCodeURL() string {
	if f.DeviceCodeURL != "" {
		return f.DeviceCodeURL
	}
	return defaultDeviceCodeURL
}

func (f DeviceFlow) accessTokenURL() string {
	if f.AccessTokenURL != "" {
		return f.AccessTokenURL
	}
	return defaultAccessTokenURL
}

func (f DeviceFlow) postForm(ctx context.Context, rawURL string, values url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, strings.NewReader(values.Encode()))
	if err != nil {
		return nil, errors.New("githubcopilot: build device flow request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := f.client().Do(req)
	if err != nil {
		return nil, errors.New("githubcopilot: device flow request failed")
	}
	defer resp.Body.Close()
	body, err := readLimitedBody(resp.Body, maxOAuthBodyBytes)
	if err != nil {
		return nil, errors.New("githubcopilot: read device flow response")
	}
	if !isSuccessStatus(resp.StatusCode) {
		return nil, fmt.Errorf("githubcopilot: device flow request failed with status %d", resp.StatusCode)
	}
	return body, nil
}
