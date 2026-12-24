package secret

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// ReadKeyFile reads a 32-byte key from path. The file must be a regular file
// with no group or other permission bits set and must not escape its parent
// directory through symlinks.
func ReadKeyFile(path string) ([]byte, error) {
	root, name, err := openKeyRoot(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(name)
	if err != nil {
		return nil, fmt.Errorf("secret: open key file %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	if err := validateKeyFile(f, path); err != nil {
		return nil, err
	}
	return readKeyBytes(f, path)
}

func openKeyRoot(path string) (*os.Root, string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, "", fmt.Errorf("secret: resolve key file %q: %w", path, err)
	}
	root, err := os.OpenRoot(filepath.Dir(abs))
	if err != nil {
		return nil, "", fmt.Errorf("secret: open key file directory for %q: %w", path, err)
	}
	return root, filepath.Base(abs), nil
}

func validateKeyFile(f *os.File, path string) error {
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("secret: stat key file %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("secret: key file %q is not a regular file", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("secret: key file %q has mode %04o, want owner-only permissions (0600)", path, info.Mode().Perm())
	}
	return nil
}

func readKeyBytes(r io.Reader, path string) ([]byte, error) {
	key, err := io.ReadAll(io.LimitReader(r, KeySize+1))
	if err != nil {
		return nil, fmt.Errorf("secret: read key file %q: %w", path, err)
	}
	if len(key) != KeySize {
		return nil, fmt.Errorf("secret: key file %q has %d bytes, want %d", path, len(key), KeySize)
	}
	return key, nil
}
