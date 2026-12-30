package llmcli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/osutil"
)

func TestBuildServeRuntimeExposesServicesAndClosesIdempotently(t *testing.T) {
	t.Setenv(osutil.GatewayTokenEnv, "")
	t.Setenv(drainGraceEnv, "")
	dir := t.TempDir()
	opts := runtimeTestOpts(t, dir)
	writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:0", "https://example.com"))
	seedProviderSecret(t, opts, "hf", "api_key", "seed-secret-value")

	rt, err := BuildServeRuntime(t.Context(), ServeOptions{
		ConfigDir: dir,
		Keystore:  "key-file",
		KeyFile:   opts.keyFile,
		Version:   "v-test",
	})
	if err != nil {
		t.Fatalf("BuildServeRuntime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if rt.Handler == nil {
		t.Fatal("Handler = nil")
	}
	if rt.Read == nil || rt.Control == nil {
		t.Fatalf("Read = %v, Control = %v, want both wired", rt.Read, rt.Control)
	}
	if rt.Drain == nil {
		t.Fatal("Drain = nil, want engine drain hook")
	}
	if rt.Shutdown == nil || rt.Close == nil {
		t.Fatal("Shutdown/Close = nil, want lifecycle hooks")
	}
	if rt.Addr != "127.0.0.1:0" {
		t.Fatalf("Addr = %q, want 127.0.0.1:0", rt.Addr)
	}
	if rt.CommitToken == nil {
		t.Fatal("CommitToken = nil, want loopback token installer")
	}
	snapshot, err := rt.Read.Status(t.Context())
	if err != nil {
		t.Fatalf("Read.Status: %v", err)
	}
	if snapshot.Version != "v-test" || snapshot.LLM != "ok" {
		t.Fatalf("Status = %+v, want version v-test llm ok", snapshot)
	}
	commitRuntimeToken(t, rt)
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(controlTokenPath(paths)); err != nil {
		t.Fatalf("stat control token: %v", err)
	}
	lockPath := paths.DB + workerLockSuffix
	info, err := os.Stat(lockPath)
	if err != nil {
		t.Fatalf("stat worker lock: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("worker lock mode = %o, want 600", info.Mode().Perm())
	}
	if err := rt.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	reacquired, err := acquireWorkerLock(lockPath)
	if err != nil {
		t.Fatalf("acquire worker lock after Close: %v", err)
	}
	defer func() { _ = reacquired.Release() }()
	if !reacquired.TryExclusive() {
		t.Fatal("TryExclusive = false after Close, want worker lock released")
	}
}

func TestBuildServeRuntimeMissingConfigDoesNotTouchState(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		opts func(dir string) ServeOptions
	}{
		{
			name: "default llm.yaml",
			opts: func(dir string) ServeOptions {
				return ServeOptions{
					ConfigDir: dir,
					Keystore:  "bogus-backend",
					KeyFile:   filepath.Join(dir, "missing.bin"),
					Version:   "test",
				}
			},
		},
		{
			name: "explicit missing config path",
			opts: func(dir string) ServeOptions {
				return ServeOptions{
					ConfigPath: filepath.Join(dir, "nested", "custom.yaml"),
					Keystore:   "bogus-backend",
					KeyFile:    filepath.Join(dir, "missing.bin"),
					Version:    "test",
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			_, err := BuildServeRuntime(t.Context(), tc.opts(dir))
			if err == nil {
				t.Fatal("BuildServeRuntime without llm.yaml succeeded")
			}
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("error = %v, want os.ErrNotExist", err)
			}
			entries, readErr := os.ReadDir(dir)
			if readErr != nil {
				t.Fatalf("ReadDir: %v", readErr)
			}
			if len(entries) != 0 {
				names := make([]string, 0, len(entries))
				for _, entry := range entries {
					names = append(names, entry.Name())
				}
				t.Fatalf("missing config created state: %v", names)
			}
		})
	}
}

func TestBuildServeRuntimeRequiresContext(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var nilCtx context.Context
	_, err := BuildServeRuntime(nilCtx, ServeOptions{ConfigDir: dir})
	if err == nil {
		t.Fatal("BuildServeRuntime(nil context) = nil error, want context required")
	}
	if err.Error() != "llmcli: context is required" {
		t.Fatalf("error = %q, want %q", err.Error(), "llmcli: context is required")
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil {
		t.Fatalf("ReadDir: %v", readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("nil context created state: %d entries", len(entries))
	}
}

func TestBuildServeRuntimeDrainGraceEnv(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		override time.Duration
		env      string
		want     time.Duration
	}{
		{name: "default", want: defaultDrainGrace},
		{name: "valid env milliseconds", env: "250ms", want: 250 * time.Millisecond},
		{name: "valid env seconds", env: "2s", want: 2 * time.Second},
		{name: "explicit override", override: time.Second, env: "250ms", want: time.Second},
		{name: "override beats invalid env", override: 3 * time.Second, env: "bogus", want: 3 * time.Second},
		{name: "invalid env", env: "not-a-duration", want: defaultDrainGrace},
		{name: "zero env", env: "0s", want: defaultDrainGrace},
		{name: "negative env", env: "-1s", want: defaultDrainGrace},
		{name: "whitespace env", env: "  ", want: defaultDrainGrace},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := parseDrainGrace(tc.override, tc.env); got != tc.want {
				t.Errorf("parseDrainGrace(%v, %q) = %v, want %v", tc.override, tc.env, got, tc.want)
			}
		})
	}
}

