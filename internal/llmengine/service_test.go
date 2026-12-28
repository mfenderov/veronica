package llmengine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

var (
	serviceCooldownNow     = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	serviceCooldownExpired = serviceCooldownNow.Add(-time.Hour)
	serviceCooldownFuture  = serviceCooldownNow.Add(time.Hour)
)

func TestStatusSnapshotCounts(t *testing.T) {
	t.Parallel()

	cooldowns := newFakeCooldownStore()
	for i, digest := range []string{"d1", "d2"} {
		if err := cooldowns.UpsertCooldown(t.Context(), llmdomain.Cooldown{
			Zone: "work", Provider: "hf", TokenDigest: digest,
			Kind: llmdomain.CooldownKindRateLimit, Until: serviceCooldownFuture,
			UpdatedAt: serviceCooldownNow.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("UpsertCooldown(digest %s): %v", digest, err)
		}
	}
	if err := cooldowns.UpsertCooldown(t.Context(), llmdomain.Cooldown{
		Zone: "work", Provider: "hf", TokenDigest: "expired",
		Kind: llmdomain.CooldownKindRateLimit, Until: serviceCooldownExpired, UpdatedAt: serviceCooldownNow,
	}); err != nil {
		t.Fatalf("UpsertCooldown(expired): %v", err)
	}

	tokens := newFakeZoneTokenStore()
	tokens.issue(t, "work", "raw-token-1")
	revoked := tokens.issue(t, "personal", "raw-token-2")
	if err := tokens.RevokeZoneToken(t.Context(), revoked.ID, serviceCooldownNow); err != nil {
		t.Fatalf("RevokeZoneToken(): %v", err)
	}
	tokens.issue(t, "work", "raw-token-3")

	other := newFakeProvider()
	other.id = "other"
	other.zone = "personal"
	h := newHarness(t, func(cfg *Config) {
		cfg.Zones = []llmdomain.Zone{"work", "personal"}
		cfg.Providers = append(cfg.Providers, other)
		cfg.Cooldowns = cooldowns
		cfg.ZoneTokens = tokens
	})
	h.provider.models = []llmdomain.ModelInfo{{ID: "Discovered"}}
	h.cache.setEntries("hf", []llmdomain.ModelCacheEntry{
		{Provider: "hf", ModelID: "Smart"}, {Provider: "hf", ModelID: "Fast"},
	})
	h.cache.setEntries("other", []llmdomain.ModelCacheEntry{{Provider: "other", ModelID: "P"}})

	snapshot, err := h.engine.Status(t.Context())
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if snapshot.Version != "v-test" || snapshot.LLM != "ok" || snapshot.KeyStore != "unlocked" ||
		snapshot.DB != "ok" || snapshot.LogWriteFailures != 0 {
		t.Errorf("readiness fields = %+v", snapshot)
	}
	wantZones := []llmdomain.ZoneSummary{
		{Name: "personal", Default: false, Providers: []string{"other"}, Aliases: []string{}},
		{Name: "work", Default: true, Providers: []string{"hf"}, Aliases: []string{}},
	}
	if !reflect.DeepEqual(snapshot.Zones, wantZones) {
		t.Errorf("Zones = %+v, want %+v", snapshot.Zones, wantZones)
	}
	if snapshot.Providers != 2 {
		t.Errorf("Providers = %d, want 2", snapshot.Providers)
	}
	if snapshot.Models != 3 {
		t.Errorf("Models = %d, want 3", snapshot.Models)
	}
	if snapshot.ActiveCooldowns != 2 {
		t.Errorf("ActiveCooldowns = %d, want 2", snapshot.ActiveCooldowns)
	}
	if snapshot.ActiveZoneTokens != 2 {
		t.Errorf("ActiveZoneTokens = %d, want 2", snapshot.ActiveZoneTokens)
	}
	if h.provider.listCallCount() != 0 || other.listCallCount() != 0 {
		t.Errorf("ListModels calls = hf:%d other:%d, want 0, 0", h.provider.listCallCount(), other.listCallCount())
	}

	t.Run("nil optional stores", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		snapshot, err := h.engine.Status(t.Context())
		if err != nil {
			t.Fatalf("Status() error = %v", err)
		}
		if snapshot.ActiveCooldowns != 0 || snapshot.ActiveZoneTokens != 0 {
			t.Errorf("optional store counts = cooldowns:%d tokens:%d, want 0, 0",
				snapshot.ActiveCooldowns, snapshot.ActiveZoneTokens)
		}
	})

	t.Run("cache list error", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		h.cache.listErr = errors.New("cache down")
		if _, err := h.engine.Status(t.Context()); err == nil || !strings.Contains(err.Error(), "cache down") {
			t.Fatalf("Status() error = %v, want cache down", err)
		}
	})

	t.Run("cooldown list error", func(t *testing.T) {
		t.Parallel()
		store := newFakeCooldownStore()
		store.setListErr(errors.New("cooldowns down"))
		h := newHarness(t, func(cfg *Config) { cfg.Cooldowns = store })
		if _, err := h.engine.Status(t.Context()); err == nil || !strings.Contains(err.Error(), "cooldowns down") {
			t.Fatalf("Status() error = %v, want cooldowns down", err)
		}
	})

	t.Run("zone token list error", func(t *testing.T) {
		t.Parallel()
		store := newFakeZoneTokenStore()
		store.setLookupErr(errors.New("tokens down"))
		h := newHarness(t, func(cfg *Config) { cfg.ZoneTokens = store })
		if _, err := h.engine.Status(t.Context()); err == nil || !strings.Contains(err.Error(), "tokens down") {
			t.Fatalf("Status() error = %v, want tokens down", err)
		}
	})
}

func TestListProvidersEffectiveEnabled(t *testing.T) {
	t.Parallel()

	alpha := newFakeProvider()
	alpha.id = "alpha"
	alpha.zone = "personal"
	store := newFakeRuntimeState()
	store.set(llmdomain.RuntimeScopeProvider, "hf", false)
	store.set(llmdomain.RuntimeScopeProvider, "alpha", true)
	h := newHarness(t, func(cfg *Config) {
		cfg.Zones = []llmdomain.Zone{"work", "personal"}
		cfg.Providers = []llmdomain.Provider{cfg.Providers[0], alpha}
		cfg.RuntimeState = store
	})

	providers, err := h.engine.ListProviders(t.Context())
	if err != nil {
		t.Fatalf("ListProviders() error = %v", err)
	}
	want := []llmdomain.ProviderSummary{
		{ID: "alpha", Dialect: "fake", Zone: "personal", Enabled: true},
		{ID: "hf", Dialect: "fake", Zone: "work", Enabled: false},
	}
	if !reflect.DeepEqual(providers, want) {
		t.Errorf("ListProviders() = %+v, want %+v", providers, want)
	}

	t.Run("nil runtime state defaults enabled", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		got, err := h.engine.ListProviders(t.Context())
		if err != nil {
			t.Fatalf("ListProviders() error = %v", err)
		}
		want := []llmdomain.ProviderSummary{
			{ID: "hf", Dialect: "fake", Zone: "work", Enabled: true},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("ListProviders() = %+v, want %+v", got, want)
		}
	})
}

