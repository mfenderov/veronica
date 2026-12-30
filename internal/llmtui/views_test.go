package llmtui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func assertContains(t *testing.T, rendered, want string) {
	t.Helper()
	if !strings.Contains(rendered, want) {
		t.Fatalf("View() missing %q:\n%s", want, rendered)
	}
}

func TestTabSwitchingAndRendering(t *testing.T) {
	t.Parallel()

	m := loadedFixtureModel(t)

	statusView := m.View()
	for _, want := range []string{
		"Veronica LLM",
		"[Status]",
		"Providers",
		"Models",
		"Requests",
		"Cooldowns",
		"Doctor",
		"Events",
		"Version: 1.2.3",
		"LLM: veronica-llm",
		"Keystore: file",
		"DB: sqlite",
		"Log write failures: 7",
		"Providers: 2",
		"Models: 2",
		"Active cooldowns: 2",
		"Active zone tokens: 4",
	} {
		assertContains(t, statusView, want)
	}

	expectations := []struct {
		key    rune
		view   viewID
		active string
		wants  []string
	}{
		{
			key: '2', view: viewProviders, active: "[Providers]",
			wants: []string{"provider-1", "anthropic", "default", "enabled", "provider-2", "copilot", "eu", "disabled"},
		},
		{
			key: '3', view: viewModels, active: "[Models]",
			wants: []string{"provider-1", "model-a", "Model Alpha", "default", "enabled", "provider-2", "model-b", "Model Beta", "eu", "disabled"},
		},
		{
			key: '4', view: viewRequests, active: "[Requests]",
			wants: []string{"req-abc", "default", "provider-1/model-a", "200", "rate_limit", "10/20", "450ms"},
		},
		{
			key: '5', view: viewCooldowns, active: "[Cooldowns]",
			wants: []string{
				"default", "provider-1", "model-a", "rate_limit", "429 quota", "2026-12-24T11:00:00Z",
				"eu", "provider-2", "*", "restricted_hold", "policy hold", "2026-12-24T12:30:00Z",
			},
		},
		{
			key: '6', view: viewDoctor, active: "[Doctor]",
			wants: []string{"Healthy: yes", "config", "ok", "loaded", "db", "warn", "slow"},
		},
		{
			key: '7', view: viewEvents, active: "[Events]",
			wants: []string{
				"Connection: connected",
				"2026-12-24T10:00:02Z", "eu", "provider-2/model-b", "429", "rate_limit", "480ms",
				"2026-12-24T10:00:01Z", "default", "provider-1/model-a", "200", "450ms",
			},
		},
		{
			key: '1', view: viewStatus, active: "[Status]",
			wants: []string{"Version: 1.2.3"},
		},
	}
	for _, tc := range expectations {
		m, _ = pressRune(t, m, tc.key)
		if m.view != tc.view {
			t.Fatalf("key %q view = %v, want %v", string(tc.key), m.view, tc.view)
		}
		rendered := m.View()
		assertContains(t, rendered, tc.active)
		for _, want := range tc.wants {
			assertContains(t, rendered, want)
		}
		if strings.Contains(rendered, "digest-secret") {
			t.Fatalf("view %v rendered a cooldown token digest:\n%s", tc.view, rendered)
		}
	}

	m, _ = pressRune(t, m, '7')
	eventsView := m.View()
	newest := strings.Index(eventsView, "2026-12-24T10:00:02Z")
	older := strings.Index(eventsView, "2026-12-24T10:00:01Z")
	if newest < 0 || older < 0 || newest > older {
		t.Fatalf("Events view not ordered newest first:\n%s", eventsView)
	}

	m, _ = pressRune(t, m, '1')
	for i := 1; i <= int(viewCount); i++ {
		m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyTab})
		want := viewID(i % int(viewCount))
		if m.view != want {
			t.Fatalf("tab %d view = %v, want %v", i, m.view, want)
		}
		if !strings.Contains(m.View(), "["+viewName(want)+"]") {
			t.Fatalf("tab %d View() missing active view %q", i, viewName(want))
		}
	}

	m, _ = pressRune(t, m, '1')
	for i := 1; i <= int(viewCount); i++ {
		m, _ = apply(t, m, tea.KeyMsg{Type: tea.KeyShiftTab})
		want := viewID((int(viewCount) - i%int(viewCount)) % int(viewCount))
		if m.view != want {
			t.Fatalf("shift+tab %d view = %v, want %v", i, m.view, want)
		}
	}

	m, _ = pressRune(t, m, '1')
	for _, key := range []rune{'0', '8', 'x', 'z'} {
		next, cmd := pressRune(t, m, key)
		if cmd != nil || next.view != viewStatus {
			t.Fatalf("key %q changed view to %v with cmd %v, want no-op", string(key), next.view, cmd != nil)
		}
		m = next
	}

	t.Run("empty states", func(t *testing.T) {
		empty := newTestModel(t, &fakeRead{}, &fakeControl{}, &fakeEvents{})
		empty, _ = pressRune(t, empty, '1')
		statusView := empty.View()
		assertContains(t, statusView, "Version: ")
		assertContains(t, statusView, "Log write failures: 0")

		checks := []struct {
			key   rune
			wants []string
		}{
			{'2', []string{"No providers."}},
			{'3', []string{"No models."}},
			{'4', []string{"No requests."}},
			{'5', []string{"No active cooldowns."}},
			{'6', []string{"No doctor checks.", "Healthy: no"}},
			{'7', []string{"No events yet.", "Connection: disconnected"}},
		}
		for _, tc := range checks {
			empty, _ = pressRune(t, empty, tc.key)
			rendered := empty.View()
			for _, want := range tc.wants {
				assertContains(t, rendered, want)
			}
		}

		footer := empty.View()
		for _, want := range []string{"q quit", "tab", "t toggle", "c clear", "r refresh"} {
			assertContains(t, footer, want)
		}
	})
}

func TestViewSafeAtZeroSize(t *testing.T) {
	t.Parallel()

	m := loadedFixtureModel(t)
	u, cmd := m.Update(tea.WindowSizeMsg{Width: 0, Height: 0})
	if cmd != nil {
		t.Fatal("WindowSizeMsg returned a command")
	}
	m, ok := u.(Model)
	if !ok {
		t.Fatalf("WindowSizeMsg returned %T, want Model", u)
	}
	for key := '1'; key <= '7'; key++ {
		m, _ = pressRune(t, m, key)
		if strings.TrimSpace(m.View()) == "" {
			t.Fatalf("View() for key %q is empty at zero size", string(key))
		}
	}

	var zero Model
	if strings.TrimSpace(zero.View()) == "" {
		t.Fatal("zero Model View() is empty")
	}
}