func TestParseDrainGraceCapsAtMax(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		override time.Duration
		env      string
		want     time.Duration
	}{
		{name: "env above max clamped", env: "60s", want: maxDrainGrace},
		{name: "env just above max clamped", env: "30001ms", want: maxDrainGrace},
		{name: "override above max clamped", override: 60 * time.Second, want: maxDrainGrace},
		{name: "valid env retained", env: "500ms", want: 500 * time.Millisecond},
		{name: "valid override retained", override: 500 * time.Millisecond, want: 500 * time.Millisecond},
		{name: "negative override default", override: -time.Second, want: defaultDrainGrace},
		{name: "invalid env default", env: "bogus", want: defaultDrainGrace},
		{name: "negative env default", env: "-1s", want: defaultDrainGrace},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := parseDrainGrace(tc.override, tc.env); got != tc.want {
				t.Errorf("parseDrainGrace(%v, %q) = %v, want %v", tc.override, tc.env, got, tc.want)
			}
		})
	}
}

func TestBuildServeRuntimeDrainGraceCapped(t *testing.T) {
	cases := []struct {
		name     string
		override time.Duration
		env      string
		want     time.Duration
	}{
		{name: "env above max capped", env: "60s", want: maxDrainGrace},
		{name: "override above max capped", override: 60 * time.Second, want: maxDrainGrace},
		{name: "valid 500ms retained", override: 500 * time.Millisecond, want: 500 * time.Millisecond},
		{name: "invalid env warns default", env: "bogus", want: defaultDrainGrace},
		{name: "negative override default", override: -time.Second, want: defaultDrainGrace},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(osutil.GatewayTokenEnv, "")
			t.Setenv(drainGraceEnv, tc.env)
			dir := t.TempDir()
			opts := runtimeTestOpts(t, dir)
			writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:0", "https://example.com"))
			rt, err := BuildServeRuntime(t.Context(), ServeOptions{
				ConfigDir:  dir,
				Keystore:   "key-file",
				KeyFile:    opts.keyFile,
				Version:    "test",
				DrainGrace: tc.override,
			})
			if err != nil {
				t.Fatalf("BuildServeRuntime: %v", err)
			}
			t.Cleanup(func() { _ = rt.Close() })
			if rt.drainGrace != tc.want {
				t.Errorf("drainGrace = %v, want %v", rt.drainGrace, tc.want)
			}
		})
	}
}

