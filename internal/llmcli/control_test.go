package llmcli

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mfenderov/veronica/internal/llmconfig"
	"github.com/mfenderov/veronica/internal/osutil"
)

func TestPrepareControlToken(t *testing.T) {
	t.Parallel()

	t.Run("loopback generates token and commits file atomically", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "config")
		paths, err := PathsForDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		token, commit, err := prepareControlToken(paths, true, "")
		if err != nil {
			t.Fatalf("prepareControlToken: %v", err)
		}
		if !strings.HasPrefix(token, "ct_") || len(token) != len("ct_")+64 {
			t.Fatalf("token = %q, want ct_ prefix and 64 hex chars", token)
		}
		if commit == nil {
			t.Fatal("commit = nil, want token file installer")
		}
		if _, err := os.Stat(controlTokenPath(paths)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("control token file created before commit: %v", err)
		}
		if err := commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
		path := controlTokenPath(paths)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat control token: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("control token mode = %o, want 600", info.Mode().Perm())
		}
		dirInfo, err := os.Stat(paths.ConfigDir)
		if err != nil {
			t.Fatalf("stat config dir: %v", err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("config dir mode = %o, want 700", dirInfo.Mode().Perm())
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read control token: %v", err)
		}
		if strings.TrimSpace(string(data)) != token {
			t.Fatalf("control token file = %q, want %q", data, token)
		}
		if err := commit(); err != nil {
			t.Fatalf("second commit: %v", err)
		}
		again, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read control token after second commit: %v", err)
		}
		if !bytes.Equal(again, data) {
			t.Fatalf("second commit changed control token file = %q, want %q", again, data)
		}

		second, secondCommit, err := prepareControlToken(paths, true, "")
		if err != nil {
			t.Fatalf("second prepareControlToken: %v", err)
		}
		if second != token {
			t.Fatalf("second prepareControlToken = %q, want persisted token %q", second, token)
		}
		if err := secondCommit(); err != nil {
			t.Fatalf("commit second token: %v", err)
		}
		secondData, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read second control token: %v", err)
		}
		if strings.TrimSpace(string(secondData)) != token {
			t.Fatalf("second control token file = %q, want %q", secondData, token)
		}
	})

	t.Run("gateway token returned unchanged without file", func(t *testing.T) {
		t.Parallel()
		paths, err := PathsForDir(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		token, commit, err := prepareControlToken(paths, true, "gateway-token")
		if err != nil {
			t.Fatalf("prepareControlToken: %v", err)
		}
		if token != "gateway-token" {
			t.Fatalf("token = %q, want gateway-token", token)
		}
		if commit != nil {
			t.Fatal("commit != nil with gateway token, want nil")
		}
		if _, err := os.Stat(controlTokenPath(paths)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("control token file exists with gateway token: %v", err)
		}
	})

	t.Run("non-loopback requires gateway token", func(t *testing.T) {
		t.Parallel()
		paths, err := PathsForDir(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		token, commit, err := prepareControlToken(paths, false, "")
		if err == nil {
			t.Fatalf("prepareControlToken non-loopback without gateway token = %q, want error", token)
		}
		if commit != nil {
			t.Fatal("commit != nil on non-loopback without gateway token")
		}
		if _, statErr := os.Stat(controlTokenPath(paths)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("control token file created on non-loopback: %v", statErr)
		}
		token, commit, err = prepareControlToken(paths, false, "gw-token")
		if err != nil {
			t.Fatalf("prepareControlToken non-loopback with gateway token: %v", err)
		}
		if token != "gw-token" {
			t.Fatalf("token = %q, want gw-token", token)
		}
		if commit != nil {
			t.Fatal("commit != nil with gateway token on non-loopback")
		}
	})

	t.Run("unwritable config dir errors on commit", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		blocker := filepath.Join(dir, "not-a-dir")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		paths, err := PathsForDir(blocker)
		if err != nil {
			t.Fatal(err)
		}
		_, commit, err := prepareControlToken(paths, true, "")
		if err != nil {
			t.Fatalf("prepareControlToken: %v", err)
		}
		if err := commit(); err == nil {
			t.Fatal("commit with regular file config dir succeeded")
		}
	})

	t.Run("rename failure cleans temp file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		paths, err := PathsForDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(controlTokenPath(paths), 0o700); err != nil {
			t.Fatal(err)
		}
		_, commit, err := prepareControlToken(paths, true, "")
		if err != nil {
			t.Fatalf("prepareControlToken: %v", err)
		}
		if err := commit(); err == nil {
			t.Fatal("commit with directory at control token path succeeded")
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".control-token-") {
				t.Fatalf("temp control token file left behind: %s", entry.Name())
			}
		}
	})
}

