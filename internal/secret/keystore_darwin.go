//go:build darwin

package secret

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"lds.li/keychain"
)

type keychainPasswordStore interface {
	Get(account string) ([]byte, error)
	Set(account string, password []byte) error
	Delete(account string) error
}

type darwinKeychainStore struct {
	store       keychainPasswordStore
	service     string
	defaultName string
}

func newOSKeyStore(cfg KeyStoreConfig) (KeyStore, error) {
	if cfg.Backend == BackendSecurityCLI {
		return newKeyringStore(goKeyringClient{}, cfg, 0), nil
	}
	return newDarwinDefaultKeyStore(cfg)
}

func newDarwinDefaultKeyStore(cfg KeyStoreConfig) (KeyStore, error) {
	if cfg.Backend == BackendSecretService {
		return nil, fmt.Errorf("secret: %w: secret-service backend is unsupported on darwin; use keychain, security-cli, or --key-file", ErrKeyStoreUnavailable)
	}
	return newDarwinKeychainStore(cfg)
}

func newDarwinKeychainStore(cfg KeyStoreConfig) (KeyStore, error) {
	store, err := keychain.NewPasswordStore(keychain.PasswordStoreOptions{Service: cfg.Service})
	if err != nil {
		return nil, fmt.Errorf("secret: open keychain for service %q: %w", cfg.Service, err)
	}
	return &darwinKeychainStore{store: store, service: cfg.Service, defaultName: cfg.Name}, nil
}

var _ EntryLocker = (*darwinKeychainStore)(nil)

func (s *darwinKeychainStore) EntryLockPath() (string, error) {
	return sharedEntryLockPath(s.service)
}

func (s *darwinKeychainStore) Get(_ context.Context, name string) ([]byte, error) {
	account := resolveName(s.defaultName, name)
	data, err := s.store.Get(account)
	if err != nil {
		return nil, keychainGetError(account, err)
	}
	return bytes.Clone(data), nil
}

func keychainGetError(account string, err error) error {
	if errors.Is(err, keychain.ErrItemNotFound) {
		return fmt.Errorf("%w: %s", ErrKeyNotFound, account)
	}
	return fmt.Errorf("secret: keychain get %q: %w", account, err)
}

func (s *darwinKeychainStore) Set(_ context.Context, name string, value []byte) error {
	account := resolveName(s.defaultName, name)
	if err := s.store.Set(account, value); err != nil {
		return fmt.Errorf("secret: keychain set %q: %w", account, err)
	}
	return nil
}

func (s *darwinKeychainStore) Delete(_ context.Context, name string) error {
	account := resolveName(s.defaultName, name)
	return keychainDeleteError(account, s.store.Delete(account))
}

func keychainDeleteError(account string, err error) error {
	if errors.Is(err, keychain.ErrItemNotFound) {
		return nil
	}
	return keychainWrappedError(account, "delete", err)
}

func keychainWrappedError(account, op string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("secret: keychain %s %q: %w", op, account, err)
}
