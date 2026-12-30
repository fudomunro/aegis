package coverage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/shared"
)

func TestStore_EmptyPathInMemoryAndDisabledNil(t *testing.T) {
	var nilStore *Store
	if nilStore.Path() != "" || nilStore.ListGapStates() == nil || nilStore.RecentCheckIns(5) != nil {
		t.Fatal("nil store should fail open on reads")
	}
	if _, ok := nilStore.GetGapState("x"); ok {
		t.Fatal("nil store GetGapState should be false")
	}
	if _, ok := nilStore.LastCheckIn(); ok {
		t.Fatal("nil store LastCheckIn should be false")
	}
	if _, err := nilStore.SetGapState("x", shared.CoverageGapState{}); err == nil {
		t.Fatal("nil store write should error")
	}
	if _, err := nilStore.RecordTicket(nil); err == nil {
		t.Fatal("nil store RecordTicket should error")
	}
	if _, err := nilStore.AppendCheckIn(shared.CoverageCheckInRecord{}); err == nil {
		t.Fatal("nil store AppendCheckIn should error")
	}

	st, err := NewStore("")
	if err != nil {
		t.Fatalf("NewStore empty path: %v", err)
	}
	if st.Path() != "" {
		t.Fatalf("Path = %q, want empty", st.Path())
	}
	got, err := st.DismissGap("setup-gap:google-calendar", shared.CoverageGapState{Title: "Connect Google Calendar"})
	if err != nil || got.Status != shared.CoverageStatusDismissed {
		t.Fatalf("DismissGap = %+v, err=%v", got, err)
	}
	reopened, err := st.ReopenGap("setup-gap:google-calendar")
	if err != nil || reopened.Status != shared.CoverageStatusOpen {
		t.Fatalf("ReopenGap = %+v, err=%v", reopened, err)
	}
}

