package llmtui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mfenderov/veronica/internal/llmdomain"
)

type fakeRead struct {
	status    llmdomain.StatusSnapshot
	providers []llmdomain.ProviderSummary
	models    []llmdomain.ModelSummary
	requests  []llmdomain.RequestLog
	doctor    llmdomain.DoctorReport

	statusErr    error
	providersErr error
	modelsErr    error
	requestsErr  error
	doctorErr    error

	statusCalls    int
	providersCalls int
	modelsCalls    int
	requestsCalls  int
	doctorCalls    int
	requestsLimits []int
	lastCtx        context.Context //nolint:containedctx // Test fake records the service call context for assertions.
}

func (f *fakeRead) Status(ctx context.Context) (llmdomain.StatusSnapshot, error) {
	f.statusCalls++
	f.lastCtx = ctx
	if f.statusErr != nil {
		return llmdomain.StatusSnapshot{}, f.statusErr
	}
	return f.status, nil
}

func (f *fakeRead) ListProviders(ctx context.Context) ([]llmdomain.ProviderSummary, error) {
	f.providersCalls++
	f.lastCtx = ctx
	if f.providersErr != nil {
		return nil, f.providersErr
	}
	return f.providers, nil
}

func (f *fakeRead) ListModels(ctx context.Context) ([]llmdomain.ModelSummary, error) {
	f.modelsCalls++
	f.lastCtx = ctx
	if f.modelsErr != nil {
		return nil, f.modelsErr
	}
	return f.models, nil
}

func (f *fakeRead) ListZones(ctx context.Context) ([]llmdomain.ZoneSummary, error) {
	f.lastCtx = ctx
	return f.status.Zones, nil
}

func (f *fakeRead) RecentRequests(ctx context.Context, limit int) ([]llmdomain.RequestLog, error) {
	f.requestsCalls++
	f.lastCtx = ctx
	f.requestsLimits = append(f.requestsLimits, limit)
	if f.requestsErr != nil {
		return nil, f.requestsErr
	}
	return f.requests, nil
}

func (f *fakeRead) Doctor(ctx context.Context) (llmdomain.DoctorReport, error) {
	f.doctorCalls++
	f.lastCtx = ctx
	if f.doctorErr != nil {
		return llmdomain.DoctorReport{}, f.doctorErr
	}
	return f.doctor, nil
}

type providerToggle struct {
	id      string
	enabled bool
}

type modelToggle struct {
	provider string
	model    string
	enabled  bool
}

type fakeControl struct {
	providerToggles []providerToggle
	modelToggles    []modelToggle
	clearRequests   []llmdomain.ClearCooldownRequest
	cleared         int

	toggleProviderErr error
	toggleModelErr    error
	clearErr          error
	lastCtx           context.Context //nolint:containedctx // Test fake records the service call context for assertions.
}

func (f *fakeControl) ToggleProvider(ctx context.Context, providerID string, enabled bool) (llmdomain.ProviderSummary, error) {
	f.lastCtx = ctx
	f.providerToggles = append(f.providerToggles, providerToggle{id: providerID, enabled: enabled})
	if f.toggleProviderErr != nil {
		return llmdomain.ProviderSummary{}, f.toggleProviderErr
	}
	return llmdomain.ProviderSummary{ID: providerID, Enabled: enabled}, nil
}

func (f *fakeControl) ToggleModel(ctx context.Context, providerID, modelID string, enabled bool) (llmdomain.ModelSummary, error) {
	f.lastCtx = ctx
	f.modelToggles = append(f.modelToggles, modelToggle{provider: providerID, model: modelID, enabled: enabled})
	if f.toggleModelErr != nil {
		return llmdomain.ModelSummary{}, f.toggleModelErr
	}
	return llmdomain.ModelSummary{Provider: providerID, ModelID: modelID, Enabled: enabled}, nil
}

func (f *fakeControl) ClearCooldown(ctx context.Context, req llmdomain.ClearCooldownRequest) (int, error) {
	f.lastCtx = ctx
	f.clearRequests = append(f.clearRequests, req)
	if f.clearErr != nil {
		return 0, f.clearErr
	}
	return f.cleared, nil
}

func (f *fakeControl) UpdateProviderMetadata(_ context.Context, providerID string, _ llmdomain.ProviderMetadataUpdate) (llmdomain.ProviderMetadata, error) {
	return llmdomain.ProviderMetadata{Provider: providerID}, nil
}

type fakeEvents struct {
	ch      chan llmdomain.RequestEvent
	err     error
	lastCtx context.Context //nolint:containedctx // Test fake records the service call context for assertions.
	calls   int
}

