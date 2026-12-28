package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/mfenderov/veronica/internal/auth"
	"github.com/mfenderov/veronica/internal/llmcli"
	"github.com/mfenderov/veronica/internal/mcpapp"
	"github.com/mfenderov/veronica/internal/registry"
	"github.com/mfenderov/veronica/internal/transport"
	"github.com/spf13/cobra"
)

func TestUnifiedRootCmdHasMCPAndLLMCommands(t *testing.T) {
	t.Parallel()

	root := newUnifiedRootCmd("1.2.3")
	rootNames := commandNames(root)
	for _, want := range []string{"serve", "upgrade", "list", "doctor", "tui", "install-service", "version", "llm"} {
		if !rootNames[want] {
			t.Errorf("root command missing %q", want)
		}
	}

	llmCmd := findSubcommand(t, root, "llm")
	llmNames := commandNames(llmCmd)
	wantLLM := []string{"serve", "secret", "token", "cooldown", "doctor", "login", "tui"}
	if len(llmNames) != len(wantLLM) {
		t.Errorf("llm subcommands = %v, want %v", llmNames, wantLLM)
	}
	for _, want := range wantLLM {
		if !llmNames[want] {
			t.Errorf("llm command missing %q", want)
		}
	}
	for _, flag := range []string{"config-dir", "keystore", "key-file"} {
		if llmCmd.PersistentFlags().Lookup(flag) == nil {
			t.Errorf("llm command missing persistent flag --%s", flag)
		}
	}

	serveCmd := findSubcommand(t, root, "serve")
	for _, flag := range []string{"config", "stdio", "worker", "keystore", "key-file"} {
		if serveCmd.Flag(flag) == nil {
			t.Errorf("veronica serve missing --%s flag", flag)
		}
	}
}

func TestUnifiedHookMissingConfigReturnsNilWithoutState(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	hook := unifiedHook{version: "v-test"}
	runtime, err := hook.StartRuntime(t.Context(), filepath.Join(dir, "config.yaml"), mcpapp.LLMOptions{
		Keystore: "bogus-backend",
		KeyFile:  filepath.Join(dir, "missing.key"),
	})
	if err != nil {
		t.Fatalf("StartRuntime error = %v, want nil", err)
	}
	if runtime != nil {
		t.Fatalf("StartRuntime runtime = %v, want nil", runtime)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("missing llm.yaml created files: %v", names)
	}
	for _, name := range []string{"llm.db", "control.token", "llm.db.worker.lock"} {
		if _, statErr := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(statErr) {
			t.Errorf("%s exists after missing llm.yaml: %v", name, statErr)
		}
	}
}

func TestUnifiedHookInvalidConfigReturnsError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "llm.yaml"), []byte("server: [\n"), 0o600); err != nil {
		t.Fatalf("write llm.yaml: %v", err)
	}
	hook := unifiedHook{version: "v-test"}
	runtime, err := hook.StartRuntime(t.Context(), filepath.Join(dir, "config.yaml"), mcpapp.LLMOptions{Keystore: "bogus-backend"})
	if err == nil {
		t.Fatal("StartRuntime error = nil, want invalid config error")
	}
	if runtime != nil {
		t.Fatalf("StartRuntime runtime = %v, want nil", runtime)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "llm.db")); !os.IsNotExist(statErr) {
		t.Fatalf("llm.db created for invalid config: %v", statErr)
	}
}

func TestUnifiedHookDegradedHandler(t *testing.T) {
	t.Parallel()

	hook := unifiedHook{version: "v-test"}
	handler := hook.DegradedHandler()
	if handler == nil {
		t.Fatal("DegradedHandler = nil")
	}

	ready := httptest.NewRecorder()
	handler.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9090/readyz", http.NoBody))
	if ready.Code != http.StatusServiceUnavailable {
		t.Fatalf("degraded /readyz status = %d, want 503", ready.Code)
	}
	if !strings.Contains(ready.Body.String(), `"degraded"`) {
		t.Fatalf("degraded /readyz body = %q, want degraded marker", ready.Body.String())
	}

	health := httptest.NewRecorder()
	handler.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9090/healthz", http.NoBody))
	if health.Code != http.StatusOK {
		t.Fatalf("degraded /healthz status = %d, want 200", health.Code)
	}
}

