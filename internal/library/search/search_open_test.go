package search

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/fudomunro/aegis/internal/shared"
)

func TestSearchIndex_OpenGuardsAndSyncRefutation(t *testing.T) {
	// Empty path -> disabled nil index.
	dis, err := Open("")
	if err != nil || dis != nil || dis.Enabled() || dis.Path() != "" {
		t.Fatalf("Open(\"\") = (%v, %v, enabled=%v, path=%q)", dis, err, dis.Enabled(), dis.Path())
	}
	if err := dis.Close(); err != nil {
		t.Fatalf("nil Close: %v", err)
	}
	if err := dis.Upsert("tracks", "", nil); err == nil {
		t.Fatal("disabled Upsert must error")
	}
	if err := dis.Sync("tracks", "", nil, nil); err == nil {
		t.Fatal("disabled Sync must error")
	}

	// Invalid parent path -> error.
	fileParent := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileParent, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(filepath.Join(fileParent, "search.db")); err == nil {
		t.Fatal("expected error when parent is a regular file")
	}

	// Real index: Upsert + Sync refutation keeps degraded source rows and drops complete absent rows.
	idx, err := Open(filepath.Join(t.TempDir(), "nested", "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if err := idx.Upsert("", "", nil); err == nil {
		t.Fatal("empty kind Upsert must error")
	}
	if err := idx.Sync("", "", nil, nil); err == nil {
		t.Fatal("empty kind Sync must error")
	}
	// Seed two docs: doc-both (spotify + degraded-svc) and doc-old (spotify only).
	if err := idx.Upsert("tracks", "ds1", []shared.SearchDocument{
		{ItemID: "doc-both", Title: "Keep Me", Body: "keep body", Services: []string{"spotify", "degraded-svc"}, Payload: []byte(`{}`)},
		{ItemID: "doc-old", Title: "Drop Me", Body: "drop body", Services: []string{"spotify"}, Payload: []byte(`{}`)},
		{ItemID: "", Title: "Ignored empty ID"},
	}); err != nil {
		t.Fatal(err)
	}
	// Sync where spotify completed (so doc-old is refuted & dropped), degraded-svc did NOT complete (so doc-both is kept & retains degraded-svc!).
	if err := idx.Sync("tracks", "ds1", nil, []string{"spotify"}); err != nil {
		t.Fatal(err)
	}
	res, err := idx.Search(shared.SearchQuery{Kind: "tracks", Dataset: "ds1", Q: "keep", Limit: 10})
	if err != nil || len(res.Docs) != 1 || res.Docs[0].ItemID != "doc-both" {
		t.Fatalf("after Sync keep = (%+v, %v), want doc-both", res, err)
	}
	resOld, err := idx.Search(shared.SearchQuery{Kind: "tracks", Dataset: "ds1", Q: "drop", Limit: 10})
	if err != nil || len(resOld.Docs) != 0 {
		t.Fatalf("after Sync drop = (%+v, %v), want 0", resOld, err)
	}
}
