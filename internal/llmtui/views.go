package llmtui

import (
	"fmt"
	"strings"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const footerHelp = "q quit  tab view  t toggle  c clear  r refresh"

// View renders the dashboard for the current view and state.
func (m Model) View() string {
	st := newStyles()
	sections := []string{
		st.title.Render("Veronica LLM"),
		m.renderTabs(st),
		m.renderContent(st),
	}
	if m.banner != "" {
		sections = append(sections, st.danger.Render("Error: "+m.banner))
	}
	if m.statusLine != "" {
		sections = append(sections, st.success.Render(m.statusLine))
	}
	sections = append(sections, st.footer.Render(footerHelp))
	return strings.Join(sections, "\n")
}

func (m Model) renderTabs(st styles) string {
	tabs := make([]string, 0, int(viewCount))
	for view := viewID(0); view < viewCount; view++ {
		name := viewName(view)
		if view == m.view {
			tabs = append(tabs, st.activeTab.Render("["+name+"]"))
			continue
		}
		tabs = append(tabs, st.tab.Render(name))
	}
	return strings.Join(tabs, "  ")
}

func (m Model) renderContent(st styles) string {
	switch m.view {
	case viewProviders:
		return m.renderProviders(st)
	case viewModels:
		return m.renderModels(st)
	case viewRequests:
		return m.renderRequests(st)
	case viewCooldowns:
		return m.renderCooldowns(st)
	case viewDoctor:
		return m.renderDoctor(st)
	case viewEvents:
		return m.renderEvents(st)
	default:
		return m.renderStatus(st)
	}
}

func (m Model) renderStatus(st styles) string {
	status := m.status
	return strings.Join([]string{
		st.heading.Render("Status"),
		"Version: " + status.Version,
		"LLM: " + status.LLM,
		"Keystore: " + status.KeyStore,
		"DB: " + status.DB,
		fmt.Sprintf("Log write failures: %d", status.LogWriteFailures),
		fmt.Sprintf("Providers: %d", status.Providers),
		fmt.Sprintf("Models: %d", status.Models),
		fmt.Sprintf("Active cooldowns: %d", status.ActiveCooldowns),
		fmt.Sprintf("Active zone tokens: %d", status.ActiveZoneTokens),
	}, "\n")
}

func (m Model) renderProviders(st styles) string {
	lines := []string{st.heading.Render("Providers")}
	if len(m.providers) == 0 {
		return strings.Join(append(lines, st.muted.Render("No providers.")), "\n")
	}
	lines = append(lines, st.muted.Render("ID  DIALECT  ZONE  STATE"))
	for index, provider := range m.providers {
		row := fmt.Sprintf("%s  %s  %s  %s",
			provider.ID, provider.Dialect, provider.Zone, stateLabel(provider.Enabled))
		lines = append(lines, m.renderItem(st, index, row))
	}
	return strings.Join(lines, "\n")
}

func (m Model) renderModels(st styles) string {
	lines := []string{st.heading.Render("Models")}
	if len(m.models) == 0 {
		return strings.Join(append(lines, st.muted.Render("No models.")), "\n")
	}
	lines = append(lines, st.muted.Render("PROVIDER  MODEL  DISPLAY NAME  ZONE  STATE"))
	for index, model := range m.models {
		row := fmt.Sprintf("%s  %s  %s  %s  %s",
			model.Provider, model.ModelID, model.DisplayName, model.Zone, stateLabel(model.Enabled))
		lines = append(lines, m.renderItem(st, index, row))
	}
	return strings.Join(lines, "\n")
}

func (m Model) renderRequests(st styles) string {
	lines := []string{st.heading.Render("Requests")}
	if len(m.requests) == 0 {
		return strings.Join(append(lines, st.muted.Render("No requests.")), "\n")
	}
	lines = append(lines, st.muted.Render("REQUEST  ZONE  PROVIDER/MODEL  STATUS  FAILURE  TOKENS  DURATION"))
	for index, request := range m.requests {
		row := fmt.Sprintf("%s  %s  %s/%s  %d  %s  %d/%d  %dms",
			request.RequestID, request.Zone, request.Provider, request.Model,
			request.StatusCode, failureLabel(request.FailureClass),
			request.InputTokens, request.OutputTokens, request.DurationMs)
		lines = append(lines, m.renderItem(st, index, row))
	}
	return strings.Join(lines, "\n")
}

func (m Model) renderCooldowns(st styles) string {
	lines := []string{st.heading.Render("Cooldowns")}
	if len(m.doctor.ActiveCooldowns) == 0 {
		return strings.Join(append(lines, st.muted.Render("No active cooldowns.")), "\n")
	}
	lines = append(lines, st.muted.Render("ZONE  PROVIDER  MODEL  KIND  REASON  UNTIL"))
	for index, cooldown := range m.doctor.ActiveCooldowns {
		row := fmt.Sprintf("%s  %s  %s  %s  %s  %s",
			cooldown.Zone, cooldown.Provider, cooldownModel(cooldown), cooldown.Kind,
			cooldown.Reason, formatTime(cooldown.Until))
		lines = append(lines, m.renderItem(st, index, row))
	}
	return strings.Join(lines, "\n")
}

func (m Model) renderDoctor(st styles) string {
	lines := []string{
		st.heading.Render("Doctor"),
		"Healthy: " + yesNo(m.doctor.Healthy),
	}
	if len(m.doctor.Checks) == 0 {
		return strings.Join(append(lines, st.muted.Render("No doctor checks.")), "\n")
	}
	lines = append(lines, st.muted.Render("CHECK  STATUS  DETAIL"))
	for index, check := range m.doctor.Checks {
		row := fmt.Sprintf("%s  %s  %s", check.Name, check.Status, check.Detail)
		lines = append(lines, m.renderItem(st, index, row))
	}
	return strings.Join(lines, "\n")
}

func (m Model) renderEvents(st styles) string {
	connection := "disconnected"
	if m.eventsConnected {
		connection = "connected"
	}
	lines := []string{
		st.heading.Render("Events"),
		"Connection: " + connection,
	}
	if len(m.events) == 0 {
		return strings.Join(append(lines, st.muted.Render("No events yet.")), "\n")
	}
	lines = append(lines, st.muted.Render("TIME  ZONE  PROVIDER/MODEL  STATUS  FAILURE  DURATION"))
	for index, event := range m.orderedEvents() {
		row := fmt.Sprintf("%s  %s  %s/%s  %d  %s  %dms",
			formatTime(event.Timestamp), event.Zone, event.Provider, event.Model,
			event.StatusCode, failureLabel(event.FailureClass), event.DurationMs)
		lines = append(lines, m.renderItem(st, index, row))
	}
	return strings.Join(lines, "\n")
}

func (m Model) renderItem(st styles, index int, row string) string {
	if index == m.cursor {
		return st.selected.Render("> " + row)
	}
	return st.normal.Render("  " + row)
}

func (m Model) orderedEvents() []llmdomain.RequestEvent {
	ordered := make([]llmdomain.RequestEvent, len(m.events))
	for index, event := range m.events {
		ordered[len(m.events)-1-index] = event
	}
	return ordered
}

func viewName(view viewID) string {
	names := [...]string{"Status", "Providers", "Models", "Requests", "Cooldowns", "Doctor", "Events"}
	return names[view]
}

func stateLabel(enabled bool) string {
	if enabled {
		return "enabled"
	}
	return "disabled"
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

func failureLabel(class llmdomain.FailureClass) string {
	if class == "" {
		return "-"
	}
	return string(class)
}

func cooldownModel(cooldown llmdomain.Cooldown) string {
	if cooldown.ModelID == "" {
		return "*"
	}
	return cooldown.ModelID
}

func formatTime(ts time.Time) string {
	return ts.UTC().Format(time.RFC3339)
}
