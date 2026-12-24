package llmcli

import (
	"io"
	"log/slog"

	"github.com/mfenderov/veronica/internal/secret"
)

// ConfigureLogging installs a process-wide JSON slog handler that redacts
// credential attributes.
func ConfigureLogging(w io.Writer) {
	slog.SetDefault(slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{ReplaceAttr: secret.RedactAttr})))
}
