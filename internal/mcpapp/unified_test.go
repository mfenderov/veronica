package mcpapp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/auth"
	"github.com/mfenderov/veronica/internal/config"
	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/registry"
	"github.com/mfenderov/veronica/internal/supervisor"
	"github.com/mfenderov/veronica/internal/transport"
	"github.com/spf13/cobra"
)

type recordingHandler struct {
	name   string
	called []string
}

func (h *recordingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.called = append(h.called, r.URL.Path)
	_, _ = io.WriteString(w, h.name+":"+r.URL.Path)
}

func TestBuildUnifiedHandlerRoutesLLMPrefixes(t *testing.T) {
	t.Parallel()

	llm := &recordingHandler{name: "llm"}
	mcp := &recordingHandler{name: "mcp"}
	unified := buildUnifiedHandler(mcp, llm)

	cases := []struct {
		path     string
		expected *recordingHandler
		other    *recordingHandler
	}{
		{path: "/v1/messages", expected: llm, other: mcp},
		{path: "/z/work/v1/models", expected: llm, other: mcp},
		{path: "/control/v1/status", expected: llm, other: mcp},
		{path: "/healthz", expected: llm, other: mcp},
		{path: "/readyz", expected: llm, other: mcp},
		{path: "/sse", expected: mcp, other: llm},
		{path: "/message", expected: mcp, other: llm},
		{path: "/mcp", expected: mcp, other: llm},
		{path: "/other", expected: mcp, other: llm},
	}
	for _, tc := range cases {
		llm.called = nil
		mcp.called = nil
		req := httptest.NewRequest(http.MethodGet, "http://gateway.test"+tc.path, http.NoBody)
		rec := httptest.NewRecorder()
		unified.ServeHTTP(rec, req)

		if !slices.Equal(tc.expected.called, []string{tc.path}) {
			t.Errorf("%s: expected handler calls = %v, want [%s]", tc.path, tc.expected.called, tc.path)
		}
		if len(tc.other.called) != 0 {
			t.Errorf("%s: other handler calls = %v, want none", tc.path, tc.other.called)
		}
	}

	if got := buildUnifiedHandler(mcp, nil); got != mcp {
		t.Fatal("buildUnifiedHandler with nil llm handler did not return mcp handler unchanged")
	}
}

func TestBuildUnifiedHandlerBypassesMCPBearerAuthForLLMRoutes(t *testing.T) {
	t.Setenv(auth.GatewayTokenEnv, "gateway-token")

	upstream := transport.NewUpstreamServer(registry.New())
	mcpHandler, err := buildGatewayHandler(upstream, config.ServerConfig{Addr: "0.0.0.0:9090"})
	if err != nil {
		t.Fatalf("buildGatewayHandler: %v", err)
	}
	llm := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "llm")
	})
	unified := buildUnifiedHandler(mcpHandler, llm)

	llmReq := httptest.NewRequest(http.MethodPost, "http://gateway.test/v1/messages", http.NoBody)
	llmRec := httptest.NewRecorder()
	unified.ServeHTTP(llmRec, llmReq)
	if llmRec.Code != http.StatusOK || llmRec.Body.String() != "llm" {
		t.Fatalf("LLM route without bearer: status=%d body=%q, want 200 llm", llmRec.Code, llmRec.Body.String())
	}

	unauthReq := httptest.NewRequest(http.MethodPost, "http://gateway.test/mcp", strings.NewReader(initializeRequestPayload))
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthRec := httptest.NewRecorder()
	unified.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("MCP route without bearer: status=%d, want 401", unauthRec.Code)
	}

	authReq := httptest.NewRequest(http.MethodPost, "http://gateway.test/mcp", strings.NewReader(initializeRequestPayload))
	authReq.Header.Set("Content-Type", "application/json")
	authReq.Header.Set("Authorization", "Bearer gateway-token")
	authRec := httptest.NewRecorder()
	unified.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK {
		t.Fatalf("MCP route with bearer: status=%d, want 200", authRec.Code)
	}
}

