package llmcli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

func TestBuildServeRuntimeDerivesConfigDirFromConfigPath(t *testing.T) {
	t.Setenv(osutil.GatewayTokenEnv, "")
	t.Setenv(drainGraceEnv, "")
	root := t.TempDir()
	dir := filepath.Join(root, "custom")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:0", "https://example.com"))
	keyPath := writeTestKeyFile(t, dir)
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := BuildServeRuntime(t.Context(), ServeOptions{
		ConfigPath: paths.LLMConfig,
		Keystore:   "key-file",
		KeyFile:    keyPath,
		Version:    "test",
	})
	if err != nil {
		t.Fatalf("BuildServeRuntime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if _, err := os.Stat(paths.DB); err != nil {
		t.Fatalf("stat db in derived dir: %v", err)
	}
	if _, err := os.Stat(paths.DB + workerLockSuffix); err != nil {
		t.Fatalf("stat worker lock in derived dir: %v", err)
	}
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
