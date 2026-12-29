package scopes

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/fudomunro/aegis/internal/core/policy"
)

func writeDataScopes(t *testing.T, scopes []Scope) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "data_scopes.json")
	raw, err := json.Marshal(file{Version: fileVersion, DataScopes: scopes})
	if err != nil {
		t.Fatalf("marshal scopes: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write scopes: %v", err)
	}
	return path
}

func TestNewStore_MissingFile(t *testing.T) {
	s, err := NewStore(filepath.Join(t.TempDir(), "missing.json"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := s.FindByAPIKey("nope"); got != nil {
		t.Fatalf("expected nil scope, got %#v", got)
	}
}

func TestNewStore_LoadAndResolve(t *testing.T) {
	path := writeDataScopes(t, []Scope{
		{ID: "shire", Name: "Shire", Dataset: "shire", APIKey: "YOUR_SHIRE_KEY", ReadOnly: true},
		{ID: "gondor", Dataset: "gondor", APIKey: "YOUR_GONDOR_KEY"},
		{ID: "off", Dataset: "x", APIKey: "YOUR_OFF_KEY", Disabled: true},
	})
	s, err := NewStore(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	sc := s.FindByAPIKey("YOUR_SHIRE_KEY")
	if sc == nil || sc.ID != "shire" || sc.Dataset != "shire" || !sc.ReadOnly {
		t.Fatalf("shire scope = %#v", sc)
	}
	if sc.APIKey != "" {
		t.Fatalf("plaintext key retained in memory: %q", sc.APIKey)
	}
	if s.FindByAPIKey("YOUR_OFF_KEY") != nil {
		t.Fatal("disabled scope must not authenticate")
	}
	if s.FindByAPIKey("wrong") != nil {
		t.Fatal("unknown key must not authenticate")
	}
	if s.Get("gondor") == nil || s.Get("missing") != nil {
		t.Fatal("Get by id failed")
	}
	if len(s.All()) != 3 {
		t.Fatalf("All() = %d scopes", len(s.All()))
	}
}

func TestStore_ReloadValidationAndCRUD(t *testing.T) {
	// Empty path rejected.
	if _, err := NewStore(""); err == nil {
		t.Fatal("expected empty path error")
	}

	// Corrupt JSON rejected.
	dir := t.TempDir()
	badPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badPath, []byte(`{bad`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(badPath); err == nil {
		t.Fatal("expected corrupt JSON error")
	}

	// Unsupported version rejected.
	badVer := filepath.Join(dir, "bad-ver.json")
	if err := os.WriteFile(badVer, []byte(`{"version":99,"data_scopes":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(badVer); err == nil {
		t.Fatal("expected unsupported version error")
	}

	// Missing scope ID rejected.
	missingID := filepath.Join(dir, "missing-id.json")
	if err := os.WriteFile(missingID, []byte(`{"version":2,"data_scopes":[{"id":"","api_key_hash":"abc"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(missingID); err == nil {
		t.Fatal("expected missing id error")
	}

	// Invalid grants rejected.
	badGrants := filepath.Join(dir, "bad-grants.json")
	if err := os.WriteFile(badGrants, []byte(`{"version":2,"data_scopes":[{"id":"s1","api_key_hash":"abc","grants":{"tracks":{"default":"bogus"}}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(badGrants); err == nil {
		t.Fatal("expected invalid grants error")
	}

	// Missing key/hash rejected.
	noKey := filepath.Join(dir, "no-key.json")
	if err := os.WriteFile(noKey, []byte(`{"version":2,"data_scopes":[{"id":"s1"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(noKey); err == nil {
		t.Fatal("expected missing key error")
	}

	// Duplicate ID and duplicate hash rejected.
	dupID := writeDataScopes(t, []Scope{
		{ID: "s1", APIKey: "k1"},
		{ID: "s1", APIKey: "k2"},
	})
	if _, err := NewStore(dupID); err == nil {
		t.Fatal("expected duplicate scope id error")
	}
	dupKey := writeDataScopes(t, []Scope{
		{ID: "s1", APIKey: "same-key"},
		{ID: "s2", APIKey: "same-key"},
	})
	if _, err := NewStore(dupKey); err == nil {
		t.Fatal("expected duplicate api_key error")
	}

	// CRUD lifecycle: Create, View, Update, Rotate + validation errors.
	store, err := NewStore(filepath.Join(dir, "live.json"))
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	if _, ok := store.View("missing"); ok {
		t.Fatal("View missing should return false")
	}
	if _, _, err := store.Create(CreateRequest{ID: ""}); err == nil {
		t.Fatal("expected empty id rejected")
	}
	if _, _, err := store.Create(CreateRequest{ID: "bad id"}); err == nil {
		t.Fatal("expected invalid id rejected")
	}
	if _, _, err := store.Create(CreateRequest{ID: "s1", Grants: policy.DataGrants{"tracks": {Default: "bogus"}}}); err == nil {
		t.Fatal("expected invalid grants rejected")
	}
	view, tok, err := store.Create(CreateRequest{
		ID: "alice", Name: "Alice", Dataset: "alice-ds", ReadOnly: true,
		Grants: policy.DataGrants{"contacts": {Default: "read"}},
	})
	if err != nil || view.ID != "alice" || tok == "" || view.APIKeyHint == "" {
		t.Fatalf("Create = (%+v, %q, %v)", view, tok, err)
	}
	if _, _, err := store.Create(CreateRequest{ID: "alice"}); err == nil {
		t.Fatal("expected duplicate Create rejected")
	}
	if got, ok := store.View("alice"); !ok || got.Name != "Alice" || got.Dataset != "alice-ds" {
		t.Fatalf("View = (%+v, %v)", got, ok)
	}
	// Update valid + errors.
	newName := "Alice B"
	dis := true
	if upd, err := store.Update("alice", UpdateRequest{Name: &newName, Disabled: &dis}); err != nil || upd.Name != "Alice B" || !upd.Disabled {
		t.Fatalf("Update = (%+v, %v)", upd, err)
	}
	if _, err := store.Update("missing", UpdateRequest{Name: &newName}); err == nil {
		t.Fatal("expected Update missing error")
	}
	badG := policy.DataGrants{"tracks": {Default: "bogus"}}
	if _, err := store.Update("alice", UpdateRequest{Grants: &badG}); err == nil {
		t.Fatal("expected Update invalid grants error")
	}
	// Re-enable and Rotate invalidates old token, activates new token.
	en := false
	if _, err := store.Update("alice", UpdateRequest{Disabled: &en}); err != nil {
		t.Fatal(err)
	}
	rotView, newTok, err := store.Rotate("alice")
	if err != nil || newTok == "" || rotView.ID != "alice" {
		t.Fatalf("Rotate = (%+v, %q, %v)", rotView, newTok, err)
	}
	if store.FindByAPIKey(tok) != nil {
		t.Fatal("old invite token must stop authenticating after Rotate")
	}
	if store.FindByAPIKey(newTok) == nil {
		t.Fatal("new invite token must authenticate after Rotate")
	}
	if _, _, err := store.Rotate("missing"); err == nil {
		t.Fatal("expected Rotate missing error")
	}
}
