package shared

import "strings"

// SyncProjectionFreeBusy is the events copy projection (issue #145): copies
// placed on this member are projected to busy blocks — times only, no title,
// description, attendees, or location. Cross-service identity (iCal UID) is
// preserved so re-runs match instead of duplicating.
const SyncProjectionFreeBusy = "freebusy"

// SyncRelationship is one source's pairing with one library kind (issue #365):
// established when the source is connected (remote service or local file
// import) and stored with the connection. Canonical marks this member as the
// kind's sync-group hub — the designated canonical home. ReadOnly marks
// members that never receive writes (local file imports). Members lists the
// service IDs in the kind's group (view data, filled by the reader).
// Projection narrows what copies placed on this member carry (issue #145):
// SyncProjectionFreeBusy for events, empty for a full copy.
// DeletePolicy controls affirmative delete propagation for this relationship
// (issue #369): "" or "manual" (default) records tombstones for admin review;
// "propagate" propagates clean tombstones to unmodified member copies while
// still routing diverged copies to the manual conflict queue.
// DeleteMode optionally overrides the kind's default delete mode ("entity",
// "empty", or "unsave").
type SyncRelationship struct {
	Kind         string `json:"kind"`
	Canonical    bool   `json:"canonical,omitempty"`
	ReadOnly     bool   `json:"read_only,omitempty"`
	Projection   string `json:"projection,omitempty"`
	DeletePolicy string `json:"delete_policy,omitempty"`
	DeleteMode   string `json:"delete_mode,omitempty"`
	// ClearDeleteMode explicitly clears a stored DeleteMode when set via an
	// admin update (internal control field, not serialized).
	ClearDeleteMode bool     `json:"-"`
	Members         []string `json:"members,omitempty"`
}

// Upstream effect vocabulary for recorded sync operations (issue #443).
// Provider-neutral and job-type-level: distinguishes observational/read-only
// work from external writes and deletions performed on connected services.
const (
	SyncEffectRead           = "read"
	SyncEffectWrite          = "write"
	SyncEffectDelete         = "delete"
	SyncEffectWriteDelete    = "write_delete"
	SyncEffectFilterAll      = "all"
	SyncEffectFilterMutating = "mutating"
)

// Sync operation outcomes (issue #443).
const (
	SyncOutcomeSucceeded = "succeeded"
	SyncOutcomePartial   = "partial"
	SyncOutcomeFailed    = "failed"
	SyncOutcomeCanceled  = "canceled"
)

// Sync operation trigger sources (issue #443).
const (
	SyncTriggerSchedule         = "schedule"
	SyncTriggerManual           = "manual"
	SyncTriggerApproval         = "approval"
	SyncTriggerConflictResolve  = "conflict_resolve"
	SyncTriggerSyncNow          = "sync_now"
	SyncTriggerSystem           = "system"
	SyncTriggerTombstoneRestore = "tombstone_restore"
	SyncTriggerTombstone        = "tombstone"
)

// Standardized SyncStep.Progress keys for provider-neutral effect and mutation
// counters (issue #443).
const (
	SyncProgressEffect        = "effect"
	SyncProgressDryRun        = "dry_run"
	SyncProgressSourceService = "source_service"
	SyncProgressTargetService = "target_service"
	SyncProgressTarget        = "target"
	SyncProgressCheckID       = "check_id"
	SyncProgressSummary       = "summary"
	SyncProgressOutcome       = "outcome"
	SyncProgressExamined      = "examined"
	SyncProgressCreated       = "created"
	SyncProgressUpdated       = "updated"
	SyncProgressDeleted       = "deleted"
	SyncProgressSkipped       = "skipped"
	SyncProgressFailed        = "failed"
	SyncProgressMerged        = "merged"
	SyncProgressRenamed       = "renamed"
	SyncProgressPartial       = "partial"
	SyncProgressConflictCount = "conflicts"
)

// SyncOperationCounts carries bounded numeric counters for one sync operation
// (issue #443). Never carries raw payloads or full item bodies.
type SyncOperationCounts struct {
	Examined int            `json:"examined,omitempty"`
	Created  int            `json:"created,omitempty"`
	Updated  int            `json:"updated,omitempty"`
	Deleted  int            `json:"deleted,omitempty"`
	Skipped  int            `json:"skipped,omitempty"`
	Failed   int            `json:"failed,omitempty"`
	Merged   int            `json:"merged,omitempty"`
	Renamed  int            `json:"renamed,omitempty"`
	Extra    map[string]int `json:"extra,omitempty"`
}

