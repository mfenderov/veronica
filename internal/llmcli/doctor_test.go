package llmcli

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/llmstore"
)

func doctorTestLLMConfig() string {
	return `server:
  addr: "127.0.0.1:9092"
default_zone: work
zones:
  work: {}
  personal: {}
providers:
  hf:
    dialect: anthropiccompat
    zone: work
    base_url: https://example.com
    credential:
      secret: api_key
  pers:
    dialect: anthropiccompat
    zone: personal
    base_url: https://example.com
    credential:
      secret: api_key
aliases:
  work:
    smart:
      target: hf/Smart
`
}

func TestDoctorHealthyReport(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLLMConfig(t, dir, doctorTestLLMConfig())
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err := runSplitCLI(t, dir, "doctor", "--config-dir", dir)
	if err != nil {
		t.Fatalf("doctor: %v (stdout=%q stderr=%q)", err, stdout, stderr)
	}
	if stderr != "" {
		t.Fatalf("doctor stderr = %q, want empty", stderr)
	}
	for _, want := range []string{
		"version: test\n",
		"config_path: " + paths.LLMConfig + "\n",
		"llm: ok\n",
		"keystore: unlocked\n",
		"db: ok\n",
		"log_write_failures: 0\n",
		"zones: 2\n",
		"providers: 2\n",
		"active_cooldowns: 0\n",
		"config: ok\n",
		"keystore: ok (unlocked)\n",
		"request_logs: ok\n",
		"cooldowns: ok\n",
		"healthy: yes\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("doctor output = %q, missing %q", stdout, want)
		}
	}
	if !strings.HasSuffix(stdout, "healthy: yes\n") {
		t.Fatalf("doctor output = %q, want final healthy: yes line", stdout)
	}
}

func TestDoctorUnhealthyOnStoreFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:9092", "https://example.com"))
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.DB, []byte("not-a-sqlite-database"), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err := runSplitCLI(t, dir, "doctor", "--config-dir", dir)
	if err == nil {
		t.Fatalf("doctor with corrupt database succeeded: %q", stdout)
	}
	if !strings.Contains(err.Error(), "open database") {
		t.Fatalf("doctor error = %v, want wrapped store open error", err)
	}
	if stderr != "" {
		t.Fatalf("doctor stderr = %q, want empty", stderr)
	}
	for _, want := range []string{
		"llm: degraded\n",
		"keystore: error\n",
		"db: error\n",
		"healthy: no\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("doctor output = %q, missing %q", stdout, want)
		}
	}
	keyData, err := os.ReadFile(testKeyPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout, string(keyData)) {
		t.Fatal("doctor output leaked keystore bytes")
	}
}

func TestDoctorShowsCooldownWarningAndTokenCounts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:9092", "https://example.com"))
	seedCooldownRows(t, dir, testCooldownRow("work", "hf", "digest-1", "", llmdomain.CooldownKindRateLimit))
	const rawZoneToken = "vt_doctor_secret_token_value"
	inspectStore(t, dir, func(store *llmstore.Store) {
		hash := sha256.Sum256([]byte(rawZoneToken))
		if _, err := store.CreateZoneToken(t.Context(), "work", hash[:], "doctor-test", time.Now()); err != nil {
			t.Fatalf("CreateZoneToken: %v", err)
		}
	})

	stdout, stderr, err := runSplitCLI(t, dir, "doctor", "--config-dir", dir)
	if err != nil {
		t.Fatalf("doctor: %v (stdout=%q stderr=%q)", err, stdout, stderr)
	}
	if stderr != "" {
		t.Fatalf("doctor stderr = %q, want empty", stderr)
	}
	for _, want := range []string{
		"active_cooldowns: 1\n",
		"cooldowns: warn (1 active)\n",
		"healthy: yes\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("doctor output = %q, missing %q", stdout, want)
		}
	}
	if strings.Contains(stdout, rawZoneToken) {
		t.Fatalf("doctor output leaked raw zone token: %q", stdout)
	}
}

func TestDoctorMissingConfigFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stdout, stderr, err := runSplitCLI(t, dir, "doctor", "--config-dir", dir)
	if err == nil {
		t.Fatalf("doctor without llm.yaml succeeded: %q", stdout)
	}
	if !strings.Contains(err.Error(), "llm.yaml") || !strings.Contains(err.Error(), dir) {
		t.Fatalf("doctor error = %v, want llm.yaml path", err)
	}
	if stdout != "" || stderr != "" {
		t.Fatalf("doctor output on missing config = %q / %q, want empty", stdout, stderr)
	}
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(paths.DB); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("database created despite missing config: %v", statErr)
	}
}

func TestDoctorChecksReportRequestLogFailures(t *testing.T) {
	t.Parallel()
	checks := doctorChecks(llmdomain.DoctorReport{
		LogWriteFailures: 3,
		ActiveCooldowns:  make([]llmdomain.Cooldown, 2),
	})
	if len(checks) != 6 {
		t.Fatalf("checks = %+v, want 6 checks", checks)
	}
	if checks[0].Name != "config" || checks[0].Status != "ok" {
		t.Fatalf("config check = %+v", checks[0])
	}
	if checks[2].Name != "keystore" || checks[2].Status != "ok" || checks[2].Detail != "unlocked" {
		t.Fatalf("keystore check = %+v, want ok (unlocked)", checks[2])
	}
	if checks[4].Name != "request_logs" || checks[4].Status != "error" || checks[4].Detail != fmt.Sprintf("%d write failures", 3) {
		t.Fatalf("request_logs check = %+v, want error (3 write failures)", checks[4])
	}
	if checks[5].Name != "cooldowns" || checks[5].Status != "warn" || checks[5].Detail != "2 active" {
		t.Fatalf("cooldowns check = %+v, want warn (2 active)", checks[5])
	}
	if doctorHealthy(checks) {
		t.Fatal("doctorHealthy = true with request_logs error")
	}
}

func TestDoctorProviderRuntimeStateFailOpen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:9092", "https://example.com"))
	store, err := openStore(t.Context(), runtimeTestOpts(t, dir))
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	if !doctorProviderEnabled(t.Context(), store, "hf") {
		t.Fatal("provider without override disabled, want enabled default")
	}
	if err := store.SetRuntimeState(t.Context(), llmdomain.RuntimeScopeProvider, "hf", false, time.Now()); err != nil {
		t.Fatalf("SetRuntimeState: %v", err)
	}
	if doctorProviderEnabled(t.Context(), store, "hf") {
		t.Fatal("provider with disabled override enabled, want disabled")
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if !doctorProviderEnabled(t.Context(), store, "hf") {
		t.Fatal("provider store error disabled, want fail open enabled")
	}
}