func (f *fakeEvents) SubscribeEvents(ctx context.Context) (<-chan llmdomain.RequestEvent, error) {
	f.calls++
	f.lastCtx = ctx
	if f.err != nil {
		return nil, f.err
	}
	if f.ch == nil {
		f.ch = make(chan llmdomain.RequestEvent, 8)
	}
	return f.ch, nil
}

func fixtureStatus() llmdomain.StatusSnapshot {
	return llmdomain.StatusSnapshot{
		Version:          "1.2.3",
		LLM:              "veronica-llm",
		KeyStore:         "file",
		DB:               "sqlite",
		LogWriteFailures: 7,
		Zones:            []llmdomain.ZoneSummary{{Name: "default", Default: true}},
		Providers:        2,
		Models:           2,
		ActiveCooldowns:  2,
		ActiveZoneTokens: 4,
	}
}

func fixtureProviders() []llmdomain.ProviderSummary {
	return []llmdomain.ProviderSummary{
		{ID: "provider-1", Dialect: "anthropic", Zone: "default", Enabled: true},
		{ID: "provider-2", Dialect: "copilot", Zone: "eu", Enabled: false},
	}
}

func fixtureModels() []llmdomain.ModelSummary {
	return []llmdomain.ModelSummary{
		{Provider: "provider-1", ModelID: "model-a", DisplayName: "Model Alpha", Zone: "default", Enabled: true},
		{Provider: "provider-2", ModelID: "model-b", DisplayName: "Model Beta", Zone: "eu", Enabled: false},
	}
}

func fixtureRequests() []llmdomain.RequestLog {
	return []llmdomain.RequestLog{{
		RequestID:    "req-abc",
		Timestamp:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
		Zone:         "default",
		Provider:     "provider-1",
		Model:        "model-a",
		StatusCode:   200,
		FailureClass: llmdomain.FailureRateLimit,
		DurationMs:   450,
		InputTokens:  10,
		OutputTokens: 20,
	}}
}

func fixtureDoctor() llmdomain.DoctorReport {
	return llmdomain.DoctorReport{
		Version:  "1.2.3",
		LLM:      "veronica-llm",
		KeyStore: "file",
		DB:       "sqlite",
		Healthy:  true,
		ActiveCooldowns: []llmdomain.Cooldown{
			{
				Zone:        "default",
				Provider:    "provider-1",
				TokenDigest: "digest-secret-one",
				ModelID:     "model-a",
				Kind:        llmdomain.CooldownKindRateLimit,
				Reason:      "429 quota",
				Until:       time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC),
			},
			{
				Zone:        "eu",
				Provider:    "provider-2",
				TokenDigest: "digest-secret-two",
				Kind:        llmdomain.CooldownKindRestrictedHold,
				Reason:      "policy hold",
				Until:       time.Date(2026, 12, 24, 12, 30, 0, 0, time.UTC),
			},
		},
		Checks: []llmdomain.DoctorCheck{
			{Name: "config", Status: "ok", Detail: "loaded"},
			{Name: "db", Status: "warn", Detail: "slow"},
		},
	}
}

func fixtureEvent(i int) llmdomain.RequestEvent {
	return llmdomain.RequestEvent{
		RequestID:    fmt.Sprintf("req-%d", i),
		AttemptIndex: 1,
		Timestamp:    time.Date(2026, 12, 24, 10, 0, i, 0, time.UTC),
		Zone:         "default",
		Provider:     "provider-1",
		Model:        "model-a",
		StatusCode:   200,
		DurationMs:   450,
	}
}

func fixtureEvents() []llmdomain.RequestEvent {
	second := fixtureEvent(2)
	second.Zone = "eu"
	second.Provider = "provider-2"
	second.Model = "model-b"
	second.StatusCode = 429
	second.FailureClass = llmdomain.FailureRateLimit
	second.DurationMs = 480
	return []llmdomain.RequestEvent{fixtureEvent(1), second}
}

func newTestModel(t *testing.T, read llmdomain.ReadService, control llmdomain.ControlService, events llmdomain.EventStream) Model {
	t.Helper()
	return NewModel(Deps{Ctx: t.Context(), Read: read, Control: control, Events: events})
}

func apply(t *testing.T, m Model, msg tea.Msg) (Model, tea.Cmd) {
	t.Helper()
	u, cmd := m.Update(msg)
	next, ok := u.(Model)
	if !ok {
		t.Fatalf("Update() returned %T, want Model", u)
	}
	return next, cmd
}

func pressRune(t *testing.T, m Model, r rune) (Model, tea.Cmd) {
	t.Helper()
	return apply(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
}

func runBatch(t *testing.T, cmd tea.Cmd) tea.BatchMsg {
	t.Helper()
	if cmd == nil {
		t.Fatal("batch command is nil")
	}
	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		t.Fatalf("batch command returned %T, want tea.BatchMsg", msg)
	}
	return batch
}

