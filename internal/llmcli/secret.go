package llmcli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/llmstore"
	"github.com/mfenderov/veronica/internal/secret"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

const keystoreProbeKey = "kek"

const secretSetFlagError = "secret set parses no flags; provide the secret on stdin"

func newSecretCmd(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secret",
		Short: "Manage encrypted secrets in the local state database",
	}
	cmd.AddCommand(
		newSecretSetCmd(opts),
		newSecretListCmd(opts),
		newSecretDeleteCmd(opts),
		newSecretResetDBCmd(opts),
	)
	return cmd
}

func newSecretSetCmd(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "set <provider> <key_name>",
		Short: "Store an encrypted secret (reads the value from stdin)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSecretSet(cmd, *opts, args[0], args[1])
		},
	}
	cmd.SetFlagErrorFunc(func(*cobra.Command, error) error {
		return errors.New(secretSetFlagError)
	})
	return cmd
}

func newSecretListCmd(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List stored secret metadata",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSecretList(cmd, *opts)
		},
	}
}

func newSecretDeleteCmd(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "delete <provider> <key_name>",
		Short: "Delete a stored secret",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSecretDelete(cmd, *opts, args[0], args[1])
		},
	}
}

func newSecretResetDBCmd(opts *globalOptions) *cobra.Command {
	var confirmDelete bool
	cmd := &cobra.Command{
		Use:   "reset-db",
		Short: "Back up and recreate the encrypted state database",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !confirmDelete {
				return errors.New("refusing to reset without --confirm-delete")
			}
			if err := runSecretResetDB(cmd, *opts); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), `database reset; re-enter secrets with "veronica-llm secret set"`)
			return nil
		},
	}
	cmd.Flags().BoolVar(&confirmDelete, "confirm-delete", false, "confirm backing up and deleting the existing database")
	return cmd
}

func runSecretSet(cmd *cobra.Command, opts globalOptions, provider, keyName string) error {
	plaintext, err := readStdinSecret(cmd)
	if err != nil {
		return err
	}
	defer clear(plaintext)
	store, err := openStore(cmd.Context(), opts)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	if err := store.PutSecret(cmd.Context(), provider, keyName, plaintext); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "stored secret %s/%s\n", provider, keyName)
	return nil
}

func readStdinSecret(cmd *cobra.Command) ([]byte, error) {
	in := cmd.InOrStdin()
	fd, isTTY := terminalFD(in)
	if isTTY {
		fmt.Fprint(cmd.ErrOrStderr(), "Enter secret value: ")
	}
	value, err := readSecret(in, isTTY, fd)
	if isTTY {
		fmt.Fprint(cmd.ErrOrStderr(), "\n")
	}
	return value, err
}

func readSecret(in io.Reader, isTTY bool, fd int) ([]byte, error) {
	var raw []byte
	var err error
	if isTTY {
		raw, err = term.ReadPassword(fd)
	} else {
		raw, err = io.ReadAll(in)
	}
	if err != nil {
		return nil, fmt.Errorf("read secret: %w", err)
	}
	value := bytes.TrimRight(raw, "\r\n")
	if len(value) == 0 {
		return nil, errors.New("secret value is empty")
	}
	return value, nil
}

func terminalFD(in io.Reader) (int, bool) {
	f, ok := in.(*os.File)
	if !ok {
		return 0, false
	}
	fd := int(f.Fd())
	return fd, term.IsTerminal(fd)
}

func runSecretList(cmd *cobra.Command, opts globalOptions) error {
	store, err := openStore(cmd.Context(), opts)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	secrets, err := store.ListSecrets(cmd.Context())
	if err != nil {
		return err
	}
	writeSecretTable(cmd.OutOrStdout(), secrets)
	return nil
}

func writeSecretTable(w io.Writer, secrets []llmdomain.SecretMetadata) {
	if len(secrets) == 0 {
		fmt.Fprintln(w, "no secrets")
		return
	}
	fmt.Fprintln(w, "PROVIDER\tKEY_NAME\tUPDATED_AT")
	for _, meta := range secrets {
		fmt.Fprintf(w, "%s\t%s\t%s\n", meta.Provider, meta.KeyName, meta.UpdatedAt.UTC().Format(time.RFC3339))
	}
}

func runSecretDelete(cmd *cobra.Command, opts globalOptions, provider, keyName string) error {
	store, err := openStore(cmd.Context(), opts)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	if err := store.DeleteSecret(cmd.Context(), provider, keyName); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "deleted secret %s/%s\n", provider, keyName)
	return nil
}

func runSecretResetDB(cmd *cobra.Command, opts globalOptions) error {
	paths, err := resolvePaths(opts)
	if err != nil {
		return err
	}
	ks, err := newKeyStore(opts)
	if err != nil {
		return err
	}
	if err := preflightKeyStore(cmd.Context(), opts, ks); err != nil {
		return err
	}
	return resetDatabase(cmd.Context(), paths.DB, ks)
}