func TestBuildServeRuntimeReleasesLockOnOpenStoreError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:0", "https://example.com"))
	_, err := BuildServeRuntime(t.Context(), ServeOptions{
		ConfigDir: dir,
		Keystore:  "bogus-backend",
		Version:   "test",
	})
	if err == nil {
		t.Fatal("BuildServeRuntime with invalid keystore succeeded")
	}
	paths, pathErr := PathsForDir(dir)
	if pathErr != nil {
		t.Fatal(pathErr)
	}
	lockPath := paths.DB + workerLockSuffix
	if _, statErr := os.Stat(lockPath); statErr != nil {
		t.Fatalf("stat worker lock: %v", statErr)
	}
	lock, lockErr := acquireWorkerLock(lockPath)
	if lockErr != nil {
		t.Fatalf("acquire worker lock after failed build: %v", lockErr)
	}
	defer func() { _ = lock.Release() }()
	if !lock.TryExclusive() {
		t.Fatal("failed build left worker lock held")
	}
	assertNoDatabase(t, paths.DB)
}

func TestBuildServeRuntimeConfigPathDoesNotRelocateState(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(osutil.GatewayTokenEnv, "")
	t.Setenv(drainGraceEnv, "")
	customDir := t.TempDir()
	customConfig := filepath.Join(customDir, "custom.yaml")
	writeTestFile(t, customConfig, minimalLLMConfig("127.0.0.1:0", "https://example.com"), 0o600)
	keyPath := writeTestKeyFile(t, customDir)

	rt, err := BuildServeRuntime(t.Context(), ServeOptions{
		ConfigPath: customConfig,
		Keystore:   "key-file",
		KeyFile:    keyPath,
		Version:    "test",
	})
	if err != nil {
		t.Fatalf("BuildServeRuntime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if rt.Addr != "127.0.0.1:0" {
		t.Errorf("Addr = %q, want custom config addr 127.0.0.1:0", rt.Addr)
	}
	commitRuntimeToken(t, rt)

	paths, err := DefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	wantDir := filepath.Join(home, ".config", "veronica")
	if paths.ConfigDir != wantDir {
		t.Fatalf("DefaultPaths ConfigDir = %q, want %q", paths.ConfigDir, wantDir)
	}
	for _, statePath := range []string{paths.DB, paths.DB + workerLockSuffix, controlTokenPath(paths)} {
		if _, statErr := os.Stat(statePath); statErr != nil {
			t.Errorf("missing default state %s: %v", statePath, statErr)
		}
	}
	for _, relocated := range []string{
		filepath.Join(customDir, "llm.db"),
		filepath.Join(customDir, "llm.db"+workerLockSuffix),
		filepath.Join(customDir, "control.token"),
	} {
		if _, statErr := os.Stat(relocated); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("state relocated beside --config: %s stat error = %v, want not-exist", relocated, statErr)
		}
	}
}

