package llmcli

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/mfenderov/veronica/internal/llmconfig"
	"github.com/mfenderov/veronica/internal/osutil"
)

const (
	controlTokenFilename = "control.token"
	controlTokenPrefix   = "ct_"
	controlTokenBytes    = 32
	controlTokenMode     = 0o600
	configDirMode        = 0o700
)

var errControlTokenMissing = errors.New("control token not found: start veronica-llm serve or set VERONICA_GATEWAY_TOKEN")

func controlTokenPath(paths Paths) string {
	return filepath.Join(paths.ConfigDir, controlTokenFilename)
}

// prepareControlToken resolves the control API token in memory. For loopback
// binds without a gateway token it also returns an idempotent commit function
// that installs the token file atomically.
func prepareControlToken(paths Paths, loopback bool, gatewayToken string) (string, func() error, error) {
	if gatewayToken != "" {
		return gatewayToken, nil, nil
	}
	if !loopback {
		return "", nil, errors.New("control API requires gateway token on non-loopback bind")
	}
	if existing, err := readControlTokenFile(controlTokenPath(paths)); err == nil {
		return existing, idempotentControlTokenCommit(paths, existing), nil
	}
	token, err := generateControlToken()
	if err != nil {
		return "", nil, err
	}
	return token, idempotentControlTokenCommit(paths, token), nil
}

func idempotentControlTokenCommit(paths Paths, token string) func() error {
	var once sync.Once
	var commitErr error
	return func() error {
		once.Do(func() {
			commitErr = writeControlToken(paths, token)
		})
		return commitErr
	}
}

func generateControlToken() (string, error) {
	buf := make([]byte, controlTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate control token: %w", err)
	}
	return controlTokenPrefix + hex.EncodeToString(buf), nil
}

func writeControlToken(paths Paths, token string) error {
	if err := os.MkdirAll(paths.ConfigDir, configDirMode); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	tmp, err := os.CreateTemp(paths.ConfigDir, ".control-token-*")
	if err != nil {
		return fmt.Errorf("create control token file: %w", err)
	}
	tmpPath := tmp.Name()
	if err := writeTempControlToken(tmp, token); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write control token file: %w", err)
	}
	target := controlTokenPath(paths)
	if err := os.Rename(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("install control token file: %w", err)
	}
	if err := os.Chmod(target, controlTokenMode); err != nil {
		return fmt.Errorf("chmod control token file: %w", err)
	}
	return nil
}

func writeTempControlToken(tmp *os.File, token string) (err error) {
	defer func() {
		if closeErr := tmp.Close(); err == nil {
			err = closeErr
		}
	}()
	if err := tmp.Chmod(controlTokenMode); err != nil {
		return err
	}
	if _, err := tmp.WriteString(token + "\n"); err != nil {
		return err
	}
	return tmp.Sync()
}

func loadControlToken(opts globalOptions, cfg *llmconfig.Config) (string, error) {
	if token := strings.TrimSpace(os.Getenv(osutil.GatewayTokenEnv)); token != "" {
		return token, nil
	}
	if cfg.Server.GatewayTokenFile != "" {
		return osutil.LoadGatewayToken(cfg.Server.GatewayTokenFile)
	}
	paths, err := resolvePaths(opts)
	if err != nil {
		return "", err
	}
	return readControlTokenFile(controlTokenPath(paths))
}

func readControlTokenFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", errControlTokenMissing
	}
	if err != nil {
		return "", fmt.Errorf("read control token file: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", errControlTokenMissing
	}
	return token, nil
}

func mountControl(engineHandler, controlHandler http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/control/v1/", controlHandler)
	mux.Handle("/", engineHandler)
	return mux
}
