package copies

import (
	"path/filepath"
	"testing"
)

func TestLedger_DeletedStatusAndNonDestructiveMarking(t *testing.T) {
	ledger, err := Open(filepath.Join(t.TempDir(), "copy_ledger.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer ledger.Close()

	_, err = ledger.Upsert(Record{
		Kind: "contacts", EntityKey: "contacts:uid:1", SourceService: "hub", SourceID: "h-1",
		Service: "member", ExternalID: "m-1", Role: CopyRoleMirror,
	})
	if err != nil {
		t.Fatalf("Upsert member: %v", err)
	}
	_, err = ledger.Upsert(Record{
		Kind: "contacts", EntityKey: "contacts:uid:1", SourceService: "hub", SourceID: "h-1",
		Service: "hub", ExternalID: "h-1", Role: CopyRoleMirror,
	})
	if err != nil {
		t.Fatalf("Upsert hub: %v", err)
	}

	if err := ledger.MarkDeleted("contacts", "contacts:uid:1", "member", "m-1", "deleted via tombstone"); err != nil {
		t.Fatalf("MarkDeleted: %v", err)
	}
	rec, ok := ledger.Get("contacts", "member", "m-1")
	if !ok || rec.Status != CopyStatusDeleted || rec.Note != "deleted via tombstone" {
		t.Fatalf("member record = %+v (ok=%v), want status=deleted and preserved row", rec, ok)
	}

	n, err := ledger.MarkSourceDeleted("contacts", "hub", "h-1", "deleted on hub")
	if err != nil || n != 1 {
		t.Fatalf("MarkSourceDeleted = (%d, %v), want (1, nil)", n, err)
	}
	hubRec, ok := ledger.Get("contacts", "hub", "h-1")
	if !ok || hubRec.Status != CopyStatusDeleted {
		t.Fatalf("hub record = %+v, want status=deleted", hubRec)
	}

	// FreshnessRollup counts deleted separately from missing.
	rollup := ledger.FreshnessRollup()
	if len(rollup) != 1 || rollup[0].Deleted != 2 || rollup[0].Missing != 0 || rollup[0].Total != 2 {
		t.Fatalf("FreshnessRollup = %+v, want deleted=2 missing=0 total=2", rollup)
	}

	// RestoreEntityStatus flips deleted rows back without removing any row.
	n, err = ledger.RestoreEntityStatus("contacts", "contacts:uid:1", CopyStatusUnknown)
	if err != nil || n != 2 {
		t.Fatalf("RestoreEntityStatus = (%d, %v), want (2, nil)", n, err)
	}
	if got := ledger.GetByEntity("contacts", "contacts:uid:1"); len(got) != 2 {
		t.Fatalf("copy ledger rows must never be deleted, got %d", len(got))
	}

	// MarkEntityDeleted marks all matching rows for a service (or across services when service="").
	n, err = ledger.MarkEntityDeleted("contacts", "contacts:uid:1", "", "bulk deleted")
	if err != nil || n != 2 {
		t.Fatalf("MarkEntityDeleted = (%d, %v), want (2, nil)", n, err)
	}
}