func loadedFixtureModel(t *testing.T) Model {
	t.Helper()
	read := &fakeRead{
		status:    fixtureStatus(),
		providers: fixtureProviders(),
		models:    fixtureModels(),
		requests:  fixtureRequests(),
		doctor:    fixtureDoctor(),
	}
	events := &fakeEvents{ch: make(chan llmdomain.RequestEvent, 1)}
	m := newTestModel(t, read, &fakeControl{}, events)
	for _, cmd := range runBatch(t, m.Init()) {
		m, _ = apply(t, m, cmd())
	}
	for _, ev := range fixtureEvents() {
		m, _ = apply(t, m, eventMsg{event: ev, ok: true})
	}
	return m
}

func TestInitIssuesLoadsAndEventSubscription(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	read := &fakeRead{
		status:    fixtureStatus(),
		providers: fixtureProviders(),
		models:    fixtureModels(),
		requests:  fixtureRequests(),
		doctor:    fixtureDoctor(),
	}
	control := &fakeControl{}
	events := &fakeEvents{ch: make(chan llmdomain.RequestEvent, 1)}
	m := NewModel(Deps{Ctx: ctx, Read: read, Control: control, Events: events})

	batch := runBatch(t, m.Init())
	if len(batch) != 6 {
		t.Fatalf("Init() batch len = %d, want 6", len(batch))
	}
	for _, cmd := range batch {
		if cmd == nil {
			t.Fatal("Init() batch contains nil command")
		}
		m, _ = apply(t, m, cmd())
	}

	if read.statusCalls != 1 || read.providersCalls != 1 || read.modelsCalls != 1 ||
		read.requestsCalls != 1 || read.doctorCalls != 1 {
		t.Fatalf("read calls = status %d providers %d models %d requests %d doctor %d, want all 1",
			read.statusCalls, read.providersCalls, read.modelsCalls, read.requestsCalls, read.doctorCalls)
	}
	if len(read.requestsLimits) != 1 || read.requestsLimits[0] != 50 {
		t.Fatalf("RecentRequests limits = %v, want [50]", read.requestsLimits)
	}
	if events.calls != 1 {
		t.Fatalf("SubscribeEvents calls = %d, want 1", events.calls)
	}
	if read.lastCtx != ctx {
		t.Error("ReadService did not receive the model context")
	}
	if events.lastCtx != ctx {
		t.Error("EventStream did not receive the model context")
	}
	if m.status.Version != "1.2.3" {
		t.Errorf("status version = %q, want 1.2.3", m.status.Version)
	}
	if len(m.providers) != 2 || len(m.models) != 2 || len(m.requests) != 1 || !m.doctor.Healthy {
		t.Fatalf("loaded data = providers %d models %d requests %d doctor.Healthy %v, want 2/2/1/true",
			len(m.providers), len(m.models), len(m.requests), m.doctor.Healthy)
	}
	if !m.eventsConnected || m.eventsCh == nil {
		t.Fatal("events were not connected after subscribe message")
	}
	if m.banner != "" {
		t.Fatalf("banner = %q, want empty", m.banner)
	}
}

func TestInitWithoutContextReportsError(t *testing.T) {
	t.Parallel()

	m := NewModel(Deps{})
	cmd := m.Init()
	if cmd == nil {
		t.Fatal("Init() = nil, want error command")
	}
	m, next := apply(t, m, cmd())
	if next != nil {
		t.Fatal("Init error message returned a follow-up command")
	}
	if !strings.Contains(m.banner, "context is required") {
		t.Fatalf("banner = %q, want context required error", m.banner)
	}
	if !strings.Contains(m.View(), "context is required") {
		t.Fatal("View() does not show the context required error")
	}
}