func TestPrepareLLMStateMissingHealthyDegraded(t *testing.T) {
	t.Run("missing config", func(t *testing.T) {
		hooks := &fakeHooks{
			degraded: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
		}
		var log bytes.Buffer
		state := prepareLLMState(t.Context(), "/cfg/config.yaml", hooks, LLMOptions{Keystore: "key-file", KeyFile: "/keys/key.bin"}, false, &log)

		if state.handler != nil || state.runtime != nil {
			t.Fatalf("state = %+v, want zero LLM state", state)
		}
		if hooks.degradedCalls.Load() != 0 {
			t.Fatalf("degraded handler called %d times, want 0", hooks.degradedCalls.Load())
		}
		if hooks.startCalls.Load() != 1 {
			t.Fatalf("StartRuntime calls = %d, want 1", hooks.startCalls.Load())
		}
		if hooks.gotCfgPath != "/cfg/config.yaml" {
			t.Fatalf("StartRuntime cfgPath = %q, want /cfg/config.yaml", hooks.gotCfgPath)
		}
		if hooks.gotOpts != (LLMOptions{Keystore: "key-file", KeyFile: "/keys/key.bin"}) {
			t.Fatalf("StartRuntime opts = %+v", hooks.gotOpts)
		}
		if log.Len() != 0 {
			t.Fatalf("startup log = %q, want empty", log.String())
		}
	})

	t.Run("healthy runtime", func(t *testing.T) {
		rt := &fakeRuntime{
			handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "healthy")
			}),
		}
		hooks := &fakeHooks{runtime: rt}
		var log bytes.Buffer
		state := prepareLLMState(t.Context(), "/cfg/config.yaml", hooks, LLMOptions{}, false, &log)

		if state.runtime != rt {
			t.Fatalf("state.runtime = %v, want fake runtime", state.runtime)
		}
		if state.handler == nil {
			t.Fatal("state.handler = nil, want runtime handler")
		}
		rec := httptest.NewRecorder()
		state.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9090/healthz", http.NoBody))
		if rec.Body.String() != "healthy" {
			t.Fatalf("handler body = %q, want healthy", rec.Body.String())
		}
		if log.Len() != 0 {
			t.Fatalf("startup log = %q, want empty", log.String())
		}
	})

	t.Run("degraded loopback guard", func(t *testing.T) {
		hooks := &fakeHooks{
			startErr: errors.New("bad llm.yaml"),
			degraded: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, "degraded")
			}),
		}
		var log bytes.Buffer
		state := prepareLLMState(t.Context(), "/cfg/config.yaml", hooks, LLMOptions{}, false, &log)

		if state.runtime != nil {
			t.Fatalf("state.runtime = %v, want nil", state.runtime)
		}
		if state.handler == nil {
			t.Fatal("state.handler = nil, want degraded handler")
		}
		if !strings.Contains(log.String(), "LLM startup failed") || !strings.Contains(log.String(), "bad llm.yaml") {
			t.Fatalf("startup log = %q, want startup failure cause", log.String())
		}
		if hooks.degradedCalls.Load() != 1 {
			t.Fatalf("degraded handler calls = %d, want 1", hooks.degradedCalls.Load())
		}

		rec := httptest.NewRecorder()
		state.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9090/readyz", http.NoBody))
		if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != "degraded" {
			t.Fatalf("degraded response: status=%d body=%q, want 503 degraded", rec.Code, rec.Body.String())
		}

		evilReq := httptest.NewRequest(http.MethodGet, "http://evil.com/readyz", http.NoBody)
		evilReq.Host = "evil.com"
		evilRec := httptest.NewRecorder()
		state.handler.ServeHTTP(evilRec, evilReq)
		if evilRec.Code != http.StatusForbidden {
			t.Fatalf("loopback guard status = %d, want 403", evilRec.Code)
		}
	})

	t.Run("degraded non-loopback is not guarded", func(t *testing.T) {
		hooks := &fakeHooks{
			startErr: errors.New("bad llm.yaml"),
			degraded: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, "degraded")
			}),
		}
		var log bytes.Buffer
		state := prepareLLMState(t.Context(), "/cfg/config.yaml", hooks, LLMOptions{}, true, &log)
		if state.handler == nil {
			t.Fatal("state.handler = nil, want degraded handler")
		}

		req := httptest.NewRequest(http.MethodGet, "http://evil.com/readyz", http.NoBody)
		req.Host = "evil.com"
		rec := httptest.NewRecorder()
		state.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("non-loopback degraded status = %d, want 503", rec.Code)
		}
	})

	if got := degradedLLMState(nil, false); got.handler != nil || got.runtime != nil || got.hooks != nil {
		t.Fatalf("degradedLLMState(nil) = %+v, want zero state", got)
	}
}

