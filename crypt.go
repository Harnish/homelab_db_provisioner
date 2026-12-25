package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"filippo.io/age"
)

// Encrypted backups are standard age files (passphrase mode), so they can be
// recovered without the provisioner: age -d db_2026-01-01.sql.gz.age | gunzip
const (
	encryptedSuffix = ".age"
	minBackupKeyLen = 20
	// scrypt cost, 2^15 (~32 MB). age's default of 2^18 needs 256 MB per file,
	// too much for a small pod; minBackupKeyLen makes up for it.
	backupScryptWork = 15
)

func checkBackupKey(key string) error {
	if key != "" && len(key) < minBackupKeyLen {
		return fmt.Errorf("backup_encryption_key must be at least %d characters (try: openssl rand -hex 32)", minBackupKeyLen)
	}
	return nil
}

// createBackup opens a backup file for writing, encrypting what is written if
// key is set. Close must succeed for the file to be complete.
func createBackup(path, key string) (io.WriteCloser, error) {
	if err := checkBackupKey(key); err != nil {
		return nil, err // never fall back to writing plaintext
	}
	f, err := createPrivate(path)
	if err != nil {
		return nil, fmt.Errorf("create file: %w", err)
	}
	if key == "" {
		return f, nil
	}
	r, err := age.NewScryptRecipient(key)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("encrypt backup: %w", err)
	}
	r.SetWorkFactor(backupScryptWork)
	w, err := age.Encrypt(f, r)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("encrypt backup: %w", err)
	}
	return &encryptedWriter{w, f}, nil
}

type encryptedWriter struct {
	io.WriteCloser
	f *os.File
}

func (e *encryptedWriter) Close() error {
	return errors.Join(e.WriteCloser.Close(), e.f.Close())
}

// openBackup opens a backup file for reading, decrypting it if its name says
// it is encrypted. Backups from before encryption was enabled still open.
func openBackup(path, key string) (io.ReadCloser, error) {
	encrypted := strings.HasSuffix(path, encryptedSuffix)
	if encrypted && key == "" {
		return nil, fmt.Errorf("%s is encrypted but backup_encryption_key is not set", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open backup: %w", err)
	}
	if !encrypted {
		return f, nil
	}
	id, err := age.NewScryptIdentity(key)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("decrypt backup: %w", err)
	}
	r, err := age.Decrypt(f, id)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("decrypt backup %s (was backup_encryption_key changed?): %w", path, err)
	}
	return struct {
		io.Reader
		io.Closer
	}{r, f}, nil
}

// backupFiles lists a database's backups ending in suffix, encrypted or not,
// oldest first.
func backupFiles(dir, database, suffix string) []string {
	files, _ := filepath.Glob(filepath.Join(dir, database+"_*"+suffix))
	encrypted, _ := filepath.Glob(filepath.Join(dir, database+"_*"+suffix+encryptedSuffix))
	files = append(files, encrypted...)
	sort.Strings(files)
	return files
}