// Add folds other's counters onto c without mutating either Extra map.
func (c SyncOperationCounts) Add(other SyncOperationCounts) SyncOperationCounts {
	out := SyncOperationCounts{
		Examined: c.Examined + other.Examined,
		Created:  c.Created + other.Created,
		Updated:  c.Updated + other.Updated,
		Deleted:  c.Deleted + other.Deleted,
		Skipped:  c.Skipped + other.Skipped,
		Failed:   c.Failed + other.Failed,
		Merged:   c.Merged + other.Merged,
		Renamed:  c.Renamed + other.Renamed,
	}
	if len(c.Extra) > 0 || len(other.Extra) > 0 {
		out.Extra = make(map[string]int, len(c.Extra)+len(other.Extra))
		for k, v := range c.Extra {
			out.Extra[k] += v
		}
		for k, v := range other.Extra {
			out.Extra[k] += v
		}
	}
	return out
}

// IsZero reports whether every counter is zero.
func (c SyncOperationCounts) IsZero() bool {
	if c.Examined != 0 || c.Created != 0 || c.Updated != 0 || c.Deleted != 0 ||
		c.Skipped != 0 || c.Failed != 0 || c.Merged != 0 || c.Renamed != 0 {
		return false
	}
	for _, v := range c.Extra {
		if v != 0 {
			return false
		}
	}
	return true
}

// IsValidSyncEffect reports whether s is a canonical operation upstream effect.
func IsValidSyncEffect(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case SyncEffectRead, SyncEffectWrite, SyncEffectDelete, SyncEffectWriteDelete:
		return true
	default:
		return false
	}
}

// IsValidSyncEffectFilter reports whether s is a valid effect filter token
// (including "all" and "mutating").
func IsValidSyncEffectFilter(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", SyncEffectFilterAll, SyncEffectFilterMutating,
		SyncEffectRead, SyncEffectWrite, SyncEffectDelete, SyncEffectWriteDelete:
		return true
	default:
		return false
	}
}

// NormalizeSyncEffect returns a canonical effect token, defaulting to "read".
func NormalizeSyncEffect(s string) string {
	v := strings.ToLower(strings.TrimSpace(s))
	if IsValidSyncEffect(v) {
		return v
	}
	return SyncEffectRead
}

// IsMutatingSyncEffect reports whether effect represents an external write or
// delete on an upstream service.
func IsMutatingSyncEffect(effect string) bool {
	switch NormalizeSyncEffect(effect) {
	case SyncEffectWrite, SyncEffectDelete, SyncEffectWriteDelete:
		return true
	default:
		return false
	}
}

// IsValidSyncOutcome reports whether s is a supported operation outcome.
func IsValidSyncOutcome(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case SyncOutcomeSucceeded, SyncOutcomePartial, SyncOutcomeFailed, SyncOutcomeCanceled:
		return true
	default:
		return false
	}
}

// NormalizeSyncOutcome returns a canonical outcome token, defaulting to "succeeded".
func NormalizeSyncOutcome(s string) string {
	v := strings.ToLower(strings.TrimSpace(s))
	if IsValidSyncOutcome(v) {
		return v
	}
	return SyncOutcomeSucceeded
}

// IsValidSyncTrigger reports whether s is a supported operation trigger.
func IsValidSyncTrigger(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case SyncTriggerSchedule, SyncTriggerManual, SyncTriggerApproval,
		SyncTriggerConflictResolve, SyncTriggerSyncNow, SyncTriggerSystem,
		SyncTriggerTombstoneRestore, SyncTriggerTombstone:
		return true
	default:
		return false
	}
}

// NormalizeSyncTrigger returns a canonical trigger token, defaulting to "system".
func NormalizeSyncTrigger(s string) string {
	v := strings.ToLower(strings.TrimSpace(s))
	if IsValidSyncTrigger(v) {
		return v
	}
	return SyncTriggerSystem
}

// DeriveSyncEffect resolves the upstream effect of a sync operation from its
// dry-run flag, explicit declaration, observed mutation counters, and runner
// fallback. Dry runs are always classified as "read".
func DeriveSyncEffect(declared string, dryRun bool, counts SyncOperationCounts, fallback string) string {
	if dryRun {
		return SyncEffectRead
	}
	hasDelete := counts.Deleted > 0 || counts.Merged > 0
	hasWrite := counts.Created > 0 || counts.Updated > 0 || counts.Renamed > 0
	switch {
	case hasDelete && hasWrite:
		return SyncEffectWriteDelete
	case hasDelete:
		return SyncEffectDelete
	case hasWrite:
		return SyncEffectWrite
	}
	if d := strings.ToLower(strings.TrimSpace(declared)); IsValidSyncEffect(d) {
		return d
	}
	if fb := strings.ToLower(strings.TrimSpace(fallback)); IsValidSyncEffect(fb) {
		return fb
	}
	return SyncEffectRead
}

// LocalImportOperationResult summarizes one synchronous local-import-store run
// so the admin surface and sync domain can record a durable sync operation
// without naming any provider or built-in library kind.
type LocalImportOperationResult struct {
	Service  string
	Kind     string
	Examined int
	Stored   int
	Skipped  int
	Failed   int
	Partial  bool
	Done     bool
	Summary  string
	Error    string
}
