package llmstore

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

func TestCooldownProviderWideUpsertActiveListAndClear(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	scope := llmdomain.CooldownQuery{Zone: "work", Provider: "hf", TokenDigest: "digest"}

	cd := llmdomain.Cooldown{
		Zone: "work", Provider: "hf", TokenDigest: "digest", Kind: llmdomain.CooldownKindRateLimit,
		Reason: "429", Until: now.Add(time.Hour), UpdatedAt: now,
	}
	if err := st.UpsertCooldown(ctx, cd); err != nil {
		t.Fatal(err)
	}
	active, err := st.ActiveCooldown(ctx, scope, now)
	if err != nil || active == nil {
		t.Fatalf("ActiveCooldown = %+v, %v; want cooldown", active, err)
	}
	if active.Zone != "work" || active.Provider != "hf" || active.TokenDigest != "digest" || active.ModelID != "" {
		t.Errorf("active scope = %+v", active)
	}
	if active.Kind != llmdomain.CooldownKindRateLimit || active.Reason != "429" ||
		!active.Until.Equal(cd.Until) || !active.UpdatedAt.Equal(cd.UpdatedAt) {
		t.Errorf("active fields = %+v, want %+v", active, cd)
	}
	modelQuery := scope
	modelQuery.ModelID = "some-model"
	if got, err := st.ActiveCooldown(ctx, modelQuery, now); err != nil || got == nil || got.ModelID != "" {
		t.Fatalf("ActiveCooldown(model query) = %+v, %v; want provider-wide fallback", got, err)
	}
	if got, err := st.ActiveCooldown(ctx, scope, now.Add(time.Hour)); err != nil || got != nil {
		t.Fatalf("ActiveCooldown(expired boundary) = %+v, %v; want nil", got, err)
	}
	if got, err := st.ActiveCooldown(ctx, llmdomain.CooldownQuery{Zone: "other", Provider: "hf", TokenDigest: "digest"}, now); err != nil || got != nil {
		t.Fatalf("ActiveCooldown(other zone) = %+v, %v; want nil", got, err)
	}
	list, err := st.ListCooldowns(ctx, now)
	if err != nil || len(list) != 1 || list[0].TokenDigest != "digest" {
		t.Fatalf("ListCooldowns = %+v, %v; want 1 row", list, err)
	}
	if list, err := st.ListCooldowns(ctx, now.Add(time.Hour)); err != nil || len(list) != 0 {
		t.Fatalf("ListCooldowns(expired) = %+v, %v; want empty", list, err)
	}

	updated := cd
	updated.Kind = llmdomain.CooldownKindRestrictedHold
	updated.Reason = "policy"
	updated.Until = now.Add(2 * time.Hour)
	updated.UpdatedAt = now.Add(time.Minute)
	if err := st.UpsertCooldown(ctx, updated); err != nil {
		t.Fatal(err)
	}
	active, err = st.ActiveCooldown(ctx, scope, now)
	if err != nil || active == nil || active.Kind != llmdomain.CooldownKindRestrictedHold ||
		active.Reason != "policy" || !active.Until.Equal(updated.Until) || !active.UpdatedAt.Equal(updated.UpdatedAt) {
		t.Fatalf("upsert update = %+v, %v", active, err)
	}

	modelScoped := updated
	modelScoped.ModelID = "model-x"
	if err := st.UpsertCooldown(ctx, modelScoped); err != nil {
		t.Fatal(err)
	}
	otherZone := updated
	otherZone.Zone = "personal"
	if err := st.UpsertCooldown(ctx, otherZone); err != nil {
		t.Fatal(err)
	}
	if err := st.ClearCooldown(ctx, scope); err != nil {
		t.Fatal(err)
	}
	if got, err := st.ActiveCooldown(ctx, scope, now); err != nil || got != nil {
		t.Fatalf("ActiveCooldown after clear = %+v, %v; want nil", got, err)
	}
	list, err = st.ListCooldowns(ctx, now)
	if err != nil || len(list) != 1 || list[0].Zone != "personal" {
		t.Fatalf("ListCooldowns after clear = %+v, %v; want only other zone", list, err)
	}
}

