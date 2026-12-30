package secret

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
)

// KeyStore stores the 32-byte master KEK outside the SQLite database.
type KeyStore interface {
	Get(ctx context.Context, name string) ([]byte, error)
	Set(ctx context.Context, name string, value []byte) error
	Delete(ctx context.Context, name string) error
}

var (
	// ErrKeyNotFound reports that the requested key is absent.
	ErrKeyNotFound = errors.New("secret: key not found")
	// ErrKeyStoreUnavailable reports that the configured keystore cannot be used.
	ErrKeyStoreUnavailable = errors.New("secret: keystore unavailable")
)

// Backend selects the OS keystore implementation.
type Backend string

// Supported keystore backends.
const (
	BackendAuto          Backend = ""
	BackendKeychain      Backend = "keychain"
	BackendSecurityCLI   Backend = "security-cli"
	BackendSecretService Backend = "secret-service"
	BackendKeyFile       Backend = "key-file"
)

const (
	defaultService = "com.mfenderov.veronica.llm"
	defaultName    = "kek"
	kekEntryName   = "kek"
)

// KeyStoreConfig configures NewKeyStore.
type KeyStoreConfig struct {
	Backend Backend
	Service string
	Name    string
	KeyFile string
}

// NewKeyStore selects a KeyStore backend: a read-only key file, an in-memory
// store under tests, or the platform-native keystore.
func NewKeyStore(cfg KeyStoreConfig) (KeyStore, error) {
	cfg = cfg.withDefaults()
	if !cfg.Backend.valid() {
		return nil, fmt.Errorf("secret: unknown keystore backend %q", cfg.Backend)
	}
	if cfg.KeyFile != "" || cfg.Backend == BackendKeyFile {
		return &keyFileStore{path: cfg.KeyFile}, nil
	}
	if testing.Testing() {
		return newMemoryKeyStore(cfg.Name), nil
	}
	return newOSKeyStore(cfg)
}

func (cfg KeyStoreConfig) withDefaults() KeyStoreConfig {
	if cfg.Service == "" {
		cfg.Service = defaultService
	}
	if cfg.Name == "" {
		cfg.Name = defaultName
	}
	return cfg
}

func (b Backend) valid() bool {
	switch b {
	case BackendAuto, BackendKeychain, BackendSecurityCLI, BackendSecretService, BackendKeyFile:
		return true
	}
	return false
}

func resolveName(defaultName, name string) string {
	if name == "" {
		return defaultName
	}
	return name
}

type memoryKeyStore struct {
	mu          sync.Mutex
	data        map[string][]byte
	defaultName string
}

func newMemoryKeyStore(name string) *memoryKeyStore {
	return &memoryKeyStore{data: make(map[string][]byte), defaultName: name}
}

func (s *memoryKeyStore) Get(_ context.Context, name string) ([]byte, error) {
	key := resolveName(s.defaultName, name)
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.data[key]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrKeyNotFound, key)
	}
	return bytes.Clone(value), nil
}

func (s *memoryKeyStore) Set(_ context.Context, name string, value []byte) error {
	key := resolveName(s.defaultName, name)
	cloned := bytes.Clone(value)
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.data[key])
	s.data[key] = cloned
	return nil
}

func (s *memoryKeyStore) Delete(_ context.Context, name string) error {
	key := resolveName(s.defaultName, name)
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.data[key])
	delete(s.data, key)
	return nil
}

type keyFileStore struct {
	path string
}

func (s *keyFileStore) Get(_ context.Context, _ string) ([]byte, error) {
	key, err := ReadKeyFile(s.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: key file %s", ErrKeyNotFound, s.path)
		}
		return nil, err
	}
	return key, nil
}

func (s *keyFileStore) Set(context.Context, string, []byte) error {
	return fmt.Errorf("%w: key-file backend is read-only", ErrKeyStoreUnavailable)
}

func (s *keyFileStore) Delete(context.Context, string) error {
	return fmt.Errorf("%w: key-file backend is read-only", ErrKeyStoreUnavailable)
}

type keyringClient interface {
	Get(service, user string) (string, error)
	Set(service, user, password string) error
	Delete(service, user string) error
}

type goKeyringClient struct{}

func (goKeyringClient) Get(service, user string) (string, error) {
	return keyring.Get(service, user)
}

func (goKeyringClient) Set(service, user, password string) error {
	return keyring.Set(service, user, password)
}

func (goKeyringClient) Delete(service, user string) error {
	return keyring.Delete(service, user)
}

type keyringStore struct {
	client      keyringClient
	service     string
	defaultName string
	callTimeout time.Duration
}

func newKeyringStore(client keyringClient, cfg KeyStoreConfig, timeout time.Duration) *keyringStore {
	return &keyringStore{
		client:      client,
		service:     cfg.Service,
		defaultName: cfg.Name,
		callTimeout: timeout,
	}
}

func (s *keyringStore) Get(ctx context.Context, name string) ([]byte, error) {
	user := resolveName(s.defaultName, name)
	value, err := callKeyring(ctx, s.callTimeout, func() (string, error) {
		return s.client.Get(s.service, user)
	})
	if err != nil {
		if errors.Is(err, keyring.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrKeyNotFound, user)
		}
		return nil, fmt.Errorf("secret: keyring get %q: %w", user, err)
	}
	return []byte(value), nil
}

func (s *keyringStore) Set(ctx context.Context, name string, value []byte) error {
	user := resolveName(s.defaultName, name)
	err := callKeyringVoid(ctx, s.callTimeout, func() error {
		return s.client.Set(s.service, user, string(value))
	})
	if err != nil {
		return fmt.Errorf("secret: keyring set %q: %w", user, err)
	}
	return nil
}

func (s *keyringStore) Delete(ctx context.Context, name string) error {
	user := resolveName(s.defaultName, name)
	err := callKeyringVoid(ctx, s.callTimeout, func() error {
		return s.client.Delete(s.service, user)
	})
	if errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("secret: keyring delete %q: %w", user, err)
	}
	return nil
}

func callKeyringVoid(ctx context.Context, timeout time.Duration, fn func() error) error {
	_, err := callKeyring(ctx, timeout, func() (struct{}, error) {
		return struct{}{}, fn()
	})
	return err
}

// callKeyring runs fn with an optional per-call timeout. go-keyring has no
// context API, so calls run in a goroutine and the buffered result channel lets
// a late return finish without blocking.
func callKeyring[T any](ctx context.Context, timeout time.Duration, fn func() (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if timeout <= 0 {
		return fn()
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := fn()
		done <- result{value: value, err: err}
	}()
	select {
	case res := <-done:
		return res.value, res.err
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}