func resetDatabase(ctx context.Context, dbPath string, ks secret.KeyStore) error {
	lock, err := acquireExclusiveWorkerLock(dbPath + workerLockSuffix)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	freshPath, err := prepareFreshDatabase(ctx, dbPath, ks)
	if err != nil {
		return err
	}
	if err := installFreshDatabase(dbPath, freshPath); err != nil {
		_ = removeDatabaseFiles(freshPath)
		return err
	}
	return removeDatabaseFiles(freshPath)
}

func prepareFreshDatabase(ctx context.Context, dbPath string, ks secret.KeyStore) (string, error) {
	freshPath := dbPath + ".fresh"
	if err := removeFreshFiles(freshPath); err != nil {
		return "", err
	}
	if err := createFreshDatabase(ctx, freshPath, ks); err != nil {
		_ = removeDatabaseFiles(freshPath)
		return "", err
	}
	return freshPath, nil
}

func createFreshDatabase(ctx context.Context, path string, ks secret.KeyStore) error {
	store, err := llmstore.Open(ctx, llmstore.Options{Path: path, KeyStore: ks})
	if err != nil {
		return fmt.Errorf("create fresh database %s: %w", path, err)
	}
	if err := store.Close(); err != nil {
		return fmt.Errorf("close fresh database %s: %w", path, err)
	}
	return nil
}

func installFreshDatabase(dbPath, freshPath string) error {
	if err := backupDatabase(dbPath); err != nil {
		return err
	}
	if err := removeDatabaseFiles(dbPath); err != nil {
		return err
	}
	if err := os.Rename(freshPath, dbPath); err != nil {
		return fmt.Errorf("reset-db: install fresh database: %w", err)
	}
	return nil
}

func preflightKeyStore(ctx context.Context, opts globalOptions, ks secret.KeyStore) error {
	if usesKeyFile(opts) {
		return validateKeyFileKey(opts.keyFile)
	}
	return probeOSKeyStore(ctx, ks)
}

func validateKeyFileKey(path string) error {
	key, err := secret.ReadKeyFile(path)
	if err != nil {
		return fmt.Errorf("preflight keystore: %w", err)
	}
	clear(key)
	return nil
}

func probeOSKeyStore(ctx context.Context, ks secret.KeyStore) error {
	key, err := ks.Get(ctx, keystoreProbeKey)
	if errors.Is(err, secret.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("preflight keystore: %w", err)
	}
	defer clear(key)
	if len(key) != secret.KeySize {
		return fmt.Errorf("preflight keystore: %s key is %d bytes, want %d", keystoreProbeKey, len(key), secret.KeySize)
	}
	return nil
}

func usesKeyFile(opts globalOptions) bool {
	return opts.keyFile != "" || secret.Backend(opts.keystore) == secret.BackendKeyFile
}

func backupDatabase(dbPath string) error {
	backedUp, err := backupFile(dbPath, dbPath+".bak")
	if err != nil || !backedUp {
		return err
	}
	return backupWAL(dbPath)
}

func backupWAL(dbPath string) error {
	backedUp, err := backupFile(dbPath+"-wal", dbPath+".bak-wal")
	if err != nil {
		return err
	}
	if backedUp {
		return nil
	}
	return removeIfExists(dbPath + ".bak-wal")
}

func backupFile(srcPath, dstPath string) (bool, error) {
	src, err := os.Open(srcPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reset-db: open %s: %w", srcPath, err)
	}
	defer func() { _ = src.Close() }()
	if err := copyAtomic(src, dstPath); err != nil {
		return false, err
	}
	return true, nil
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reset-db: remove %s: %w", path, err)
	}
	return nil
}

func copyAtomic(src io.Reader, dstPath string) error {
	tmpPath, err := createBackupTemp(src, filepath.Dir(dstPath))
	if err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("reset-db: chmod backup: %w", err)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("reset-db: replace backup: %w", err)
	}
	return nil
}

func createBackupTemp(src io.Reader, dir string) (string, error) {
	tmp, err := os.CreateTemp(dir, ".llm-db-backup-*")
	if err != nil {
		return "", fmt.Errorf("reset-db: create backup temp file: %w", err)
	}
	name := tmp.Name()
	if err := writeAndSync(tmp, src); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return "", fmt.Errorf("reset-db: close backup: %w", err)
	}
	return name, nil
}

func writeAndSync(tmp *os.File, src io.Reader) error {
	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("reset-db: copy database to backup: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("reset-db: sync backup: %w", err)
	}
	return nil
}

func removeDatabaseFiles(dbPath string) error {
	for _, path := range databaseFiles(dbPath) {
		if err := removeIfExists(path); err != nil {
			return err
		}
	}
	return nil
}

func removeFreshFiles(freshPath string) error {
	for _, path := range databaseFiles(freshPath) {
		if err := removeFreshFile(path); err != nil {
			return err
		}
	}
	return nil
}

func removeFreshFile(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reset-db: inspect %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("reset-db: %s is not a regular file", path)
	}
	return removeIfExists(path)
}

func databaseFiles(dbPath string) []string {
	return []string{dbPath, dbPath + "-wal", dbPath + "-shm", dbPath + "-journal"}
}
