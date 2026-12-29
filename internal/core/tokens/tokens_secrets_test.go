package tokens

import (
	"path/filepath"
	"testing"
)

func TestTokenStore_SecretKeysAndPersistenceError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens.json")
	ts, err := newTestTokenStore(path, "pass-123")
	if err != nil {
		t.Fatal(err)
	}
	if keys := ts.SecretKeys(); len(keys) != 0 {
		t.Fatalf("empty SecretKeys = %v, want empty", keys)
	}
	if err := ts.SetSecret("immich:api_key", "secret-val"); err != nil {
		t.Fatal(err)
	}
	if err := ts.SetSecret("ynab:token", "secret-val-2"); err != nil {
		t.Fatal(err)
	}
	if keys := ts.SecretKeys(); len(keys) != 2 {
		t.Fatalf("SecretKeys = %v, want 2 keys", keys)
	}
	if err := ts.DeleteSecret("ynab:token"); err != nil {
		t.Fatal(err)
	}
	if keys := ts.SecretKeys(); len(keys) != 1 || keys[0] != "immich:api_key" {
		t.Fatalf("SecretKeys after delete = %v, want [immich:api_key]", keys)
	}
}