func TestListModelsReportsToggleStateAndPropagatesErrors(t *testing.T) {
	t.Parallel()

	t.Run("skips disabled providers, reports model state and sorts", func(t *testing.T) {
		t.Parallel()
		alpha := newFakeProvider()
		alpha.id = "alpha"
		alpha.models = []llmdomain.ModelInfo{
			{ID: "Z", DisplayName: "Zed"},
			{ID: "A"},
			{ID: "M", DisplayName: "Model M"},
		}
		beta := newFakeProvider()
		beta.id = "beta"
		beta.zone = "personal"
		beta.models = []llmdomain.ModelInfo{{ID: "B"}}
		gamma := newFakeProvider()
		gamma.id = "gamma"
		store := newFakeRuntimeState()
		store.set(llmdomain.RuntimeScopeProvider, "beta", false)
		store.set(llmdomain.RuntimeScopeModel, "alpha/M", false)
		h := newHarness(t, func(cfg *Config) {
			cfg.Zones = []llmdomain.Zone{"work", "personal"}
			cfg.Providers = []llmdomain.Provider{gamma, beta, alpha}
			cfg.RuntimeState = store
		})
		h.cache.setEntries("gamma", []llmdomain.ModelCacheEntry{
			{Provider: "gamma", ModelID: "Cached", DisplayName: "Cached G"},
		})

		models, err := h.engine.ListModels(t.Context())
		if err != nil {
			t.Fatalf("ListModels() error = %v", err)
		}
		want := []llmdomain.ModelSummary{
			{Provider: "alpha", ModelID: "A", DisplayName: "A", Zone: "work", Enabled: true},
			{Provider: "alpha", ModelID: "M", DisplayName: "Model M", Zone: "work", Enabled: false},
			{Provider: "alpha", ModelID: "Z", DisplayName: "Zed", Zone: "work", Enabled: true},
			{Provider: "gamma", ModelID: "Cached", DisplayName: "Cached G", Zone: "work", Enabled: true},
		}
		if !reflect.DeepEqual(models, want) {
			t.Errorf("ListModels() = %+v, want %+v", models, want)
		}
		if beta.listCallCount() != 0 {
			t.Errorf("disabled beta ListModels calls = %d, want 0", beta.listCallCount())
		}
		if alpha.listCallCount() != 1 || gamma.listCallCount() != 0 {
			t.Errorf("ListModels calls = alpha:%d gamma:%d, want 1, 0",
				alpha.listCallCount(), gamma.listCallCount())
		}
		if h.cache.replaceCount() != 1 {
			t.Errorf("ReplaceModelCache calls = %d, want 1", h.cache.replaceCount())
		}
	})

	t.Run("cache list error", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		h.cache.listErr = errors.New("cache failed")
		if _, err := h.engine.ListModels(t.Context()); err == nil || !strings.Contains(err.Error(), "cache failed") {
			t.Fatalf("ListModels() error = %v, want cache failed", err)
		}
	})

	t.Run("lister error", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		h.provider.listErr = errors.New("discovery failed")
		if _, err := h.engine.ListModels(t.Context()); err == nil || !strings.Contains(err.Error(), "discovery failed") {
			t.Fatalf("ListModels() error = %v, want discovery failed", err)
		}
	})
}

func TestListZonesShape(t *testing.T) {
	t.Parallel()

	beta := newFakeProvider()
	beta.id = "beta"
	beta.zone = "personal"
	zeta := newFakeProvider()
	zeta.id = "zeta"
	alpha := newFakeProvider()
	alpha.id = "alpha"
	h := newHarness(t, func(cfg *Config) {
		cfg.Zones = []llmdomain.Zone{"work", "personal"}
		cfg.DefaultZone = "work"
		cfg.Providers = []llmdomain.Provider{zeta, cfg.Providers[0], beta, alpha}
		cfg.Aliases = map[llmdomain.Zone]map[string]Alias{
			"work": {
				"zzz": {Target: Target{ProviderID: "hf", Model: "Smart"}},
				"aaa": {Target: Target{ProviderID: "alpha", Model: "A"}},
			},
		}
	})

	zones, err := h.engine.ListZones(t.Context())
	if err != nil {
		t.Fatalf("ListZones() error = %v", err)
	}
	want := []llmdomain.ZoneSummary{
		{Name: "personal", Default: false, Providers: []string{"beta"}, Aliases: []string{}},
		{Name: "work", Default: true, Providers: []string{"alpha", "hf", "zeta"}, Aliases: []string{"aaa", "zzz"}},
	}
	if !reflect.DeepEqual(zones, want) {
		t.Errorf("ListZones() = %+v, want %+v", zones, want)
	}
}

func TestRecentRequestsLimitClamp(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	entry := llmdomain.RequestLog{RequestID: "req-1", Provider: "hf", Model: "Smart"}
	if err := h.logs.InsertRequestLog(t.Context(), entry); err != nil {
		t.Fatalf("InsertRequestLog() error = %v", err)
	}

	cases := []struct{ in, want int }{
		{0, 50}, {-5, 50}, {1, 1}, {10, 10}, {500, 500}, {501, 500}, {9999, 500},
	}
	for _, tc := range cases {
		got, err := h.engine.RecentRequests(t.Context(), tc.in)
		if err != nil {
			t.Fatalf("RecentRequests(%d) error = %v", tc.in, err)
		}
		if len(got) != 1 || got[0].RequestID != "req-1" {
			t.Errorf("RecentRequests(%d) = %+v, want req-1", tc.in, got)
		}
	}
	wantLimits := []int{50, 50, 1, 10, 500, 500, 500}
	if got := h.logs.recentLimitCalls(); !slices.Equal(got, wantLimits) {
		t.Errorf("RecentRequestLogs limits = %v, want %v", got, wantLimits)
	}

	h.logs.setRecentErr(errors.New("logs down"))
	if _, err := h.engine.RecentRequests(t.Context(), 5); err == nil || !strings.Contains(err.Error(), "logs down") {
		t.Fatalf("RecentRequests() error = %v, want logs down", err)
	}
}

func checkByName(t *testing.T, checks []llmdomain.DoctorCheck, name string) llmdomain.DoctorCheck {
	t.Helper()
	for _, check := range checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("missing doctor check %q in %+v", name, checks)
	return llmdomain.DoctorCheck{}
}

