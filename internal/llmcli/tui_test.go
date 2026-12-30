package llmcli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mfenderov/veronica/internal/llmclient"
	"github.com/mfenderov/veronica/internal/llmconfig"
	"github.com/mfenderov/veronica/internal/llmtui"
	"github.com/mfenderov/veronica/internal/osutil"
	"github.com/spf13/cobra"
)

func TestTUIBaseURLAndClientConfig(t *testing.T) {
	t.Run("tuiBaseURL maps addresses", func(t *testing.T) {
		tests := []struct {
			name    string
			addr    string
			want    string
			wantErr bool
		}{
			{name: "loopback", addr: "127.0.0.1:9092", want: "http://127.0.0.1:9092"},
			{name: "wildcard ipv4", addr: "0.0.0.0:9092", want: "http://127.0.0.1:9092"},
			{name: "empty host", addr: ":9092", want: "http://127.0.0.1:9092"},
			{name: "wildcard ipv6", addr: "[::]:9092", want: "http://127.0.0.1:9092"},
			{name: "localhost", addr: "localhost:9092", want: "http://127.0.0.1:9092"},
			{name: "explicit host", addr: "10.0.0.5:9092", want: "http://10.0.0.5:9092"},
			{name: "explicit ipv6 host", addr: "[2001:db8::1]:9092", want: "http://[2001:db8::1]:9092"},
			{name: "missing port", addr: "127.0.0.1", wantErr: true},
			{name: "empty port", addr: "127.0.0.1:", wantErr: true},
			{name: "empty addr", addr: "", wantErr: true},
		}
		for _, tt := range tests {
			got, err := tuiBaseURL(tt.addr)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("tuiBaseURL(%q) = %q, want error", tt.addr, got)
				}
				continue
			}
			if err != nil || got != tt.want {
				t.Fatalf("tuiBaseURL(%q) = %q, %v; want %q", tt.addr, got, err, tt.want)
			}
		}
	})

	t.Run("env token builds client", func(t *testing.T) {
		dir := t.TempDir()
		writeLLMConfig(t, dir, minimalLLMConfig("0.0.0.0:9092", "https://example.com"))
		t.Setenv(osutil.GatewayTokenEnv, "ct_env_token")
		opts := runtimeTestOpts(t, dir)
		cfg, err := llmconfig.Load(pathsForTest(t, dir).LLMConfig)
		if err != nil {
			t.Fatal(err)
		}
		baseURL, err := tuiBaseURL(cfg.Server.Addr)
		if err != nil {
			t.Fatalf("tuiBaseURL: %v", err)
		}
		token, err := loadControlToken(opts, cfg)
		if err != nil || token != "ct_env_token" {
			t.Fatalf("loadControlToken = %q, %v; want ct_env_token", token, err)
		}
		if _, err := llmclient.New(llmclient.Config{BaseURL: baseURL, Token: token}); err != nil {
			t.Fatalf("llmclient.New with env token: %v", err)
		}
	})

	t.Run("file token builds client", func(t *testing.T) {
		dir := t.TempDir()
		writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:9092", "https://example.com"))
		t.Setenv(osutil.GatewayTokenEnv, "")
		paths := pathsForTest(t, dir)
		if err := writeControlToken(paths, "ct_file_token"); err != nil {
			t.Fatalf("writeControlToken: %v", err)
		}
		opts := runtimeTestOpts(t, dir)
		cfg, err := llmconfig.Load(paths.LLMConfig)
		if err != nil {
			t.Fatal(err)
		}
		baseURL, err := tuiBaseURL(cfg.Server.Addr)
		if err != nil {
			t.Fatalf("tuiBaseURL: %v", err)
		}
		token, err := loadControlToken(opts, cfg)
		if err != nil || token != "ct_file_token" {
			t.Fatalf("loadControlToken = %q, %v; want ct_file_token", token, err)
		}
		if _, err := llmclient.New(llmclient.Config{BaseURL: baseURL, Token: token}); err != nil {
			t.Fatalf("llmclient.New with file token: %v", err)
		}
	})

	t.Run("missing config and token errors", func(t *testing.T) {
		programCalled := false
		origProgram := runTUIProgram
		runTUIProgram = func(context.Context, llmtui.Model) error {
			programCalled = true
			return errors.New("unexpected TUI launch")
		}
		t.Cleanup(func() { runTUIProgram = origProgram })
		t.Setenv(osutil.GatewayTokenEnv, "")

		missingConfigDir := t.TempDir()
		err := runTUI(t.Context(), runtimeTestOpts(t, missingConfigDir))
		if err == nil || !strings.Contains(err.Error(), "llm.yaml") {
			t.Fatalf("runTUI without config = %v, want llm.yaml error", err)
		}
		if programCalled {
			t.Fatal("TUI program launched without config")
		}

		noTokenDir := t.TempDir()
		writeLLMConfig(t, noTokenDir, minimalLLMConfig("127.0.0.1:9092", "https://example.com"))
		err = runTUI(t.Context(), runtimeTestOpts(t, noTokenDir))
		if !errors.Is(err, errControlTokenMissing) {
			t.Fatalf("runTUI without token = %v, want errControlTokenMissing", err)
		}
		if programCalled {
			t.Fatal("TUI program launched without token")
		}

		badAddrDir := t.TempDir()
		writeLLMConfig(t, badAddrDir, minimalLLMConfig("not-an-addr", "https://example.com"))
		t.Setenv(osutil.GatewayTokenEnv, "ct_env_token")
		err = runTUI(t.Context(), runtimeTestOpts(t, badAddrDir))
		if err == nil || !strings.Contains(err.Error(), "invalid server addr") {
			t.Fatalf("runTUI with invalid addr = %v, want invalid server addr error", err)
		}
		if programCalled {
			t.Fatal("TUI program launched with invalid addr")
		}

		err = runTUI(t.Context(), globalOptions{configDir: "   "})
		if err == nil {
			t.Fatal("runTUI with invalid config dir succeeded")
		}
		if programCalled {
			t.Fatal("TUI program launched with invalid config dir")
		}
	})
}

