package cli

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/fudomunro/aegis/internal/connectors"
)

func TestImportTakeoutCLI_ValidationAndHappyPath(t *testing.T) {
	// 1. Empty archive path fails immediately.
	if code := ImportTakeout("  ", "", "", 10); code != 1 {
		t.Fatalf("empty archivePath exit = %d, want 1", code)
	}
	// 2. Nonexistent/corrupt archive path (directory) fails open with exit 1.
	dir := t.TempDir()
	if code := ImportTakeout(dir, filepath.Join(dir, "copies.db"), dir, 10); code != 1 {
		t.Fatalf("bad archive path exit = %d, want 1", code)
	}
	// 3. Nonexistent takeout export path returns exit 1 when ingest errors with 0 stored/listed.
	archivePath := filepath.Join(dir, "mail-archive.db")
	copiesPath := filepath.Join(dir, "copies.db")
	if code := ImportTakeout(archivePath, copiesPath, filepath.Join(dir, "missing-mbox"), 0); code != 1 {
		t.Fatalf("missing takeout path exit = %d, want 1", code)
	}
	// 4. Valid mbox import succeeds and records takeout snapshot in copy ledger.
	mboxPath := filepath.Join(dir, "Mail.mbox")
	mbox := "From a@example.com Mon Jun  1 10:00:00 2026\r\nFrom: a@example.com\r\nTo: b@example.com\r\nSubject: Hello\r\nMessage-ID: <h1@example.com>\r\nDate: Mon, 01 Jun 2026 10:00:00 +0000\r\n\r\nBody\r\n\n"
	if err := os.WriteFile(mboxPath, []byte(mbox), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := ImportTakeout(archivePath, copiesPath, mboxPath, 0); code != 0 {
		t.Fatalf("valid takeout import exit = %d, want 0", code)
	}
	// Disabled copy ledger ("") still imports cleanly.
	archive2 := filepath.Join(dir, "mail-archive-2.db")
	if code := ImportTakeout(archive2, "", mboxPath, 5); code != 0 {
		t.Fatalf("takeout import without copy ledger exit = %d, want 0", code)
	}
}

type fakeImportOutcome struct {
	failed bool
}

func (f fakeImportOutcome) LogAttrs() []any { return []any{"stored", 1} }
func (f fakeImportOutcome) Failed() bool    { return f.failed }
func (f fakeImportOutcome) Summary() string { return "1 stored" }

type fakeImportAdmin struct {
	out connectors.ImportOutcome
	err error
}

func (f fakeImportAdmin) admin() connectors.ImportAdmin {
	return connectors.ImportAdmin{
		Import: func(string) (connectors.ImportOutcome, error) {
			return f.out, f.err
		},
	}
}

type fakeImportStore struct {
	enabled  bool
	adminVal connectors.ImportAdmin
}

func (s *fakeImportStore) Path() string                   { return "/tmp/fake.db" }
func (s *fakeImportStore) Enabled() bool                 { return s.enabled }
func (s *fakeImportStore) Close() error                  { return nil }
func (s *fakeImportStore) Admin() connectors.ImportAdmin { return s.adminVal }

func TestImportLocalStoreCLI_GuardsAndOutcomes(t *testing.T) {
	// 1. Empty store path -> 1.
	if code := ImportLocalStore(connectors.LocalImportStoreSpec{Stem: "demo"}, "  ", "/tmp/in"); code != 1 {
		t.Fatalf("empty storePath = %d, want 1", code)
	}
	// 2. Open error -> 1.
	openErrSpec := connectors.LocalImportStoreSpec{
		Stem: "demo",
		Open: func(string) (connectors.ImportStore, error) { return nil, errors.New("open boom") },
	}
	if code := ImportLocalStore(openErrSpec, "/tmp/a.db", "/tmp/in"); code != 1 {
		t.Fatalf("open err = %d, want 1", code)
	}
	// 3. Disabled store -> 1.
	disSpec := connectors.LocalImportStoreSpec{
		Stem: "demo",
		Open: func(string) (connectors.ImportStore, error) { return &fakeImportStore{enabled: false}, nil },
	}
	if code := ImportLocalStore(disSpec, "/tmp/a.db", "/tmp/in"); code != 1 {
		t.Fatalf("disabled store = %d, want 1", code)
	}
	// 4. Import error -> 1.
	impErrSpec := connectors.LocalImportStoreSpec{
		Stem: "demo",
		Open: func(string) (connectors.ImportStore, error) {
			return &fakeImportStore{enabled: true, adminVal: fakeImportAdmin{err: errors.New("import boom")}.admin()}, nil
		},
	}
	if code := ImportLocalStore(impErrSpec, "/tmp/a.db", "/tmp/in"); code != 1 {
		t.Fatalf("import err = %d, want 1", code)
	}
	// 5. Failed import outcome -> 1; happy import outcome -> 0.
	failOutSpec := connectors.LocalImportStoreSpec{
		Stem: "demo",
		Open: func(string) (connectors.ImportStore, error) {
			return &fakeImportStore{enabled: true, adminVal: fakeImportAdmin{out: fakeImportOutcome{failed: true}}.admin()}, nil
		},
	}
	if code := ImportLocalStore(failOutSpec, "/tmp/a.db", "/tmp/in"); code != 1 {
		t.Fatalf("failed outcome = %d, want 1", code)
	}
	okOutSpec := connectors.LocalImportStoreSpec{
		Stem: "demo",
		Open: func(string) (connectors.ImportStore, error) {
			return &fakeImportStore{enabled: true, adminVal: fakeImportAdmin{out: fakeImportOutcome{failed: false}}.admin()}, nil
		},
	}
	if code := ImportLocalStore(okOutSpec, "/tmp/a.db", "/tmp/in"); code != 0 {
		t.Fatalf("ok outcome = %d, want 0", code)
	}
	// 6. Real quicken store with valid QIF export succeeds end-to-end.
	quickenSpec, ok := connectors.LocalImportStoreSpecFor("quicken")
	if !ok {
		t.Fatal("quicken local import store spec missing")
	}
	dir := t.TempDir()
	exportPath := filepath.Join(dir, "quicken.qif")
	qif := "!Type:Bank\nD03/05/2024\nT-45.67\nPAmazon.com\nLGroceries\n^\n"
	if err := os.WriteFile(exportPath, []byte(qif), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := ImportLocalStore(quickenSpec, filepath.Join(dir, "quicken.db"), exportPath); code != 0 {
		t.Fatalf("real quicken import exit = %d, want 0", code)
	}
}
