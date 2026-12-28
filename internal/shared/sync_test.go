package shared

import "testing"

func TestSyncOperationCounts_AddAndIsZero(t *testing.T) {
	var zero SyncOperationCounts
	if !zero.IsZero() {
		t.Fatal("zero value should be zero")
	}
	a := SyncOperationCounts{
		Examined: 10, Created: 2, Updated: 1, Skipped: 3,
		Extra: map[string]int{"opportunities_found": 2},
	}
	if a.IsZero() {
		t.Fatal("non-zero counts reported IsZero")
	}
	b := SyncOperationCounts{
		Deleted: 4, Merged: 4, Renamed: 1, Failed: 1,
		Extra: map[string]int{"opportunities_found": 1, "opportunities_new": 1},
	}
	sum := a.Add(b)
	if sum.Examined != 10 || sum.Created != 2 || sum.Updated != 1 ||
		sum.Deleted != 4 || sum.Merged != 4 || sum.Renamed != 1 ||
		sum.Skipped != 3 || sum.Failed != 1 {
		t.Fatalf("unexpected sum: %+v", sum)
	}
	if sum.Extra["opportunities_found"] != 3 || sum.Extra["opportunities_new"] != 1 {
		t.Fatalf("unexpected extra: %+v", sum.Extra)
	}
	// Original Extra maps must not be mutated.
	if a.Extra["opportunities_found"] != 2 {
		t.Fatalf("original map mutated: %+v", a.Extra)
	}
}

func TestSyncEffectAndVocabulary(t *testing.T) {
	for _, s := range []string{"read", "write", "delete", "write_delete", " WRITE "} {
		if !IsValidSyncEffect(s) {
			t.Errorf("IsValidSyncEffect(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"", "all", "mutating", "unknown"} {
		if IsValidSyncEffect(s) {
			t.Errorf("IsValidSyncEffect(%q) = true, want false", s)
		}
	}
	for _, s := range []string{"", "all", "mutating", "read", "write", "delete", "write_delete"} {
		if !IsValidSyncEffectFilter(s) {
			t.Errorf("IsValidSyncEffectFilter(%q) = false, want true", s)
		}
	}
	if IsValidSyncEffectFilter("bogus") {
		t.Error("expected bogus effect filter to be invalid")
	}
	if got := NormalizeSyncEffect("bogus"); got != SyncEffectRead {
		t.Fatalf("NormalizeSyncEffect(bogus) = %q, want read", got)
	}
	if got := NormalizeSyncEffect(" DELETE "); got != SyncEffectDelete {
		t.Fatalf("NormalizeSyncEffect(DELETE) = %q, want delete", got)
	}
	if !IsMutatingSyncEffect(SyncEffectWrite) || !IsMutatingSyncEffect(SyncEffectDelete) || !IsMutatingSyncEffect(SyncEffectWriteDelete) {
		t.Fatal("expected write/delete/write_delete to be mutating")
	}
	if IsMutatingSyncEffect(SyncEffectRead) {
		t.Fatal("read must not be mutating")
	}
	if !IsValidSyncOutcome("partial") || IsValidSyncOutcome("queued") {
		t.Fatal("unexpected IsValidSyncOutcome result")
	}
	if NormalizeSyncOutcome("bad") != SyncOutcomeSucceeded {
		t.Fatal("bad outcome should normalize to succeeded")
	}
	if !IsValidSyncTrigger("conflict_resolve") || IsValidSyncTrigger("bogus") {
		t.Fatal("unexpected IsValidSyncTrigger result")
	}
	if NormalizeSyncTrigger("") != SyncTriggerSystem {
		t.Fatal("empty trigger should normalize to system")
	}
}

func TestDeriveSyncEffect(t *testing.T) {
	cases := []struct {
		name     string
		declared string
		dryRun   bool
		counts   SyncOperationCounts
		fallback string
		want     string
	}{
		{"dry_run_overrides_counts", "delete", true, SyncOperationCounts{Deleted: 3, Updated: 2}, SyncEffectDelete, SyncEffectRead},
		{"write_and_delete", "", false, SyncOperationCounts{Updated: 1, Deleted: 2}, SyncEffectDelete, SyncEffectWriteDelete},
		{"delete_only", "", false, SyncOperationCounts{Merged: 2}, SyncEffectWrite, SyncEffectDelete},
		{"write_only", "", false, SyncOperationCounts{Created: 1}, SyncEffectDelete, SyncEffectWrite},
		{"declared_read", "read", false, SyncOperationCounts{}, SyncEffectDelete, SyncEffectRead},
		{"declared_write", "write", false, SyncOperationCounts{}, SyncEffectRead, SyncEffectWrite},
		{"fallback_delete", "", false, SyncOperationCounts{}, SyncEffectDelete, SyncEffectDelete},
		{"default_read", "", false, SyncOperationCounts{}, "", SyncEffectRead},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DeriveSyncEffect(tc.declared, tc.dryRun, tc.counts, tc.fallback); got != tc.want {
				t.Fatalf("DeriveSyncEffect() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHygieneEffectValidationAndDefaults(t *testing.T) {
	if got := DefaultHygieneEffect(HygieneCheckSpec{CanApply: false}); got != SyncEffectRead {
		t.Fatalf("read-only default = %q, want read", got)
	}
	if got := DefaultHygieneEffect(HygieneCheckSpec{CanApply: true}); got != SyncEffectDelete {
		t.Fatalf("apply default = %q, want delete", got)
	}
	if got := DefaultHygieneEffect(HygieneCheckSpec{CanApply: true, Effect: SyncEffectWriteDelete}); got != SyncEffectWriteDelete {
		t.Fatalf("declared effect = %q, want write_delete", got)
	}

	base := HygieneCheckSpec{ID: "c1", Service: "s1", Kind: "records", Label: "Check 1"}
	if err := ValidateHygieneCheckSpec(base); err != nil {
		t.Fatalf("valid read-only spec rejected: %v", err)
	}
	badEff := base
	badEff.Effect = "invalid"
	if err := ValidateHygieneCheckSpec(badEff); err == nil {
		t.Fatal("expected invalid effect to fail validation")
	}
	badApply := base
	badApply.CanApply = true
	badApply.Effect = SyncEffectRead
	if err := ValidateHygieneCheckSpec(badApply); err == nil {
		t.Fatal("expected apply-capable check with read effect to fail validation")
	}
	badRO := base
	badRO.CanApply = false
	badRO.Effect = SyncEffectWrite
	if err := ValidateHygieneCheckSpec(badRO); err == nil {
		t.Fatal("expected read-only check with write effect to fail validation")
	}
	goodWD := base
	goodWD.CanApply = true
	goodWD.Effect = SyncEffectWriteDelete
	if err := ValidateHygieneCheckSpec(goodWD); err != nil {
		t.Fatalf("valid write_delete spec rejected: %v", err)
	}
}
