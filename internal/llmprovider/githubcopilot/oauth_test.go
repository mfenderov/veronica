package githubcopilot

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

type capturedForm struct {
	method      string
	host        string
	path        string
	accept      string
	contentType string
	form        url.Values
}

func TestDeviceFlowStartPoll(t *testing.T) {
	t.Parallel()

	t.Run("start and poll through pending slow down and success", func(t *testing.T) {
		t.Parallel()

		forms := make(chan capturedForm, 8)
		var tokenCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseForm(); err != nil {
				t.Errorf("ParseForm() error = %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			forms <- capturedForm{
				method:      r.Method,
				host:        r.Host,
				path:        r.URL.Path,
				accept:      r.Header.Get("Accept"),
				contentType: r.Header.Get("Content-Type"),
				form:        r.PostForm.Clone(),
			}
			switch r.URL.Path {
			case "/login/device/code":
				writeJSON(w, `{"device_code":"dev-secret-code","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","interval":5,"expires_in":900}`)
			case "/login/oauth/access_token":
				switch tokenCalls.Add(1) {
				case 1:
					writeJSON(w, `{"error":"authorization_pending","error_description":"pending secret"}`)
				case 2:
					writeJSON(w, `{"error":"slow_down"}`)
				default:
					writeJSON(w, `{"access_token":"gho_access_token","token_type":"bearer","scope":"read:user"}`)
				}
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		client := newRewriteClient(t, srv, "github.com")
		flow := DeviceFlow{ClientID: "client-123", HTTPClient: client}

		login, err := flow.Start(t.Context())
		if err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		wantLogin := DeviceLogin{
			DeviceCode:      "dev-secret-code",
			UserCode:        "ABCD-1234",
			VerificationURI: "https://github.com/login/device",
			Interval:        5,
			ExpiresIn:       900,
		}
		if login != wantLogin {
			t.Errorf("Start() = %#v, want %#v", login, wantLogin)
		}
		startForm := <-forms
		assertDeviceForm(t, startForm, "/login/device/code", http.MethodPost, "github.com")
		if got := startForm.form.Get("client_id"); got != "client-123" {
			t.Errorf("start client_id = %q, want client-123", got)
		}
		if got := startForm.form.Get("scope"); got != "read:user" {
			t.Errorf("start scope = %q, want read:user", got)
		}

		token, err := flow.Poll(t.Context(), login)
		if !errors.Is(err, ErrAuthorizationPending) {
			t.Fatalf("Poll() pending error = %v, want ErrAuthorizationPending", err)
		}
		if token != "" {
			t.Errorf("Poll() pending token = %q, want empty", token)
		}
		if strings.Contains(err.Error(), "dev-secret-code") || strings.Contains(err.Error(), "pending secret") {
			t.Errorf("Poll() error leaked secret: %q", err.Error())
		}
		pendingForm := <-forms
		assertDeviceForm(t, pendingForm, "/login/oauth/access_token", http.MethodPost, "github.com")
		assertPollForm(t, pendingForm.form, "client-123", "dev-secret-code")

		token, err = flow.Poll(t.Context(), login)
		if !errors.Is(err, ErrSlowDown) {
			t.Fatalf("Poll() slow_down error = %v, want ErrSlowDown", err)
		}
		if token != "" {
			t.Errorf("Poll() slow_down token = %q, want empty", token)
		}
		login.Interval += 5
		if login.Interval != 10 {
			t.Errorf("interval after slow_down = %d, want 10", login.Interval)
		}
		slowForm := <-forms
		assertPollForm(t, slowForm.form, "client-123", "dev-secret-code")

		token, err = flow.Poll(t.Context(), login)
		if err != nil {
			t.Fatalf("Poll() success error = %v", err)
		}
		if token != "gho_access_token" {
			t.Errorf("Poll() success token = %q, want gho_access_token", token)
		}
		successForm := <-forms
		assertDeviceForm(t, successForm, "/login/oauth/access_token", http.MethodPost, "github.com")
		assertPollForm(t, successForm.form, "client-123", "dev-secret-code")
	})

	terminalErrors := []struct {
		name     string
		status   int
		body     string
		sentinel error
	}{
		{
			name:     "expired token",
			status:   http.StatusOK,
			body:     `{"error":"expired_token","error_description":"secret-description"}`,
			sentinel: ErrExpiredToken,
		},
		{
			name:     "access denied",
			status:   http.StatusOK,
			body:     `{"error":"access_denied","error_description":"secret-description"}`,
			sentinel: ErrAccessDenied,
		},
		{
			name:     "other oauth error",
			status:   http.StatusOK,
			body:     `{"error":"incorrect_client_credentials","error_description":"secret-description"}`,
			sentinel: nil,
		},
		{
			name:     "malformed json",
			status:   http.StatusOK,
			body:     `not-json-secret-body`,
			sentinel: nil,
		},
		{
			name:     "missing access token",
			status:   http.StatusOK,
			body:     `{}`,
			sentinel: nil,
		},
		{
			name:     "non 200 status",
			status:   http.StatusInternalServerError,
			body:     `{"error":"server_error","error_description":"secret-description"}`,
			sentinel: nil,
		},
	}

	for _, tc := range terminalErrors {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)
			client := newRewriteClient(t, srv, "github.com")
			flow := DeviceFlow{ClientID: "client-123", HTTPClient: client}

			token, err := flow.Poll(t.Context(), DeviceLogin{DeviceCode: "dev-secret-code"})
			if err == nil {
				t.Fatalf("Poll() error = nil, token = %q; want error", token)
			}
			if token != "" {
				t.Errorf("Poll() token = %q, want empty", token)
			}
			if tc.sentinel != nil {
				if !errors.Is(err, tc.sentinel) {
					t.Errorf("Poll() error = %v, want %v", err, tc.sentinel)
				}
			} else if errors.Is(err, ErrAuthorizationPending) || errors.Is(err, ErrSlowDown) ||
				errors.Is(err, ErrExpiredToken) || errors.Is(err, ErrAccessDenied) {
				t.Errorf("Poll() error = %v, want generic error", err)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "dev-secret-code") ||
				strings.Contains(err.Error(), "client-123") {
				t.Errorf("Poll() error leaked secret or request data: %q", err.Error())
			}
		})
	}

	t.Run("start rejects bad responses without leaking body", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name   string
			status int
			body   string
		}{
			{name: "non 200", status: http.StatusInternalServerError, body: "secret-body"},
			{name: "malformed json", status: http.StatusOK, body: "not-json-secret"},
			{name: "oauth error", status: http.StatusOK, body: `{"error":"bad","error_description":"secret-body"}`},
			{name: "missing device code", status: http.StatusOK, body: `{"user_code":"ABCD"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				t.Cleanup(srv.Close)
				client := newRewriteClient(t, srv, "github.com")
				flow := DeviceFlow{ClientID: "client-123", HTTPClient: client}

				login, err := flow.Start(t.Context())
				if err == nil {
					t.Fatalf("Start() = %#v, nil; want error", login)
				}
				if login != (DeviceLogin{}) {
					t.Errorf("Start() login = %#v, want zero", login)
				}
				if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "client-123") {
					t.Errorf("Start() error leaked secret or request data: %q", err.Error())
				}
			})
		}
	})

	t.Run("rejects empty client or device code without dial", func(t *testing.T) {
		t.Parallel()

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)
		client := newRewriteClient(t, srv, "github.com")

		flow := DeviceFlow{HTTPClient: client}
		if _, err := flow.Start(t.Context()); err == nil {
			t.Error("Start() error = nil, want missing client ID error")
		}
		if _, err := flow.Poll(t.Context(), DeviceLogin{DeviceCode: "dev"}); err == nil {
			t.Error("Poll() error = nil, want missing client ID error")
		}

		flow = DeviceFlow{ClientID: "client-123", HTTPClient: client}
		if _, err := flow.Poll(t.Context(), DeviceLogin{}); err == nil {
			t.Error("Poll() with empty device code error = nil, want error")
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("upstream hits = %d, want 0", got)
		}
	})

	t.Run("default http client and explicit urls", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/device":
				writeJSON(w, `{"device_code":"dev","user_code":"CODE","verification_uri":"https://github.com/login/device","interval":1,"expires_in":60}`)
			case "/token":
				writeJSON(w, `{"access_token":"token"}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		flow := DeviceFlow{
			ClientID:       "client-123",
			HTTPClient:     srv.Client(),
			DeviceCodeURL:  srv.URL + "/device",
			AccessTokenURL: srv.URL + "/token",
		}
		login, err := flow.Start(t.Context())
		if err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		token, err := flow.Poll(t.Context(), login)
		if err != nil || token != "token" {
			t.Fatalf("Poll() = (%q, %v), want (token, nil)", token, err)
		}
	})
}

func assertDeviceForm(t *testing.T, got capturedForm, path, method, host string) {
	t.Helper()
	if got.method != method {
		t.Errorf("method = %q, want %q", got.method, method)
	}
	if got.path != path {
		t.Errorf("path = %q, want %q", got.path, path)
	}
	if got.host != host {
		t.Errorf("host = %q, want %q", got.host, host)
	}
	if got.accept != "application/json" {
		t.Errorf("Accept = %q, want application/json", got.accept)
	}
	if got.contentType != "application/x-www-form-urlencoded" {
		t.Errorf("Content-Type = %q, want application/x-www-form-urlencoded", got.contentType)
	}
}

func assertPollForm(t *testing.T, form url.Values, clientID, deviceCode string) {
	t.Helper()
	if got := form.Get("client_id"); got != clientID {
		t.Errorf("client_id = %q, want %q", got, clientID)
	}
	if got := form.Get("device_code"); got != deviceCode {
		t.Errorf("device_code = %q, want %q", got, deviceCode)
	}
	if got := form.Get("grant_type"); got != "urn:ietf:params:oauth:grant-type:device_code" {
		t.Errorf("grant_type = %q, want device code grant type", got)
	}
}