func TestToggleProviderKey(t *testing.T) {
	t.Parallel()

	read := &fakeRead{providers: fixtureProviders()}
	control := &fakeControl{}
	m := newTestModel(t, read, control, &fakeEvents{})
	m, _ = apply(t, m, providersMsg{providers: fixtureProviders()})

	m, _ = pressRune(t, m, '2')
	if m.view != viewProviders {
		t.Fatalf("view = %v, want providers", m.view)
	}
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyDown})
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursor != 1 {
		t.Fatalf("cursor = %d, want 1", m.cursor)
	}

	m, cmd := pressRune(t, m, 't')
	if cmd == nil {
		t.Fatal("t on Providers returned nil command")
	}
	msg := cmd()
	action, ok := msg.(actionMsg)
	if !ok {
		t.Fatalf("toggle command returned %T, want actionMsg", msg)
	}
	if len(control.providerToggles) != 1 {
		t.Fatalf("ToggleProvider calls = %d, want 1", len(control.providerToggles))
	}
	if control.providerToggles[0] != (providerToggle{id: "provider-2", enabled: true}) {
		t.Fatalf("ToggleProvider args = %+v, want provider-2 enabled=true", control.providerToggles[0])
	}
	if control.lastCtx != m.ctx {
		t.Error("ToggleProvider did not receive the model context")
	}
	if action.isError || !strings.Contains(action.message, "provider-2") || !strings.Contains(action.message, "enabled") {
		t.Fatalf("action = %+v, want success message naming provider-2 enabled", action)
	}

	m, refresh := apply(t, m, msg)
	if m.statusLine != action.message {
		t.Fatalf("statusLine = %q, want %q", m.statusLine, action.message)
	}
	if !strings.Contains(m.View(), action.message) {
		t.Fatal("View() does not show the action status line")
	}
	if refresh == nil {
		t.Fatal("toggle result returned nil refresh command")
	}
	if _, ok := refresh().(providersMsg); !ok {
		t.Fatal("toggle result refresh did not load providers")
	}
	if read.providersCalls != 1 {
		t.Fatalf("ListProviders calls = %d, want 1 after refresh", read.providersCalls)
	}

	control.toggleProviderErr = errors.New("denied")
	_, badCmd := pressRune(t, m, 't')
	if badCmd == nil {
		t.Fatal("failing toggle returned nil command")
	}
	badMsg := badCmd()
	badAction, ok := badMsg.(actionMsg)
	if !ok || !badAction.isError {
		t.Fatalf("failing toggle action = %+v (ok=%v), want error action", badAction, ok)
	}
	if !strings.Contains(badAction.message, "toggle provider") || !strings.Contains(badAction.message, "denied") {
		t.Fatalf("error message = %q, want toggle provider and denied", badAction.message)
	}
	m, badRefresh := apply(t, m, badMsg)
	if badRefresh != nil {
		t.Fatal("failed toggle returned a refresh command")
	}
	if m.statusLine != "" {
		t.Fatalf("statusLine = %q after error, want empty", m.statusLine)
	}
	if !strings.Contains(m.banner, "denied") {
		t.Fatalf("banner = %q, want denied error", m.banner)
	}

	noop := newTestModel(t, &fakeRead{}, &fakeControl{}, &fakeEvents{})
	if _, cmd := pressRune(t, noop, 't'); cmd != nil {
		t.Fatal("t on Status view returned a command")
	}
	noop, _ = pressRune(t, noop, '2')
	if _, cmd := pressRune(t, noop, 't'); cmd != nil {
		t.Fatal("t on empty Providers view returned a command")
	}
}

func TestToggleModelKey(t *testing.T) {
	t.Parallel()

	read := &fakeRead{models: fixtureModels()}
	control := &fakeControl{}
	m := newTestModel(t, read, control, &fakeEvents{})
	m, _ = apply(t, m, modelsMsg{models: fixtureModels()})

	m, _ = pressRune(t, m, '3')
	if m.view != viewModels {
		t.Fatalf("view = %v, want models", m.view)
	}
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyDown})
	m, cmd := pressRune(t, m, 't')
	if cmd == nil {
		t.Fatal("t on Models returned nil command")
	}
	msg := cmd()
	action, ok := msg.(actionMsg)
	if !ok {
		t.Fatalf("toggle command returned %T, want actionMsg", msg)
	}
	if len(control.modelToggles) != 1 {
		t.Fatalf("ToggleModel calls = %d, want 1", len(control.modelToggles))
	}
	want := modelToggle{provider: "provider-2", model: "model-b", enabled: true}
	if control.modelToggles[0] != want {
		t.Fatalf("ToggleModel args = %+v, want %+v", control.modelToggles[0], want)
	}
	if control.lastCtx != m.ctx {
		t.Error("ToggleModel did not receive the model context")
	}
	if action.isError || !strings.Contains(action.message, "provider-2/model-b") || !strings.Contains(action.message, "enabled") {
		t.Fatalf("action = %+v, want success message naming provider-2/model-b enabled", action)
	}

	m, refresh := apply(t, m, msg)
	if m.statusLine != action.message {
		t.Fatalf("statusLine = %q, want %q", m.statusLine, action.message)
	}
	if refresh == nil {
		t.Fatal("toggle model result returned nil refresh command")
	}
	if _, ok := refresh().(modelsMsg); !ok {
		t.Fatal("toggle model refresh did not load models")
	}
	if read.modelsCalls != 1 {
		t.Fatalf("ListModels calls = %d, want 1 after refresh", read.modelsCalls)
	}

	control.toggleModelErr = errors.New("model denied")
	_, badCmd := pressRune(t, m, 't')
	if badCmd == nil {
		t.Fatal("failing model toggle returned nil command")
	}
	badMsg := badCmd()
	badAction, ok := badMsg.(actionMsg)
	if !ok || !badAction.isError {
		t.Fatalf("failing model toggle action = %+v (ok=%v), want error action", badAction, ok)
	}
	if !strings.Contains(badAction.message, "toggle model") || !strings.Contains(badAction.message, "model denied") {
		t.Fatalf("error message = %q, want toggle model and model denied", badAction.message)
	}
	m, badRefresh := apply(t, m, badMsg)
	if badRefresh != nil {
		t.Fatal("failed model toggle returned a refresh command")
	}
	if !strings.Contains(m.banner, "model denied") {
		t.Fatalf("banner = %q, want model denied error", m.banner)
	}

	empty := newTestModel(t, &fakeRead{}, &fakeControl{}, &fakeEvents{})
	empty, _ = pressRune(t, empty, '3')
	if _, cmd := pressRune(t, empty, 't'); cmd != nil {
		t.Fatal("t on empty Models view returned a command")
	}
}

