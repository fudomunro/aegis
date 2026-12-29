package shared

import (
	"encoding/json"
	"strings"
	"time"
)

// Sync tombstones (issue #369): durable records of affirmative deletions on a
// sync group's canonical home, retained within a recovery window so deletions
// can propagate safely to write-capable members and be undone within the
// retention period. Provider-free and built-in-kind-free seam vocabulary.

// Tombstone lifecycle statuses.
const (
	TombstoneStatusPending     = "pending"     // recorded; awaiting admin propagation or policy trigger
	TombstoneStatusPropagating = "propagating" // delete_propagate sync job in flight
	TombstoneStatusPropagated  = "propagated"  // deleted on all eligible write-capable members
	TombstoneStatusPartial     = "partial"     // deleted on some members; conflicts/failures/skips remain on others
	TombstoneStatusRestored    = "restored"    // operator undid the delete within the recovery window
	TombstoneStatusDismissed   = "dismissed"   // operator dismissed a pending tombstone without deleting
	TombstoneStatusExpired     = "expired"     // recovery window elapsed
)

// Tombstone delete modes (declared per library kind via ConvergePlan.DeleteOps).
const (
	TombstoneDeleteModeEntity    = "entity" // delete the member entity itself (contact, event, playlist)
	TombstoneDeleteModeEmptyList = "empty"  // clear synced items from a member collection without deleting the container (playlist fallback)
	TombstoneDeleteModeUnsave    = "unsave" // unlike / unsave / unfollow a synced item on a replica
)

// Tombstone creation sources.
const (
	TombstoneSourceHubDetect      = "hub_detect"      // detected absent on canonical home during sync/freshness check
	TombstoneSourceAdminDelete    = "admin_delete"    // explicit admin-initiated delete on canonical home
	TombstoneSourceConflictAccept = "conflict_accept" // admin accepted a member-side missing-delete conflict
	TombstoneSourceManual         = "manual"          // admin recorded a tombstone directly
)

// Per-relationship delete propagation policies (issue #369).
const (
	SyncDeletePolicyManual    = "manual"    // default: record tombstones for admin review, never auto-delete on members
	SyncDeletePolicyPropagate = "propagate" // enqueue delete propagation for unmodified copies; diverged copies still conflict
)

// Tombstone member propagation outcomes.
const (
	TombstoneMemberPending    = "pending"
	TombstoneMemberDeleted    = "deleted"
	TombstoneMemberEmptied    = "emptied"
	TombstoneMemberUnsaved    = "unsaved"
	TombstoneMemberConflicted = "conflicted"
	TombstoneMemberFailed     = "failed"
	TombstoneMemberSkipped    = "skipped"
	TombstoneMemberKept       = "kept"
)

// DefaultTombstoneRetentionDays is the default recovery window for sync
// tombstones before they expire (overridable via -sync-tombstone-retention-days
// or AEGIS_SYNC_TOMBSTONE_RETENTION_DAYS).
const DefaultTombstoneRetentionDays = 30

// TombstoneMemberResult records one write-capable member's outcome for a
// tombstone propagation run (issue #369). Redacted: ids, modes, and short
// reason strings only.
type TombstoneMemberResult struct {
	Service        string    `json:"service"`
	ExternalID     string    `json:"external_id,omitempty"`
	Status         string    `json:"status"`
	Mode           string    `json:"mode,omitempty"`
	ETag           string    `json:"etag,omitempty"`
	ConflictID     string    `json:"conflict_id,omitempty"`
	ConflictReason string    `json:"conflict_reason,omitempty"`
	Error          string    `json:"error,omitempty"`
	PropagatedAt   time.Time `json:"propagated_at,omitempty"`
}

// SyncTombstone is one durable record of an affirmative deletion on a sync
// group's canonical home (issue #369). It lives in its own SQLite table
// independent of the deleted upstream item and independent of copy-ledger rows,
// so it survives the delete it records for the full recovery window.
type SyncTombstone struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"`
	SourceService string `json:"source_service"`
	SourceID      string `json:"source_id,omitempty"`
	EntityKey     string `json:"entity_key"`
	ItemKey       string `json:"item_key,omitempty"`
	ExternalID    string `json:"external_id,omitempty"`
	Subject       string `json:"subject,omitempty"`
	DeleteMode    string `json:"delete_mode"`
	Status        string `json:"status"`
	Source        string `json:"source"`
	Reason        string `json:"reason,omitempty"`
	// Snapshot carries bounded neutral metadata captured before the delete so
	// the operator can restore within the retention window. Never carries
	// tokens, OAuth secrets, or raw HTTP bodies.
	Snapshot      json.RawMessage                  `json:"snapshot,omitempty"`
	MemberStates  map[string]TombstoneMemberResult `json:"member_states,omitempty"`
	RetentionDays int                              `json:"retention_days"`
	DeletedAt     time.Time                        `json:"deleted_at"`
	ExpiresAt     time.Time                        `json:"expires_at"`
	RestoredAt    time.Time                        `json:"restored_at,omitempty"`
	CreatedAt     time.Time                        `json:"created_at"`
	UpdatedAt     time.Time                        `json:"updated_at"`
}

// NormalizeTombstoneStatus normalizes a tombstone lifecycle token.
func NormalizeTombstoneStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case TombstoneStatusPending:
		return TombstoneStatusPending
	case TombstoneStatusPropagating:
		return TombstoneStatusPropagating
	case TombstoneStatusPropagated:
		return TombstoneStatusPropagated
	case TombstoneStatusPartial:
		return TombstoneStatusPartial
	case TombstoneStatusRestored:
		return TombstoneStatusRestored
	case TombstoneStatusDismissed:
		return TombstoneStatusDismissed
	case TombstoneStatusExpired:
		return TombstoneStatusExpired
	default:
		return TombstoneStatusPending
	}
}

