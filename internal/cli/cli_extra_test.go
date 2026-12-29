package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSeedDemoDatasets_AndTokenRekeyErrorPaths(t *testing.T) {
	dir := t.TempDir()
	archivePath := filepath.Join(dir, "mail-archive.db")
	if code := SeedDemoDatasets(dir, archivePath); code != 0 {
		t.Fatalf("SeedDemoDatasets exit = %d, want 0", code)
	}
	for _, name := range []string{"shire-library.json", "gondor-library.json", "lincoln-library.json"} {
		if _, err := os.Stat(filepath.Join(dir, "sample", "datasets", name)); err != nil {
			t.Fatalf("missing demo dataset %s: %v", name, err)
		}
	}

	// TokenRekey validation errors.
	if code := TokenRekey("", "old", "new"); code != 1 {
		t.Fatalf("empty path = %d, want 1", code)
	}
	if code := TokenRekey(filepath.Join(dir, "t.json"), "", "new"); code != 1 {
		t.Fatalf("empty current pass = %d, want 1", code)
	}
	if code := TokenRekey(filepath.Join(dir, "t.json"), "old", "  "); code != 1 {
		t.Fatalf("empty new pass = %d, want 1", code)
	}
	// Corrupt token file -> exit 1.
	badTok := filepath.Join(dir, "bad-tokens.json")
	if err := os.WriteFile(badTok, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := TokenRekey(badTok, "old", "new"); code != 1 {
		t.Fatalf("corrupt token file = %d, want 1", code)
	}
}