func TestInitializeLLMStateRequiresValidAddrAndSkipsNilHooks(t *testing.T) {
	t.Run("invalid addr for HTTP hooks", func(t *testing.T) {
		hooks := &fakeHooks{}
		app := &appContext{cfg: &config.Config{Server: config.ServerConfig{Addr: "not-an-addr"}}}
		_, err := initializeLLMState(t.Context(), app, hooks, LLMOptions{}, true)
		if err == nil || !strings.Contains(err.Error(), "failed to configure gateway handler") {
			t.Fatalf("initializeLLMState error = %v, want gateway handler error", err)
		}
		if hooks.startCalls.Load() != 0 {
			t.Fatalf("StartRuntime calls = %d, want 0", hooks.startCalls.Load())
		}
	})

	t.Run("nil hooks skips addr validation", func(t *testing.T) {
		app := &appContext{cfg: &config.Config{Server: config.ServerConfig{Addr: "not-an-addr"}}}
		state, err := initializeLLMState(t.Context(), app, nil, LLMOptions{}, true)
		if err != nil {
			t.Fatalf("initializeLLMState error = %v, want nil for nil hooks", err)
		}
		if state.handler != nil || state.runtime != nil {
			t.Fatalf("state = %+v, want zero state", state)
		}
	})

	t.Run("stdio skips addr validation", func(t *testing.T) {
		hooks := &fakeHooks{}
		app := &appContext{
			cfg:     &config.Config{Server: config.ServerConfig{Addr: "not-an-addr"}},
			cfgPath: "/cfg/config.yaml",
		}
		state, err := initializeLLMState(t.Context(), app, hooks, LLMOptions{}, false)
		if err != nil {
			t.Fatalf("initializeLLMState error = %v, want nil for stdio", err)
		}
		if state.handler != nil || state.runtime != nil {
			t.Fatalf("state = %+v, want zero state", state)
		}
		if hooks.startCalls.Load() != 1 {
			t.Fatalf("StartRuntime calls = %d, want 1", hooks.startCalls.Load())
		}
		if hooks.gotOpts != (LLMOptions{}) {
			t.Fatalf("stdio StartRuntime opts = %+v, want zero listener auth", hooks.gotOpts)
		}
	})

	t.Run("missing llm config", func(t *testing.T) {
		hooks := &fakeHooks{}
		app := &appContext{
			cfg:     &config.Config{Server: config.ServerConfig{Addr: "127.0.0.1:9090"}},
			cfgPath: "/cfg/config.yaml",
		}
		state, err := initializeLLMState(t.Context(), app, hooks, LLMOptions{Keystore: "key-file"}, true)
		if err != nil {
			t.Fatalf("initializeLLMState error = %v", err)
		}
		if state.handler != nil || state.runtime != nil {
			t.Fatalf("state = %+v, want zero state", state)
		}
		if hooks.startCalls.Load() != 1 {
			t.Fatalf("StartRuntime calls = %d, want 1", hooks.startCalls.Load())
		}
		if hooks.gotCfgPath != "/cfg/config.yaml" || hooks.gotOpts != (LLMOptions{Keystore: "key-file", ListenAddr: "127.0.0.1:9090"}) {
			t.Fatalf("StartRuntime got cfgPath=%q opts=%+v", hooks.gotCfgPath, hooks.gotOpts)
		}
	})
}

func TestInitializeLLMStatePassesUnifiedListenerAuth(t *testing.T) {
	t.Run("non-loopback resolves auth_token_file token", func(t *testing.T) {
		t.Setenv(auth.GatewayTokenEnv, "")
		dir := t.TempDir()
		tokenPath := filepath.Join(dir, "gateway.token")
		if err := os.WriteFile(tokenPath, []byte("file-gw-token\n"), 0o600); err != nil {
			t.Fatalf("write token file: %v", err)
		}
		hooks := &fakeHooks{}
		app := &appContext{
			cfg:     &config.Config{Server: config.ServerConfig{Addr: "0.0.0.0:9090", AuthTokenFile: tokenPath}},
			cfgPath: filepath.Join(dir, "config.yaml"),
		}
		state, err := initializeLLMState(t.Context(), app, hooks, LLMOptions{Keystore: "key-file", KeyFile: "/keys/key.bin"}, true)
		if err != nil {
			t.Fatalf("initializeLLMState error = %v", err)
		}
		if state.handler != nil || state.runtime != nil {
			t.Fatalf("state = %+v, want zero state from fakeHooks", state)
		}
		if hooks.startCalls.Load() != 1 {
			t.Fatalf("StartRuntime calls = %d, want 1", hooks.startCalls.Load())
		}
		want := LLMOptions{Keystore: "key-file", KeyFile: "/keys/key.bin", ListenAddr: "0.0.0.0:9090", GatewayToken: "file-gw-token"}
		if hooks.gotOpts != want {
			t.Fatalf("StartRuntime opts = %+v, want %+v", hooks.gotOpts, want)
		}
	})

	t.Run("loopback ignores missing token file", func(t *testing.T) {
		t.Setenv(auth.GatewayTokenEnv, "")
		hooks := &fakeHooks{}
		app := &appContext{
			cfg:     &config.Config{Server: config.ServerConfig{Addr: "127.0.0.1:9090", AuthTokenFile: "/missing/gateway.token"}},
			cfgPath: "/cfg/config.yaml",
		}
		if _, err := initializeLLMState(t.Context(), app, hooks, LLMOptions{Keystore: "keychain"}, true); err != nil {
			t.Fatalf("initializeLLMState error = %v", err)
		}
		want := LLMOptions{Keystore: "keychain", ListenAddr: "127.0.0.1:9090"}
		if hooks.gotOpts != want {
			t.Fatalf("StartRuntime opts = %+v, want %+v", hooks.gotOpts, want)
		}
	})

	t.Run("loopback forwards loadable env token", func(t *testing.T) {
		t.Setenv(auth.GatewayTokenEnv, "env-gw-token")
		hooks := &fakeHooks{}
		app := &appContext{
			cfg:     &config.Config{Server: config.ServerConfig{Addr: "localhost:9090"}},
			cfgPath: "/cfg/config.yaml",
		}
		if _, err := initializeLLMState(t.Context(), app, hooks, LLMOptions{}, true); err != nil {
			t.Fatalf("initializeLLMState error = %v", err)
		}
		want := LLMOptions{ListenAddr: "localhost:9090", GatewayToken: "env-gw-token"}
		if hooks.gotOpts != want {
			t.Fatalf("StartRuntime opts = %+v, want %+v", hooks.gotOpts, want)
		}
	})

	t.Run("non-loopback missing token fails before runtime start", func(t *testing.T) {
		t.Setenv(auth.GatewayTokenEnv, "")
		hooks := &fakeHooks{}
		app := &appContext{
			cfg:     &config.Config{Server: config.ServerConfig{Addr: "0.0.0.0:9090"}},
			cfgPath: "/cfg/config.yaml",
		}
		_, err := initializeLLMState(t.Context(), app, hooks, LLMOptions{}, true)
		if err == nil || !strings.Contains(err.Error(), "gateway token") {
			t.Fatalf("initializeLLMState error = %v, want gateway token error", err)
		}
		if hooks.startCalls.Load() != 0 {
			t.Fatalf("StartRuntime calls = %d, want 0", hooks.startCalls.Load())
		}
	})
}

