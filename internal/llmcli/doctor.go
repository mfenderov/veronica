package llmcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"github.com/mfenderov/veronica/internal/llmconfig"
	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/llmstore"
	"github.com/spf13/cobra"
)

const (
	doctorCheckOK    = "ok"
	doctorCheckWarn  = "warn"
	doctorCheckError = "error"
	doctorStateOK    = "ok"
	doctorUnlocked   = "unlocked"
	doctorDegraded   = "degraded"
	doctorErrorState = "error"
)

var errDoctorUnhealthy = errors.New("doctor found unhealthy state")

func newDoctorCmd(opts *globalOptions, version string) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Run offline local health checks",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDoctor(cmd, *opts, version)
		},
	}
}

func runDoctor(cmd *cobra.Command, opts globalOptions, version string) error {
	paths, err := resolvePaths(opts)
	if err != nil {
		return err
	}
	cfg, err := llmconfig.Load(paths.LLMConfig)
	if err != nil {
		return err
	}
	report, err := buildDoctorReport(cmd.Context(), opts, paths, cfg, version)
	if len(report.Checks) > 0 {
		writeDoctorReport(cmd.OutOrStdout(), report)
	}
	if err != nil {
		return err
	}
	if !report.Healthy {
		return errDoctorUnhealthy
	}
	return nil
}

func buildDoctorReport(ctx context.Context, opts globalOptions, paths Paths, cfg *llmconfig.Config, version string) (llmdomain.DoctorReport, error) {
	store, err := openStore(ctx, opts)
	if err != nil {
		return unhealthyDoctorReport(paths, version), fmt.Errorf("doctor: store open failed: %w", err)
	}
	defer func() { _ = store.Close() }()
	return healthyDoctorReport(ctx, store, paths, cfg, version)
}

func unhealthyDoctorReport(paths Paths, version string) llmdomain.DoctorReport {
	return llmdomain.DoctorReport{
		Version:    version,
		ConfigPath: paths.LLMConfig,
		LLM:        doctorDegraded,
		KeyStore:   doctorErrorState,
		DB:         doctorErrorState,
		Checks: []llmdomain.DoctorCheck{
			{Name: "config", Status: doctorCheckOK},
			{Name: "llm", Status: doctorCheckError, Detail: doctorDegraded},
			{Name: "keystore", Status: doctorCheckError, Detail: doctorErrorState},
			{Name: "db", Status: doctorCheckError, Detail: doctorErrorState},
			{Name: "request_logs", Status: doctorCheckError, Detail: "store unavailable"},
			{Name: "cooldowns", Status: doctorCheckError, Detail: "store unavailable"},
		},
		Healthy: false,
	}
}

func healthyDoctorReport(ctx context.Context, store *llmstore.Store, paths Paths, cfg *llmconfig.Config, version string) (llmdomain.DoctorReport, error) {
	cooldowns, err := store.ListCooldowns(ctx, time.Now())
	if err != nil {
		return llmdomain.DoctorReport{}, fmt.Errorf("doctor: list cooldowns: %w", err)
	}
	report := llmdomain.DoctorReport{
		Version:          version,
		ConfigPath:       paths.LLMConfig,
		LLM:              doctorStateOK,
		KeyStore:         doctorUnlocked,
		DB:               doctorStateOK,
		LogWriteFailures: store.LogWriteFailures(),
		Zones:            doctorZones(cfg),
		Providers:        doctorProviders(ctx, cfg, store),
		ActiveCooldowns:  cooldowns,
	}
	report.Checks = doctorChecks(report)
	report.Healthy = doctorHealthy(report.Checks)
	return report, nil
}

func doctorZones(cfg *llmconfig.Config) []llmdomain.ZoneSummary {
	zoneNames := cfg.ZoneList()
	zones := make([]llmdomain.ZoneSummary, 0, len(zoneNames))
	for _, zone := range zoneNames {
		name := string(zone)
		zones = append(zones, llmdomain.ZoneSummary{
			Name:      name,
			Default:   name == cfg.DefaultZone,
			Providers: doctorZoneProviders(cfg, name),
			Aliases:   doctorZoneAliases(cfg, name),
		})
	}
	return zones
}

