package storage_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/buggregator/server/v2/internal/storage"
)

// TestAttachmentStore_StaysInsideBaseDir: a key that leads outside the base
// directory is refused by Store, Get and GetReader (GHSA-8xg8-mx97-mj26).
func TestAttachmentStore_StaysInsideBaseDir(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "attachments")
	store := storage.NewAttachmentStore("filesystem", dir)

	secret := filepath.Join(root, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	bad := []string{
		"event-1/../../canary.txt",
		"../canary.txt",
		"event-1/../..",
		"..",
		".",
		"",
		filepath.Join(root, "abs-canary.txt"),
	}
	for _, key := range bad {
		if err := store.Store(key, []byte("pwned")); err == nil {
			t.Errorf("Store(%q) succeeded, want refusal", key)
		}
	}
	for _, name := range []string{"canary.txt", "abs-canary.txt"} {
		if _, err := os.Stat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s written outside the base dir (stat err %v)", name, err)
		}
	}

	for _, key := range []string{"../secret.txt", "event-1/../../secret.txt", secret} {
		if data, err := store.Get(key); err == nil {
			t.Errorf("Get(%q) read %q, want refusal", key, data)
		}
		if rc, err := store.GetReader(key); err == nil {
			rc.Close()
			t.Errorf("GetReader(%q) opened a file, want refusal", key)
		}
	}
}

// TestAttachmentStore_LegacyAndNewKeys: keys stored before the fix
// ({event}/{filename}) and new ones ({event}/{attachment uuid}) both read back.
func TestAttachmentStore_LegacyAndNewKeys(t *testing.T) {
	dir := t.TempDir()
	store := storage.NewAttachmentStore("filesystem", dir)

	legacy := filepath.Join(dir, "event-1", "report v2.pdf")
	if err := os.MkdirAll(filepath.Dir(legacy), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.Store("event-1/0b7d3c1e-att", []byte("new")); err != nil {
		t.Fatal(err)
	}

	for key, want := range map[string]string{"event-1/report v2.pdf": "old", "event-1/0b7d3c1e-att": "new"} {
		data, err := store.Get(key)
		if err != nil || string(data) != want {
			t.Errorf("Get(%q) = %q, %v; want %q", key, data, err, want)
		}
		rc, err := store.GetReader(key)
		if err != nil {
			t.Errorf("GetReader(%q): %v", key, err)
			continue
		}
		data, _ = io.ReadAll(rc)
		rc.Close()
		if string(data) != want {
			t.Errorf("GetReader(%q) = %q, want %q", key, data, want)
		}
	}
}
