package secret

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadKeyFileValid(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "kek.bin")
	if err := os.WriteFile(path, make([]byte, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := ReadKeyFile(path)
	if err != nil || len(key) != 32 {
		t.Fatalf("ReadKeyFile = len %d, err %v; want 32 nil", len(key), err)
	}
}

func TestReadKeyFileRejectsSymlinkEscape(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	target := filepath.Join(outside, "outside.bin")
	if err := os.WriteFile(target, make([]byte, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	link := filepath.Join(dir, "kek.bin")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadKeyFile(link); err == nil {
		t.Fatal("expected error for symlink escaping root")
	}
}

func TestReadKeyFileRejectsLooseMode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "kek.bin")
	if err := os.WriteFile(path, make([]byte, 32), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadKeyFile(path); err == nil {
		t.Fatal("expected error for 0644 key file")
	}
}

func TestReadKeyFileRejectsWrongLength(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, n := range []int{0, 31, 33} {
		path := filepath.Join(dir, "kek.bin")
		if err := os.WriteFile(path, make([]byte, n), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadKeyFile(path); err == nil {
			t.Fatalf("ReadKeyFile accepted %d-byte key", n)
		}
	}
}

func TestReadKeyFileRejectsNonRegular(t *testing.T) {
	t.Parallel()
	if _, err := ReadKeyFile(t.TempDir()); err == nil {
		t.Fatal("expected error for directory key path")
	}
}

func TestReadKeyFileMissing(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "missing.bin")
	if _, err := ReadKeyFile(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadKeyFile missing = %v, want fs.ErrNotExist", err)
	}
}

func TestReadKeyFileMissingParentDirectory(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "missing-dir", "kek.bin")
	if _, err := ReadKeyFile(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadKeyFile missing parent = %v, want fs.ErrNotExist", err)
	}
}

func TestReadKeyFileRelativePath(t *testing.T) {
	dir := t.TempDir()
	key := bytes.Repeat([]byte{7}, 32)
	if err := os.WriteFile(filepath.Join(dir, "kek.bin"), key, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	got, err := ReadKeyFile("kek.bin")
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("ReadKeyFile relative = %x, %v; want original key", got, err)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("read boom") }

func TestReadKeyBytesReadError(t *testing.T) {
	t.Parallel()
	if _, err := readKeyBytes(failingReader{}, "kek.bin"); err == nil || !strings.Contains(err.Error(), "read boom") {
		t.Fatalf("readKeyBytes error = %v, want wrapped read failure", err)
	}
}

var _ io.Reader = failingReader{}