func pathsForTest(t *testing.T, dir string) Paths {
	t.Helper()
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestRunTUIInvokesProgram(t *testing.T) {
	dir := t.TempDir()
	writeLLMConfig(t, dir, minimalLLMConfig("0.0.0.0:9092", "https://example.com"))
	t.Setenv(osutil.GatewayTokenEnv, "")
	paths := pathsForTest(t, dir)
	if err := writeControlToken(paths, "ct_file_token"); err != nil {
		t.Fatalf("writeControlToken: %v", err)
	}

	sentinel := errors.New("tui program stopped")
	var (
		capturedCtx   context.Context
		capturedModel llmtui.Model
		insideErr     error
		calls         int
	)
	origProgram := runTUIProgram
	runTUIProgram = func(ctx context.Context, model llmtui.Model) error {
		calls++
		capturedCtx = ctx
		capturedModel = model
		insideErr = ctx.Err()
		return sentinel
	}
	t.Cleanup(func() { runTUIProgram = origProgram })

	err := runTUI(t.Context(), runtimeTestOpts(t, dir))
	if !errors.Is(err, sentinel) {
		t.Fatalf("runTUI error = %v, want sentinel propagated", err)
	}
	if calls != 1 {
		t.Fatalf("program calls = %d, want 1", calls)
	}
	if capturedCtx == nil {
		t.Fatal("program context = nil, want cancellable context")
	}
	if capturedCtx.Done() == nil {
		t.Fatal("program context is not cancellable")
	}
	if insideErr != nil {
		t.Fatalf("program context canceled before return: %v", insideErr)
	}
	if !errors.Is(capturedCtx.Err(), context.Canceled) {
		t.Fatalf("program context after Run = %v, want context.Canceled", capturedCtx.Err())
	}
	view := capturedModel.View()
	if !strings.Contains(view, "Veronica LLM") {
		t.Fatalf("model View = %q, want Veronica LLM dashboard", view)
	}
	if capturedModel.Init() == nil {
		t.Fatal("model Init = nil, want commands")
	}
}

func TestResolveUnifiedTUIEndpoint(t *testing.T) {
	dir := t.TempDir()
	llmTokenPath := filepath.Join(dir, "llm-gateway.token")
	writeTestFile(t, llmTokenPath, "llm-token\n", 0o600)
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
	paths := pathsForTest(t, dir)
	unifiedOpts := globalOptions{configDir: dir, unified: true}

	t.Run("standalone keeps llm.yaml addr and token", func(t *testing.T) {
		t.Setenv(osutil.GatewayTokenEnv, "")
		baseURL, token, resolveErr := resolveTUIEndpoint(globalOptions{configDir: dir}, paths)
		if resolveErr != nil {
			t.Fatalf("resolveTUIEndpoint standalone: %v", resolveErr)
		}
		if baseURL != "http://127.0.0.1:9092" || token != "llm-token" {
			t.Fatalf("standalone endpoint = (%q, %q), want (http://127.0.0.1:9092, llm-token)", baseURL, token)
		}
	})

	t.Run("config.yaml addr and auth_token_file win in unified mode", func(t *testing.T) {
		t.Setenv(osutil.GatewayTokenEnv, "")
		authPath := filepath.Join(dir, "unified-gateway.token")
		writeTestFile(t, authPath, "unified-token\n", 0o600)
		writeTestFile(t, filepath.Join(dir, "config.yaml"), fmt.Sprintf("server:\n  addr: 127.0.0.1:9190\n  auth_token_file: %s\n", authPath), 0o600)
		baseURL, token, resolveErr := resolveTUIEndpoint(unifiedOpts, paths)
		if resolveErr != nil {
			t.Fatalf("resolveTUIEndpoint unified: %v", resolveErr)
		}
		if baseURL != "http://127.0.0.1:9190" || token != "unified-token" {
			t.Fatalf("unified endpoint = (%q, %q), want (http://127.0.0.1:9190, unified-token)", baseURL, token)
		}
	})

	t.Run("environment token wins over config.yaml auth token", func(t *testing.T) {
		t.Setenv(osutil.GatewayTokenEnv, "env-token")
		authPath := filepath.Join(dir, "unified-gateway.token")
		writeTestFile(t, authPath, "unified-token\n", 0o600)
		writeTestFile(t, filepath.Join(dir, "config.yaml"), fmt.Sprintf("server:\n  addr: 127.0.0.1:9190\n  auth_token_file: %s\n", authPath), 0o600)
		_, token, resolveErr := resolveTUIEndpoint(unifiedOpts, paths)
		if resolveErr != nil || token != "env-token" {
			t.Fatalf("resolveTUIEndpoint = (_, %q, %v), want env-token", token, resolveErr)
		}
	})

	t.Run("loopback unified falls back to control.token and ignores llm.yaml token", func(t *testing.T) {
		t.Setenv(osutil.GatewayTokenEnv, "")
		writeTestFile(t, filepath.Join(dir, "config.yaml"), "server:\n  addr: 127.0.0.1:9190\n", 0o600)
		if writeErr := writeControlToken(paths, "ct_control_file"); writeErr != nil {
			t.Fatalf("writeControlToken: %v", writeErr)
		}
		baseURL, token, resolveErr := resolveTUIEndpoint(unifiedOpts, paths)
		if resolveErr != nil {
			t.Fatalf("resolveTUIEndpoint unified loopback: %v", resolveErr)
		}
		if baseURL != "http://127.0.0.1:9190" || token != "ct_control_file" {
			t.Fatalf("unified loopback endpoint = (%q, %q), want control.token", baseURL, token)
		}
	})

	t.Run("missing config.yaml uses default unified addr", func(t *testing.T) {
		t.Setenv(osutil.GatewayTokenEnv, "")
		dir := t.TempDir()
		writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:9092", "https://example.com"))
		paths := pathsForTest(t, dir)
		if err := writeControlToken(paths, "ct_default_addr"); err != nil {
			t.Fatalf("writeControlToken: %v", err)
		}
		baseURL, token, resolveErr := resolveTUIEndpoint(globalOptions{configDir: dir, unified: true}, paths)
		if resolveErr != nil {
			t.Fatalf("resolveTUIEndpoint missing config.yaml: %v", resolveErr)
		}
		if baseURL != "http://127.0.0.1:9090" || token != "ct_default_addr" {
			t.Fatalf("unified default endpoint = (%q, %q), want default port 9090", baseURL, token)
		}
	})

	t.Run("non-loopback without token errors", func(t *testing.T) {
		t.Setenv(osutil.GatewayTokenEnv, "")
		dir := t.TempDir()
		writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:9092", "https://example.com"))
		writeTestFile(t, filepath.Join(dir, "config.yaml"), "server:\n  addr: 0.0.0.0:9190\n", 0o600)
		paths := pathsForTest(t, dir)
		if err := writeControlToken(paths, "ct_ignored"); err != nil {
			t.Fatalf("writeControlToken: %v", err)
		}
		_, _, resolveErr := resolveTUIEndpoint(globalOptions{configDir: dir, unified: true}, paths)
		if resolveErr == nil || !strings.Contains(resolveErr.Error(), "gateway token") {
			t.Fatalf("resolveTUIEndpoint non-loopback error = %v, want gateway token error", resolveErr)
		}
	})

	t.Run("malformed config.yaml errors", func(t *testing.T) {
		t.Setenv(osutil.GatewayTokenEnv, "")
		dir := t.TempDir()
		writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:9092", "https://example.com"))
		writeTestFile(t, filepath.Join(dir, "config.yaml"), "server: [\n", 0o600)
		paths := pathsForTest(t, dir)
		if _, _, resolveErr := resolveTUIEndpoint(globalOptions{configDir: dir, unified: true}, paths); resolveErr == nil {
			t.Fatal("resolveTUIEndpoint malformed config.yaml = nil error, want error")
		}
	})

	t.Run("loopback without control token errors", func(t *testing.T) {
		t.Setenv(osutil.GatewayTokenEnv, "")
		dir := t.TempDir()
		writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:9092", "https://example.com"))
		writeTestFile(t, filepath.Join(dir, "config.yaml"), "server:\n  addr: 127.0.0.1:9190\n", 0o600)
		paths := pathsForTest(t, dir)
		if _, _, resolveErr := resolveTUIEndpoint(globalOptions{configDir: dir, unified: true}, paths); !errors.Is(resolveErr, errControlTokenMissing) {
			t.Fatalf("resolveTUIEndpoint missing token error = %v, want errControlTokenMissing", resolveErr)
		}
	})

	t.Run("unified does not require llm.yaml", func(t *testing.T) {
		t.Setenv(osutil.GatewayTokenEnv, "")
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, "config.yaml"), "server:\n  addr: 127.0.0.1:9190\n", 0o600)
		paths := pathsForTest(t, dir)
		if err := writeControlToken(paths, "ct_no_llm_yaml"); err != nil {
			t.Fatalf("writeControlToken: %v", err)
		}
		baseURL, token, resolveErr := resolveTUIEndpoint(globalOptions{configDir: dir, unified: true}, paths)
		if resolveErr != nil {
			t.Fatalf("resolveTUIEndpoint unified without llm.yaml: %v", resolveErr)
		}
		if baseURL != "http://127.0.0.1:9190" || token != "ct_no_llm_yaml" {
			t.Fatalf("unified endpoint without llm.yaml = (%q, %q), want control token on 9190", baseURL, token)
		}
	})
}