// IsValidTombstoneStatus reports whether s is a known tombstone status token.
func IsValidTombstoneStatus(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case TombstoneStatusPending, TombstoneStatusPropagating, TombstoneStatusPropagated,
		TombstoneStatusPartial, TombstoneStatusRestored, TombstoneStatusDismissed, TombstoneStatusExpired:
		return true
	default:
		return false
	}
}

// IsActiveTombstoneStatus reports whether status represents a live (not restored,
// dismissed, or expired) tombstone that suppresses missing-copy alerts and can
// be propagated or restored.
func IsActiveTombstoneStatus(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case TombstoneStatusPending, TombstoneStatusPropagating, TombstoneStatusPropagated, TombstoneStatusPartial:
		return true
	default:
		return false
	}
}

// NormalizeTombstoneSource normalizes a tombstone origin token.
func NormalizeTombstoneSource(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case TombstoneSourceHubDetect:
		return TombstoneSourceHubDetect
	case TombstoneSourceAdminDelete:
		return TombstoneSourceAdminDelete
	case TombstoneSourceConflictAccept:
		return TombstoneSourceConflictAccept
	case TombstoneSourceManual:
		return TombstoneSourceManual
	default:
		return TombstoneSourceManual
	}
}

// IsValidTombstoneSource reports whether s is a known tombstone origin token.
func IsValidTombstoneSource(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case TombstoneSourceHubDetect, TombstoneSourceAdminDelete, TombstoneSourceConflictAccept, TombstoneSourceManual:
		return true
	default:
		return false
	}
}

// IsValidTombstoneDeleteMode reports whether s is a canonical tombstone delete mode.
func IsValidTombstoneDeleteMode(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case TombstoneDeleteModeEntity, TombstoneDeleteModeEmptyList, TombstoneDeleteModeUnsave:
		return true
	default:
		return false
	}
}

// NormalizeSyncDeletePolicy returns the canonical sync-relationship delete policy,
// defaulting empty values to SyncDeletePolicyManual (safe by default).
func NormalizeSyncDeletePolicy(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case SyncDeletePolicyPropagate:
		return SyncDeletePolicyPropagate
	default:
		return SyncDeletePolicyManual
	}
}

// IsValidSyncDeletePolicy reports whether s is empty or a valid delete policy.
func IsValidSyncDeletePolicy(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", SyncDeletePolicyManual, SyncDeletePolicyPropagate:
		return true
	default:
		return false
	}
}

// IsExpired reports whether the tombstone's recovery window has passed at now.
func (t SyncTombstone) IsExpired(now time.Time) bool {
	if strings.EqualFold(strings.TrimSpace(t.Status), TombstoneStatusExpired) {
		return true
	}
	if t.ExpiresAt.IsZero() {
		return false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return !now.UTC().Before(t.ExpiresAt.UTC())
}

// CanRestore reports whether the tombstone can currently be undone within its
// retention window.
func (t SyncTombstone) CanRestore(now time.Time) bool {
	return IsActiveTombstoneStatus(t.Status) && !t.IsExpired(now)
}

// MatchesEntity reports whether this tombstone targets the given kind, entity
// key, and optional item key.
func (t SyncTombstone) MatchesEntity(kind, entityKey, itemKey string) bool {
	if !strings.EqualFold(strings.TrimSpace(t.Kind), strings.TrimSpace(kind)) {
		return false
	}
	if strings.TrimSpace(t.EntityKey) != strings.TrimSpace(entityKey) {
		return false
	}
	wantItem := strings.TrimSpace(itemKey)
	gotItem := strings.TrimSpace(t.ItemKey)
	if wantItem == "" && gotItem == "" {
		return true
	}
	return wantItem == gotItem
}

// HasSnapshot reports whether the tombstone carries non-empty recovery data.
func (t SyncTombstone) HasSnapshot() bool {
	s := strings.TrimSpace(string(t.Snapshot))
	return s != "" && s != "{}" && s != "null"
}

// DeriveTombstoneStatus computes the aggregate tombstone lifecycle status from
// per-member propagation outcomes across expected write-capable targets.
func DeriveTombstoneStatus(members map[string]TombstoneMemberResult, expectedTargets []string) string {
	if len(expectedTargets) == 0 && len(members) == 0 {
		return TombstoneStatusPropagated
	}
	hasPendingOrIssue := false
	for _, svc := range expectedTargets {
		m, ok := members[svc]
		if !ok {
			hasPendingOrIssue = true
			continue
		}
		switch strings.ToLower(strings.TrimSpace(m.Status)) {
		case TombstoneMemberDeleted, TombstoneMemberEmptied, TombstoneMemberUnsaved, TombstoneMemberKept:
			// settled cleanly (kept is an explicit operator reject on that copy)
		default:
			hasPendingOrIssue = true
		}
	}
	for _, m := range members {
		switch strings.ToLower(strings.TrimSpace(m.Status)) {
		case TombstoneMemberConflicted, TombstoneMemberFailed, TombstoneMemberPending:
			hasPendingOrIssue = true
		}
	}
	if hasPendingOrIssue {
		return TombstoneStatusPartial
	}
	return TombstoneStatusPropagated
}