func TestUnifiedNonLoopbackMCPBearerAuthWrapsOnlyMCP(t *testing.T) {
	t.Setenv(auth.GatewayTokenEnv, "")
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "gateway.token")
	if err := os.WriteFile(tokenPath, []byte("mcp-gateway-token\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	upstream := transport.NewUpstreamServer(registry.New())
	mcpHandler, err := buildGatewayHandler(upstream, config.ServerConfig{Addr: "0.0.0.0:9090", AuthTokenFile: tokenPath})
	if err != nil {
		t.Fatalf("buildGatewayHandler: %v", err)
	}
	llm := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer zone-token" {
			http.Error(w, "llm auth required", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, "llm")
	})
	unified := buildUnifiedHandler(mcpHandler, llm)

	llmReq := httptest.NewRequest(http.MethodPost, "http://gateway.test/v1/messages", http.NoBody)
	llmReq.Header.Set("Authorization", "Bearer zone-token")
	llmRec := httptest.NewRecorder()
	unified.ServeHTTP(llmRec, llmReq)
	if llmRec.Code != http.StatusOK || llmRec.Body.String() != "llm" {
		t.Fatalf("LLM route with zone token: status=%d body=%q, want 200 llm", llmRec.Code, llmRec.Body.String())
	}

	for _, tc := range []struct {
		name   string
		header string
	}{
		{name: "missing bearer"},
		{name: "zone token instead of MCP gateway token", header: "Bearer zone-token"},
	} {
		req := httptest.NewRequest(http.MethodPost, "http://gateway.test/mcp", strings.NewReader(initializeRequestPayload))
		req.Header.Set("Content-Type", "application/json")
		if tc.header != "" {
			req.Header.Set("Authorization", tc.header)
		}
		rec := httptest.NewRecorder()
		unified.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: MCP status = %d, want 401", tc.name, rec.Code)
		}
	}

	mcpReq := httptest.NewRequest(http.MethodPost, "http://gateway.test/mcp", strings.NewReader(initializeRequestPayload))
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("Authorization", "Bearer mcp-gateway-token")
	mcpRec := httptest.NewRecorder()
	unified.ServeHTTP(mcpRec, mcpReq)
	if mcpRec.Code != http.StatusOK {
		t.Fatalf("MCP route with gateway token status = %d, want 200", mcpRec.Code)
	}
}

func TestServeHTTPWithHooksHealthyCommitsRegistersAndDrains(t *testing.T) {
	events := make(chan string, 16)
	original := newInheritedListener(t)
	readyR := readyPipe(t)
	_ = replaceStdinWithPipe(t)

	reg := registry.New()
	if err := reg.Register(domain.NewModule(domain.ModuleConfig{
		Name: "drainable", Transport: domain.TransportStdio, Command: "/bin/echo",
	}), &eventStopClient{events: events}); err != nil {
		t.Fatalf("register module: %v", err)
	}
	rt := &fakeRuntime{
		handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "llm-handler:"+r.URL.Path)
		}),
		events: events,
	}
	hooks := &fakeHooks{
		runtime: rt,
		degraded: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "degraded-handler:"+r.URL.Path)
		}),
	}
	app := &appContext{
		cfg:     &config.Config{Server: config.ServerConfig{Addr: "127.0.0.1:0"}},
		cfgPath: t.TempDir() + "/config.yaml",
		reg:     reg,
	}
	state := prepareLLMState(t.Context(), app.cfgPath, hooks, LLMOptions{Keystore: "key-file", KeyFile: "/key"}, false, io.Discard)
	upstream := transport.NewUpstreamServer(reg)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() { done <- serveHTTPWithHooks(app, upstream, cancel, signals, state) }()

	waitForReadyLine(t, readyR)
	expectEvent(t, events, "commit")
	expectEvent(t, events, "register")

	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	t.Cleanup(client.CloseIdleConnections)
	baseURL := "http://" + original.Addr().String()

	status, body := httpDo(t, client, http.MethodGet, baseURL+"/v1/messages", "")
	if status != http.StatusOK || body != "llm-handler:/v1/messages" {
		t.Fatalf("GET /v1/messages: status=%d body=%q, want 200 llm-handler", status, body)
	}
	status, body = httpDo(t, client, http.MethodGet, baseURL+"/healthz", "")
	if status != http.StatusOK || body != "llm-handler:/healthz" {
		t.Fatalf("GET /healthz: status=%d body=%q, want 200 llm-handler", status, body)
	}
	status, body = httpDo(t, client, http.MethodPost, baseURL+"/mcp", initializeRequestPayload)
	if status != http.StatusOK || strings.Contains(body, "llm-handler") {
		t.Fatalf("POST /mcp: status=%d body=%q, want 200 MCP response", status, body)
	}

	signals <- syscall.SIGTERM
	if err := waitServeDone(t, done); err != nil {
		t.Fatalf("serveHTTPWithHooks returned %v after signal", err)
	}
	expectEvent(t, events, "drain")
	expectEvent(t, events, "shutdown")
	expectEvent(t, events, "module-stop")
	expectEvent(t, events, "close")
	if ctx.Err() != context.Canceled {
		t.Fatalf("app context err = %v, want context.Canceled", ctx.Err())
	}
	if hooks.degradedCalls.Load() != 0 {
		t.Fatalf("degraded handler calls = %d, want 0", hooks.degradedCalls.Load())
	}
}

