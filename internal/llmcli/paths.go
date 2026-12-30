// Package llmcli implements the command-line interface for veronica-llm.
package llmcli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Paths holds the filesystem locations used by veronica-llm.
type Paths struct {
	ConfigDir string
	LLMConfig string
	DB        string
	PID       string
}

// DefaultPaths returns the default veronica-llm paths under ~/.config/veronica.
func DefaultPaths() (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, fmt.Errorf("llmcli: resolve home directory: %w", err)
	}
	return PathsForDir(filepath.Join(home, ".config", "veronica"))
}

// PathsForDir returns the veronica-llm paths rooted at dir.
func PathsForDir(dir string) (Paths, error) {
	if strings.TrimSpace(dir) == "" {
		return Paths{}, errors.New("llmcli: config directory is required")
	}
	cleanDir := filepath.Clean(dir)
	return Paths{
		ConfigDir: cleanDir,
		LLMConfig: filepath.Join(cleanDir, "llm.yaml"),
		DB:        filepath.Join(cleanDir, "llm.db"),
		PID:       filepath.Join(cleanDir, "veronica-llm.pid"),
	}, nil
}
