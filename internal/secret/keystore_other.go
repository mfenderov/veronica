//go:build !darwin && !linux

package secret

import (
	"fmt"
	"runtime"
)

func newOSKeyStore(_ KeyStoreConfig) (KeyStore, error) {
	return nil, fmt.Errorf("%w: OS keystore is not supported on %s; use --key-file", ErrKeyStoreUnavailable, runtime.GOOS)
}