func TestServeHTTPWithHooksCommitFailureFallsBackDegraded(t *testing.T) {
	events := make(chan string, 16)
	original := newInheritedListener(t)
	readyR := readyPipe(t)
	_ = replaceStdinWithPipe(t)
	stderr := captureStderr(t)

	rt := &fakeRuntime{
		handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "runtime-handler:"+r.URL.Path)
		}),
		events:    events,
		commitErr: errors.New("commit token failed"),
		closeErr:  errors.New("close runtime failed"),
	}
	hooks := &fakeHooks{
		runtime: rt,
		degraded: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Degraded", "yes")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "degraded-handler:"+r.URL.Path)
		}),
	}
	reg := registry.New()
	app := &appContext{
		cfg:     &config.Config{Server: config.ServerConfig{Addr: "127.0.0.1:0"}},
		cfgPath: t.TempDir() + "/config.yaml",
		reg:     reg,
	}
	state := prepareLLMState(t.Context(), app.cfgPath, hooks, LLMOptions{}, false, io.Discard)
	upstream := transport.NewUpstreamServer(reg)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() { done <- serveHTTPWithHooks(app, upstream, cancel, signals, state) }()

	waitForReadyLine(t, readyR)
	expectEvent(t, events, "commit")
	expectEvent(t, events, "shutdown")
	expectEvent(t, events, "close")
	expectNoEvent(t, events, "after commit failure before serving")
	if hooks.degradedCalls.Load() != 1 {
		t.Fatalf("degraded handler calls = %d, want 1", hooks.degradedCalls.Load())
	}

	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	t.Cleanup(client.CloseIdleConnections)
	baseURL := "http://" + original.Addr().String()

	status, body := httpDo(t, client, http.MethodGet, baseURL+"/readyz", "")
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "degraded-handler:/readyz") {
		t.Fatalf("GET /readyz: status=%d body=%q, want 503 degraded marker", status, body)
	}
	status, _ = httpDoHost(t, client, http.MethodGet, baseURL+"/readyz", "", "evil.com")
	if status != http.StatusForbidden {
		t.Fatalf("degraded /readyz with non-loopback Host status = %d, want 403", status)
	}
	status, body = httpDo(t, client, http.MethodPost, baseURL+"/mcp", initializeRequestPayload)
	if status != http.StatusOK || strings.Contains(body, "degraded-handler") {
		t.Fatalf("POST /mcp: status=%d body=%q, want 200 MCP response", status, body)
	}

	signals <- syscall.SIGTERM
	if err := waitServeDone(t, done); err != nil {
		t.Fatalf("serveHTTPWithHooks returned %v after signal", err)
	}
	expectNoEvent(t, events, "after degraded drain")
	if ctx.Err() != context.Canceled {
		t.Fatalf("app context err = %v, want context.Canceled", ctx.Err())
	}

	logs := stderr.stop()
	for _, want := range []string{"LLM startup failed", "commit token failed", "close runtime failed"} {
		if !strings.Contains(logs, want) {
			t.Errorf("stderr = %q, want substring %q", logs, want)
		}
	}
}