func TestCooldownModelScopePreferenceFallbackAndClear(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	scope := llmdomain.CooldownQuery{Zone: "work", Provider: "hf", TokenDigest: "digest"}

	providerWide := llmdomain.Cooldown{
		Zone: "work", Provider: "hf", TokenDigest: "digest", Kind: llmdomain.CooldownKindRateLimit,
		Reason: "provider", Until: now.Add(time.Hour), UpdatedAt: now,
	}
	modelX := llmdomain.Cooldown{
		Zone: "work", Provider: "hf", TokenDigest: "digest", ModelID: "model-x",
		Kind: llmdomain.CooldownKindModelUnsupported, Reason: "model", Until: now.Add(2 * time.Hour), UpdatedAt: now,
	}
	modelY := llmdomain.Cooldown{
		Zone: "work", Provider: "hf", TokenDigest: "digest", ModelID: "model-y",
		Kind: llmdomain.CooldownKindModelUnsupported, Reason: "model", Until: now.Add(30 * time.Minute), UpdatedAt: now,
	}
	for _, cd := range []llmdomain.Cooldown{providerWide, modelX, modelY} {
		if err := st.UpsertCooldown(ctx, cd); err != nil {
			t.Fatal(err)
		}
	}

	queryX := scope
	queryX.ModelID = "model-x"
	if got, err := st.ActiveCooldown(ctx, queryX, now); err != nil || got == nil ||
		got.ModelID != "model-x" || got.Kind != llmdomain.CooldownKindModelUnsupported {
		t.Fatalf("ActiveCooldown(model-x) = %+v, %v; want exact model row", got, err)
	}
	queryY := scope
	queryY.ModelID = "model-y"
	if got, err := st.ActiveCooldown(ctx, queryY, now); err != nil || got == nil ||
		got.ModelID != "model-y" || got.Kind != llmdomain.CooldownKindModelUnsupported {
		t.Fatalf("ActiveCooldown(model-y) = %+v, %v; want exact model row", got, err)
	}
	queryZ := scope
	queryZ.ModelID = "model-z"
	if got, err := st.ActiveCooldown(ctx, queryZ, now); err != nil || got == nil ||
		got.ModelID != "" || got.Kind != llmdomain.CooldownKindRateLimit {
		t.Fatalf("ActiveCooldown(model-z) = %+v, %v; want provider-wide fallback", got, err)
	}
	if got, err := st.ActiveCooldown(ctx, scope, now); err != nil || got == nil || got.ModelID != "" {
		t.Fatalf("ActiveCooldown(provider-wide) = %+v, %v", got, err)
	}

	expiredX := modelX
	expiredX.Kind = llmdomain.CooldownKindLapsed
	expiredX.Until = now
	expiredX.UpdatedAt = now.Add(time.Minute)
	if err := st.UpsertCooldown(ctx, expiredX); err != nil {
		t.Fatal(err)
	}
	if got, err := st.ActiveCooldown(ctx, queryX, now); err != nil || got == nil ||
		got.ModelID != "" || got.Kind != llmdomain.CooldownKindRateLimit {
		t.Fatalf("ActiveCooldown(expired exact model) = %+v, %v; want provider-wide fallback", got, err)
	}
	list, err := st.ListCooldowns(ctx, now)
	if err != nil || len(list) != 2 || list[0].ModelID != "" || list[1].ModelID != "model-y" {
		t.Fatalf("ListCooldowns = %+v, %v; want active provider-wide and model-y", list, err)
	}

	if err := st.UpsertCooldown(ctx, modelX); err != nil {
		t.Fatal(err)
	}
	clearX := scope
	clearX.ModelID = "model-x"
	if err := st.ClearCooldown(ctx, clearX); err != nil {
		t.Fatal(err)
	}
	if got, err := st.ActiveCooldown(ctx, queryX, now); err != nil || got == nil || got.ModelID != "" {
		t.Fatalf("ActiveCooldown(model-x after clear) = %+v, %v; want provider-wide row", got, err)
	}
	if got, err := st.ActiveCooldown(ctx, queryY, now); err != nil || got == nil || got.ModelID != "model-y" {
		t.Fatalf("model-y cleared unexpectedly: %+v, %v", got, err)
	}
	if err := st.ClearCooldown(ctx, scope); err != nil {
		t.Fatal(err)
	}
	if got, err := st.ActiveCooldown(ctx, scope, now); err != nil || got != nil {
		t.Fatalf("ActiveCooldown after provider-wide clear = %+v, %v; want nil", got, err)
	}
	list, err = st.ListCooldowns(ctx, now)
	if err != nil || len(list) != 0 {
		t.Fatalf("ListCooldowns after clear = %+v, %v; want empty", list, err)
	}
}

