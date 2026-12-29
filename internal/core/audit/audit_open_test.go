package audit

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAuditOpen_DisabledDefaultRetentionAndErrors(t *testing.T) {
	// Empty path -> disabled log.
	dis, err := Open("", 0)
	if err != nil || dis.Enabled() {
		t.Fatalf("Open(\"\") = (%v, %v), want disabled", dis.Enabled(), err)
	}

	// Non-positive retention defaults to DefaultRetentionDays; nested directory created.
	path := filepath.Join(t.TempDir(), "nested", "dir", "audit.db")
	lg, err := Open(path, 0)
	if err != nil {
		t.Fatalf("Open nested: %v", err)
	}
	defer lg.Close()
	if !lg.Enabled() || lg.Retention() != time.Duration(DefaultRetentionDays)*24*time.Hour {
		t.Fatalf("log = (enabled=%v, retention=%v)", lg.Enabled(), lg.Retention())
	}

	// Invalid path (existing regular file as parent dir) returns error.
	fileParent := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileParent, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(filepath.Join(fileParent, "audit.db"), 7); err == nil {
		t.Fatal("expected error when parent is a regular file")
	}
}