func TestClearCooldownKey(t *testing.T) {
	t.Parallel()

	read := &fakeRead{doctor: fixtureDoctor()}
	control := &fakeControl{cleared: 2}
	m := newTestModel(t, read, control, &fakeEvents{})
	m, _ = apply(t, m, doctorMsg{report: fixtureDoctor()})

	m, _ = pressRune(t, m, '5')
	if m.view != viewCooldowns {
		t.Fatalf("view = %v, want cooldowns", m.view)
	}
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursor != 1 {
		t.Fatalf("cursor = %d, want 1", m.cursor)
	}
	m, cmd := pressRune(t, m, 'c')
	if cmd == nil {
		t.Fatal("c on Cooldowns returned nil command")
	}
	msg := cmd()
	action, ok := msg.(actionMsg)
	if !ok {
		t.Fatalf("clear command returned %T, want actionMsg", msg)
	}
	wantReq := llmdomain.ClearCooldownRequest{
		Zone:        "eu",
		Provider:    "provider-2",
		ModelID:     "",
		TokenDigest: "digest-secret-two",
	}
	if len(control.clearRequests) != 1 || control.clearRequests[0] != wantReq {
		t.Fatalf("ClearCooldown requests = %+v, want [%+v]", control.clearRequests, wantReq)
	}
	if control.lastCtx != m.ctx {
		t.Error("ClearCooldown did not receive the model context")
	}
	if action.isError || action.message != "Cleared 2 cooldown(s)" {
		t.Fatalf("action = %+v, want Cleared 2 cooldown(s)", action)
	}

	m, refresh := apply(t, m, msg)
	if m.statusLine != action.message {
		t.Fatalf("statusLine = %q, want %q", m.statusLine, action.message)
	}
	if refresh == nil {
		t.Fatal("clear cooldown result returned nil refresh command")
	}
	if _, ok := refresh().(doctorMsg); !ok {
		t.Fatal("clear cooldown refresh did not load doctor")
	}
	if read.doctorCalls != 1 {
		t.Fatalf("Doctor calls = %d, want 1 after refresh", read.doctorCalls)
	}

	control.clearErr = errors.New("locked")
	_, badCmd := pressRune(t, m, 'c')
	if badCmd == nil {
		t.Fatal("failing clear returned nil command")
	}
	badMsg := badCmd()
	badAction, ok := badMsg.(actionMsg)
	if !ok || !badAction.isError {
		t.Fatalf("failing clear action = %+v (ok=%v), want error action", badAction, ok)
	}
	if !strings.Contains(badAction.message, "clear cooldown") || !strings.Contains(badAction.message, "locked") {
		t.Fatalf("error message = %q, want clear cooldown and locked", badAction.message)
	}
	m, badRefresh := apply(t, m, badMsg)
	if badRefresh != nil {
		t.Fatal("failed clear returned a refresh command")
	}
	if m.statusLine != "" {
		t.Fatalf("statusLine = %q after error, want empty", m.statusLine)
	}
	if !strings.Contains(m.banner, "locked") {
		t.Fatalf("banner = %q, want locked error", m.banner)
	}

	noop := newTestModel(t, &fakeRead{}, &fakeControl{}, &fakeEvents{})
	if _, cmd := pressRune(t, noop, 'c'); cmd != nil {
		t.Fatal("c on Status view returned a command")
	}
	noop, _ = pressRune(t, noop, '5')
	if _, cmd := pressRune(t, noop, 'c'); cmd != nil {
		t.Fatal("c on empty Cooldowns view returned a command")
	}
}