func TestDoctorHealthyAndUnhealthyChecks(t *testing.T) {
	t.Parallel()

	t.Run("healthy", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, func(cfg *Config) { cfg.ConfigPath = "/etc/veronica/llm.yaml" })
		report, err := h.engine.Doctor(t.Context())
		if err != nil {
			t.Fatalf("Doctor() error = %v", err)
		}
		if !report.Healthy {
			t.Errorf("Healthy = false, want true")
		}
		if report.Version != "v-test" || report.ConfigPath != "/etc/veronica/llm.yaml" ||
			report.LLM != "ok" || report.KeyStore != "unlocked" || report.DB != "ok" ||
			report.LogWriteFailures != 0 {
			t.Errorf("report fields = %+v", report)
		}
		if report.ActiveCooldowns == nil || len(report.ActiveCooldowns) != 0 {
			t.Errorf("ActiveCooldowns = %#v, want empty non-nil slice", report.ActiveCooldowns)
		}
		wantChecks := []llmdomain.DoctorCheck{
			{Name: "config", Status: "ok"},
			{Name: "llm", Status: "ok"},
			{Name: "keystore", Status: "ok"},
			{Name: "db", Status: "ok"},
			{Name: "request_logs", Status: "ok"},
			{Name: "cooldowns", Status: "ok"},
		}
		if !reflect.DeepEqual(report.Checks, wantChecks) {
			t.Errorf("Checks = %+v, want %+v", report.Checks, wantChecks)
		}
		zones, _ := h.engine.ListZones(t.Context())
		if !reflect.DeepEqual(report.Zones, zones) {
			t.Errorf("Zones = %+v, want %+v", report.Zones, zones)
		}
		providers, _ := h.engine.ListProviders(t.Context())
		if !reflect.DeepEqual(report.Providers, providers) {
			t.Errorf("Providers = %+v, want %+v", report.Providers, providers)
		}
	})

	t.Run("warnings keep report healthy", func(t *testing.T) {
		t.Parallel()
		cooldowns := newFakeCooldownStore()
		for i := range 2 {
			if err := cooldowns.UpsertCooldown(t.Context(), llmdomain.Cooldown{
				Zone: "work", Provider: "hf", TokenDigest: fmt.Sprintf("d%d", i),
				Kind: llmdomain.CooldownKindRateLimit, Until: serviceCooldownFuture, UpdatedAt: serviceCooldownNow,
			}); err != nil {
				t.Fatalf("UpsertCooldown(%d): %v", i, err)
			}
		}
		h := newHarness(t, func(cfg *Config) { cfg.Cooldowns = cooldowns })
		report, err := h.engine.Doctor(t.Context())
		if err != nil {
			t.Fatalf("Doctor() error = %v", err)
		}
		if !report.Healthy {
			t.Errorf("Healthy = false, want true with only warnings")
		}
		if len(report.ActiveCooldowns) != 2 {
			t.Errorf("ActiveCooldowns = %+v, want 2 rows", report.ActiveCooldowns)
		}
		wantConfig := llmdomain.DoctorCheck{Name: "config", Status: "warn", Detail: "config path unknown"}
		if got := checkByName(t, report.Checks, "config"); got != wantConfig {
			t.Errorf("config check = %+v, want %+v", got, wantConfig)
		}
		wantCooldowns := llmdomain.DoctorCheck{Name: "cooldowns", Status: "warn", Detail: "2 active"}
		if got := checkByName(t, report.Checks, "cooldowns"); got != wantCooldowns {
			t.Errorf("cooldowns check = %+v, want %+v", got, wantCooldowns)
		}
	})

	t.Run("log write failures are errors", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		h.logs.setFailures(3)
		report, err := h.engine.Doctor(t.Context())
		if err != nil {
			t.Fatalf("Doctor() error = %v", err)
		}
		if report.Healthy {
			t.Errorf("Healthy = true, want false")
		}
		if report.LogWriteFailures != 3 {
			t.Errorf("LogWriteFailures = %d, want 3", report.LogWriteFailures)
		}
		want := llmdomain.DoctorCheck{Name: "request_logs", Status: "error", Detail: "3 write failures"}
		if got := checkByName(t, report.Checks, "request_logs"); got != want {
			t.Errorf("request_logs check = %+v, want %+v", got, want)
		}
	})

	t.Run("unhealthy readiness fields", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, func(cfg *Config) {
			cfg.ConfigPath = "/etc/veronica/llm.yaml"
			cfg.Readiness = func() Readiness {
				return Readiness{
					Version: "v-test", LLM: "degraded", KeyStore: "locked", DB: "error",
					ProvidersByZone: map[string]int{"work": 1},
				}
			}
		})
		report, err := h.engine.Doctor(t.Context())
		if err != nil {
			t.Fatalf("Doctor() error = %v", err)
		}
		if report.Healthy {
			t.Errorf("Healthy = true, want false")
		}
		if report.LLM != "degraded" || report.KeyStore != "locked" || report.DB != "error" {
			t.Errorf("readiness fields = %+v", report)
		}
		want := map[string]llmdomain.DoctorCheck{
			"llm":      {Name: "llm", Status: "error", Detail: "degraded"},
			"keystore": {Name: "keystore", Status: "error", Detail: "locked"},
			"db":       {Name: "db", Status: "error", Detail: "error"},
		}
		for name, wantCheck := range want {
			if got := checkByName(t, report.Checks, name); got != wantCheck {
				t.Errorf("%s check = %+v, want %+v", name, got, wantCheck)
			}
		}
	})

	t.Run("cooldown store error", func(t *testing.T) {
		t.Parallel()
		cooldowns := newFakeCooldownStore()
		cooldowns.setListErr(errors.New("cooldowns down"))
		h := newHarness(t, func(cfg *Config) { cfg.Cooldowns = cooldowns })
		if _, err := h.engine.Doctor(t.Context()); err == nil || !strings.Contains(err.Error(), "cooldowns down") {
			t.Fatalf("Doctor() error = %v, want cooldowns down", err)
		}
	})
}

