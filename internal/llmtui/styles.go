package llmtui

import "github.com/charmbracelet/lipgloss"

// styles is the local Lipgloss palette mirroring internal/tui.
type styles struct {
	title     lipgloss.Style
	tab       lipgloss.Style
	activeTab lipgloss.Style
	heading   lipgloss.Style
	muted     lipgloss.Style
	selected  lipgloss.Style
	normal    lipgloss.Style
	success   lipgloss.Style
	danger    lipgloss.Style
	footer    lipgloss.Style
}

func newStyles() styles {
	primary := lipgloss.Color("#38BDF8")  // Sky blue accent
	success := lipgloss.Color("#34D399")  // Mint green
	danger := lipgloss.Color("#F87171")   // Coral red
	subtle := lipgloss.Color("#94A3B8")   // Light slate
	selectBg := lipgloss.Color("#1E3A5F") // Deep blue highlight
	text := lipgloss.Color("#CBD5E1")     // Body text
	white := lipgloss.Color("#FFFFFF")
	dark := lipgloss.Color("#0F172A")

	return styles{
		title:     lipgloss.NewStyle().Bold(true).Foreground(primary).Padding(0, 1),
		tab:       lipgloss.NewStyle().Foreground(subtle),
		activeTab: lipgloss.NewStyle().Bold(true).Foreground(dark).Background(primary).Padding(0, 1),
		heading:   lipgloss.NewStyle().Bold(true).Foreground(primary),
		muted:     lipgloss.NewStyle().Foreground(subtle),
		selected:  lipgloss.NewStyle().Bold(true).Foreground(white).Background(selectBg),
		normal:    lipgloss.NewStyle().Foreground(text),
		success:   lipgloss.NewStyle().Foreground(success),
		danger:    lipgloss.NewStyle().Foreground(danger),
		footer:    lipgloss.NewStyle().Foreground(subtle).Padding(0, 1),
	}
}