func TestServeHTTPWithHooksCleansUpRuntimeOnSetupErrors(t *testing.T) {
	t.Run("gateway config error", func(t *testing.T) {
		t.Setenv(auth.GatewayTokenEnv, "")
		events := make(chan string, 8)
		rt := &fakeRuntime{handler: http.NotFoundHandler(), events: events}
		state := llmWorkerState{
			handler: rt.Handler(),
			runtime: rt,
			hooks:   &fakeHooks{degraded: http.NotFoundHandler()},
		}
		app := &appContext{
			cfg: &config.Config{Server: config.ServerConfig{Addr: "0.0.0.0:9090"}},
			reg: registry.New(),
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err := serveHTTPWithHooks(app, transport.NewUpstreamServer(app.reg), cancel, make(chan os.Signal, 1), state)
		if err == nil || !strings.Contains(err.Error(), "failed to configure gateway handler") {
			t.Fatalf("serveHTTPWithHooks error = %v, want gateway handler error", err)
		}
		expectEvent(t, events, "shutdown")
		expectEvent(t, events, "close")
		expectNoEvent(t, events, "after setup error cleanup")
		if ctx.Err() != nil {
			t.Fatalf("context canceled on setup error: %v", ctx.Err())
		}
	})

	t.Run("listener error", func(t *testing.T) {
		t.Setenv(supervisor.ListenerFDEnv, "2")
		events := make(chan string, 8)
		rt := &fakeRuntime{handler: http.NotFoundHandler(), events: events}
		state := llmWorkerState{
			handler: rt.Handler(),
			runtime: rt,
			hooks:   &fakeHooks{degraded: http.NotFoundHandler()},
		}
		app := &appContext{
			cfg: &config.Config{Server: config.ServerConfig{Addr: "127.0.0.1:0"}},
			reg: registry.New(),
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err := serveHTTPWithHooks(app, transport.NewUpstreamServer(app.reg), cancel, make(chan os.Signal, 1), state)
		if err == nil || !strings.Contains(err.Error(), "failed to listen") {
			t.Fatalf("serveHTTPWithHooks error = %v, want listen error", err)
		}
		expectEvent(t, events, "shutdown")
		expectEvent(t, events, "close")
		expectNoEvent(t, events, "after listener error cleanup")
		if ctx.Err() != nil {
			t.Fatalf("context canceled on listener error: %v", ctx.Err())
		}
	})
}

func TestDrainGatewayWithHooksOrderAndCloseLast(t *testing.T) {
	events := make(chan string, 16)
	reg := registry.New()
	if err := reg.Register(domain.NewModule(domain.ModuleConfig{
		Name: "module", Transport: domain.TransportStdio, Command: "/bin/echo",
	}), &eventStopClient{events: events}); err != nil {
		t.Fatalf("register module: %v", err)
	}
	app := &appContext{reg: reg}
	upstream := transport.NewUpstreamServer(reg)
	ln, err := transport.ListenReusePort("127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenReusePort: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	started := make(chan struct{})
	release := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		events <- "handler-done"
		w.WriteHeader(http.StatusNoContent)
	})
	tracker := supervisor.NewConnTracker()
	serveErr := make(chan error, 1)
	go func() { serveErr <- upstream.ServeListenerWithConnState(ln, handler, tracker.ConnState) }()

	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	t.Cleanup(client.CloseIdleConnections)
	statusCh := make(chan int, 1)
	reqErrCh := make(chan error, 1)
	go func() {
		resp, reqErr := client.Get("http://" + ln.Addr().String() + "/")
		if reqErr != nil {
			reqErrCh <- reqErr
			return
		}
		_ = resp.Body.Close()
		statusCh <- resp.StatusCode
	}()
	waitClosedCh(t, started, 5*time.Second, "in-flight request never reached handler")

	rt := &fakeRuntime{handler: http.NotFoundHandler(), events: events}
	ctx, cancel := context.WithCancel(t.Context())
	drainDone := make(chan struct{})
	go func() {
		drainGatewayWithHooks(app, upstream, cancel, tracker, rt)
		close(drainDone)
	}()

	expectEvent(t, events, "drain")
	expectEvent(t, events, "shutdown")
	expectNoEvent(t, events, "while request is still in flight")

	close(release)
	select {
	case status := <-statusCh:
		if status != http.StatusNoContent {
			t.Fatalf("in-flight status = %d, want 204", status)
		}
	case err := <-reqErrCh:
		t.Fatalf("in-flight request failed during drain: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight request did not complete after release")
	}
	waitClosedCh(t, drainDone, 5*time.Second, "drainGatewayWithHooks did not return")
	expectEvent(t, events, "handler-done")
	expectEvent(t, events, "module-stop")
	expectEvent(t, events, "close")
	if ctx.Err() != context.Canceled {
		t.Fatalf("app context err = %v, want context.Canceled", ctx.Err())
	}
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("ServeListener returned %v after drain", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeListener did not return after drain")
	}
}

func TestDrainGatewayCreatesFreshMCPContextAfterLLMDrain(t *testing.T) {
	events := make(chan string, 8)
	stopped := make(chan stopObservation, 1)
	reg := registry.New()
	if err := reg.Register(domain.NewModule(domain.ModuleConfig{
		Name: "module", Transport: domain.TransportStdio, Command: "/bin/echo",
	}), &contextStopClient{stopped: stopped}); err != nil {
		t.Fatalf("register module: %v", err)
	}
	app := &appContext{reg: reg}
	upstream := transport.NewUpstreamServer(reg)
	runtime := &fakeRuntime{
		handler:    http.NotFoundHandler(),
		events:     events,
		drainDelay: 100 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(t.Context())
	drainGatewayWithHooksTimeout(app, upstream, cancel, nil, runtime, 50*time.Millisecond)

	expectEvent(t, events, "drain")
	expectEvent(t, events, "shutdown")
	expectEvent(t, events, "close")
	select {
	case observation := <-stopped:
		if observation.err != nil {
			t.Fatalf("module Stop context expired before MCP drain: %v", observation.err)
		}
		if !observation.hasDeadline || !observation.futureDeadline {
			t.Fatalf("module Stop context hasDeadline=%v futureDeadline=%v, want fresh MCP deadline", observation.hasDeadline, observation.futureDeadline)
		}
	default:
		t.Fatal("module client was not stopped during drain")
	}
	if ctx.Err() != context.Canceled {
		t.Fatalf("app context err = %v, want context.Canceled", ctx.Err())
	}
}

func TestRunSupervisorWorkerArgsIncludeLLMFlagsAndTimeouts(t *testing.T) {
	t.Parallel()

	cfgPath := "/cfg/config.yaml"
	cases := []struct {
		name string
		opts LLMOptions
		want []string
	}{
		{
			name: "no llm flags",
			want: []string{"serve", "--worker", "--config", cfgPath},
		},
		{
			name: "keystore and key file",
			opts: LLMOptions{Keystore: "key-file", KeyFile: "/keys/key.bin"},
			want: []string{"serve", "--worker", "--config", cfgPath, "--keystore", "key-file", "--key-file", "/keys/key.bin"},
		},
		{
			name: "keystore only",
			opts: LLMOptions{Keystore: "keychain"},
			want: []string{"serve", "--worker", "--config", cfgPath, "--keystore", "keychain"},
		},
		{
			name: "key file only",
			opts: LLMOptions{KeyFile: "/keys/key.bin"},
			want: []string{"serve", "--worker", "--config", cfgPath, "--key-file", "/keys/key.bin"},
		},
	}
	for _, tc := range cases {
		got := buildWorkerArgs(cfgPath, tc.opts)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: buildWorkerArgs = %v, want %v", tc.name, got, tc.want)
		}
	}

	cfg := config.DefaultConfig()
	cfg.Server.Addr = "127.0.0.1:9095"
	opts := LLMOptions{Keystore: "key-file", KeyFile: "/keys/key.bin"}
	supCfg := supervisorConfig(cfg, cfgPath, "/bin/veronica", "/cfg/veronica.pid", opts)
	if supCfg.ListenAddr != cfg.Server.Addr {
		t.Errorf("ListenAddr = %q, want %q", supCfg.ListenAddr, cfg.Server.Addr)
	}
	if supCfg.PidPath != "/cfg/veronica.pid" {
		t.Errorf("PidPath = %q, want /cfg/veronica.pid", supCfg.PidPath)
	}
	if supCfg.ExecPath != "/bin/veronica" {
		t.Errorf("ExecPath = %q, want /bin/veronica", supCfg.ExecPath)
	}
	if !slices.Equal(supCfg.WorkerArgs, buildWorkerArgs(cfgPath, opts)) {
		t.Errorf("WorkerArgs = %v, want %v", supCfg.WorkerArgs, buildWorkerArgs(cfgPath, opts))
	}
	if supCfg.ReadyTimeout != 75*time.Second {
		t.Errorf("ReadyTimeout = %v, want 75s", supCfg.ReadyTimeout)
	}
	if supCfg.DrainTimeout != 45*time.Second {
		t.Errorf("DrainTimeout = %v, want 45s", supCfg.DrainTimeout)
	}
	if supCfg.RestartDelay != time.Second {
		t.Errorf("RestartDelay = %v, want 1s", supCfg.RestartDelay)
	}
}

func TestNewServeCmdWithHooksFlags(t *testing.T) {
	t.Parallel()

	for name, cmd := range map[string]*cobra.Command{
		"hooks":     NewServeCmdWithHooks("0.1.0", &fakeHooks{degraded: http.NotFoundHandler()}),
		"nil hooks": NewServeCmd("0.1.0"),
	} {
		for _, flag := range []string{"config", "stdio", "worker", "keystore", "key-file"} {
			if cmd.Flag(flag) == nil {
				t.Errorf("%s serve command missing --%s flag", name, flag)
			}
		}
		workerFlag := cmd.Flag("worker")
		if workerFlag == nil || !workerFlag.Hidden {
			t.Fatalf("%s serve command expected hidden --worker flag", name)
		}
	}
}

type fakeRuntime struct {
	handler    http.Handler
	events     chan<- string
	commitErr  error
	closeErr   error
	drainDelay time.Duration
}

func (r *fakeRuntime) record(name string) {
	if r.events != nil {
		r.events <- name
	}
}

func (r *fakeRuntime) Handler() http.Handler { return r.handler }

func (r *fakeRuntime) RegisterTools(*transport.UpstreamServer) { r.record("register") }

func (r *fakeRuntime) CommitToken() error {
	r.record("commit")
	return r.commitErr
}

func (r *fakeRuntime) Drain(ctx context.Context) error {
	if r.drainDelay > 0 {
		timer := time.NewTimer(r.drainDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	r.record("drain")
	return nil
}

func (r *fakeRuntime) Shutdown() { r.record("shutdown") }

func (r *fakeRuntime) Close() error {
	r.record("close")
	return r.closeErr
}

type fakeHooks struct {
	runtime       LLMRuntime
	startErr      error
	degraded      http.Handler
	startCalls    atomic.Int32
	degradedCalls atomic.Int32
	gotCfgPath    string
	gotOpts       LLMOptions
}

func (h *fakeHooks) StartRuntime(_ context.Context, cfgPath string, opts LLMOptions) (LLMRuntime, error) {
	h.startCalls.Add(1)
	h.gotCfgPath = cfgPath
	h.gotOpts = opts
	if h.startErr != nil {
		return nil, h.startErr
	}
	return h.runtime, nil
}

func (h *fakeHooks) DegradedHandler() http.Handler {
	h.degradedCalls.Add(1)
	if h.degraded != nil {
		return h.degraded
	}
	return http.NotFoundHandler()
}

type eventStopClient struct {
	events chan<- string
}

func (c *eventStopClient) Start(context.Context) error { return nil }
func (c *eventStopClient) Stop(context.Context) error {
	c.events <- "module-stop"
	return nil
}
func (c *eventStopClient) ListTools(context.Context) ([]domain.Tool, error) { return nil, nil }
func (c *eventStopClient) CallTool(context.Context, domain.ToolCall) (domain.ToolResult, error) {
	return domain.ToolResult{}, nil
}
func (c *eventStopClient) Status() domain.ModuleStatus { return domain.StatusActive }

type stopObservation struct {
	err            error
	hasDeadline    bool
	futureDeadline bool
}

type contextStopClient struct {
	stopped chan<- stopObservation
}

func (c *contextStopClient) Start(context.Context) error { return nil }
func (c *contextStopClient) Stop(ctx context.Context) error {
	deadline, ok := ctx.Deadline()
	observation := stopObservation{err: ctx.Err(), hasDeadline: ok}
	if ok {
		observation.futureDeadline = deadline.After(time.Now())
	}
	c.stopped <- observation
	return nil
}
func (c *contextStopClient) ListTools(context.Context) ([]domain.Tool, error) { return nil, nil }
func (c *contextStopClient) CallTool(context.Context, domain.ToolCall) (domain.ToolResult, error) {
	return domain.ToolResult{}, nil
}
func (c *contextStopClient) Status() domain.ModuleStatus { return domain.StatusActive }

func newInheritedListener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	tcpLn, ok := ln.(*net.TCPListener)
	if !ok {
		t.Fatalf("listener type = %T, want *net.TCPListener", ln)
	}
	file, err := tcpLn.File()
	if err != nil {
		t.Fatalf("listener File: %v", err)
	}
	fd, err := syscall.Dup(int(file.Fd()))
	_ = file.Close()
	if err != nil {
		t.Fatalf("dup listener fd: %v", err)
	}
	t.Setenv(supervisor.ListenerFDEnv, strconv.Itoa(fd))
	return ln
}

func readyPipe(t *testing.T) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})
	t.Setenv(supervisor.ReadyFDEnv, strconv.Itoa(int(w.Fd())))
	return r
}

