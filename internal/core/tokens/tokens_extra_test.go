package tokens

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNewStoreWithIterations_ValidationAndCorruptFiles(t *testing.T) {
	// Non-positive iterations rejected.
	if _, err := NewStoreWithIterations(filepath.Join(t.TempDir(), "t.json"), "pw", 0); err == nil {
		t.Fatal("expected error for 0 iterations")
	}
	if _, err := NewStoreWithIterations(filepath.Join(t.TempDir(), "t.json"), "pw", -5); err == nil {
		t.Fatal("expected error for negative iterations")
	}

	// Custom iteration count persists and reloads cleanly.
	path := filepath.Join(t.TempDir(), "custom.json")
	ts, err := NewStoreWithIterations(path, "pw", 2048)
	if err != nil {
		t.Fatalf("NewStoreWithIterations(2048): %v", err)
	}
	if ts.KDFIterations() != 2048 {
		t.Fatalf("KDFIterations = %d, want 2048", ts.KDFIterations())
	}
	if err := ts.Save("spotify", &OAuthToken{AccessToken: "tok"}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewStoreWithIterations(path, "pw", 2048)
	if err != nil || reloaded.Get("spotify") == nil {
		t.Fatalf("reload custom iterations = (%v, %v)", reloaded, err)
	}

	// Corrupt JSON and unsupported version token files fail cleanly.
	badJSON := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(badJSON, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStoreWithIterations(badJSON, "pw", 1000); err == nil {
		t.Fatal("expected corrupt token JSON error")
	}
	badVer := filepath.Join(t.TempDir(), "badver.json")
	if err := os.WriteFile(badVer, []byte(`{"version":99,"tokens":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStoreWithIterations(badVer, "pw", 1000); err == nil {
		t.Fatal("expected unsupported token version error")
	}
}