func TestEventsAppendCapAndDisconnect(t *testing.T) {
	t.Parallel()

	t.Run("delivery and disconnect", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		events := &fakeEvents{ch: make(chan llmdomain.RequestEvent, 2)}
		m := NewModel(Deps{Ctx: ctx, Read: &fakeRead{}, Control: &fakeControl{}, Events: events})

		m, wait := apply(t, m, m.subscribeCmd()())
		if !m.eventsConnected || m.eventsCh == nil || wait == nil {
			t.Fatal("subscribe did not connect events or return wait command")
		}

		ev := fixtureEvent(1)
		events.ch <- ev
		waitMsg := wait()
		em, ok := waitMsg.(eventMsg)
		if !ok || !em.ok || em.err != nil || em.event.RequestID != ev.RequestID {
			t.Fatalf("wait command returned %+v, want event req-1", em)
		}
		var reissued tea.Cmd
		m, reissued = apply(t, m, waitMsg)
		if len(m.events) != 1 || reissued == nil {
			t.Fatalf("after event: events=%d reissued=%v, want 1 and non-nil", len(m.events), reissued != nil)
		}

		close(events.ch)
		m, closedCmd := apply(t, m, reissued())
		if closedCmd != nil {
			t.Fatal("closed event channel returned a wait command")
		}
		if m.eventsConnected || m.eventsCh != nil {
			t.Fatal("closed event channel left events connected")
		}
		m, _ = pressRune(t, m, '7')
		if !strings.Contains(m.View(), "disconnected") {
			t.Fatalf("Events view after close = %q, want disconnected text", m.View())
		}

		m, errCmd := apply(t, m, eventMsg{err: errors.New("stream broke")})
		if errCmd != nil {
			t.Fatal("event error returned a wait command")
		}
		if !strings.Contains(m.banner, "events") || !strings.Contains(m.banner, "stream broke") {
			t.Fatalf("banner = %q, want events stream error", m.banner)
		}
		if !strings.Contains(m.View(), "stream broke") {
			t.Fatal("View() does not show the event stream error banner")
		}
	})

	t.Run("context cancellation ends wait", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		events := &fakeEvents{ch: make(chan llmdomain.RequestEvent)}
		m := NewModel(Deps{Ctx: ctx, Read: &fakeRead{}, Control: &fakeControl{}, Events: events})

		m, wait := apply(t, m, m.subscribeCmd()())
		if wait == nil {
			t.Fatal("subscribe returned nil wait command")
		}
		cancel()
		msg := wait()
		em, ok := msg.(eventMsg)
		if !ok || !errors.Is(em.err, context.Canceled) {
			t.Fatalf("wait command after cancel = %+v, want context canceled error", em)
		}
		m, _ = apply(t, m, msg)
		if m.eventsConnected {
			t.Fatal("canceled event wait left events connected")
		}
		if !strings.Contains(m.banner, "events") || !strings.Contains(m.banner, "context canceled") {
			t.Fatalf("banner = %q, want events context canceled", m.banner)
		}
	})

	t.Run("subscribe error", func(t *testing.T) {
		t.Parallel()
		events := &fakeEvents{err: errors.New("unauthorized")}
		m := newTestModel(t, &fakeRead{}, &fakeControl{}, events)
		m, cmd := apply(t, m, m.subscribeCmd()())
		if cmd != nil {
			t.Fatal("subscribe error returned a follow-up command")
		}
		if m.eventsConnected {
			t.Fatal("subscribe error marked events connected")
		}
		if !strings.Contains(m.banner, "events") || !strings.Contains(m.banner, "unauthorized") {
			t.Fatalf("banner = %q, want events unauthorized", m.banner)
		}
	})

	t.Run("cap keeps newest", func(t *testing.T) {
		t.Parallel()
		m := newTestModel(t, &fakeRead{}, &fakeControl{}, &fakeEvents{})
		for i := 1; i <= maxEvents+5; i++ {
			var cmd tea.Cmd
			m, cmd = apply(t, m, eventMsg{event: fixtureEvent(i), ok: true})
			if cmd != nil {
				t.Fatal("event without subscription returned a wait command")
			}
		}
		if len(m.events) != maxEvents {
			t.Fatalf("events len = %d, want %d", len(m.events), maxEvents)
		}
		if m.events[0].RequestID != "req-6" {
			t.Fatalf("oldest retained event = %q, want req-6", m.events[0].RequestID)
		}
		if m.events[len(m.events)-1].RequestID != "req-105" {
			t.Fatalf("newest retained event = %q, want req-105", m.events[len(m.events)-1].RequestID)
		}
	})
}