func waitForReadyLine(t *testing.T, r *os.File) {
	t.Helper()
	ready := make(chan string, 1)
	go func() {
		buf := make([]byte, 16)
		n, _ := r.Read(buf)
		ready <- string(buf[:n])
	}()
	select {
	case got := <-ready:
		if got != "ready\n" {
			t.Fatalf("ready payload = %q, want ready\\n", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("gateway never signalled ready")
	}
}

func waitServeDone(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return after signal")
		return nil
	}
}

func expectEvent(t *testing.T, events <-chan string, want string) {
	t.Helper()
	select {
	case got := <-events:
		if got != want {
			t.Fatalf("event = %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for event %q", want)
	}
}

func expectNoEvent(t *testing.T, events <-chan string, reason string) {
	t.Helper()
	select {
	case got := <-events:
		t.Fatalf("unexpected event %q %s", got, reason)
	default:
	}
}

func httpDo(t *testing.T, client *http.Client, method, url, body string) (int, string) {
	t.Helper()
	return httpDoHost(t, client, method, url, body, "")
}

func httpDoHost(t *testing.T, client *http.Client, method, url, body, host string) (int, string) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if host != "" {
		req.Host = host
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, url, err)
	}
	return resp.StatusCode, string(data)
}

type stderrCapture struct {
	old    *os.File
	read   *os.File
	write  *os.File
	done   chan string
	once   sync.Once
	output string
}

func captureStderr(t *testing.T) *stderrCapture {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	c := &stderrCapture{old: os.Stderr, read: r, write: w, done: make(chan string, 1)}
	os.Stderr = w
	go func() {
		data, _ := io.ReadAll(r)
		c.done <- string(data)
	}()
	t.Cleanup(func() { _ = c.stop() })
	return c
}

func (c *stderrCapture) stop() string {
	c.once.Do(func() {
		os.Stderr = c.old
		_ = c.write.Close()
		c.output = <-c.done
		_ = c.read.Close()
	})
	return c.output
}