func TestUnifiedHookBuildsHealthyRuntimeAndRegistersTools(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("server:\n  addr: 127.0.0.1:0\n"), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}
	keyPath := filepath.Join(dir, "key.bin")
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	if err := os.WriteFile(keyPath, key, 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	llmYAML := `server:
  addr: "127.0.0.1:0"
zones:
  work: {}
providers:
  hf:
    dialect: anthropiccompat
    zone: work
    base_url: https://example.com
    credential:
      secret: api_key
`
	if err := os.WriteFile(filepath.Join(dir, "llm.yaml"), []byte(llmYAML), 0o600); err != nil {
		t.Fatalf("write llm.yaml: %v", err)
	}

	hook := unifiedHook{version: "v-test"}
	runtime, err := hook.StartRuntime(t.Context(), filepath.Join(dir, "config.yaml"), mcpapp.LLMOptions{
		Keystore: "key-file",
		KeyFile:  keyPath,
	})
	if err != nil {
		t.Fatalf("StartRuntime: %v", err)
	}
	if runtime == nil {
		t.Fatal("StartRuntime runtime = nil, want healthy runtime")
	}
	if runtime.Handler() == nil {
		t.Fatal("runtime.Handler() = nil")
	}
	if err := runtime.CommitToken(); err != nil {
		t.Fatalf("CommitToken: %v", err)
	}
	tokenPath := filepath.Join(dir, "control.token")
	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("stat control.token: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("control.token mode = %o, want 600", info.Mode().Perm())
	}

	upstream := transport.NewUpstreamServer(registry.New())
	runtime.RegisterTools(upstream)
	tools := upstream.MCPServer().ListTools()
	for _, want := range []string{
		"veronica_llm_status",
		"veronica_llm_list_providers",
		"veronica_llm_list_models",
		"veronica_llm_list_zones",
		"veronica_llm_recent_requests",
		"veronica_llm_doctor",
		"veronica_llm_toggle_provider",
		"veronica_llm_toggle_model",
		"veronica_llm_clear_cooldown",
		"veronica_llm_update_provider_metadata",
	} {
		if _, ok := tools[want]; !ok {
			t.Errorf("upstream missing LLM tool %q", want)
		}
	}

	runtime.Shutdown()
	if err := runtime.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	lock, err := os.OpenFile(filepath.Join(dir, "llm.db.worker.lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open worker lock: %v", err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("worker lock still held after Close: %v", err)
	}
	_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
}

func TestUnifiedHookForwardsUnifiedListenerAuth(t *testing.T) {
	t.Run("non-loopback listener uses gateway token", func(t *testing.T) {
		t.Setenv(auth.GatewayTokenEnv, "")
		dir := t.TempDir()
		tokenPath := filepath.Join(dir, "gateway.token")
		if err := os.WriteFile(tokenPath, []byte("unified-gw-token\n"), 0o600); err != nil {
			t.Fatalf("write gateway token: %v", err)
		}
		writeUnifiedConfig(t, filepath.Join(dir, "config.yaml"), fmt.Sprintf("server:\n  addr: 0.0.0.0:9090\n  auth_token_file: %s\n", tokenPath))
		writeUnifiedLLMConfig(t, dir, "127.0.0.1:9092")
		keyPath := writeUnifiedTestKey(t, dir)

		hook := unifiedHook{version: "v-test"}
		runtime, err := hook.StartRuntime(t.Context(), filepath.Join(dir, "config.yaml"), mcpapp.LLMOptions{
			Keystore:     "key-file",
			KeyFile:      keyPath,
			ListenAddr:   "0.0.0.0:9090",
			GatewayToken: "unified-gw-token",
		})
		if err != nil {
			t.Fatalf("StartRuntime: %v", err)
		}
		if runtime == nil {
			t.Fatal("StartRuntime runtime = nil, want healthy runtime")
		}
		t.Cleanup(func() {
			runtime.Shutdown()
			_ = runtime.Close()
		})
		if err := runtime.CommitToken(); err != nil {
			t.Fatalf("CommitToken: %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "control.token")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("control.token created for non-loopback unified runtime: %v", statErr)
		}
		readyNoAuth := httptest.NewRecorder()
		runtime.Handler().ServeHTTP(readyNoAuth, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9090/readyz", http.NoBody))
		if readyNoAuth.Code != http.StatusUnauthorized {
			t.Fatalf("non-loopback unified /readyz without auth status = %d, want 401", readyNoAuth.Code)
		}
		readyAuth := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9090/readyz", http.NoBody)
		req.Header.Set("Authorization", "Bearer unified-gw-token")
		runtime.Handler().ServeHTTP(readyAuth, req)
		if readyAuth.Code != http.StatusOK {
			t.Fatalf("non-loopback unified /readyz with gateway token status = %d, want 200 (body %s)", readyAuth.Code, readyAuth.Body.String())
		}
	})

	t.Run("loopback listener overrides non-loopback llm.yaml", func(t *testing.T) {
		t.Setenv(auth.GatewayTokenEnv, "")
		dir := t.TempDir()
		writeUnifiedConfig(t, filepath.Join(dir, "config.yaml"), "server:\n  addr: 127.0.0.1:9090\n")
		writeUnifiedLLMConfig(t, dir, "0.0.0.0:9092")
		keyPath := writeUnifiedTestKey(t, dir)

		hook := unifiedHook{version: "v-test"}
		runtime, err := hook.StartRuntime(t.Context(), filepath.Join(dir, "config.yaml"), mcpapp.LLMOptions{
			Keystore:   "key-file",
			KeyFile:    keyPath,
			ListenAddr: "127.0.0.1:9090",
		})
		if err != nil {
			t.Fatalf("StartRuntime: %v", err)
		}
		if runtime == nil {
			t.Fatal("StartRuntime runtime = nil, want healthy runtime")
		}
		t.Cleanup(func() {
			runtime.Shutdown()
			_ = runtime.Close()
		})
		if err := runtime.CommitToken(); err != nil {
			t.Fatalf("CommitToken: %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "control.token")); statErr != nil {
			t.Fatalf("loopback unified runtime did not write control.token: %v", statErr)
		}
		ready := httptest.NewRecorder()
		runtime.Handler().ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9090/readyz", http.NoBody))
		if ready.Code != http.StatusOK {
			t.Fatalf("loopback unified /readyz without auth status = %d, want 200 (body %s)", ready.Code, ready.Body.String())
		}
	})
}

func writeUnifiedConfig(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", filepath.Base(path), err)
	}
}

func writeUnifiedLLMConfig(t *testing.T, dir, addr string) {
	t.Helper()
	writeUnifiedConfig(t, filepath.Join(dir, "llm.yaml"), fmt.Sprintf(`server:
  addr: %q
zones:
  work: {}
providers:
  hf:
    dialect: anthropiccompat
    zone: work
    base_url: https://example.com
    credential:
      secret: api_key
`, addr))
}

func writeUnifiedTestKey(t *testing.T, dir string) string {
	t.Helper()
	keyPath := filepath.Join(dir, "key.bin")
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	if err := os.WriteFile(keyPath, key, 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	return keyPath
}

func TestUnifiedRuntimeNilHooksAreSafe(t *testing.T) {
	t.Parallel()

	runtime := &unifiedRuntime{rt: &llmcli.ServeRuntime{}}
	if runtime.Handler() != nil {
		t.Fatal("Handler() = non-nil, want nil")
	}
	if err := runtime.CommitToken(); err != nil {
		t.Fatalf("CommitToken: %v", err)
	}
	if err := runtime.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	runtime.Shutdown()
	if err := runtime.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func commandNames(cmd *cobra.Command) map[string]bool {
	names := make(map[string]bool)
	for _, sub := range cmd.Commands() {
		names[sub.Name()] = true
	}
	return names
}

func findSubcommand(t *testing.T, parent *cobra.Command, name string) *cobra.Command {
	t.Helper()
	for _, sub := range parent.Commands() {
		if sub.Name() == name {
			return sub
		}
	}
	t.Fatalf("command %q missing subcommand %q", parent.Name(), name)
	return nil
}