func TestToggleProviderAndModelPersistence(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2026, 12, 24, 12, 30, 0, 0, time.UTC)
	store := newFakeRuntimeState()
	h := newHarness(t, func(cfg *Config) {
		cfg.RuntimeState = store
		cfg.Now = func() time.Time { return fixedNow }
	})
	h.cache.setEntries("hf", []llmdomain.ModelCacheEntry{
		{Provider: "hf", ModelID: "Smart", DisplayName: "Smart Tier"},
	})

	provider, err := h.engine.ToggleProvider(t.Context(), "hf", false)
	if err != nil {
		t.Fatalf("ToggleProvider(disable) error = %v", err)
	}
	wantProvider := llmdomain.ProviderSummary{ID: "hf", Dialect: "fake", Zone: "work", Enabled: false}
	if provider != wantProvider {
		t.Errorf("ToggleProvider(disable) = %+v, want %+v", provider, wantProvider)
	}

	model, err := h.engine.ToggleModel(t.Context(), "hf", "Smart", false)
	if err != nil {
		t.Fatalf("ToggleModel(disable) error = %v", err)
	}
	wantModel := llmdomain.ModelSummary{
		Provider: "hf", ModelID: "Smart", DisplayName: "Smart Tier", Zone: "work", Enabled: false,
	}
	if model != wantModel {
		t.Errorf("ToggleModel(disable) = %+v, want %+v", model, wantModel)
	}

	uncached, err := h.engine.ToggleModel(t.Context(), "hf", "Uncached", true)
	if err != nil {
		t.Fatalf("ToggleModel(enable uncached) error = %v", err)
	}
	if uncached.DisplayName != "Uncached" {
		t.Errorf("ToggleModel(uncached) DisplayName = %q, want Uncached", uncached.DisplayName)
	}

	if _, err := h.engine.ToggleProvider(t.Context(), "hf", true); err != nil {
		t.Fatalf("ToggleProvider(enable) error = %v", err)
	}

	wantSets := []runtimeStateSet{
		{scopeType: llmdomain.RuntimeScopeProvider, scopeID: "hf", enabled: false, now: fixedNow},
		{scopeType: llmdomain.RuntimeScopeModel, scopeID: "hf/Smart", enabled: false, now: fixedNow},
		{scopeType: llmdomain.RuntimeScopeModel, scopeID: "hf/Uncached", enabled: true, now: fixedNow},
		{scopeType: llmdomain.RuntimeScopeProvider, scopeID: "hf", enabled: true, now: fixedNow},
	}
	if got := store.setCalls(); !reflect.DeepEqual(got, wantSets) {
		t.Errorf("SetRuntimeState calls = %+v, want %+v", got, wantSets)
	}
	if enabled, found := store.state(llmdomain.RuntimeScopeProvider, "hf"); !found || !enabled {
		t.Errorf("provider state = enabled:%v found:%v, want true true", enabled, found)
	}
	if enabled, found := store.state(llmdomain.RuntimeScopeModel, "hf/Smart"); !found || enabled {
		t.Errorf("model Smart state = enabled:%v found:%v, want false true", enabled, found)
	}

	if _, err := h.engine.ToggleProvider(t.Context(), "ghost", true); !errors.Is(err, llmdomain.ErrProviderNotFound) {
		t.Errorf("ToggleProvider(unknown) error = %v, want ErrProviderNotFound", err)
	}
	if _, err := h.engine.ToggleModel(t.Context(), "ghost", "Smart", true); !errors.Is(err, llmdomain.ErrProviderNotFound) {
		t.Errorf("ToggleModel(unknown provider) error = %v, want ErrProviderNotFound", err)
	}
	if _, err := h.engine.ToggleModel(t.Context(), "hf", "", true); !errors.Is(err, llmdomain.ErrInvalidControlRequest) {
		t.Errorf("ToggleModel(empty model) error = %v, want ErrInvalidControlRequest", err)
	}

	nilStore := newHarness(t, nil)
	if _, err := nilStore.engine.ToggleProvider(t.Context(), "hf", true); err == nil ||
		!strings.Contains(err.Error(), "runtime state store is not configured") {
		t.Errorf("ToggleProvider(nil store) error = %v, want not configured", err)
	}
	if _, err := nilStore.engine.ToggleModel(t.Context(), "hf", "Smart", true); err == nil ||
		!strings.Contains(err.Error(), "runtime state store is not configured") {
		t.Errorf("ToggleModel(nil store) error = %v, want not configured", err)
	}

	boom := errors.New("write failed")
	store.setSetErr(boom)
	if _, err := h.engine.ToggleProvider(t.Context(), "hf", false); !errors.Is(err, boom) {
		t.Errorf("ToggleProvider(store error) error = %v, want write failed", err)
	}
	if _, err := h.engine.ToggleModel(t.Context(), "hf", "Smart", true); !errors.Is(err, boom) {
		t.Errorf("ToggleModel(store error) error = %v, want write failed", err)
	}
}

func seedCooldownRows(t *testing.T, store *fakeCooldownStore) {
	t.Helper()
	rows := []llmdomain.Cooldown{
		{Zone: "work", Provider: "hf", TokenDigest: "d1", ModelID: "", Kind: llmdomain.CooldownKindRateLimit, Until: serviceCooldownFuture, UpdatedAt: serviceCooldownNow},
		{Zone: "work", Provider: "hf", TokenDigest: "d1", ModelID: "Smart", Kind: llmdomain.CooldownKindModelUnsupported, Until: serviceCooldownFuture, UpdatedAt: serviceCooldownNow},
		{Zone: "work", Provider: "hf", TokenDigest: "d2", ModelID: "Fast", Kind: llmdomain.CooldownKindModelUnsupported, Until: serviceCooldownFuture, UpdatedAt: serviceCooldownNow},
		{Zone: "work", Provider: "other", TokenDigest: "d1", ModelID: "", Kind: llmdomain.CooldownKindRateLimit, Until: serviceCooldownFuture, UpdatedAt: serviceCooldownNow},
		{Zone: "personal", Provider: "hf", TokenDigest: "d1", ModelID: "", Kind: llmdomain.CooldownKindRateLimit, Until: serviceCooldownFuture, UpdatedAt: serviceCooldownNow},
		{Zone: "work", Provider: "hf", TokenDigest: "d3", ModelID: "", Kind: llmdomain.CooldownKindRateLimit, Until: serviceCooldownExpired, UpdatedAt: serviceCooldownNow},
	}
	for _, row := range rows {
		if err := store.UpsertCooldown(t.Context(), row); err != nil {
			t.Fatalf("UpsertCooldown(%+v): %v", row, err)
		}
	}
}

func cdKey(zone llmdomain.Zone, provider, digest, model string) cooldownKey {
	return cooldownKey{zone: zone, provider: provider, digest: digest, model: model}
}

func cooldownKeys(rows []llmdomain.Cooldown) map[cooldownKey]bool {
	keys := make(map[cooldownKey]bool, len(rows))
	for _, row := range rows {
		keys[keyForCooldown(row)] = true
	}
	return keys
}

func sortedCooldownQueries(queries []llmdomain.CooldownQuery) []llmdomain.CooldownQuery {
	out := append([]llmdomain.CooldownQuery(nil), queries...)
	slices.SortFunc(out, func(a, b llmdomain.CooldownQuery) int {
		if c := strings.Compare(string(a.Zone), string(b.Zone)); c != 0 {
			return c
		}
		if c := strings.Compare(a.Provider, b.Provider); c != 0 {
			return c
		}
		if c := strings.Compare(a.TokenDigest, b.TokenDigest); c != 0 {
			return c
		}
		return strings.Compare(a.ModelID, b.ModelID)
	})
	return out
}