func TestRefreshAndQuit(t *testing.T) {
	t.Parallel()

	read := &fakeRead{
		status:    fixtureStatus(),
		providers: fixtureProviders(),
		models:    fixtureModels(),
		requests:  fixtureRequests(),
		doctor:    fixtureDoctor(),
	}
	events := &fakeEvents{ch: make(chan llmdomain.RequestEvent, 1)}
	m := newTestModel(t, read, &fakeControl{}, events)

	m, refresh := pressRune(t, m, 'r')
	if refresh == nil {
		t.Fatal("r returned nil command")
	}
	batch := runBatch(t, refresh)
	if len(batch) != 5 {
		t.Fatalf("r batch len = %d, want 5", len(batch))
	}
	for _, cmd := range batch {
		if cmd == nil {
			t.Fatal("r batch contains nil command")
		}
		m, _ = apply(t, m, cmd())
	}
	if read.statusCalls != 1 || read.providersCalls != 1 || read.modelsCalls != 1 ||
		read.requestsCalls != 1 || read.doctorCalls != 1 {
		t.Fatal("r did not reload status, providers, models, requests, and doctor")
	}
	if events.calls != 0 {
		t.Fatalf("r subscribed to events %d times, want 0", events.calls)
	}

	for _, tc := range []struct {
		name string
		msg  tea.KeyMsg
	}{
		{"q", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}}},
		{"ctrl+c", tea.KeyMsg{Type: tea.KeyCtrlC}},
	} {
		_, quit := apply(t, m, tc.msg)
		if quit == nil {
			t.Fatalf("%s returned nil quit command", tc.name)
		}
		if _, ok := quit().(tea.QuitMsg); !ok {
			t.Fatalf("%s command did not return tea.QuitMsg", tc.name)
		}
	}
}

func TestErrorBannerClearsOnSuccessfulLoad(t *testing.T) {
	t.Parallel()

	read := &fakeRead{
		status:    fixtureStatus(),
		providers: fixtureProviders(),
		models:    fixtureModels(),
		requests:  fixtureRequests(),
		doctor:    fixtureDoctor(),
	}
	m := newTestModel(t, read, &fakeControl{}, &fakeEvents{})

	tests := []struct {
		name   string
		setErr func(error)
		load   func(Model) tea.Msg
		prefix string
	}{
		{"status", func(err error) { read.statusErr = err }, func(m Model) tea.Msg { return m.loadStatusCmd()() }, "status: boom"},
		{"providers", func(err error) { read.providersErr = err }, func(m Model) tea.Msg { return m.loadProvidersCmd()() }, "providers: boom"},
		{"models", func(err error) { read.modelsErr = err }, func(m Model) tea.Msg { return m.loadModelsCmd()() }, "models: boom"},
		{"requests", func(err error) { read.requestsErr = err }, func(m Model) tea.Msg { return m.loadRequestsCmd()() }, "requests: boom"},
		{"doctor", func(err error) { read.doctorErr = err }, func(m Model) tea.Msg { return m.loadDoctorCmd()() }, "doctor: boom"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.setErr(errors.New("boom"))
			m, _ = apply(t, m, tc.load(m))
			if m.banner != tc.prefix {
				t.Fatalf("banner = %q, want %q", m.banner, tc.prefix)
			}
			if !strings.Contains(m.View(), "Error: "+tc.prefix) {
				t.Fatalf("View() does not show error banner %q", tc.prefix)
			}

			tc.setErr(nil)
			m, _ = apply(t, m, tc.load(m))
			if m.banner != "" {
				t.Fatalf("banner = %q after successful load, want empty", m.banner)
			}
			if strings.Contains(m.View(), "boom") {
				t.Fatal("View() still shows the previous error after a successful load")
			}
		})
	}
}

func TestActionReloadAndAuxiliaryMessages(t *testing.T) {
	t.Parallel()

	m := newTestModel(t, &fakeRead{}, &fakeControl{}, &fakeEvents{})

	m, cmd := apply(t, m, actionMsg{message: "done", reload: viewStatus})
	if cmd != nil {
		t.Fatal("action with status reload returned a command")
	}
	if m.statusLine != "done" {
		t.Fatalf("statusLine = %q, want done", m.statusLine)
	}

	m, cmd = apply(t, m, actionMsg{message: "failed", isError: true})
	if cmd != nil {
		t.Fatal("failed action returned a command")
	}
	if m.banner != "failed" || m.statusLine != "" {
		t.Fatalf("banner/statusLine = %q/%q, want failed/empty", m.banner, m.statusLine)
	}

	m, cmd = apply(t, m, errorMsg{err: errors.New("cfg broken")})
	if cmd != nil {
		t.Fatal("error message returned a command")
	}
	if m.banner != "cfg broken" {
		t.Fatalf("banner = %q, want cfg broken", m.banner)
	}

	m, cmd = apply(t, m, struct{}{})
	if cmd != nil || m.banner != "cfg broken" {
		t.Fatalf("unknown message: cmd=%v banner=%q, want nil and cfg broken", cmd != nil, m.banner)
	}

	u, cmd := m.Update(tea.WindowSizeMsg{Width: 0, Height: 0})
	if cmd != nil {
		t.Fatal("WindowSizeMsg returned a command")
	}
	if _, ok := u.(Model); !ok {
		t.Fatalf("WindowSizeMsg returned %T, want Model", u)
	}
}