func TestBuildServeRuntimeUsesUnifiedListenerAddr(t *testing.T) {
	t.Run("unified loopback overrides non-loopback llm.yaml", func(t *testing.T) {
		t.Setenv(osutil.GatewayTokenEnv, "")
		t.Setenv(drainGraceEnv, "")
		dir := t.TempDir()
		opts := runtimeTestOpts(t, dir)
		writeLLMConfig(t, dir, minimalLLMConfig("0.0.0.0:9092", "https://example.com"))

		rt, err := BuildServeRuntime(t.Context(), ServeOptions{
			ConfigDir:    dir,
			Keystore:     "key-file",
			KeyFile:      opts.keyFile,
			Version:      "test",
			ListenerAddr: "127.0.0.1:9090",
		})
		if err != nil {
			t.Fatalf("BuildServeRuntime: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		if rt.Addr != "127.0.0.1:9090" {
			t.Errorf("Addr = %q, want 127.0.0.1:9090", rt.Addr)
		}

		commitRuntimeToken(t, rt)
		paths, err := PathsForDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, statErr := os.Stat(controlTokenPath(paths)); statErr != nil {
			t.Fatalf("loopback unified runtime did not generate control.token: %v", statErr)
		}
		ready := httptest.NewRecorder()
		rt.Handler.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9090/readyz", http.NoBody))
		if ready.Code != http.StatusOK {
			t.Fatalf("loopback unified /readyz without auth status = %d, want 200 (body %s)", ready.Code, ready.Body.String())
		}
		messages := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:9090/v1/messages", strings.NewReader(`{"model":"hf/Smart"}`))
		req.Header.Set("Content-Type", "application/json")
		rt.Handler.ServeHTTP(messages, req)
		if messages.Code == http.StatusUnauthorized {
			t.Fatalf("loopback unified inference without token status = 401, want allowed (body %s)", messages.Body.String())
		}
	})

	t.Run("unified non-loopback uses gateway token and ignores llm.yaml", func(t *testing.T) {
		t.Setenv(osutil.GatewayTokenEnv, "")
		t.Setenv(drainGraceEnv, "")
		dir := t.TempDir()
		opts := runtimeTestOpts(t, dir)
		llmTokenPath := filepath.Join(dir, "llm-gateway.token")
		writeTestFile(t, llmTokenPath, "llm-yaml-token\n", 0o600)
		writeLLMConfig(t, dir, fmt.Sprintf(`server:
  addr: "127.0.0.1:9092"
  gateway_token_file: %s
zones:
  work: {}
providers:
  hf:
    dialect: anthropiccompat
    zone: work
    base_url: https://example.com
    credential:
      secret: api_key
`, llmTokenPath))

		rt, err := BuildServeRuntime(t.Context(), ServeOptions{
			ConfigDir:    dir,
			Keystore:     "key-file",
			KeyFile:      opts.keyFile,
			Version:      "test",
			ListenerAddr: "0.0.0.0:9090",
			GatewayToken: "gw",
		})
		if err != nil {
			t.Fatalf("BuildServeRuntime: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		if rt.Addr != "0.0.0.0:9090" {
			t.Errorf("Addr = %q, want 0.0.0.0:9090", rt.Addr)
		}
		if rt.CommitToken != nil {
			t.Fatal("CommitToken != nil on non-loopback unified runtime, want nil")
		}
		paths, err := PathsForDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, statErr := os.Stat(controlTokenPath(paths)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("control.token created on non-loopback unified runtime: %v", statErr)
		}

		readyNoAuth := httptest.NewRecorder()
		rt.Handler.ServeHTTP(readyNoAuth, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9090/readyz", http.NoBody))
		if readyNoAuth.Code != http.StatusUnauthorized {
			t.Fatalf("non-loopback unified /readyz without auth status = %d, want 401", readyNoAuth.Code)
		}
		readyWrong := httptest.NewRecorder()
		wrongReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9090/readyz", http.NoBody)
		wrongReq.Header.Set("Authorization", "Bearer llm-yaml-token")
		rt.Handler.ServeHTTP(readyWrong, wrongReq)
		if readyWrong.Code != http.StatusUnauthorized {
			t.Fatalf("non-loopback unified /readyz with llm.yaml token status = %d, want 401", readyWrong.Code)
		}
		readyAuth := httptest.NewRecorder()
		authReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9090/readyz", http.NoBody)
		authReq.Header.Set("Authorization", "Bearer gw")
		rt.Handler.ServeHTTP(readyAuth, authReq)
		if readyAuth.Code != http.StatusOK {
			t.Fatalf("non-loopback unified /readyz with gateway token status = %d, want 200 (body %s)", readyAuth.Code, readyAuth.Body.String())
		}

		controlNoAuth := httptest.NewRecorder()
		rt.Handler.ServeHTTP(controlNoAuth, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9090/control/v1/status", http.NoBody))
		if controlNoAuth.Code != http.StatusUnauthorized {
			t.Fatalf("unified control without auth status = %d, want 401", controlNoAuth.Code)
		}
		controlAuth := httptest.NewRecorder()
		controlReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9090/control/v1/status", http.NoBody)
		controlReq.Header.Set("Authorization", "Bearer gw")
		rt.Handler.ServeHTTP(controlAuth, controlReq)
		if controlAuth.Code != http.StatusOK {
			t.Fatalf("unified control with gateway token status = %d, want 200 (body %s)", controlAuth.Code, controlAuth.Body.String())
		}
	})

	t.Run("unified non-loopback without gateway token errors", func(t *testing.T) {
		t.Setenv(osutil.GatewayTokenEnv, "")
		t.Setenv(drainGraceEnv, "")
		dir := t.TempDir()
		opts := runtimeTestOpts(t, dir)
		writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:9092", "https://example.com"))

		rt, err := BuildServeRuntime(t.Context(), ServeOptions{
			ConfigDir:    dir,
			Keystore:     "key-file",
			KeyFile:      opts.keyFile,
			Version:      "test",
			ListenerAddr: "0.0.0.0:9090",
		})
		if err == nil {
			_ = rt.Close()
			t.Fatal("unified non-loopback without gateway token succeeded")
		}
		if !strings.Contains(err.Error(), "gateway token") || !strings.Contains(err.Error(), "0.0.0.0:9090") {
			t.Fatalf("error = %v, want gateway token error mentioning listener addr", err)
		}
		paths, pathErr := PathsForDir(dir)
		if pathErr != nil {
			t.Fatal(pathErr)
		}
		assertNoDatabase(t, paths.DB)
	})

	t.Run("standalone keeps llm.yaml addr and gateway token behavior", func(t *testing.T) {
		t.Setenv(osutil.GatewayTokenEnv, "")
		t.Setenv(drainGraceEnv, "")

		loopbackDir := t.TempDir()
		loopbackOpts := runtimeTestOpts(t, loopbackDir)
		writeLLMConfig(t, loopbackDir, minimalLLMConfig("127.0.0.1:9092", "https://example.com"))
		loopbackRuntime, err := BuildServeRuntime(t.Context(), ServeOptions{
			ConfigDir:    loopbackDir,
			Keystore:     "key-file",
			KeyFile:      loopbackOpts.keyFile,
			Version:      "test",
			GatewayToken: "ignored-in-standalone",
		})
		if err != nil {
			t.Fatalf("standalone loopback BuildServeRuntime: %v", err)
		}
		t.Cleanup(func() { _ = loopbackRuntime.Close() })
		if loopbackRuntime.CommitToken == nil {
			t.Fatal("standalone loopback CommitToken = nil, want control token installer")
		}
		if loopbackRuntime.Addr != "127.0.0.1:9092" {
			t.Errorf("standalone loopback Addr = %q, want llm.yaml addr 127.0.0.1:9092", loopbackRuntime.Addr)
		}
		commitRuntimeToken(t, loopbackRuntime)
		loopbackPaths, err := PathsForDir(loopbackDir)
		if err != nil {
			t.Fatal(err)
		}
		if _, statErr := os.Stat(controlTokenPath(loopbackPaths)); statErr != nil {
			t.Fatalf("standalone loopback did not generate control.token: %v", statErr)
		}

		nonLoopbackDir := t.TempDir()
		nonLoopbackOpts := runtimeTestOpts(t, nonLoopbackDir)
		writeLLMConfig(t, nonLoopbackDir, minimalLLMConfig("0.0.0.0:9092", "https://example.com"))
		rt, err := BuildServeRuntime(t.Context(), ServeOptions{
			ConfigDir:    nonLoopbackDir,
			Keystore:     "key-file",
			KeyFile:      nonLoopbackOpts.keyFile,
			Version:      "test",
			GatewayToken: "ignored-in-standalone",
		})
		if err == nil {
			_ = rt.Close()
			t.Fatal("standalone non-loopback without llm.yaml/env gateway token succeeded")
		}
		if !strings.Contains(err.Error(), "gateway token") {
			t.Fatalf("error = %v, want gateway token error", err)
		}

		t.Setenv(osutil.GatewayTokenEnv, "standalone-gw")
		rt, err = BuildServeRuntime(t.Context(), ServeOptions{
			ConfigDir: nonLoopbackDir,
			Keystore:  "key-file",
			KeyFile:   nonLoopbackOpts.keyFile,
			Version:   "test",
		})
		if err != nil {
			t.Fatalf("standalone non-loopback with env gateway token: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		readyNoAuth := httptest.NewRecorder()
		rt.Handler.ServeHTTP(readyNoAuth, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9092/readyz", http.NoBody))
		if readyNoAuth.Code != http.StatusUnauthorized {
			t.Fatalf("standalone non-loopback /readyz without auth status = %d, want 401", readyNoAuth.Code)
		}
		readyAuth := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9092/readyz", http.NoBody)
		req.Header.Set("Authorization", "Bearer standalone-gw")
		rt.Handler.ServeHTTP(readyAuth, req)
		if readyAuth.Code != http.StatusOK {
			t.Fatalf("standalone non-loopback /readyz with token status = %d, want 200 (body %s)", readyAuth.Code, readyAuth.Body.String())
		}
	})
}

func TestBuildServeRuntimeCloseSkipsCheckpointWhileWorkerOverlaps(t *testing.T) {
	t.Setenv(osutil.GatewayTokenEnv, "")
	t.Setenv(drainGraceEnv, "")
	dir := t.TempDir()
	opts := runtimeTestOpts(t, dir)
	writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:0", "https://example.com"))
	first, err := BuildServeRuntime(t.Context(), ServeOptions{
		ConfigDir: dir,
		Keystore:  "key-file",
		KeyFile:   opts.keyFile,
		Version:   "test",
	})
	if err != nil {
		t.Fatalf("first BuildServeRuntime: %v", err)
	}
	t.Cleanup(func() { _ = first.Close() })
	second, err := BuildServeRuntime(t.Context(), ServeOptions{
		ConfigDir: dir,
		Keystore:  "key-file",
		KeyFile:   opts.keyFile,
		Version:   "test",
	})
	if err != nil {
		t.Fatalf("second BuildServeRuntime: %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStore(t.Context(), opts)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	for i := range 3 {
		if err := store.InsertRequestLog(t.Context(), llmdomain.RequestLog{
			RequestID: fmt.Sprintf("req-%d", i),
			Timestamp: now,
		}); err != nil {
			_ = store.Close()
			t.Fatalf("InsertRequestLog: %v", err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close writer store: %v", err)
	}
	walPath := paths.DB + "-wal"
	if size := testFileSize(t, walPath); size == 0 {
		t.Fatal("WAL size before close = 0, want > 0")
	}
	if err := first.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if size := testFileSize(t, walPath); size == 0 {
		t.Fatal("WAL truncated while second worker held shared lock")
	}
	if err := second.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if size := testFileSize(t, walPath); size != 0 {
		t.Errorf("WAL size after final Close = %d, want 0", size)
	}
}

func TestWorkerLockSkipsCheckpointDuringOverlap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	opts := runtimeTestOpts(t, dir)
	store, err := openStore(t.Context(), opts)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	for i := range 3 {
		if err := store.InsertRequestLog(t.Context(), llmdomain.RequestLog{
			RequestID: fmt.Sprintf("req-%d", i),
			Timestamp: now,
		}); err != nil {
			t.Fatalf("InsertRequestLog: %v", err)
		}
	}
	walPath := paths.DB + "-wal"
	if size := testFileSize(t, walPath); size == 0 {
		t.Fatal("WAL size before checkpoint = 0, want > 0")
	}
	lockPath := paths.DB + workerLockSuffix
	first, err := acquireWorkerLock(lockPath)
	if err != nil {
		t.Fatalf("acquire first: %v", err)
	}
	t.Cleanup(func() { _ = first.Release() })
	second, err := acquireWorkerLock(lockPath)
	if err != nil {
		t.Fatalf("acquire second: %v", err)
	}
	t.Cleanup(func() { _ = second.Release() })
	if checkpointIfExclusive(t.Context(), first, store) {
		t.Fatal("checkpointIfExclusive = true while second worker held shared lock")
	}
	if size := testFileSize(t, walPath); size == 0 {
		t.Fatal("WAL truncated while second worker held shared lock")
	}
	if err := second.Release(); err != nil {
		t.Fatalf("release second: %v", err)
	}
	if !checkpointIfExclusive(t.Context(), first, store) {
		t.Fatal("checkpointIfExclusive = false after exclusive upgrade")
	}
	if size := testFileSize(t, walPath); size != 0 {
		t.Errorf("WAL size after exclusive checkpoint = %d, want 0", size)
	}
}

func testFileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Size()
}
