package llmtui

import (
	tea "github.com/charmbracelet/bubbletea"
	"github.com/mfenderov/veronica/internal/llmdomain"
)

// Update applies one message to the dashboard state.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		return m.handleKey(msg)
	case tea.WindowSizeMsg:
		return m, nil
	default:
		return m.updateLoads(msg)
	}
}

func (m Model) updateLoads(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case statusMsg:
		return m.handleStatus(msg)
	case providersMsg:
		return m.handleProviders(msg)
	case modelsMsg:
		return m.handleModels(msg)
	case requestsMsg:
		return m.handleRequests(msg)
	case doctorMsg:
		return m.handleDoctor(msg)
	default:
		return m.updateRuntime(msg)
	}
}

func (m Model) updateRuntime(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case subscribeMsg:
		return m.handleSubscribe(msg)
	case eventMsg:
		return m.handleEvent(msg)
	case actionMsg:
		return m.handleAction(msg)
	case errorMsg:
		return m.handleError(msg)
	default:
		return m, nil
	}
}

func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	switch {
	case isQuitKey(key):
		return m, tea.Quit
	case key == "r":
		return m, m.refreshAllCmd()
	case key == "t":
		return m.handleToggleKey()
	case key == "c":
		return m.handleClearKey()
	default:
		return m.handleNavigationKey(key)
	}
}

func isQuitKey(key string) bool {
	return key == "q" || key == "ctrl+c"
}

func (m Model) handleNavigationKey(key string) (tea.Model, tea.Cmd) {
	if next, ok := viewForKey(key); ok {
		m.view = next
		m.cursor = 0
		return m, nil
	}
	if delta, ok := cursorStep(key); ok {
		m = m.withCursor(delta)
		return m, nil
	}
	if next, ok := tabTarget(key, m.view); ok {
		m.view = next
		m.cursor = 0
		return m, nil
	}
	return m, nil
}

func viewForKey(key string) (viewID, bool) {
	if len(key) != 1 || key[0] < '1' || key[0] > byte('0'+int(viewCount)) {
		return 0, false
	}
	return viewID(key[0] - '1'), true
}

func cursorStep(key string) (int, bool) {
	switch key {
	case "up", "k":
		return -1, true
	case "down", "j":
		return 1, true
	default:
		return 0, false
	}
}

func tabTarget(key string, current viewID) (viewID, bool) {
	switch key {
	case "tab":
		return (current + 1) % viewCount, true
	case "shift+tab":
		return (current + viewCount - 1) % viewCount, true
	default:
		return current, false
	}
}

func (m Model) handleToggleKey() (tea.Model, tea.Cmd) {
	switch m.view {
	case viewProviders:
		provider, ok := at(m.providers, m.cursor)
		if !ok {
			return m, nil
		}
		return m, m.toggleProviderCmd(provider)
	case viewModels:
		summary, ok := at(m.models, m.cursor)
		if !ok {
			return m, nil
		}
		return m, m.toggleModelCmd(summary)
	default:
		return m, nil
	}
}

func (m Model) handleClearKey() (tea.Model, tea.Cmd) {
	if m.view != viewCooldowns {
		return m, nil
	}
	cooldown, ok := at(m.doctor.ActiveCooldowns, m.cursor)
	if !ok {
		return m, nil
	}
	return m, m.clearCooldownCmd(cooldown)
}

func (m Model) handleStatus(msg statusMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		return m.fail("status", msg.err), nil
	}
	m.status = msg.status
	m.banner = ""
	return m, nil
}

func (m Model) handleProviders(msg providersMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		return m.fail("providers", msg.err), nil
	}
	m.providers = msg.providers
	m.banner = ""
	m = m.clampCursor()
	return m, nil
}

func (m Model) handleModels(msg modelsMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		return m.fail("models", msg.err), nil
	}
	m.models = msg.models
	m.banner = ""
	m = m.clampCursor()
	return m, nil
}

func (m Model) handleRequests(msg requestsMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		return m.fail("requests", msg.err), nil
	}
	m.requests = msg.requests
	m.banner = ""
	m = m.clampCursor()
	return m, nil
}

func (m Model) handleDoctor(msg doctorMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		return m.fail("doctor", msg.err), nil
	}
	m.doctor = msg.report
	m.banner = ""
	m = m.clampCursor()
	return m, nil
}

func (m Model) handleSubscribe(msg subscribeMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		return m.withoutEvents().fail("events", msg.err), nil
	}
	m.eventsCh = msg.ch
	m.eventsConnected = true
	m.banner = ""
	return m, m.waitEventCmd()
}

func (m Model) handleEvent(msg eventMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		return m.withoutEvents().fail("events", msg.err), nil
	}
	if !msg.ok {
		return m.withoutEvents(), nil
	}
	m.events = appendCapped(m.events, msg.event)
	m = m.clampCursor()
	if m.eventsCh == nil {
		return m, nil
	}
	return m, m.waitEventCmd()
}

func (m Model) handleAction(msg actionMsg) (tea.Model, tea.Cmd) {
	if msg.isError {
		m.banner = msg.message
		m.statusLine = ""
		return m, nil
	}
	m.statusLine = msg.message
	return m, m.reloadCmd(msg.reload)
}

func (m Model) handleError(msg errorMsg) (tea.Model, tea.Cmd) {
	m.banner = msg.err.Error()
	return m, nil
}

func (m Model) reloadCmd(view viewID) tea.Cmd {
	switch view {
	case viewProviders:
		return m.loadProvidersCmd()
	case viewModels:
		return m.loadModelsCmd()
	case viewDoctor:
		return m.loadDoctorCmd()
	default:
		return nil
	}
}

func (m Model) fail(scope string, err error) Model {
	m.banner = scope + ": " + err.Error()
	return m
}

func (m Model) withoutEvents() Model {
	m.eventsCh = nil
	m.eventsConnected = false
	return m
}

func (m Model) withCursor(delta int) Model {
	count := m.listLen()
	if count == 0 {
		m.cursor = 0
		return m
	}
	m.cursor = max(0, min(m.cursor+delta, count-1))
	return m
}

func (m Model) clampCursor() Model {
	m.cursor = max(0, min(m.cursor, m.listLen()-1))
	return m
}

func (m Model) listLen() int {
	switch m.view {
	case viewProviders:
		return len(m.providers)
	case viewModels:
		return len(m.models)
	case viewRequests:
		return len(m.requests)
	case viewCooldowns:
		return len(m.doctor.ActiveCooldowns)
	case viewDoctor:
		return len(m.doctor.Checks)
	case viewEvents:
		return len(m.events)
	default:
		return 0
	}
}

func at[T any](items []T, index int) (T, bool) {
	if index < 0 || index >= len(items) {
		var zero T
		return zero, false
	}
	return items[index], true
}

func appendCapped(events []llmdomain.RequestEvent, event llmdomain.RequestEvent) []llmdomain.RequestEvent {
	if len(events) < maxEvents {
		return append(events, event)
	}
	copy(events, events[1:])
	events[maxEvents-1] = event
	return events
}
