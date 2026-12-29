package shared

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAtomicWriteFile_ReplacesContents(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "atomic.json")
	if err := AtomicWriteFile(path, []byte(`{"a":1}`+"\n"), 0o644); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := AtomicWriteFile(path, []byte(`{"a":2}`+"\n"), 0o644); err != nil {
		t.Fatalf("second write: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"a":2}`+"\n" {
		t.Fatalf("content = %q", data)
	}
	// No leftover temp files.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "atomic.json" {
			t.Fatalf("unexpected leftover %q", e.Name())
		}
	}
}

func TestAtomicWriteFile_CreatesParentDir(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "deep", "cfg.json")
	if err := AtomicWriteFile(path, []byte("ok\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "ok\n" {
		t.Fatalf("content = %q", data)
	}
}

func TestAtomicWriteFile_PermsAndErrorPaths(t *testing.T) {
	dir := t.TempDir()
	secretPath := filepath.Join(dir, "secret.json")
	if err := AtomicWriteFile(secretPath, []byte("top-secret\n"), 0o600); err != nil {
		t.Fatalf("0600 write: %v", err)
	}
	info, err := os.Stat(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("perm = %o, want 600", info.Mode().Perm())
	}

	// Parent path is an existing regular file -> MkdirAll fails.
	blockedParent := filepath.Join(secretPath, "child.json")
	if err := AtomicWriteFile(blockedParent, []byte("x"), 0o600); err == nil {
		t.Fatal("expected error when parent is a regular file")
	}

	// Target path is an existing directory -> Rename fails and leaves no temp files behind.
	targetDir := filepath.Join(dir, "already-a-dir")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := AtomicWriteFile(targetDir, []byte("x"), 0o600); err == nil {
		t.Fatal("expected error when target is a directory")
	}
}