func TestClearCooldownFiltersAndCounts(t *testing.T) {
	t.Parallel()

	t.Run("all models", func(t *testing.T) {
		t.Parallel()
		store := newFakeCooldownStore()
		seedCooldownRows(t, store)
		h := newHarness(t, func(cfg *Config) { cfg.Cooldowns = store })
		cleared, err := h.engine.ClearCooldown(t.Context(), llmdomain.ClearCooldownRequest{Zone: "work", Provider: "hf"})
		if err != nil {
			t.Fatalf("ClearCooldown() error = %v", err)
		}
		if cleared != 3 {
			t.Errorf("ClearCooldown() cleared = %d, want 3", cleared)
		}
		wantQueries := []llmdomain.CooldownQuery{
			{Zone: "work", Provider: "hf", TokenDigest: "d1"},
			{Zone: "work", Provider: "hf", TokenDigest: "d1", ModelID: "Smart"},
			{Zone: "work", Provider: "hf", TokenDigest: "d2", ModelID: "Fast"},
		}
		if got := sortedCooldownQueries(store.clearQueries()); !reflect.DeepEqual(got, wantQueries) {
			t.Errorf("ClearCooldown queries = %+v, want %+v", got, wantQueries)
		}
		wantRemaining := map[cooldownKey]bool{
			cdKey("work", "other", "d1", ""):  true,
			cdKey("personal", "hf", "d1", ""): true,
			cdKey("work", "hf", "d3", ""):     true,
		}
		if got := cooldownKeys(store.snapshot()); !reflect.DeepEqual(got, wantRemaining) {
			t.Errorf("remaining cooldowns = %+v, want %+v", got, wantRemaining)
		}
	})

	t.Run("model only", func(t *testing.T) {
		t.Parallel()
		store := newFakeCooldownStore()
		seedCooldownRows(t, store)
		h := newHarness(t, func(cfg *Config) { cfg.Cooldowns = store })
		cleared, err := h.engine.ClearCooldown(t.Context(), llmdomain.ClearCooldownRequest{
			Zone: "work", Provider: "hf", ModelID: "Smart",
		})
		if err != nil {
			t.Fatalf("ClearCooldown() error = %v", err)
		}
		if cleared != 1 {
			t.Errorf("ClearCooldown() cleared = %d, want 1", cleared)
		}
		wantQueries := []llmdomain.CooldownQuery{
			{Zone: "work", Provider: "hf", TokenDigest: "d1", ModelID: "Smart"},
		}
		if got := store.clearQueries(); !reflect.DeepEqual(got, wantQueries) {
			t.Errorf("ClearCooldown queries = %+v, want %+v", got, wantQueries)
		}
		wantRemaining := map[cooldownKey]bool{
			cdKey("work", "hf", "d1", ""):     true,
			cdKey("work", "hf", "d2", "Fast"): true,
			cdKey("work", "other", "d1", ""):  true,
			cdKey("personal", "hf", "d1", ""): true,
			cdKey("work", "hf", "d3", ""):     true,
		}
		if got := cooldownKeys(store.snapshot()); !reflect.DeepEqual(got, wantRemaining) {
			t.Errorf("remaining cooldowns = %+v, want %+v", got, wantRemaining)
		}
	})

	t.Run("token digest filter", func(t *testing.T) {
		t.Parallel()
		store := newFakeCooldownStore()
		seedCooldownRows(t, store)
		h := newHarness(t, func(cfg *Config) { cfg.Cooldowns = store })
		cleared, err := h.engine.ClearCooldown(t.Context(), llmdomain.ClearCooldownRequest{
			Zone: "work", Provider: "hf", TokenDigest: "d1",
		})
		if err != nil {
			t.Fatalf("ClearCooldown() error = %v", err)
		}
		if cleared != 2 {
			t.Errorf("ClearCooldown() cleared = %d, want 2", cleared)
		}
		wantQueries := []llmdomain.CooldownQuery{
			{Zone: "work", Provider: "hf", TokenDigest: "d1"},
			{Zone: "work", Provider: "hf", TokenDigest: "d1", ModelID: "Smart"},
		}
		if got := sortedCooldownQueries(store.clearQueries()); !reflect.DeepEqual(got, wantQueries) {
			t.Errorf("ClearCooldown queries = %+v, want %+v", got, wantQueries)
		}
		wantRemaining := map[cooldownKey]bool{
			cdKey("work", "hf", "d2", "Fast"): true,
			cdKey("work", "other", "d1", ""):  true,
			cdKey("personal", "hf", "d1", ""): true,
			cdKey("work", "hf", "d3", ""):     true,
		}
		if got := cooldownKeys(store.snapshot()); !reflect.DeepEqual(got, wantRemaining) {
			t.Errorf("remaining cooldowns = %+v, want %+v", got, wantRemaining)
		}
	})

	t.Run("invalid requests", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			req  llmdomain.ClearCooldownRequest
		}{
			{"invalid zone", llmdomain.ClearCooldownRequest{Zone: "Bad Zone", Provider: "hf"}},
			{"empty zone", llmdomain.ClearCooldownRequest{Provider: "hf"}},
			{"empty provider", llmdomain.ClearCooldownRequest{Zone: "work"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				store := newFakeCooldownStore()
				h := newHarness(t, func(cfg *Config) { cfg.Cooldowns = store })
				if _, err := h.engine.ClearCooldown(t.Context(), tc.req); !errors.Is(err, llmdomain.ErrInvalidControlRequest) {
					t.Errorf("ClearCooldown(%s) error = %v, want ErrInvalidControlRequest", tc.req, err)
				}
				if calls := store.clearQueries(); len(calls) != 0 {
					t.Errorf("ClearCooldown store calls = %v, want none", calls)
				}
			})
		}
	})

	t.Run("nil cooldown store", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		_, err := h.engine.ClearCooldown(t.Context(), llmdomain.ClearCooldownRequest{Zone: "work", Provider: "hf"})
		if err == nil || !strings.Contains(err.Error(), "cooldown store is not configured") {
			t.Fatalf("ClearCooldown(nil store) error = %v, want not configured", err)
		}
	})

	t.Run("list error", func(t *testing.T) {
		t.Parallel()
		store := newFakeCooldownStore()
		seedCooldownRows(t, store)
		boom := errors.New("list failed")
		store.setListErr(boom)
		h := newHarness(t, func(cfg *Config) { cfg.Cooldowns = store })
		if _, err := h.engine.ClearCooldown(t.Context(), llmdomain.ClearCooldownRequest{Zone: "work", Provider: "hf"}); !errors.Is(err, boom) {
			t.Errorf("ClearCooldown() error = %v, want list failed", err)
		}
		if calls := store.clearQueries(); len(calls) != 0 {
			t.Errorf("ClearCooldown store calls = %v, want none", calls)
		}
	})

	t.Run("clear error", func(t *testing.T) {
		t.Parallel()
		store := newFakeCooldownStore()
		seedCooldownRows(t, store)
		boom := errors.New("clear failed")
		store.setClearErr(boom)
		h := newHarness(t, func(cfg *Config) { cfg.Cooldowns = store })
		if _, err := h.engine.ClearCooldown(t.Context(), llmdomain.ClearCooldownRequest{Zone: "work", Provider: "hf"}); !errors.Is(err, boom) {
			t.Errorf("ClearCooldown() error = %v, want clear failed", err)
		}
		if calls := store.clearQueries(); len(calls) == 0 {
			t.Error("ClearCooldown made no store calls, want at least one attempt")
		}
	})
}

type fakeProviderMetadataStore struct {
	mu          sync.Mutex
	entries     map[string]llmdomain.ProviderMetadata
	getErr      error
	setErr      error
	getCalls    []string
	setCalls    []llmdomain.ProviderMetadata
	setAttempts int
}

func newFakeProviderMetadataStore() *fakeProviderMetadataStore {
	return &fakeProviderMetadataStore{entries: make(map[string]llmdomain.ProviderMetadata)}
}