func TestUnifiedLLMCommandResolvesUnifiedTUI(t *testing.T) {
	dir := t.TempDir()
	llmTokenPath := filepath.Join(dir, "llm-gateway.token")
	writeTestFile(t, llmTokenPath, "llm-token\n", 0o600)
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
	writeTestFile(t, filepath.Join(dir, "config.yaml"), "server:\n  addr: 127.0.0.1:9190\n", 0o600)
	t.Setenv(osutil.GatewayTokenEnv, "")
	if err := os.Remove(filepath.Join(dir, "control.token")); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("remove control.token: %v", err)
	}

	sentinel := errors.New("tui launched")
	origProgram := runTUIProgram
	runTUIProgram = func(context.Context, llmtui.Model) error {
		return sentinel
	}
	t.Cleanup(func() { runTUIProgram = origProgram })

	standalone := NewLLMCommand("test")
	standalone.SetArgs([]string{"tui", "--config-dir", dir})
	if err := standalone.ExecuteContext(t.Context()); !errors.Is(err, sentinel) {
		t.Fatalf("standalone llm tui error = %v, want tui launch sentinel", err)
	}

	unified := NewUnifiedLLMCommand("test")
	unified.SetArgs([]string{"tui", "--config-dir", dir})
	if err := unified.ExecuteContext(t.Context()); !errors.Is(err, errControlTokenMissing) {
		t.Fatalf("unified llm tui error = %v, want errControlTokenMissing", err)
	}
}

func TestRootCmdIncludesSlice4Commands(t *testing.T) {
	t.Parallel()
	root := NewRootCmd("test")
	commands := make(map[string]*cobra.Command)
	for _, cmd := range root.Commands() {
		commands[cmd.Name()] = cmd
	}
	for _, name := range []string{"token", "cooldown", "doctor", "login", "tui", "secret", "serve", "version"} {
		if commands[name] == nil {
			t.Fatalf("root command missing %q", name)
		}
	}
	loginCmd := commands["login"]
	copilotCmd, _, err := loginCmd.Find([]string{"copilot"})
	if err != nil {
		t.Fatalf("login copilot subcommand missing: %v", err)
	}
	if copilotCmd.Name() != "copilot" {
		t.Fatalf("login subcommand = %q, want copilot", copilotCmd.Name())
	}
	if copilotCmd.Flags().Lookup("provider") == nil {
		t.Fatal("login copilot missing --provider flag")
	}
}