func TestListCooldownsOrdersByScope(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	scopes := []llmdomain.Cooldown{
		{Zone: "work", Provider: "hf", TokenDigest: "d2", ModelID: "m2"},
		{Zone: "alpha", Provider: "hf", TokenDigest: "d1"},
		{Zone: "work", Provider: "hf", TokenDigest: "d1"},
		{Zone: "work", Provider: "hf", TokenDigest: "d2", ModelID: "m1"},
	}
	for _, cd := range scopes {
		cd.Kind = llmdomain.CooldownKindRateLimit
		cd.Reason = "r"
		cd.Until = now.Add(time.Hour)
		cd.UpdatedAt = now
		if err := st.UpsertCooldown(ctx, cd); err != nil {
			t.Fatal(err)
		}
	}
	list, err := st.ListCooldowns(ctx, now)
	if err != nil || len(list) != len(scopes) {
		t.Fatalf("ListCooldowns = %+v, %v", list, err)
	}
	gotKeys := make([]string, 0, len(list))
	for _, cd := range list {
		gotKeys = append(gotKeys, string(cd.Zone)+"/"+cd.Provider+"/"+cd.TokenDigest+"/"+cd.ModelID)
	}
	wantKeys := []string{
		"alpha/hf/d1/",
		"work/hf/d1/",
		"work/hf/d2/m1",
		"work/hf/d2/m2",
	}
	for i := range wantKeys {
		if gotKeys[i] != wantKeys[i] {
			t.Fatalf("ordering = %v, want %v", gotKeys, wantKeys)
		}
	}
}

func TestCooldownCorruptTimestampFailsClosed(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cd := llmdomain.Cooldown{
		Zone: "work", Provider: "hf", TokenDigest: "digest", Kind: llmdomain.CooldownKindRateLimit,
		Reason: "r", Until: now.Add(time.Hour), UpdatedAt: now,
	}
	if err := st.UpsertCooldown(ctx, cd); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, "UPDATE cooldowns SET until_ts = 'bad-time'"); err != nil {
		t.Fatal(err)
	}
	query := llmdomain.CooldownQuery{Zone: "work", Provider: "hf", TokenDigest: "digest"}
	if _, err := st.ActiveCooldown(ctx, query, now); err == nil {
		t.Fatal("ActiveCooldown with corrupt timestamp = nil error, want error")
	}
	if _, err := st.ListCooldowns(ctx, now); err == nil {
		t.Fatal("ListCooldowns with corrupt timestamp = nil error, want error")
	}
}