func (f *fakeProviderMetadataStore) GetProviderMetadata(_ context.Context, provider string) (llmdomain.ProviderMetadata, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls = append(f.getCalls, provider)
	if f.getErr != nil {
		return llmdomain.ProviderMetadata{}, false, f.getErr
	}
	meta, found := f.entries[provider]
	return meta, found, nil
}

func (f *fakeProviderMetadataStore) SetProviderMetadata(_ context.Context, meta llmdomain.ProviderMetadata) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setAttempts++
	if f.setErr != nil {
		return f.setErr
	}
	f.setCalls = append(f.setCalls, meta)
	f.entries[meta.Provider] = meta
	return nil
}

func (f *fakeProviderMetadataStore) ListProviderMetadata(context.Context) ([]llmdomain.ProviderMetadata, error) {
	return nil, nil
}

func (f *fakeProviderMetadataStore) setGetErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getErr = err
}

func (f *fakeProviderMetadataStore) setSetErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setErr = err
}

func (f *fakeProviderMetadataStore) getCallsCopy() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.getCalls...)
}

func (f *fakeProviderMetadataStore) setCallsCopy() []llmdomain.ProviderMetadata {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]llmdomain.ProviderMetadata(nil), f.setCalls...)
}

func (f *fakeProviderMetadataStore) setAttemptCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.setAttempts
}

func newMetadataHarness(t *testing.T) (*harness, *fakeProviderMetadataStore) {
	t.Helper()
	store := newFakeProviderMetadataStore()
	h := newHarness(t, func(cfg *Config) { cfg.ProviderMetadata = store })
	return h, store
}

type yieldingProviderMetadataStore struct {
	mu    sync.Mutex
	meta  llmdomain.ProviderMetadata
	found bool
}

func (s *yieldingProviderMetadataStore) GetProviderMetadata(_ context.Context, provider string) (llmdomain.ProviderMetadata, bool, error) {
	runtime.Gosched()
	s.mu.Lock()
	defer s.mu.Unlock()
	meta := s.meta
	meta.Provider = provider
	return meta, s.found, nil
}

func (s *yieldingProviderMetadataStore) SetProviderMetadata(_ context.Context, meta llmdomain.ProviderMetadata) error {
	runtime.Gosched()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.meta = meta
	s.found = true
	return nil
}

func (s *yieldingProviderMetadataStore) ListProviderMetadata(context.Context) ([]llmdomain.ProviderMetadata, error) {
	return nil, nil
}

func TestUpdateProviderMetadataConcurrentPartialUpdatesDoNotLoseFields(t *testing.T) {
	t.Parallel()
	for i := range 50 {
		store := &yieldingProviderMetadataStore{}
		h := newHarness(t, func(cfg *Config) { cfg.ProviderMetadata = store })
		displayName := fmt.Sprintf("Display %d", i)
		notes := fmt.Sprintf("Notes %d", i)
		updates := []llmdomain.ProviderMetadataUpdate{
			{DisplayName: &displayName},
			{Notes: &notes},
		}
		start := make(chan struct{})
		errs := make(chan error, len(updates))
		var wg sync.WaitGroup
		for _, update := range updates {
			wg.Add(1)
			go func(u llmdomain.ProviderMetadataUpdate) {
				defer wg.Done()
				<-start
				_, err := h.engine.UpdateProviderMetadata(t.Context(), "hf", u)
				errs <- err
			}(update)
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("iteration %d: UpdateProviderMetadata error = %v", i, err)
			}
		}
		meta, found, err := store.GetProviderMetadata(t.Context(), "hf")
		if err != nil || !found {
			t.Fatalf("iteration %d: GetProviderMetadata found=%v err=%v", i, found, err)
		}
		if meta.DisplayName != displayName || meta.Notes != notes {
			t.Fatalf("iteration %d: metadata = %+v, want display %q and notes %q", i, meta, displayName, notes)
		}
	}
}

func TestUpdateProviderMetadataPersistsAndUpdatesSummary(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	store := newFakeProviderMetadataStore()
	h := newHarness(t, func(cfg *Config) {
		cfg.ProviderMetadata = store
		cfg.RuntimeState = newFakeRuntimeState()
		cfg.Now = func() time.Time { return now }
	})

	displayName := "Hugging Face"
	notes := "Preferred provider"
	updated, err := h.engine.UpdateProviderMetadata(t.Context(), "hf", llmdomain.ProviderMetadataUpdate{
		DisplayName: &displayName,
		Notes:       &notes,
	})
	if err != nil {
		t.Fatalf("UpdateProviderMetadata() error = %v", err)
	}
	want := llmdomain.ProviderMetadata{
		Provider: "hf", DisplayName: "Hugging Face", Notes: "Preferred provider", UpdatedAt: now,
	}
	if updated != want {
		t.Errorf("UpdateProviderMetadata() = %+v, want %+v", updated, want)
	}
	if calls := store.setCallsCopy(); !reflect.DeepEqual(calls, []llmdomain.ProviderMetadata{want}) {
		t.Errorf("SetProviderMetadata calls = %+v, want [%+v]", calls, want)
	}

	providers, err := h.engine.ListProviders(t.Context())
	if err != nil {
		t.Fatalf("ListProviders() error = %v", err)
	}
	wantProviders := []llmdomain.ProviderSummary{
		{ID: "hf", DisplayName: "Hugging Face", Dialect: "fake", Zone: "work", Enabled: true},
	}
	if !reflect.DeepEqual(providers, wantProviders) {
		t.Errorf("ListProviders() = %+v, want %+v", providers, wantProviders)
	}

	summary, err := h.engine.ToggleProvider(t.Context(), "hf", false)
	if err != nil {
		t.Fatalf("ToggleProvider() error = %v", err)
	}
	wantSummary := llmdomain.ProviderSummary{
		ID: "hf", DisplayName: "Hugging Face", Dialect: "fake", Zone: "work", Enabled: false,
	}
	if summary != wantSummary {
		t.Errorf("ToggleProvider() = %+v, want %+v", summary, wantSummary)
	}

	now = now.Add(time.Minute)
	newNotes := "Updated notes"
	updated, err = h.engine.UpdateProviderMetadata(t.Context(), "hf", llmdomain.ProviderMetadataUpdate{Notes: &newNotes})
	if err != nil {
		t.Fatalf("UpdateProviderMetadata(partial) error = %v", err)
	}
	wantPartial := llmdomain.ProviderMetadata{
		Provider: "hf", DisplayName: "Hugging Face", Notes: "Updated notes", UpdatedAt: now,
	}
	if updated != wantPartial {
		t.Errorf("UpdateProviderMetadata(partial) = %+v, want %+v", updated, wantPartial)
	}

	empty := ""
	if _, err := h.engine.UpdateProviderMetadata(t.Context(), "hf", llmdomain.ProviderMetadataUpdate{DisplayName: &empty}); err != nil {
		t.Fatalf("UpdateProviderMetadata(clear) error = %v", err)
	}
	providers, err = h.engine.ListProviders(t.Context())
	if err != nil {
		t.Fatalf("ListProviders(cleared) error = %v", err)
	}
	if len(providers) != 1 || providers[0].DisplayName != "" {
		t.Errorf("ListProviders(cleared) = %+v, want empty DisplayName", providers)
	}
	if got := store.setAttemptCount(); got != 3 {
		t.Errorf("SetProviderMetadata attempts = %d, want 3", got)
	}
}