func TestLoadControlTokenPriority(t *testing.T) {
	t.Setenv(osutil.GatewayTokenEnv, "")
	dir := t.TempDir()
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, controlTokenPath(paths), "ct_file_token\n", 0o600)
	gatewayPath := filepath.Join(dir, "gateway-token")
	writeTestFile(t, gatewayPath, "gw_file_token\n", 0o600)
	opts := globalOptions{configDir: dir}
	cfgWithFile := &llmconfig.Config{Server: llmconfig.ServerConfig{GatewayTokenFile: gatewayPath}}
	cfgWithoutFile := &llmconfig.Config{}

	t.Run("env wins over file and control token", func(t *testing.T) {
		t.Setenv(osutil.GatewayTokenEnv, "  env_token  ")
		token, err := loadControlToken(opts, cfgWithFile)
		if err != nil {
			t.Fatalf("loadControlToken: %v", err)
		}
		if token != "env_token" {
			t.Fatalf("token = %q, want env_token", token)
		}
	})

	t.Run("gateway token file next", func(t *testing.T) {
		token, err := loadControlToken(opts, cfgWithFile)
		if err != nil {
			t.Fatalf("loadControlToken: %v", err)
		}
		if token != "gw_file_token" {
			t.Fatalf("token = %q, want gw_file_token", token)
		}
	})

	t.Run("control token fallback", func(t *testing.T) {
		token, err := loadControlToken(opts, cfgWithoutFile)
		if err != nil {
			t.Fatalf("loadControlToken: %v", err)
		}
		if token != "ct_file_token" {
			t.Fatalf("token = %q, want ct_file_token", token)
		}
	})

	t.Run("missing control token mentions serve", func(t *testing.T) {
		emptyDir := t.TempDir()
		_, err := loadControlToken(globalOptions{configDir: emptyDir}, cfgWithoutFile)
		if err == nil {
			t.Fatal("loadControlToken without control token succeeded")
		}
		if !strings.Contains(err.Error(), "serve") {
			t.Fatalf("error = %v, want mention of serve", err)
		}
	})

	t.Run("empty control token mentions serve", func(t *testing.T) {
		emptyDir := t.TempDir()
		emptyPaths, err := PathsForDir(emptyDir)
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, controlTokenPath(emptyPaths), " \n", 0o600)
		_, err = loadControlToken(globalOptions{configDir: emptyDir}, cfgWithoutFile)
		if err == nil {
			t.Fatal("loadControlToken with empty control token succeeded")
		}
		if !strings.Contains(err.Error(), "serve") {
			t.Fatalf("error = %v, want mention of serve", err)
		}
	})

	t.Run("unreadable gateway token file propagates", func(t *testing.T) {
		cfg := &llmconfig.Config{Server: llmconfig.ServerConfig{
			GatewayTokenFile: filepath.Join(dir, "missing-gateway-token"),
		}}
		token, err := loadControlToken(opts, cfg)
		if err == nil {
			t.Fatalf("loadControlToken with missing gateway token file = %q, want error", token)
		}
		if !strings.Contains(err.Error(), "gateway token file") {
			t.Fatalf("error = %v, want gateway token file error", err)
		}
	})

	t.Run("unreadable control token file errors", func(t *testing.T) {
		badDir := t.TempDir()
		badPaths, err := PathsForDir(badDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(controlTokenPath(badPaths), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := loadControlToken(globalOptions{configDir: badDir}, cfgWithoutFile); err == nil {
			t.Fatal("loadControlToken with directory at control token path succeeded")
		}
	})
}

func TestControlMuxRoutes(t *testing.T) {
	t.Parallel()
	control := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer control-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "control:"+r.URL.Path)
	})
	engine := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "engine:"+r.URL.Path)
	})
	handler := mountControl(engine, control)

	tests := []struct {
		name   string
		method string
		path   string
		auth   string
		want   int
		body   string
	}{
		{name: "control status with token", method: http.MethodGet, path: "/control/v1/status", auth: "Bearer control-token", want: http.StatusOK, body: "control:/control/v1/status"},
		{name: "control events with token", method: http.MethodGet, path: "/control/v1/events", auth: "Bearer control-token", want: http.StatusOK, body: "control:/control/v1/events"},
		{name: "control without token", method: http.MethodGet, path: "/control/v1/status", want: http.StatusUnauthorized},
		{name: "health engine", method: http.MethodGet, path: "/healthz", want: http.StatusOK, body: "engine:/healthz"},
		{name: "models engine", method: http.MethodGet, path: "/v1/models", want: http.StatusOK, body: "engine:/v1/models"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequestWithContext(t.Context(), tt.method, "http://127.0.0.1"+tt.path, nil)
			if tt.auth != "" {
				req.Header.Set("Authorization", tt.auth)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, tt.want, rec.Body.String())
			}
			if tt.body != "" && rec.Body.String() != tt.body {
				t.Fatalf("body = %q, want %q", rec.Body.String(), tt.body)
			}
		})
	}
}
