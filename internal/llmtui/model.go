// Package llmtui renders the Bubble Tea dashboard for the Veronica LLM control API.
package llmtui

import (
	"context"
	"errors"
	"fmt"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mfenderov/veronica/internal/llmdomain"
)

const (
	maxEvents           = 100
	recentRequestsLimit = 50
	contextRequiredMsg  = "llm tui: context is required"
)

// Deps supplies the control services and cancellation context for the TUI.
// Ctx is required; callers pass their command or program context.
type Deps struct {
	Ctx     context.Context //nolint:containedctx // Bubble Tea has no context parameter; NewModel receives the caller context.
	Read    llmdomain.ReadService
	Control llmdomain.ControlService
	Events  llmdomain.EventStream
}

type viewID int

const (
	viewStatus viewID = iota
	viewProviders
	viewModels
	viewRequests
	viewCooldowns
	viewDoctor
	viewEvents
	viewCount
)

// Model is the Bubble Tea model for the Veronica LLM dashboard.
type Model struct {
	ctx     context.Context //nolint:containedctx // Bubble Tea model methods have no context parameter; set once by NewModel.
	read    llmdomain.ReadService
	control llmdomain.ControlService
	stream  llmdomain.EventStream

	view   viewID
	cursor int

	status    llmdomain.StatusSnapshot
	providers []llmdomain.ProviderSummary
	models    []llmdomain.ModelSummary
	requests  []llmdomain.RequestLog
	doctor    llmdomain.DoctorReport

	eventsCh        <-chan llmdomain.RequestEvent
	eventsConnected bool
	events          []llmdomain.RequestEvent

	banner     string
	statusLine string
}

type statusMsg struct {
	status llmdomain.StatusSnapshot
	err    error
}

type providersMsg struct {
	providers []llmdomain.ProviderSummary
	err       error
}

type modelsMsg struct {
	models []llmdomain.ModelSummary
	err    error
}

type requestsMsg struct {
	requests []llmdomain.RequestLog
	err      error
}

type doctorMsg struct {
	report llmdomain.DoctorReport
	err    error
}

type subscribeMsg struct {
	ch  <-chan llmdomain.RequestEvent
	err error
}

type eventMsg struct {
	event llmdomain.RequestEvent
	ok    bool
	err   error
}

type actionMsg struct {
	message string
	isError bool
	reload  viewID
}

type errorMsg struct {
	err error
}

// NewModel builds a dashboard model backed by deps.
// Deps.Ctx must be non-nil; otherwise Init reports a configuration error.
func NewModel(deps Deps) Model {
	return Model{
		ctx:     deps.Ctx,
		read:    deps.Read,
		control: deps.Control,
		stream:  deps.Events,
	}
}

// Init loads all read models and opens the event stream subscription.
func (m Model) Init() tea.Cmd {
	if m.ctx == nil {
		return func() tea.Msg {
			return errorMsg{err: errors.New(contextRequiredMsg)}
		}
	}
	return tea.Batch(
		m.loadStatusCmd(),
		m.loadProvidersCmd(),
		m.loadModelsCmd(),
		m.loadRequestsCmd(),
		m.loadDoctorCmd(),
		m.subscribeCmd(),
	)
}

func (m Model) loadStatusCmd() tea.Cmd {
	return func() tea.Msg {
		status, err := m.read.Status(m.ctx)
		return statusMsg{status: status, err: err}
	}
}

func (m Model) loadProvidersCmd() tea.Cmd {
	return func() tea.Msg {
		providers, err := m.read.ListProviders(m.ctx)
		return providersMsg{providers: providers, err: err}
	}
}

func (m Model) loadModelsCmd() tea.Cmd {
	return func() tea.Msg {
		models, err := m.read.ListModels(m.ctx)
		return modelsMsg{models: models, err: err}
	}
}

func (m Model) loadRequestsCmd() tea.Cmd {
	return func() tea.Msg {
		requests, err := m.read.RecentRequests(m.ctx, recentRequestsLimit)
		return requestsMsg{requests: requests, err: err}
	}
}

func (m Model) loadDoctorCmd() tea.Cmd {
	return func() tea.Msg {
		report, err := m.read.Doctor(m.ctx)
		return doctorMsg{report: report, err: err}
	}
}

func (m Model) subscribeCmd() tea.Cmd {
	return func() tea.Msg {
		ch, err := m.stream.SubscribeEvents(m.ctx)
		return subscribeMsg{ch: ch, err: err}
	}
}

func (m Model) waitEventCmd() tea.Cmd {
	ch := m.eventsCh
	ctx := m.ctx
	return func() tea.Msg {
		select {
		case event, ok := <-ch:
			return eventMsg{event: event, ok: ok}
		case <-ctx.Done():
			return eventMsg{err: ctx.Err()}
		}
	}
}

func (m Model) refreshAllCmd() tea.Cmd {
	return tea.Batch(
		m.loadStatusCmd(),
		m.loadProvidersCmd(),
		m.loadModelsCmd(),
		m.loadRequestsCmd(),
		m.loadDoctorCmd(),
	)
}

func (m Model) toggleProviderCmd(provider llmdomain.ProviderSummary) tea.Cmd {
	enabled := !provider.Enabled
	return func() tea.Msg {
		if _, err := m.control.ToggleProvider(m.ctx, provider.ID, enabled); err != nil {
			return actionMsg{message: "toggle provider: " + err.Error(), isError: true}
		}
		return actionMsg{
			message: fmt.Sprintf("Provider %s %s", provider.ID, stateLabel(enabled)),
			reload:  viewProviders,
		}
	}
}

func (m Model) toggleModelCmd(summary llmdomain.ModelSummary) tea.Cmd {
	enabled := !summary.Enabled
	return func() tea.Msg {
		if _, err := m.control.ToggleModel(m.ctx, summary.Provider, summary.ModelID, enabled); err != nil {
			return actionMsg{message: "toggle model: " + err.Error(), isError: true}
		}
		return actionMsg{
			message: fmt.Sprintf("Model %s/%s %s", summary.Provider, summary.ModelID, stateLabel(enabled)),
			reload:  viewModels,
		}
	}
}

func (m Model) clearCooldownCmd(cooldown llmdomain.Cooldown) tea.Cmd {
	req := llmdomain.ClearCooldownRequest{
		Zone:        cooldown.Zone,
		Provider:    cooldown.Provider,
		ModelID:     cooldown.ModelID,
		TokenDigest: cooldown.TokenDigest,
	}
	return func() tea.Msg {
		cleared, err := m.control.ClearCooldown(m.ctx, req)
		if err != nil {
			return actionMsg{message: "clear cooldown: " + err.Error(), isError: true}
		}
		return actionMsg{
			message: fmt.Sprintf("Cleared %d cooldown(s)", cleared),
			reload:  viewDoctor,
		}
	}
}