func TestUpdateProviderMetadataValidation(t *testing.T) {
	t.Parallel()

	t.Run("unknown provider", func(t *testing.T) {
		t.Parallel()
		h, store := newMetadataHarness(t)
		displayName := "Hugging Face"
		if _, err := h.engine.UpdateProviderMetadata(t.Context(), "ghost", llmdomain.ProviderMetadataUpdate{DisplayName: &displayName}); !errors.Is(err, llmdomain.ErrProviderNotFound) {
			t.Errorf("UpdateProviderMetadata(unknown) error = %v, want ErrProviderNotFound", err)
		}
		if len(store.getCallsCopy()) != 0 || store.setAttemptCount() != 0 {
			t.Errorf("store calls = get:%v set:%d, want none", store.getCallsCopy(), store.setAttemptCount())
		}
	})

	t.Run("no metadata fields", func(t *testing.T) {
		t.Parallel()
		h, store := newMetadataHarness(t)
		_, err := h.engine.UpdateProviderMetadata(t.Context(), "hf", llmdomain.ProviderMetadataUpdate{})
		if !errors.Is(err, llmdomain.ErrInvalidControlRequest) {
			t.Fatalf("UpdateProviderMetadata(no fields) error = %v, want ErrInvalidControlRequest", err)
		}
		if !strings.Contains(err.Error(), "no metadata fields provided") {
			t.Errorf("error = %q, want no metadata fields provided", err)
		}
		if len(store.getCallsCopy()) != 0 || store.setAttemptCount() != 0 {
			t.Errorf("store calls = get:%v set:%d, want none", store.getCallsCopy(), store.setAttemptCount())
		}
	})

	t.Run("nil metadata store", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		displayName := "Hugging Face"
		_, err := h.engine.UpdateProviderMetadata(t.Context(), "hf", llmdomain.ProviderMetadataUpdate{DisplayName: &displayName})
		if err == nil || err.Error() != "llmengine: provider metadata store is not configured" {
			t.Errorf("UpdateProviderMetadata(nil store) error = %v, want provider metadata store is not configured", err)
		}
	})

	t.Run("display name validation", func(t *testing.T) {
		t.Parallel()
		invalid := []struct {
			name        string
			value       string
			leak        string
			wantMessage string
		}{
			{
				name:        "too long",
				value:       strings.Repeat("é", 129),
				leak:        "ééé",
				wantMessage: "display_name must be at most 128 characters",
			},
			{
				name:        "nul",
				value:       "leak-display-marker\x00",
				leak:        "leak-display-marker",
				wantMessage: "display_name contains invalid characters",
			},
			{
				name:        "tab",
				value:       "leak-display-marker\t",
				leak:        "leak-display-marker",
				wantMessage: "display_name contains invalid characters",
			},
			{
				name:        "newline",
				value:       "leak-display-marker\n",
				leak:        "leak-display-marker",
				wantMessage: "display_name contains invalid characters",
			},
			{
				name:        "carriage return",
				value:       "leak-display-marker\r",
				leak:        "leak-display-marker",
				wantMessage: "display_name contains invalid characters",
			},
			{
				name:        "unit separator",
				value:       "leak-display-marker\x1f",
				leak:        "leak-display-marker",
				wantMessage: "display_name contains invalid characters",
			},
			{
				name:        "delete",
				value:       "leak-display-marker\x7f",
				leak:        "leak-display-marker",
				wantMessage: "display_name contains invalid characters",
			},
		}
		for _, tc := range invalid {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				h, store := newMetadataHarness(t)
				value := tc.value
				_, err := h.engine.UpdateProviderMetadata(t.Context(), "hf", llmdomain.ProviderMetadataUpdate{DisplayName: &value})
				if !errors.Is(err, llmdomain.ErrInvalidControlRequest) {
					t.Fatalf("UpdateProviderMetadata() error = %v, want ErrInvalidControlRequest", err)
				}
				if !strings.Contains(err.Error(), tc.wantMessage) {
					t.Errorf("error = %q, want %q", err, tc.wantMessage)
				}
				if strings.Contains(err.Error(), tc.leak) {
					t.Errorf("error = %q echoes field value", err)
				}
				if calls := store.setAttemptCount(); calls != 0 {
					t.Errorf("SetProviderMetadata attempts = %d, want 0", calls)
				}
			})
		}

		valid := []struct {
			name  string
			value string
		}{
			{name: "max runes", value: strings.Repeat("é", 128)},
			{name: "printable unicode", value: "Ünïcode – provider"},
		}
		for _, tc := range valid {
			t.Run("valid/"+tc.name, func(t *testing.T) {
				t.Parallel()
				h, store := newMetadataHarness(t)
				value := tc.value
				meta, err := h.engine.UpdateProviderMetadata(t.Context(), "hf", llmdomain.ProviderMetadataUpdate{DisplayName: &value})
				if err != nil {
					t.Fatalf("UpdateProviderMetadata() error = %v", err)
				}
				if meta.DisplayName != value {
					t.Errorf("DisplayName = %q, want %q", meta.DisplayName, value)
				}
				if calls := store.setAttemptCount(); calls != 1 {
					t.Errorf("SetProviderMetadata attempts = %d, want 1", calls)
				}
			})
		}
	})

	t.Run("notes validation", func(t *testing.T) {
		t.Parallel()
		invalid := []struct {
			name        string
			value       string
			leak        string
			wantMessage string
		}{
			{
				name:        "too long",
				value:       strings.Repeat("é", 1025),
				leak:        "ééé",
				wantMessage: "notes must be at most 1024 characters",
			},
			{
				name:        "nul",
				value:       "leak-notes-marker\x00",
				leak:        "leak-notes-marker",
				wantMessage: "notes contains invalid characters",
			},
			{
				name:        "carriage return",
				value:       "leak-notes-marker\r",
				leak:        "leak-notes-marker",
				wantMessage: "notes contains invalid characters",
			},
			{
				name:        "unit separator",
				value:       "leak-notes-marker\x1f",
				leak:        "leak-notes-marker",
				wantMessage: "notes contains invalid characters",
			},
			{
				name:        "delete",
				value:       "leak-notes-marker\x7f",
				leak:        "leak-notes-marker",
				wantMessage: "notes contains invalid characters",
			},
		}
		for _, tc := range invalid {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				h, store := newMetadataHarness(t)
				value := tc.value
				_, err := h.engine.UpdateProviderMetadata(t.Context(), "hf", llmdomain.ProviderMetadataUpdate{Notes: &value})
				if !errors.Is(err, llmdomain.ErrInvalidControlRequest) {
					t.Fatalf("UpdateProviderMetadata() error = %v, want ErrInvalidControlRequest", err)
				}
				if !strings.Contains(err.Error(), tc.wantMessage) {
					t.Errorf("error = %q, want %q", err, tc.wantMessage)
				}
				if strings.Contains(err.Error(), tc.leak) {
					t.Errorf("error = %q echoes field value", err)
				}
				if calls := store.setAttemptCount(); calls != 0 {
					t.Errorf("SetProviderMetadata attempts = %d, want 0", calls)
				}
			})
		}

		valid := []struct {
			name  string
			value string
		}{
			{name: "max runes", value: strings.Repeat("é", 1024)},
			{name: "newline and tab", value: "line one\nline two\tcol"},
			{name: "printable unicode", value: "Ünïcode – notes"},
		}
		for _, tc := range valid {
			t.Run("valid/"+tc.name, func(t *testing.T) {
				t.Parallel()
				h, store := newMetadataHarness(t)
				value := tc.value
				meta, err := h.engine.UpdateProviderMetadata(t.Context(), "hf", llmdomain.ProviderMetadataUpdate{Notes: &value})
				if err != nil {
					t.Fatalf("UpdateProviderMetadata() error = %v", err)
				}
				if meta.Notes != value {
					t.Errorf("Notes = %q, want %q", meta.Notes, value)
				}
				if calls := store.setAttemptCount(); calls != 1 {
					t.Errorf("SetProviderMetadata attempts = %d, want 1", calls)
				}
			})
		}
	})

	t.Run("get error propagated", func(t *testing.T) {
		t.Parallel()
		h, store := newMetadataHarness(t)
		boom := errors.New("get failed")
		store.setGetErr(boom)
		displayName := "HF"
		if _, err := h.engine.UpdateProviderMetadata(t.Context(), "hf", llmdomain.ProviderMetadataUpdate{DisplayName: &displayName}); !errors.Is(err, boom) {
			t.Errorf("UpdateProviderMetadata(get error) error = %v, want get failed", err)
		}
		if calls := store.setAttemptCount(); calls != 0 {
			t.Errorf("SetProviderMetadata attempts = %d, want 0", calls)
		}
	})

	t.Run("set error propagated", func(t *testing.T) {
		t.Parallel()
		h, store := newMetadataHarness(t)
		boom := errors.New("set failed")
		store.setSetErr(boom)
		displayName := "HF"
		if _, err := h.engine.UpdateProviderMetadata(t.Context(), "hf", llmdomain.ProviderMetadataUpdate{DisplayName: &displayName}); !errors.Is(err, boom) {
			t.Errorf("UpdateProviderMetadata(set error) error = %v, want set failed", err)
		}
		if calls := store.setAttemptCount(); calls != 1 {
			t.Errorf("SetProviderMetadata attempts = %d, want 1", calls)
		}
	})

	t.Run("missing metadata starts empty and preserves untouched field", func(t *testing.T) {
		t.Parallel()
		store := newFakeProviderMetadataStore()
		now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
		h := newHarness(t, func(cfg *Config) {
			cfg.ProviderMetadata = store
			cfg.Now = func() time.Time { return now }
		})
		notes := "initial notes"
		meta, err := h.engine.UpdateProviderMetadata(t.Context(), "hf", llmdomain.ProviderMetadataUpdate{Notes: &notes})
		if err != nil {
			t.Fatalf("UpdateProviderMetadata(notes) error = %v", err)
		}
		want := llmdomain.ProviderMetadata{Provider: "hf", Notes: "initial notes", UpdatedAt: now}
		if meta != want {
			t.Errorf("UpdateProviderMetadata(notes) = %+v, want %+v", meta, want)
		}
		now = now.Add(time.Minute)
		displayName := "Hugging Face"
		meta, err = h.engine.UpdateProviderMetadata(t.Context(), "hf", llmdomain.ProviderMetadataUpdate{DisplayName: &displayName})
		if err != nil {
			t.Fatalf("UpdateProviderMetadata(display name) error = %v", err)
		}
		want = llmdomain.ProviderMetadata{
			Provider: "hf", DisplayName: "Hugging Face", Notes: "initial notes", UpdatedAt: now,
		}
		if meta != want {
			t.Errorf("UpdateProviderMetadata(display name) = %+v, want %+v", meta, want)
		}
	})
}