func TestStore_PersistReloadAndLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "coverage.json")
	st, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	fixed := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return fixed }

	if _, err := st.SetGapState("", shared.CoverageGapState{}); err == nil {
		t.Fatal("expected error on empty gap id")
	}
	if _, err := st.SetGapState("bad", shared.CoverageGapState{Status: "bogus"}); err == nil {
		t.Fatal("expected error on invalid status")
	}

	// Add support gap, queue it, record a ticket, verify reopen guard.
	id := shared.CoverageGapID(shared.CoverageGapSupport, "", "apple-notes", "", "")
	added, err := st.AddSupportGap(id, shared.CoverageGapState{
		Kind:          "apple-notes",
		Title:         "Add Apple Notes import for alice@example.com",
		ProposedScope: "Capture notes at /Users/alice/Notes",
	})
	if err != nil {
		t.Fatalf("AddSupportGap: %v", err)
	}
	if added.Status != shared.CoverageStatusWanted {
		t.Fatalf("status = %q, want wanted", added.Status)
	}
	if strings.Contains(added.Title, "alice@example.com") || strings.Contains(added.ProposedScope, "/Users/alice") {
		t.Fatalf("SetGapState must scrub free text: %+v", added)
	}

	queued, err := st.QueueGap(id, shared.CoverageGapState{})
	if err != nil || queued.Status != shared.CoverageStatusQueued {
		t.Fatalf("QueueGap = %+v, err=%v", queued, err)
	}

	n, err := st.RecordTicket([]shared.CoverageTicketUpdate{
		{GapID: id, TicketNumber: 501, TicketURL: "https://github.com/fudomunro/aegis/issues/501"},
		{Signature: "coverage|connector-field|google|contacts.handles", TicketNumber: 502, TicketURL: "https://github.com/fudomunro/aegis/issues/502"},
		{GapID: "", Signature: "", TicketNumber: 0},
	})
	if err != nil || n != 2 {
		t.Fatalf("RecordTicket = %d, err=%v", n, err)
	}
	if _, err := st.ReopenGap(id); err == nil {
		t.Fatal("reopen of ticketed gap should fail")
	}

	// Append check-ins including cap (>50).
	for i := 0; i < maxCheckIns+5; i++ {
		if _, err := st.AppendCheckIn(shared.CoverageCheckInRecord{
			Complete: i%2 == 0,
			Response: "missing data item",
			Parser:   shared.CoverageParserDeclaredRegistry,
		}); err != nil {
			t.Fatalf("AppendCheckIn(%d): %v", i, err)
		}
	}

	// File mode must be 0600.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat coverage.json: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 0600", info.Mode().Perm())
	}

	// Reload from disk and verify persistence.
	reloaded, err := NewStore(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(reloaded.RecentCheckIns(0)) != maxCheckIns {
		t.Fatalf("checkins len = %d, want %d", len(reloaded.RecentCheckIns(0)), maxCheckIns)
	}
	if last, ok := reloaded.LastCheckIn(); !ok || last.IsZero() {
		t.Fatalf("LastCheckIn = %v, ok=%v", last, ok)
	}
	got, ok := reloaded.GetGapState(id)
	if !ok || got.Status != shared.CoverageStatusTicketed || got.TicketNumber != 501 {
		t.Fatalf("reloaded gap = %+v, ok=%v", got, ok)
	}
	fieldID := gapIDFromSignature("coverage|connector-field|google|contacts.handles")
	gotField, ok := reloaded.GetGapState(fieldID)
	if !ok || gotField.TicketNumber != 502 {
		t.Fatalf("reloaded field gap (%s) = %+v, ok=%v", fieldID, gotField, ok)
	}

	// Corrupt file and bad version must fail load.
	badPath := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(badPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(badPath); err == nil {
		t.Fatal("expected parse error for corrupt coverage.json")
	}
	badVerPath := filepath.Join(t.TempDir(), "ver.json")
	if err := os.WriteFile(badVerPath, []byte(`{"version":99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(badVerPath); err == nil {
		t.Fatal("expected version error")
	}
}

func TestStore_PersistFailureRollsBack(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "coverage.json")
	st, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	// Replace the file path with a directory so AtomicWriteFile fails on persist.
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DismissGap("g1", shared.CoverageGapState{Title: "t"}); err == nil {
		t.Fatal("expected persist error when path is a directory")
	}
	if _, ok := st.GetGapState("g1"); ok {
		t.Fatal("failed persist must roll back in-memory state")
	}
	if _, err := st.AppendCheckIn(shared.CoverageCheckInRecord{Response: "hi"}); err == nil {
		t.Fatal("expected AppendCheckIn persist error")
	}
	if _, ok := st.LastCheckIn(); ok {
		t.Fatal("failed AppendCheckIn must roll back LastCheckIn")
	}
	// Also exercise rollback of existing gap on failed persist.
	st2, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st2.DismissGap("g1", shared.CoverageGapState{Title: "orig"})
	st2.path = path
	if _, err := st2.AddSupportGap("g1", shared.CoverageGapState{Kind: "k"}); err == nil {
		t.Fatal("expected AddSupportGap persist error")
	}
	got, _ := st2.GetGapState("g1")
	if got.Kind != "" {
		t.Fatalf("failed AddSupportGap must roll back existing entry, got %+v", got)
	}
	if _, err := st2.RecordTicket([]shared.CoverageTicketUpdate{{GapID: "g1", TicketNumber: 1}}); err == nil {
		t.Fatal("expected RecordTicket persist error")
	}
	got, _ = st2.GetGapState("g1")
	if got.TicketNumber != 0 {
		t.Fatalf("failed RecordTicket must roll back, got %+v", got)
	}
	if _, err := st.ReopenGap("missing"); err == nil {
		t.Fatal("expected ReopenGap missing error")
	}
	if _, err := st.ReopenGap(""); err == nil {
		t.Fatal("expected ReopenGap empty error")
	}
	if _, err := st.QueueGap("", shared.CoverageGapState{}); err == nil {
		t.Fatal("expected QueueGap empty error")
	}
	if _, err := st.AddSupportGap("", shared.CoverageGapState{}); err == nil {
		t.Fatal("expected AddSupportGap empty error")
	}
	if n, err := st2.RecordTicket(nil); err != nil || n != 0 {
		t.Fatalf("empty RecordTicket = %d, %v", n, err)
	}
}

func TestWriteCoverageBundle_ScrubsAndPermissions(t *testing.T) {
	if _, err := WriteCoverageBundle("", shared.CoverageBundle{}); err == nil {
		t.Fatal("expected error on empty dataDir")
	}
	dir := t.TempDir()
	now := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
	bundle := shared.CoverageBundle{
		CapturedAt: now,
		Version:    "dev",
		Commit:     "abc1234",
		QueuedWorkItems: []shared.CoverageBundleGap{
			{
				Signature: "coverage|new-connector|example|notes",
				Priority:  shared.CoveragePriorityP1,
				Source:    shared.CoverageSourceUserCheckIn,
				Title:     "Add notes capture for bob@example.com from /Users/bob/notes",
				Summary:   "Captured with Bearer secret999",
				WorkItem: &shared.CoverageWorkItem{
					Signature:     "coverage|new-connector|example|notes",
					Title:         "Add notes capture for bob@example.com",
					WorkKind:      shared.CoverageWorkNewConnector,
					ProposedScope: "Read ~/notes folder",
				},
			},
		},
		DismissedSigs: []string{"b", "a", "a", ""},
	}
	path, err := WriteCoverageBundle(dir, bundle)
	if err != nil {
		t.Fatalf("WriteCoverageBundle: %v", err)
	}
	if !strings.HasSuffix(path, "coverage-20261230T150000Z.json") {
		t.Fatalf("unexpected path %q", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat bundle: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("bundle mode = %o, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read bundle: %v", err)
	}
	text := string(raw)
	for _, leaked := range []string{"bob@example.com", "/Users/bob", "secret999", "~/notes"} {
		if strings.Contains(text, leaked) {
			t.Fatalf("bundle leaked %q:\n%s", leaked, text)
		}
	}
}