func TestRuntimeStateStoreRoundTrip(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	if enabled, found, err := st.GetRuntimeState(ctx, "provider", "hf"); err != nil || found || enabled {
		t.Fatalf("GetRuntimeState(missing) = %v, %v, %v; want false, false, nil", enabled, found, err)
	}
	if err := st.SetRuntimeState(ctx, "provider", "hf", true, now); err != nil {
		t.Fatal(err)
	}
	if enabled, found, err := st.GetRuntimeState(ctx, "provider", "hf"); err != nil || !found || !enabled {
		t.Fatalf("GetRuntimeState(hf) = %v, %v, %v; want true, true, nil", enabled, found, err)
	}
	if err := st.SetRuntimeState(ctx, "provider", "hf", false, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if enabled, found, err := st.GetRuntimeState(ctx, "provider", "hf"); err != nil || !found || enabled {
		t.Fatalf("GetRuntimeState(hf updated) = %v, %v, %v; want false, true, nil", enabled, found, err)
	}
	if err := st.SetRuntimeState(ctx, "provider", "oc", true, now); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRuntimeState(ctx, "model", "hf/smart", false, now); err != nil {
		t.Fatal(err)
	}
	providers, err := st.ListRuntimeStates(ctx, "provider")
	if err != nil || len(providers) != 2 || providers["hf"] || !providers["oc"] {
		t.Fatalf("ListRuntimeStates(provider) = %+v, %v", providers, err)
	}
	models, err := st.ListRuntimeStates(ctx, "model")
	if err != nil || len(models) != 1 || models["hf/smart"] != false {
		t.Fatalf("ListRuntimeStates(model) = %+v, %v", models, err)
	}
	empty, err := st.ListRuntimeStates(ctx, "unknown")
	if err != nil || len(empty) != 0 {
		t.Fatalf("ListRuntimeStates(unknown) = %+v, %v; want empty", empty, err)
	}
}

func TestZoneTokenStoreRoundTrip(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	hash1 := []byte{1, 2, 3, 4}
	hash2 := []byte{5, 6, 7, 8}
	first, err := st.CreateZoneToken(ctx, "work", hash1, "ci", now)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID == "" || first.Zone != "work" || !bytes.Equal(first.TokenHash, hash1) ||
		first.Label != "ci" || !first.CreatedAt.Equal(now) || first.RevokedAt != nil {
		t.Fatalf("CreateZoneToken = %+v", first)
	}
	if _, err := st.CreateZoneToken(ctx, "work", hash1, "duplicate", now); err == nil {
		t.Fatal("CreateZoneToken duplicate hash = nil error, want error")
	}
	second, err := st.CreateZoneToken(ctx, "personal", hash2, "laptop", now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	lookedUp, err := st.LookupZoneToken(ctx, hash1)
	if err != nil || lookedUp == nil || lookedUp.ID != first.ID || lookedUp.Label != "ci" {
		t.Fatalf("LookupZoneToken = %+v, %v", lookedUp, err)
	}
	if _, err := st.LookupZoneToken(ctx, []byte{9}); !errors.Is(err, llmdomain.ErrTokenNotFound) {
		t.Fatalf("LookupZoneToken(unknown) = %v, want ErrTokenNotFound", err)
	}
	tokens, err := st.ListZoneTokens(ctx)
	if err != nil || len(tokens) != 2 || tokens[0].ID != first.ID || tokens[1].ID != second.ID {
		t.Fatalf("ListZoneTokens = %+v, %v", tokens, err)
	}
	revokedAt := now.Add(time.Hour)
	if err := st.RevokeZoneToken(ctx, first.ID, revokedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := st.LookupZoneToken(ctx, hash1); !errors.Is(err, llmdomain.ErrTokenNotFound) {
		t.Fatalf("LookupZoneToken(revoked) = %v, want ErrTokenNotFound", err)
	}
	if err := st.RevokeZoneToken(ctx, "missing-id", revokedAt); !errors.Is(err, llmdomain.ErrTokenNotFound) {
		t.Fatalf("RevokeZoneToken(missing) = %v, want ErrTokenNotFound", err)
	}
	tokens, err = st.ListZoneTokens(ctx)
	if err != nil || len(tokens) != 2 || tokens[0].RevokedAt == nil || !tokens[0].RevokedAt.Equal(revokedAt) ||
		tokens[1].RevokedAt != nil {
		t.Fatalf("ListZoneTokens after revoke = %+v, %v", tokens, err)
	}
}

func TestListZoneTokensOrdersAcrossFractionPrecision(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	late, err := st.CreateZoneToken(ctx, "work", []byte{1}, "late", base.Add(500*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	early, err := st.CreateZoneToken(ctx, "work", []byte{2}, "early", base)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := st.ListZoneTokens(ctx)
	if err != nil || len(tokens) != 2 {
		t.Fatalf("ListZoneTokens = %+v, %v", tokens, err)
	}
	if tokens[0].ID != early.ID || tokens[1].ID != late.ID {
		t.Fatalf("order = %s, %s; want early then late", tokens[0].Label, tokens[1].Label)
	}
}

func TestZoneTokenCorruptTimestampFailsClosed(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	if _, err := st.CreateZoneToken(ctx, "work", []byte{1}, "ci", now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, "UPDATE zone_tokens SET created_at = 'bad-time'"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.LookupZoneToken(ctx, []byte{1}); err == nil {
		t.Fatal("LookupZoneToken with corrupt timestamp = nil error, want error")
	}
	if _, err := st.ListZoneTokens(ctx); err == nil {
		t.Fatal("ListZoneTokens with corrupt timestamp = nil error, want error")
	}
}

func TestModelCacheStoreReplaceAndList(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	other := llmdomain.ModelCacheEntry{
		Provider: "oc", ModelID: "oc/fast", DisplayName: "Fast", Endpoints: "openai",
		ContextLimit: 128000, Metadata: `{"a":1}`, FetchedAt: now,
	}
	if err := st.ReplaceModelCache(ctx, "oc", []llmdomain.ModelCacheEntry{other}); err != nil {
		t.Fatal(err)
	}
	entries := []llmdomain.ModelCacheEntry{
		{
			Provider: "hf", ModelID: "model-b", DisplayName: "B", Endpoints: "anthropic",
			ContextLimit: 200000, Metadata: `{"b":2}`, FetchedAt: now,
		},
		{
			Provider: "hf", ModelID: "model-a", DisplayName: "A", Endpoints: "openai",
			ContextLimit: 100000, Metadata: `{"a":1}`, FetchedAt: now.Add(time.Minute),
		},
	}
	if err := st.ReplaceModelCache(ctx, "hf", entries); err != nil {
		t.Fatal(err)
	}
	got, err := st.ListModelCache(ctx, "hf")
	if err != nil || len(got) != 2 {
		t.Fatalf("ListModelCache = %+v, %v", got, err)
	}
	if got[0].ModelID != "model-a" || got[0].Provider != "hf" || got[0].DisplayName != "A" ||
		got[0].Endpoints != "openai" || got[0].ContextLimit != 100000 || got[0].Metadata != `{"a":1}` ||
		!got[0].FetchedAt.Equal(now.Add(time.Minute)) {
		t.Errorf("model-a entry = %+v", got[0])
	}
	if got[1].ModelID != "model-b" || got[1].ContextLimit != 200000 || !got[1].FetchedAt.Equal(now) {
		t.Errorf("model-b entry = %+v", got[1])
	}
	if err := st.ReplaceModelCache(ctx, "hf", []llmdomain.ModelCacheEntry{entries[1]}); err != nil {
		t.Fatal(err)
	}
	got, err = st.ListModelCache(ctx, "hf")
	if err != nil || len(got) != 1 || got[0].ModelID != "model-a" {
		t.Fatalf("ListModelCache after replace = %+v, %v", got, err)
	}
	oc, err := st.ListModelCache(ctx, "oc")
	if err != nil || len(oc) != 1 || oc[0].ModelID != "oc/fast" {
		t.Fatalf("ListModelCache(oc) = %+v, %v", oc, err)
	}
	if err := st.ReplaceModelCache(ctx, "hf", nil); err != nil {
		t.Fatal(err)
	}
	got, err = st.ListModelCache(ctx, "hf")
	if err != nil || len(got) != 0 {
		t.Fatalf("ListModelCache(cleared) = %+v, %v; want empty", got, err)
	}
}

func TestReplaceModelCacheRollsBackOnInsertError(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	keep := llmdomain.ModelCacheEntry{Provider: "hf", ModelID: "keep", FetchedAt: now}
	if err := st.ReplaceModelCache(ctx, "hf", []llmdomain.ModelCacheEntry{keep}); err != nil {
		t.Fatal(err)
	}
	dup := llmdomain.ModelCacheEntry{Provider: "hf", ModelID: "dup", FetchedAt: now}
	if err := st.ReplaceModelCache(ctx, "hf", []llmdomain.ModelCacheEntry{dup, dup}); err == nil {
		t.Fatal("ReplaceModelCache with duplicate model_id = nil error, want error")
	}
	got, err := st.ListModelCache(ctx, "hf")
	if err != nil || len(got) != 1 || got[0].ModelID != "keep" {
		t.Fatalf("ListModelCache after rolled-back replace = %+v, %v; want keep", got, err)
	}
}