func TestCursorBoundsAndReset(t *testing.T) {
	t.Parallel()

	m := newTestModel(t, &fakeRead{}, &fakeControl{}, &fakeEvents{})
	m, _ = apply(t, m, statusMsg{status: fixtureStatus()})
	m, _ = apply(t, m, providersMsg{providers: fixtureProviders()})
	m, _ = apply(t, m, modelsMsg{models: fixtureModels()})
	m, _ = apply(t, m, requestsMsg{requests: fixtureRequests()})
	m, _ = apply(t, m, doctorMsg{report: fixtureDoctor()})
	m, _ = apply(t, m, eventMsg{event: fixtureEvent(1), ok: true})
	m, _ = apply(t, m, eventMsg{event: fixtureEvent(2), ok: true})

	m, _ = pressRune(t, m, '1')
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursor != 0 {
		t.Fatalf("Status cursor = %d, want 0", m.cursor)
	}

	m, _ = pressRune(t, m, '2')
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyUp})
	if m.cursor != 0 {
		t.Fatalf("Providers cursor after up = %d, want 0", m.cursor)
	}
	m, _ = pressRune(t, m, 'k')
	if m.cursor != 0 {
		t.Fatalf("Providers cursor after k = %d, want 0", m.cursor)
	}
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursor != 1 {
		t.Fatalf("Providers cursor after down = %d, want 1", m.cursor)
	}
	m, _ = pressRune(t, m, 'j')
	if m.cursor != 1 {
		t.Fatalf("Providers cursor after j at end = %d, want 1", m.cursor)
	}
	m, _ = pressRune(t, m, 'k')
	if m.cursor != 0 {
		t.Fatalf("Providers cursor after k = %d, want 0", m.cursor)
	}
	m, _ = pressRune(t, m, 'j')
	if m.cursor != 1 {
		t.Fatalf("Providers cursor after j = %d, want 1", m.cursor)
	}

	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyTab})
	if m.view != viewModels || m.cursor != 0 {
		t.Fatalf("after tab: view=%v cursor=%d, want models/0", m.view, m.cursor)
	}
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursor != 1 {
		t.Fatalf("Models cursor = %d, want 1", m.cursor)
	}
	m, _ = pressRune(t, m, '3')
	if m.cursor != 0 {
		t.Fatalf("cursor did not reset on same-view key: %d", m.cursor)
	}
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyDown})
	m, _ = pressRune(t, m, 'k')
	if m.cursor != 0 {
		t.Fatalf("Models cursor after k = %d, want 0", m.cursor)
	}

	m, _ = pressRune(t, m, '4')
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursor != 0 {
		t.Fatalf("Requests cursor = %d, want 0", m.cursor)
	}

	m, _ = pressRune(t, m, '5')
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursor != 1 {
		t.Fatalf("Cooldowns cursor = %d, want 1", m.cursor)
	}
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursor != 1 {
		t.Fatalf("Cooldowns cursor clamped = %d, want 1", m.cursor)
	}
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyUp})
	if m.cursor != 0 {
		t.Fatalf("Cooldowns cursor after up = %d, want 0", m.cursor)
	}

	m, _ = pressRune(t, m, '6')
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursor != 1 {
		t.Fatalf("Doctor cursor = %d, want 1", m.cursor)
	}
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyUp})
	if m.cursor != 0 {
		t.Fatalf("Doctor cursor after up = %d, want 0", m.cursor)
	}

	m, _ = pressRune(t, m, '7')
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursor != 1 {
		t.Fatalf("Events cursor = %d, want 1", m.cursor)
	}
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyUp})
	if m.cursor != 0 {
		t.Fatalf("Events cursor after up = %d, want 0", m.cursor)
	}

	m, _ = pressRune(t, m, '2')
	m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursor != 1 {
		t.Fatalf("Providers cursor before shrink = %d, want 1", m.cursor)
	}
	m, _ = apply(t, m, providersMsg{providers: fixtureProviders()[:1]})
	if m.cursor != 0 {
		t.Fatalf("Providers cursor after shrink = %d, want 0", m.cursor)
	}
}
