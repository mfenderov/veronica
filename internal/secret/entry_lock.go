package secret

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
)

// EntryLocker is implemented by KeyStore backends whose underlying entry can
// be shared by multiple databases or processes, such as the OS keychain.
type EntryLocker interface {
	// EntryLockPath returns the path of a cross-process lock file protecting
	// first-time initialization of the shared keystore entry.
	EntryLockPath() (string, error)
}

var _ EntryLocker = (*keyringStore)(nil)

func sharedEntryLockPath(service string) (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("secret: resolve cache directory: %w", err)
	}
	dir := filepath.Join(base, "veronica", "locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("secret: create lock directory: %w", err)
	}
	sum := sha256.Sum256([]byte(service + "\x00" + kekEntryName))
	return filepath.Join(dir, hex.EncodeToString(sum[:])+".lock"), nil
}

func (s *keyringStore) EntryLockPath() (string, error) {
	return sharedEntryLockPath(s.service)
}
