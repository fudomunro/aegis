package mail

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

func TestArchive_HasMessageDedupWithPendingRollbackAndSearchEdges(t *testing.T) {
	a, err := Open(filepath.Join(t.TempDir(), "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	sink := Sink{A: a}

	// 1. Store a message with Message-ID and one without Message-ID; verify Sink.HasMessage dedup.
	rec1 := Record{
		Service:     "google-gmail",
		ServiceName: "Gmail",
		ID:          "gm-1",
		MessageID:   "<m1@example.com>",
		Subject:     "Quarterly Report",
		FromName:    "Ada Lovelace",
		FromEmail:   "ada@example.com",
		To:          []kinds.Contact{kinds.NewContact("google-gmail", "Gmail", "", "Team", []string{"team@example.com"}, nil)},
		SentAt:      "2026-06-01T10:00:00Z",
		Labels:      []string{"INBOX"},
	}
	if err := a.Upsert(rec1); err != nil {
		t.Fatal(err)
	}
	rec2 := Record{
		Service:     "google-gmail",
		ServiceName: "Gmail",
		ID:          "gm-2",
		Subject:     "No MsgID",
		FromName:    "Bob Smith",
		FromEmail:   "bob@example.com",
		SentAt:      "2026-06-02T10:00:00Z",
	}
	if err := a.Upsert(rec2); err != nil {
		t.Fatal(err)
	}

	// Dedup by Message-ID on same service -> true; different service -> false (cross-service attachment).
	if exists, err := sink.HasMessage("google-gmail", kinds.Message{EntityID: "<M1@example.com>"}); err != nil || !exists {
		t.Fatalf("HasMessage by Message-ID = (%v, %v), want true", exists, err)
	}
	if exists, err := sink.HasMessage("google-takeout", kinds.Message{EntityID: "<m1@example.com>"}); err != nil || exists {
		t.Fatalf("HasMessage cross-service = (%v, %v), want false", exists, err)
	}
	// Dedup by fallback service_msg_id when Message-ID is empty -> true.
	if exists, err := sink.HasMessage("google-gmail", kinds.Message{Sources: []kinds.MessageSource{{Service: "google-gmail", ID: "gm-2"}}}); err != nil || !exists {
		t.Fatalf("HasMessage by service_msg_id = (%v, %v), want true", exists, err)
	}
	if exists, err := sink.HasMessage("google-gmail", kinds.Message{Sources: []kinds.MessageSource{{Service: "google-gmail", ID: "gm-999"}}}); err != nil || exists {
		t.Fatalf("HasMessage missing = (%v, %v), want false", exists, err)
	}

	// 2. withPending rollback & buffer preservation: failed batch leaves a.pending intact and rolls back fn(tx).
	if err := a.Store(Record{Service: "google-gmail", ID: "gm-valid-pending", Subject: "Buffered"}); err != nil {
		t.Fatal(err)
	}
	// Inject an invalid buffered row directly to force upsertRecord error mid-batch.
	a.mu.Lock()
	a.pending = append(a.pending, Record{Service: "", ID: ""})
	pendingBefore := len(a.pending)
	a.mu.Unlock()
	if err := a.Flush(); err == nil {
		t.Fatal("expected Flush error on invalid buffered record")
	}
	a.mu.Lock()
	pendingAfter := len(a.pending)
	// Remove the invalid row so we can also test fn(tx) error rollback.
	a.pending = a.pending[:1]
	a.mu.Unlock()
	if pendingAfter != pendingBefore {
		t.Fatalf("failed Flush must keep buffer intact: before=%d after=%d", pendingBefore, pendingAfter)
	}

	// fn(tx) error rolls back buffered rows (cursor never advances ahead of rows!).
	wantErr := errors.New("cursor write failed")
	if err := a.withPending(func(ex dbtx) error { return wantErr }); !errors.Is(err, wantErr) {
		t.Fatalf("withPending fn error = %v, want %v", err, wantErr)
	}
	if cur, err := a.LoadSyncCursor("google-gmail"); err != nil || cur.PageToken != "" {
		t.Fatalf("cursor must not advance after failed withPending: (%+v, %v)", cur, err)
	}
	// Now let withPending succeed -> clears buffer and commits.
	if err := a.SetMeta(connectors.TakeoutPathMetaKey, "/tmp/t"); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	a.mu.Lock()
	remPending := len(a.pending)
	a.mu.Unlock()
	if remPending != 0 {
		t.Fatalf("pending after commit = %d, want 0", remPending)
	}

	// 3. Search edge cases: limit/offset clamping, from_name partial match, blank label skip,
	// empty-sanitized FTS query, past-the-end offset, and normalizeMailTimeBound layouts.
	resFrom, err := a.Search(SearchQuery{From: "Lovelace", Labels: []string{"  ", "INBOX"}, Limit: 99999, Offset: -5})
	if err != nil || len(resFrom.Messages) != 1 || len(resFrom.Messages[0].Sources) == 0 || resFrom.Messages[0].Sources[0].ID != "gm-1" {
		t.Fatalf("Search by from_name = (%+v, %v), want gm-1", resFrom, err)
	}
	// FTS query consisting only of punctuation sanitizes to empty match -> returns 0 matches cleanly (no SQL error).
	resEmptyFTS, err := a.Search(SearchQuery{Q: "---", Limit: 0, Offset: 999})
	if err != nil || len(resEmptyFTS.Messages) != 0 {
		t.Fatalf("Search empty-sanitized FTS + past-end offset = (%+v, %v)", resEmptyFTS, err)
	}
	// normalizeMailTimeBound supports RFC3339Nano, RFC3339, and falls back on bad string.
	if got := normalizeMailTimeBound("2026-06-01T10:00:00.123456789Z", true); got == "" {
		t.Fatal("RFC3339Nano bound empty")
	}
	if got := normalizeMailTimeBound("2026-06-01T10:00:00Z", false); got == "" {
		t.Fatal("RFC3339 bound empty")
	}
	if got := normalizeMailTimeBound("not-a-date", true); got != "not-a-date" {
		t.Fatalf("invalid bound fallback = %q", got)
	}

	// 4. Status() reports LastSyncAt, LastSyncError, TakeoutPath, and saved cursors.
	if err := a.SaveSyncCursor("google-gmail", shared.MailIngestCursor{PageToken: "tok-2", Done: true, LastSyncAt: "2026-06-03T00:00:00Z", Error: "transient"}); err != nil {
		t.Fatal(err)
	}
	st, err := a.Status()
	if err != nil || !st.Enabled || st.MessageCount != 3 || st.TakeoutPath != "/tmp/t" ||
		st.LastSyncAt != "2026-06-03T00:00:00Z" || st.LastSyncError != "transient" ||
		st.SyncPageToken["google-gmail"] != "tok-2" || !st.SyncDone["google-gmail"] {
		t.Fatalf("Status = (%+v, %v)", st, err)
	}
	if !strings.HasSuffix(a.Path(), "mail.db") {
		t.Fatalf("Path = %q", a.Path())
	}

	// 5. Disabled archive and invalid Record.Payload edge guards.
	disabled, err := Open("")
	if err != nil || disabled != nil {
		t.Fatalf("disabled Open = (%v, %v), want (nil, nil)", disabled, err)
	}
	var nilArch *Archive
	if err := nilArch.Store(rec1); err == nil {
		t.Fatal("nil Store must error")
	}
	if _, err := nilArch.Search(SearchQuery{}); err == nil {
		t.Fatal("nil Search must error")
	}
	if st, err := nilArch.Status(); err != nil || st.Enabled {
		t.Fatalf("nil Status = (%+v, %v), want disabled status and nil err", st, err)
	}
	if _, ok := nilArch.GetMerged("", "s", "id"); ok {
		t.Fatal("nil GetMerged must return false")
	}
	if _, err := nilArch.LoadSyncCursor("s"); err == nil {
		t.Fatal("nil LoadSyncCursor must error")
	}
	if _, err := (Sink{A: nilArch}).HasMessage("s", kinds.Message{}); err == nil {
		t.Fatal("nil Sink.HasMessage must error")
	}
	if err := a.Store(Record{Service: "", ID: "x"}); err == nil {
		t.Fatal("Store missing Service must error")
	}
	if err := a.Upsert(Record{Service: "s", ID: ""}); err == nil {
		t.Fatal("Upsert missing ID must error")
	}
	if p, err := (Record{}).Payload(); err != nil || p != nil {
		t.Fatalf("empty Record.Payload = (%v, %v)", p, err)
	}
	if _, err := (Record{PayloadGzip: []byte("not-gzip")}).Payload(); err == nil {
		t.Fatal("corrupt gzip Record.Payload must error")
	}
}
