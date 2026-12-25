package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
)

const testBackupKey = "test-key-0123456789abcdef"

func TestBackupEncryptionRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app_2026-01-01.sql.gz.age")
	want := bytes.Repeat([]byte("SECRET ROW\n"), 20000) // spans several age chunks
	w, err := createBackup(path, testBackupKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(want); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	raw, _ := os.ReadFile(path)
	if bytes.Contains(raw, []byte("SECRET")) {
		t.Fatal("plaintext in encrypted backup")
	}
	r, err := openBackup(path, testBackupKey)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("round trip: %d bytes, err %v", len(got), err)
	}

	for _, key := range []string{"", "wrong-key-0123456789abcdef"} {
		if _, err := openBackup(path, key); err == nil {
			t.Errorf("opened with key %q", key)
		}
	}

	// A truncated file must be an error, not a short restore.
	os.WriteFile(path, raw[:len(raw)-100], 0600)
	r2, err := openBackup(path, testBackupKey)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if _, err := io.ReadAll(r2); err == nil {
		t.Error("truncated backup read without error")
	}
}

func TestCreateBackup_ShortKeyWritesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.sql.gz.age")
	if _, err := createBackup(path, "short"); err == nil {
		t.Fatal("short key accepted")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("file created despite the bad key")
	}
}

func TestBackupFiles_MixedPlainAndEncrypted(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"app_2026-01-01.sql.gz", "app_2026-01-02.sql.gz.age", "app_2026-01-03.sql.gz.age", "app_2026-01-04.sql.gz.age.part"} {
		os.WriteFile(filepath.Join(dir, n), []byte("plain"), 0600)
	}
	pruneBackups(dir, "app", ".sql.gz", 2)
	files := backupFiles(dir, "app", ".sql.gz")
	if len(files) != 2 || filepath.Base(files[1]) != "app_2026-01-03.sql.gz.age" {
		t.Fatalf("after prune: %v", files)
	}

	plain := filepath.Join(dir, "app_2025-01-01.sql.gz")
	os.WriteFile(plain, []byte("plain"), 0600)
	r, err := openBackup(plain, testBackupKey) // made before encryption was enabled
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got, _ := io.ReadAll(r); string(got) != "plain" {
		t.Errorf("got %q", got)
	}
}
