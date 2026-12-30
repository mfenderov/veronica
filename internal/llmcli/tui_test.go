package llmcli

import (
	"context"
	"errors"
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