func TestListProvidersIgnoresMetadataStoreErrorWithWarning(t *testing.T) {
	capture := &warnCaptureHandler{}
	previous := slog.Default()
	slog.SetDefault(slog.New(capture))
	t.Cleanup(func() { slog.SetDefault(previous) })

	store := newFakeProviderMetadataStore()
	store.setGetErr(errors.New("metadata store down"))
	h := newHarness(t, func(cfg *Config) {
		cfg.ProviderMetadata = store
		cfg.RuntimeState = newFakeRuntimeState()
	})

	providers, err := h.engine.ListProviders(t.Context())
	if err != nil {
		t.Fatalf("ListProviders() error = %v", err)
	}
	want := []llmdomain.ProviderSummary{
		{ID: "hf", Dialect: "fake", Zone: "work", Enabled: true},
	}
	if !reflect.DeepEqual(providers, want) {
		t.Errorf("ListProviders() = %+v, want %+v", providers, want)
	}

	summary, err := h.engine.ToggleProvider(t.Context(), "hf", false)
	if err != nil {
		t.Fatalf("ToggleProvider() error = %v", err)
	}
	if summary.ID != "hf" || summary.DisplayName != "" || summary.Enabled {
		t.Errorf("ToggleProvider() = %+v, want hf disabled with empty DisplayName", summary)
	}
	if got := capture.warningsWithMessage("provider metadata lookup failed"); got < 2 {
		t.Errorf("provider metadata warnings = %d, want at least 2", got)
	}

	before := capture.warningsWithMessage("provider metadata lookup failed")
	missingH := newHarness(t, func(cfg *Config) { cfg.ProviderMetadata = newFakeProviderMetadataStore() })
	missingProviders, err := missingH.engine.ListProviders(t.Context())
	if err != nil {
		t.Fatalf("ListProviders(missing metadata) error = %v", err)
	}
	if len(missingProviders) != 1 || missingProviders[0].DisplayName != "" {
		t.Errorf("ListProviders(missing metadata) = %+v, want empty DisplayName", missingProviders)
	}
	if got := capture.warningsWithMessage("provider metadata lookup failed"); got != before {
		t.Errorf("missing metadata warnings = %d, want %d", got, before)
	}

	nilH := newHarness(t, nil)
	nilProviders, err := nilH.engine.ListProviders(t.Context())
	if err != nil {
		t.Fatalf("ListProviders(nil store) error = %v", err)
	}
	if len(nilProviders) != 1 || nilProviders[0].DisplayName != "" {
		t.Errorf("ListProviders(nil store) = %+v, want empty DisplayName", nilProviders)
	}
	if got := capture.warningsWithMessage("provider metadata lookup failed"); got != before {
		t.Errorf("nil store warnings = %d, want %d", got, before)
	}
}
