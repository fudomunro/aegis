package shared

import (
	"encoding/json"
	"testing"
	"time"
)

func TestTombstoneStatusAndSourceNormalization(t *testing.T) {
	if !IsValidTombstoneStatus("pending") || !IsValidTombstoneStatus("PROPAGATED") || IsValidTombstoneStatus("bogus") {
		t.Fatal("IsValidTombstoneStatus mismatch")
	}
	if got := NormalizeTombstoneStatus("PARTIAL"); got != TombstoneStatusPartial {
		t.Fatalf("NormalizeTombstoneStatus = %q, want partial", got)
	}
	if got := NormalizeTombstoneStatus("unknown"); got != TombstoneStatusPending {
		t.Fatalf("NormalizeTombstoneStatus default = %q, want pending", got)
	}
	for _, active := range []string{"pending", "propagating", "propagated", "partial"} {
		if !IsActiveTombstoneStatus(active) {
			t.Fatalf("expected %q to be active", active)
		}
	}
	for _, inactive := range []string{"restored", "dismissed", "expired"} {
		if IsActiveTombstoneStatus(inactive) {
			t.Fatalf("expected %q to be inactive", inactive)
		}
	}
	if !IsValidTombstoneSource("hub_detect") || !IsValidTombstoneSource("conflict_accept") || IsValidTombstoneSource("nope") {
		t.Fatal("IsValidTombstoneSource mismatch")
	}
	if got := NormalizeTombstoneSource("ADMIN_DELETE"); got != TombstoneSourceAdminDelete {
		t.Fatalf("NormalizeTombstoneSource = %q", got)
	}
	if !IsValidTombstoneDeleteMode("entity") || !IsValidTombstoneDeleteMode("empty") || !IsValidTombstoneDeleteMode("unsave") || IsValidTombstoneDeleteMode("wipe") {
		t.Fatal("IsValidTombstoneDeleteMode mismatch")
	}
	if NormalizeSyncDeletePolicy("") != SyncDeletePolicyManual || NormalizeSyncDeletePolicy("PROPAGATE") != SyncDeletePolicyPropagate {
		t.Fatal("NormalizeSyncDeletePolicy mismatch")
	}
	if !IsValidSyncDeletePolicy("") || !IsValidSyncDeletePolicy("manual") || !IsValidSyncDeletePolicy("propagate") || IsValidSyncDeletePolicy("auto") {
		t.Fatal("IsValidSyncDeletePolicy mismatch")
	}
	if !IsValidSyncTrigger(SyncTriggerTombstoneRestore) || !IsValidSyncTrigger(SyncTriggerTombstone) {
		t.Fatal("tombstone triggers must be valid sync triggers")
	}
}

func TestSyncTombstone_RetentionAndMatching(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	ts := SyncTombstone{
		Kind:         "contacts",
		EntityKey:    "contacts:uid:card-1",
		ItemKey:      "",
		Status:       TombstoneStatusPropagated,
		ExpiresAt:    now.Add(24 * time.Hour),
		Snapshot:     json.RawMessage(`{"contact":{"name":"Ada"}}`),
		MemberStates: map[string]TombstoneMemberResult{},
	}
	if ts.IsExpired(now) || !ts.CanRestore(now) {
		t.Fatalf("fresh tombstone must not be expired and must be restorable")
	}
	if !ts.HasSnapshot() {
		t.Fatal("expected HasSnapshot true")
	}
	if !ts.MatchesEntity("contacts", "contacts:uid:card-1", "") {
		t.Fatal("expected MatchesEntity true")
	}
	if ts.MatchesEntity("events", "contacts:uid:card-1", "") {
		t.Fatal("expected MatchesEntity false on different kind")
	}
	if !ts.IsExpired(now.Add(48*time.Hour)) || ts.CanRestore(now.Add(48*time.Hour)) {
		t.Fatal("tombstone past ExpiresAt must be expired and not restorable")
	}
	restored := ts
	restored.Status = TombstoneStatusRestored
	if restored.CanRestore(now) {
		t.Fatal("restored tombstone must not be restorable again")
	}
	noSnap := ts
	noSnap.Snapshot = json.RawMessage(`{}`)
	if noSnap.HasSnapshot() {
		t.Fatal("empty JSON object must report HasSnapshot false")
	}
}

func TestDeriveTombstoneStatus(t *testing.T) {
	targets := []string{"m1", "m2"}
	// All deleted -> propagated
	if got := DeriveTombstoneStatus(map[string]TombstoneMemberResult{
		"m1": {Service: "m1", Status: TombstoneMemberDeleted},
		"m2": {Service: "m2", Status: TombstoneMemberKept},
	}, targets); got != TombstoneStatusPropagated {
		t.Fatalf("got %q, want propagated", got)
	}
	// One conflicted -> partial
	if got := DeriveTombstoneStatus(map[string]TombstoneMemberResult{
		"m1": {Service: "m1", Status: TombstoneMemberDeleted},
		"m2": {Service: "m2", Status: TombstoneMemberConflicted},
	}, targets); got != TombstoneStatusPartial {
		t.Fatalf("got %q, want partial", got)
	}
	// Missing expected target -> partial
	if got := DeriveTombstoneStatus(map[string]TombstoneMemberResult{
		"m1": {Service: "m1", Status: TombstoneMemberDeleted},
	}, targets); got != TombstoneStatusPartial {
		t.Fatalf("got %q, want partial when target missing", got)
	}
	// Empty targets -> propagated
	if got := DeriveTombstoneStatus(nil, nil); got != TombstoneStatusPropagated {
		t.Fatalf("got %q, want propagated", got)
	}
}