func doctorZoneProviders(cfg *llmconfig.Config, zone string) []string {
	providers := make([]string, 0)
	for id, pc := range cfg.Providers {
		if pc.Zone == zone {
			providers = append(providers, id)
		}
	}
	slices.Sort(providers)
	return providers
}

func doctorZoneAliases(cfg *llmconfig.Config, zone string) []string {
	aliases := make([]string, 0, len(cfg.Aliases[zone]))
	for name := range cfg.Aliases[zone] {
		aliases = append(aliases, name)
	}
	slices.Sort(aliases)
	return aliases
}

func doctorProviders(ctx context.Context, cfg *llmconfig.Config, store *llmstore.Store) []llmdomain.ProviderSummary {
	ids := slices.Sorted(maps.Keys(cfg.Providers))
	providers := make([]llmdomain.ProviderSummary, 0, len(ids))
	for _, id := range ids {
		pc := cfg.Providers[id]
		providers = append(providers, llmdomain.ProviderSummary{
			ID:      id,
			Dialect: pc.Dialect,
			Zone:    llmdomain.Zone(pc.Zone),
			Enabled: doctorProviderEnabled(ctx, store, id),
		})
	}
	return providers
}

func doctorProviderEnabled(ctx context.Context, store *llmstore.Store, id string) bool {
	enabled, ok, err := store.GetRuntimeState(ctx, llmdomain.RuntimeScopeProvider, id)
	if err != nil || !ok {
		return true
	}
	return enabled
}

func doctorChecks(report llmdomain.DoctorReport) []llmdomain.DoctorCheck {
	return []llmdomain.DoctorCheck{
		{Name: "config", Status: doctorCheckOK},
		{Name: "llm", Status: doctorCheckOK},
		{Name: "keystore", Status: doctorCheckOK, Detail: doctorUnlocked},
		{Name: "db", Status: doctorCheckOK},
		doctorRequestLogsCheck(report.LogWriteFailures),
		doctorCooldownsCheck(len(report.ActiveCooldowns)),
	}
}

func doctorRequestLogsCheck(failures uint64) llmdomain.DoctorCheck {
	if failures == 0 {
		return llmdomain.DoctorCheck{Name: "request_logs", Status: doctorCheckOK}
	}
	return llmdomain.DoctorCheck{
		Name:   "request_logs",
		Status: doctorCheckError,
		Detail: fmt.Sprintf("%d write failures", failures),
	}
}

func doctorCooldownsCheck(active int) llmdomain.DoctorCheck {
	if active == 0 {
		return llmdomain.DoctorCheck{Name: "cooldowns", Status: doctorCheckOK}
	}
	return llmdomain.DoctorCheck{
		Name:   "cooldowns",
		Status: doctorCheckWarn,
		Detail: fmt.Sprintf("%d active", active),
	}
}

func doctorHealthy(checks []llmdomain.DoctorCheck) bool {
	for _, check := range checks {
		if check.Status == doctorCheckError {
			return false
		}
	}
	return true
}

func writeDoctorReport(w io.Writer, report llmdomain.DoctorReport) {
	fmt.Fprintf(w, "version: %s\n", report.Version)
	fmt.Fprintf(w, "config_path: %s\n", report.ConfigPath)
	fmt.Fprintf(w, "llm: %s\n", report.LLM)
	fmt.Fprintf(w, "keystore: %s\n", report.KeyStore)
	fmt.Fprintf(w, "db: %s\n", report.DB)
	fmt.Fprintf(w, "log_write_failures: %d\n", report.LogWriteFailures)
	fmt.Fprintf(w, "zones: %d\n", len(report.Zones))
	fmt.Fprintf(w, "providers: %d\n", len(report.Providers))
	fmt.Fprintf(w, "active_cooldowns: %d\n", len(report.ActiveCooldowns))
	for _, check := range report.Checks {
		writeDoctorCheck(w, check)
	}
	fmt.Fprintf(w, "healthy: %s\n", doctorHealthyLabel(report.Healthy))
}

func writeDoctorCheck(w io.Writer, check llmdomain.DoctorCheck) {
	if check.Detail == "" {
		fmt.Fprintf(w, "%s: %s\n", check.Name, check.Status)
		return
	}
	fmt.Fprintf(w, "%s: %s (%s)\n", check.Name, check.Status, check.Detail)
}

func doctorHealthyLabel(healthy bool) string {
	if healthy {
		return "yes"
	}
	return "no"
}
