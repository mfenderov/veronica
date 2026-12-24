//go:build linux

package secret

import (
	"fmt"
	"os"
	"slices"
	"time"
)

const keyringCallTimeout = 60 * time.Second

func newOSKeyStore(cfg KeyStoreConfig) (KeyStore, error) {
	if err := linuxBackendError(cfg.Backend); err != nil {
		return nil, err
	}
	return newLinuxKeyringStore(cfg)
}

func linuxBackendError(backend Backend) error {
	if slices.Contains([]Backend{BackendAuto, BackendSecretService}, backend) {
		return nil
	}
	return fmt.Errorf("secret: %w: backend %q is unsupported on linux; use secret-service or --key-file", ErrKeyStoreUnavailable, backend)
}

func newLinuxKeyringStore(cfg KeyStoreConfig) (KeyStore, error) {
	if err := sessionBusError(); err != nil {
		return nil, err
	}
	return newKeyringStore(goKeyringClient{}, cfg, keyringCallTimeout), nil
}

func sessionBusError() error {
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		return fmt.Errorf("%w: no D-Bus session bus (DBUS_SESSION_BUS_ADDRESS is unset); run inside a graphical or user systemd session or pass --key-file", ErrKeyStoreUnavailable)
	}
	return nil
}
