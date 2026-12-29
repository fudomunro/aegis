package syncjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/hygiene"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

// Data-hygiene sync runners (issue #434). Provider-free and kind-agnostic:
// connectors declare checks, detection, and apply behavior through
// connectors.HygieneProvider; these runners execute hygiene_check and
// hygiene_apply jobs on the durable queue without naming any provider or
// built-in library kind.

// ErrSyncQueueDisabled is returned when an enqueue is attempted against a nil
// or disabled JobStore.
var ErrSyncQueueDisabled = errors.New("sync queue disabled")

// HygieneCheckJobPayload is the durable job payload for one hygiene_check run.
type HygieneCheckJobPayload struct {
	Service string `json:"service"`
	CheckID string `json:"check_id"`
}

// HygieneApplyJobPayload is the durable job payload for one hygiene_apply
// execution, including the admin-reviewed revision and optional bounded
// sub-step state so long applies resume only the reviewed proposal across
// process restarts.
type HygieneApplyJobPayload struct {
	OpportunityID  string   `json:"opportunity_id"`
	Revision       string   `json:"revision"`
	DryRun         bool     `json:"dry_run,omitempty"`
	CanonicalName  string   `json:"canonical_name,omitempty"`
	Cursor         string   `json:"cursor,omitempty"`
	StepsDone      int      `json:"steps_done,omitempty"`
	AppliedSteps   int      `json:"applied_steps,omitempty"`
	ModifiedIDs    []string `json:"modified_ids,omitempty"`
	LastMessage    string   `json:"last_message,omitempty"`
	AlreadyApplied bool     `json:"already_applied,omitempty"`
	Created        int      `json:"created,omitempty"`
	Updated        int      `json:"updated,omitempty"`
	Deleted        int      `json:"deleted,omitempty"`
	Merged         int      `json:"merged,omitempty"`
	Renamed        int      `json:"renamed,omitempty"`
	Skipped        int      `json:"skipped,omitempty"`
	Effect         string   `json:"effect,omitempty"`
}

// EnqueueHygieneCheck enqueues an idempotent hygiene_check job for (service,
// checkID) triggered manually.
func EnqueueHygieneCheck(jobs *JobStore, kind, service, checkID string) (SyncJob, error) {
	return EnqueueHygieneCheckWithTrigger(jobs, kind, service, checkID, shared.SyncTriggerManual)
}

// EnqueueHygieneCheckWithTrigger enqueues an idempotent hygiene_check job for
// (service, checkID) with an explicit trigger source (e.g. manual or schedule).
func EnqueueHygieneCheckWithTrigger(jobs *JobStore, kind, service, checkID, trigger string) (SyncJob, error) {
	service = strings.TrimSpace(service)
	checkID = strings.TrimSpace(checkID)
	if service == "" || checkID == "" {
		return SyncJob{}, fmt.Errorf("hygiene check job requires service and check_id")
	}
	if jobs == nil || !jobs.Enabled() {
		return SyncJob{}, ErrSyncQueueDisabled
	}
	jobKind := hygieneJobKind(kind)
	return jobs.Enqueue(SyncEnqueue{
		Kind:      jobKind,
		JobType:   SyncJobTypeHygieneCheck,
		Service:   service,
		Trigger:   shared.NormalizeSyncTrigger(trigger),
		EntityKey: checkID,
		Payload: map[string]any{
			"service":  service,
			"check_id": checkID,
		},
	})
}

// EnqueueHygieneApply enqueues an approved hygiene_apply job for opp pinned to
// expectedRevision. Real applies use entity_key "opp:<id>"; dry runs use
// "opp:<id>:dry_run" so dry runs never collide with or reset an approved apply
// job.
func EnqueueHygieneApply(jobs *JobStore, kind string, opp shared.CleanupOpportunity, expectedRevision string, dryRun bool) (SyncJob, error) {
	return EnqueueHygieneApplyWithCanonicalName(jobs, kind, opp, expectedRevision, dryRun, "")
}

// EnqueueHygieneApplyWithCanonicalName enqueues a hygiene_apply (or dry-run
// hygiene_apply) job. When dryRun is true and canonicalName is non-empty, the
// override rides in the dry-run job payload so dry-run previews can validate a
// custom display name without mutating the stored opportunity.
func EnqueueHygieneApplyWithCanonicalName(jobs *JobStore, kind string, opp shared.CleanupOpportunity, expectedRevision string, dryRun bool, canonicalName string) (SyncJob, error) {
	opp.ID = strings.TrimSpace(opp.ID)
	opp.Service = strings.TrimSpace(opp.Service)
	expectedRevision = strings.TrimSpace(expectedRevision)
	canonicalName = strings.TrimSpace(canonicalName)
	if opp.ID == "" || opp.Service == "" {
		return SyncJob{}, fmt.Errorf("hygiene apply job requires opportunity id and service")
	}
	if jobs == nil || !jobs.Enabled() {
		return SyncJob{}, ErrSyncQueueDisabled
	}
	if expectedRevision == "" {
		return SyncJob{}, hygiene.ErrRevisionRequired
	}
	if opp.Revision != expectedRevision || shared.HygieneOpportunityRevision(opp) != expectedRevision {
		return SyncJob{}, hygiene.ErrRevisionMismatch
	}
	return jobs.Enqueue(approvedHygieneApplyEnqueue(kind, opp, expectedRevision, dryRun, canonicalName))
}

func approvedHygieneApplyEnqueue(kind string, opp shared.CleanupOpportunity, expectedRevision string, dryRun bool, canonicalName string) SyncEnqueue {
	if strings.TrimSpace(kind) == "" {
		kind = opp.Kind
	}
	jobKind := hygieneJobKind(kind)
	entityKey := "opp:" + opp.ID
	payload := map[string]any{
		"opportunity_id": opp.ID,
		"revision":       expectedRevision,
	}
	if dryRun {
		entityKey = "opp:" + opp.ID + ":dry_run"
		payload["dry_run"] = true
		if cname := strings.TrimSpace(canonicalName); cname != "" {
			payload["canonical_name"] = cname
		}
	}
	return SyncEnqueue{
		Kind:      jobKind,
		JobType:   SyncJobTypeHygieneApply,
		Service:   opp.Service,
		Trigger:   shared.SyncTriggerApproval,
		EntityKey: entityKey,
		Payload:   payload,
		approved:  true,
	}
}

// ApproveAndEnqueueHygieneApply atomically claims a reviewed cleanup
// opportunity as applying and enqueues its hygiene_apply job pinned to
// expectedRevision. When hygStore and jobs share the same SQLite *sql.DB
// handle, both writes execute in one transaction so a crash or error between
// claim and enqueue can never strand an opportunity in applying state. When the
// two stores use separate databases, the claim runs first with live rollback,
// and ReconcileOrphanedApplying recovers any interrupted claim on reopen.
func ApproveAndEnqueueHygieneApply(
	hygStore *hygiene.Store,
	jobs *JobStore,
	kind string,
	opp shared.CleanupOpportunity,
	expectedRevision string,
) (shared.CleanupOpportunity, SyncJob, error) {
	return ApproveAndEnqueueHygieneApplyWithPayload(hygStore, jobs, kind, opp, expectedRevision, nil)
}

// ApproveAndEnqueueHygieneApplyWithPayload atomically claims a reviewed cleanup
// opportunity (optionally folding admin-supplied payload overrides such as a
// custom canonical display name into action_payload and revision) and enqueues
// its hygiene_apply job pinned to the resulting approved revision.
func ApproveAndEnqueueHygieneApplyWithPayload(
	hygStore *hygiene.Store,
	jobs *JobStore,
	kind string,
	opp shared.CleanupOpportunity,
	expectedRevision string,
	updatedPayload map[string]any,
) (shared.CleanupOpportunity, SyncJob, error) {
	if hygStore == nil || !hygStore.Enabled() {
		return shared.CleanupOpportunity{}, SyncJob{}, hygiene.ErrStoreDisabled
	}
	if jobs == nil || !jobs.Enabled() {
		return shared.CleanupOpportunity{}, SyncJob{}, ErrSyncQueueDisabled
	}
	opp.ID = strings.TrimSpace(opp.ID)
	expectedRevision = strings.TrimSpace(expectedRevision)
	if opp.ID == "" {
		return shared.CleanupOpportunity{}, SyncJob{}, hygiene.ErrOpportunityNotFound
	}
	if expectedRevision == "" {
		return shared.CleanupOpportunity{}, SyncJob{}, hygiene.ErrRevisionRequired
	}

	// Co-located stores share one SQLite handle: commit claim + job + approved_job_id
	// atomically in a single transaction.
	if hygStore.DB() != nil && hygStore.DB() == jobs.DB() {
		tx, err := hygStore.DB().Begin()
		if err != nil {
			return shared.CleanupOpportunity{}, SyncJob{}, err
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()
		claimed, err := hygStore.ClaimOpportunityApplyingWithPayloadTx(tx, opp.ID, expectedRevision, updatedPayload, hygStore.Now())
		if err != nil {
			return shared.CleanupOpportunity{}, SyncJob{}, err
		}
		job, err := jobs.enqueueTx(tx, approvedHygieneApplyEnqueue(kind, claimed, claimed.Revision, false, ""))
		if err != nil {
			return shared.CleanupOpportunity{}, SyncJob{}, err
		}
		if err := hygStore.SetOpportunityApprovedJobTx(tx, claimed.ID, job.ID, hygStore.Now()); err != nil {
			return shared.CleanupOpportunity{}, SyncJob{}, err
		}
		if err := tx.Commit(); err != nil {
			return shared.CleanupOpportunity{}, SyncJob{}, err
		}
		committed = true
		return claimed, job, nil
	}

	// Non-co-located stores: claim first, roll back on live enqueue error, and
	// rely on ReconcileOrphanedApplying on reopen if the process exits in between.
	claimed, err := hygStore.ClaimOpportunityApplyingWithPayload(opp.ID, expectedRevision, updatedPayload)
	if err != nil {
		return shared.CleanupOpportunity{}, SyncJob{}, err
	}
	job, err := jobs.Enqueue(approvedHygieneApplyEnqueue(kind, claimed, claimed.Revision, false, ""))
	if err != nil {
		_, _ = hygStore.RestoreOpportunityPending(claimed.ID)
		return shared.CleanupOpportunity{}, SyncJob{}, err
	}
	_ = hygStore.SetOpportunityApprovedJobID(claimed.ID, job.ID)
	return claimed, job, nil
}

// HasActiveHygieneApplyJob reports whether opp currently has a live (queued,
// running, or paused) hygiene_apply job matching its persisted approvedRevision.
func HasActiveHygieneApplyJob(jobs *JobStore, opp shared.CleanupOpportunity, approvedRevision, approvedJobID string) bool {
	if jobs == nil || !jobs.Enabled() {
		return false
	}
	approvedRevision = strings.TrimSpace(approvedRevision)
	if approvedRevision == "" {
		return false
	}
	if opp.Revision != approvedRevision || shared.HygieneOpportunityRevision(opp) != approvedRevision {
		return false
	}
	if id := strings.TrimSpace(approvedJobID); id != "" {
		if job, err := jobs.GetByID(id); err == nil && isActiveHygieneApplyJob(job, opp.ID, approvedRevision) {
			return true
		}
	}
	job, ok := jobs.GetByKey(hygieneJobKind(opp.Kind), SyncJobTypeHygieneApply, opp.Service, "opp:"+opp.ID)
	return ok && isActiveHygieneApplyJob(job, opp.ID, approvedRevision)
}

func isActiveHygieneApplyJob(job SyncJob, oppID, approvedRev string) bool {
	if job.JobType != SyncJobTypeHygieneApply {
		return false
	}
	switch job.State {
	case SyncJobQueued, SyncJobRunning, SyncJobPaused:
	default:
		return false
	}
	p := ParseHygieneApplyPayload(job.Payload)
	return !p.DryRun && p.OpportunityID == oppID && p.Revision == approvedRev
}

// ReconcileOrphanedApplying restores any opportunity stuck in applying state
// back to pending when no live hygiene_apply job exists for it. Safe to run at
// startup/reopen before starting the worker.
func ReconcileOrphanedApplying(hygStore *hygiene.Store, jobs *JobStore) (int, error) {
	if hygStore == nil || !hygStore.Enabled() {
		return 0, nil
	}
	return hygStore.RecoverOrphanedApplying(func(opp shared.CleanupOpportunity, approvedRev, approvedJobID string) bool {
		return HasActiveHygieneApplyJob(jobs, opp, approvedRev, approvedJobID)
	})
}

// ReconcileOrphanedApplying recovers any applying opportunities that lack a
// live hygiene_apply job on this Runners instance.
func (r *Runners) ReconcileOrphanedApplying() (int, error) {
	if r == nil {
		return 0, nil
	}
	return ReconcileOrphanedApplying(r.Hygiene, r.Jobs)
}

// ParseHygieneApplyPayload decodes a hygiene_apply job payload safely for
// admin cancel recovery, orphan detection, and revision checks.
func ParseHygieneApplyPayload(raw json.RawMessage) HygieneApplyJobPayload {
	var p HygieneApplyJobPayload
	if len(raw) == 0 {
		return p
	}
	_ = json.Unmarshal(raw, &p)
	p.OpportunityID = strings.TrimSpace(p.OpportunityID)
	p.Revision = strings.TrimSpace(p.Revision)
	p.Cursor = strings.TrimSpace(p.Cursor)
	return p
}

func hygieneJobKind(kind string) string {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return shared.HygieneKindScope
	}
	return kind
}

// hygieneCheckRunner executes hygiene_check jobs for any library kind.
type hygieneCheckRunner struct {
	run *Runners
}

// JobTypes implements SyncRunner.
func (r *hygieneCheckRunner) JobTypes() []string {
	return []string{SyncJobTypeHygieneCheck}
}

// Kind implements SyncRunner. Empty marks the runner kind-agnostic so it serves
// built-in, custom, and user-defined library kinds alike.
func (r *hygieneCheckRunner) Kind() string { return "" }

// Run executes one hygiene check against its upstream connector, reconciles
// cleanup opportunities in the durable store, and updates check run metadata.
func (r *hygieneCheckRunner) Run(ctx context.Context, job SyncJob) (SyncStep, error) {
	if r == nil || r.run == nil {
		return SyncStep{}, fmt.Errorf("%w: hygiene check runner not wired", ErrSyncTerminal)
	}
	s := r.run

	var p HygieneCheckJobPayload
	if len(job.Payload) > 0 {
		if err := json.Unmarshal(job.Payload, &p); err != nil {
			return SyncStep{}, fmt.Errorf("%w: bad hygiene check payload: %v", ErrSyncTerminal, err)
		}
	}
	p.Service = strings.TrimSpace(p.Service)
	if p.Service == "" {
		p.Service = strings.TrimSpace(job.Service)
	}
	p.CheckID = strings.TrimSpace(p.CheckID)
	if p.Service == "" || p.CheckID == "" {
		return SyncStep{}, fmt.Errorf("%w: hygiene check requires service and check_id", ErrSyncTerminal)
	}

	hygStore := s.Hygiene
	if hygStore == nil || !hygStore.Enabled() {
		return SyncStep{}, fmt.Errorf("%w: %w", ErrSyncTerminal, hygiene.ErrStoreDisabled)
	}
	if s.Host != nil && s.Host.ServiceBlocked(p.Service) {
		return SyncStep{}, fmt.Errorf("%w: service %q is blocked", ErrSyncTerminal, p.Service)
	}

	spec, provider, errMsg := resolveHygieneCheckConnector(s.Connectors, p.Service, p.CheckID)
	if errMsg != nil {
		return SyncStep{}, errMsg
	}

	cfg, hasCfg := hygStore.GetCheckConfig(p.Service, p.CheckID)
	if !hasCfg || !cfg.Enabled {
		return SyncStep{
			Done:          true,
			Effect:        shared.SyncEffectRead,
			TargetService: p.Service,
			CheckID:       p.CheckID,
			Counts:        &shared.SyncOperationCounts{Skipped: 1},
			Summary:       "Hygiene check disabled — skipped",
			Progress: map[string]any{
				"service":               p.Service,
				"check_id":              p.CheckID,
				"kind":                  spec.Kind,
				"effect":                shared.SyncEffectRead,
				"opportunities_found":   0,
				"opportunities_new":     0,
				"opportunities_cleared": 0,
				"skipped":               true,
				"reason":                "hygiene check is disabled",
				"summary":               "Hygiene check disabled — skipped",
			},
		}, nil
	}

	rules := cfg.Rules
	if rules == nil {
		rules = shared.DefaultHygieneRules(spec)
	} else if validated, verr := shared.ValidateHygieneRules(spec, rules); verr == nil {
		rules = validated
	}

	before := hygStore.ListOpportunities(hygiene.OpportunityFilter{
		Service: p.Service,
		CheckID: p.CheckID,
	})
	beforePending := make(map[string]bool, len(before))
	beforeAll := make(map[string]shared.CleanupOpportunity, len(before))
	for _, opp := range before {
		beforeAll[opp.Fingerprint] = opp
		if opp.Status == shared.HygieneStatusPending {
			beforePending[opp.Fingerprint] = true
		}
	}

	now := time.Now().UTC()
	detected, detectErr := provider.DetectHygiene(ctx, p.CheckID, rules)
	if detectErr != nil {
		terminal, retryAfter, wrapped := classifyHygieneError(detectErr)
		redacted := scrubSignalError(wrapped.Error())
		if terminal {
			_, _ = hygStore.RecordCheckRun(p.Service, p.CheckID, now, redacted, job.ID)
			return SyncStep{}, redactHygieneSyncError(wrapped, redacted)
		}
		_ = hygStore.RecordCheckError(p.Service, p.CheckID, redacted, job.ID)
		return SyncStep{RetryAfter: retryAfter}, redactHygieneSyncError(wrapped, redacted)
	}

	normalized := kinds.NormalizeDetectedHygieneOpportunities(p.Service, p.CheckID, spec.Kind, detected)
	after, syncErr := hygStore.SyncCheckOpportunities(p.Service, p.CheckID, spec.Kind, normalized)
	if syncErr != nil {
		if isHygieneValidationError(syncErr) {
			redacted := scrubSignalError(syncErr.Error())
			_, _ = hygStore.RecordCheckRun(p.Service, p.CheckID, now, redacted, job.ID)
			return SyncStep{}, fmt.Errorf("%w: %s", ErrSyncTerminal, redacted)
		}
		redacted := scrubSignalError(syncErr.Error())
		_ = hygStore.RecordCheckError(p.Service, p.CheckID, redacted, job.ID)
		return SyncStep{}, redactHygieneSyncError(syncErr, redacted)
	}

	afterPending := make(map[string]bool, len(after))
	for _, opp := range after {
		if opp.Status == shared.HygieneStatusPending {
			afterPending[opp.Fingerprint] = true
		}
	}
	foundCount := len(afterPending)
	newCount := 0
	for fp := range afterPending {
		if !beforePending[fp] {
			if _, known := beforeAll[fp]; !known {
				newCount++
			}
		}
	}
	clearedCount := 0
	for fp := range beforePending {
		if !afterPending[fp] {
			clearedCount++
		}
	}

	_, _ = hygStore.RecordCheckRun(p.Service, p.CheckID, time.Now().UTC(), "", job.ID)

	summary := fmt.Sprintf("Found %d open (%d new, %d cleared)", foundCount, newCount, clearedCount)
	counts := shared.SyncOperationCounts{
		Examined: foundCount + clearedCount,
	}
	if foundCount > 0 {
		counts.Extra = map[string]int{"opportunities_found": foundCount}
	}
	if newCount > 0 {
		if counts.Extra == nil {
			counts.Extra = map[string]int{}
		}
		counts.Extra["opportunities_new"] = newCount
	}
	if clearedCount > 0 {
		if counts.Extra == nil {
			counts.Extra = map[string]int{}
		}
		counts.Extra["opportunities_cleared"] = clearedCount
	}

	return SyncStep{
		Done:          true,
		Effect:        shared.SyncEffectRead,
		TargetService: p.Service,
		CheckID:       p.CheckID,
		Counts:        &counts,
		Summary:       summary,
		Progress: map[string]any{
			"service":               p.Service,
			"check_id":              p.CheckID,
			"kind":                  spec.Kind,
			"effect":                shared.SyncEffectRead,
			"opportunities_found":   foundCount,
			"opportunities_new":     newCount,
			"opportunities_cleared": clearedCount,
			"summary":               summary,
		},
	}, nil
}

// hygieneApplyRunner executes hygiene_apply jobs for any library kind.
type hygieneApplyRunner struct {
	run *Runners
}

// JobTypes implements SyncRunner.
func (r *hygieneApplyRunner) JobTypes() []string {
	return []string{SyncJobTypeHygieneApply}
}

// Kind implements SyncRunner. Empty marks the runner kind-agnostic.
func (r *hygieneApplyRunner) Kind() string { return "" }

// Run executes one bounded step of an approved cleanup opportunity upstream.
// Every execution is pinned to the reviewed revision stored in the job payload:
// the runner never claims an unapproved pending row and refuses to execute if
// the stored opportunity's revision differs from the approved revision.
func (r *hygieneApplyRunner) Run(ctx context.Context, job SyncJob) (SyncStep, error) {
	if r == nil || r.run == nil {
		return SyncStep{}, fmt.Errorf("%w: hygiene apply runner not wired", ErrSyncTerminal)
	}
	s := r.run

	var p HygieneApplyJobPayload
	if len(job.Payload) > 0 {
		if err := json.Unmarshal(job.Payload, &p); err != nil {
			return SyncStep{}, fmt.Errorf("%w: bad hygiene apply payload: %v", ErrSyncTerminal, err)
		}
	}
	p.OpportunityID = strings.TrimSpace(p.OpportunityID)
	p.Revision = strings.TrimSpace(p.Revision)
	p.Cursor = strings.TrimSpace(p.Cursor)
	if p.OpportunityID == "" {
		return SyncStep{}, fmt.Errorf("%w: hygiene apply requires opportunity_id", ErrSyncTerminal)
	}
	if p.Revision == "" {
		return SyncStep{}, fmt.Errorf("%w: %w", ErrSyncTerminal, hygiene.ErrRevisionRequired)
	}

	hygStore := s.Hygiene
	if hygStore == nil || !hygStore.Enabled() {
		return SyncStep{}, fmt.Errorf("%w: %w", ErrSyncTerminal, hygiene.ErrStoreDisabled)
	}

	opp, ok := hygStore.GetOpportunity(p.OpportunityID)
	if !ok {
		return SyncStep{}, fmt.Errorf("%w: %w", ErrSyncTerminal, hygiene.ErrOpportunityNotFound)
	}
	oppKind := strings.TrimSpace(opp.Kind)
	if oppKind == "" {
		oppKind = strings.TrimSpace(job.Kind)
	}
	errStep := func() SyncStep {
		prog := map[string]any{
			"service":  opp.Service,
			"check_id": opp.CheckID,
		}
		if oppKind != "" {
			prog["kind"] = oppKind
		}
		return SyncStep{
			TargetService: opp.Service,
			CheckID:       opp.CheckID,
			DryRun:        p.DryRun,
			Progress:      prog,
		}
	}

	// Verify the stored opportunity still matches the exact reviewed revision
	// before touching upstream or changing review state.
	actualRev := shared.HygieneOpportunityRevision(opp)
	if opp.Revision != p.Revision || actualRev != p.Revision {
		if !p.DryRun && opp.Status == shared.HygieneStatusApplying {
			_, _ = hygStore.MarkOpportunityFailed(opp.ID, hygiene.ErrRevisionMismatch.Error())
			r.auditApplyOutcome(opp, oppKind, false)
		}
		return errStep(), fmt.Errorf("%w: %w", ErrSyncTerminal, hygiene.ErrRevisionMismatch)
	}

	if p.DryRun {
		switch opp.Status {
		case shared.HygieneStatusPending, shared.HygieneStatusFailed, shared.HygieneStatusApplying:
			if opp.Status == shared.HygieneStatusApplying {
				approvedRev, _, _ := hygStore.GetOpportunityApproval(opp.ID)
				if approvedRev != p.Revision {
					return errStep(), fmt.Errorf("%w: %w", ErrSyncTerminal, hygiene.ErrRevisionMismatch)
				}
			}
		default:
			return errStep(), fmt.Errorf("%w: cleanup opportunity is %s", ErrSyncTerminal, opp.Status)
		}
	} else {
		switch opp.Status {
		case shared.HygieneStatusApplying:
			approvedRev, _, _ := hygStore.GetOpportunityApproval(opp.ID)
			if approvedRev != p.Revision {
				_, _ = hygStore.MarkOpportunityFailed(opp.ID, hygiene.ErrRevisionMismatch.Error())
				r.auditApplyOutcome(opp, oppKind, false)
				return errStep(), fmt.Errorf("%w: %w", ErrSyncTerminal, hygiene.ErrRevisionMismatch)
			}
		case shared.HygieneStatusApplied:
			// Idempotent success when an approved apply for this exact revision
			// already completed.
			noopSummary := "Already applied upstream (no changes made)"
			noopCounts := shared.SyncOperationCounts{Examined: len(opp.Items)}
			return SyncStep{
				Done:          true,
				Effect:        shared.SyncEffectRead,
				DryRun:        false,
				TargetService: opp.Service,
				CheckID:       opp.CheckID,
				Counts:        &noopCounts,
				Summary:       noopSummary,
				Progress: map[string]any{
					"opportunity_id":  opp.ID,
					"service":         opp.Service,
					"check_id":        opp.CheckID,
					"kind":            oppKind,
					"effect":          shared.SyncEffectRead,
					"status":          shared.HygieneStatusApplied,
					"already_applied": true,
					"summary":         noopSummary,
				},
			}, nil
		default:
			// Never auto-claim a pending or failed row inside the worker: every
			// real apply must enter applying through the admin approval flow.
			return errStep(), fmt.Errorf("%w: cleanup opportunity is not approved (status=%s): %w",
				ErrSyncTerminal, opp.Status, hygiene.ErrInvalidTransition)
		}
	}

	if s.Host != nil && s.Host.ServiceBlocked(opp.Service) {
		errText := "service is blocked"
		if !p.DryRun {
			_, _ = hygStore.MarkOpportunityFailed(opp.ID, errText)
			r.auditApplyOutcome(opp, oppKind, false)
		}
		return errStep(), fmt.Errorf("%w: %s", ErrSyncTerminal, errText)
	}

	spec, provider, lookupErr := resolveHygieneCheckConnector(s.Connectors, opp.Service, opp.CheckID)
	if lookupErr != nil {
		if !p.DryRun {
			_, _ = hygStore.MarkOpportunityFailed(opp.ID, scrubSignalError(lookupErr.Error()))
			r.auditApplyOutcome(opp, oppKind, false)
		}
		return errStep(), lookupErr
	}
	if !spec.CanApply {
		if !p.DryRun {
			_, _ = hygStore.RestoreOpportunityPending(opp.ID)
			r.auditApplyOutcome(opp, oppKind, false)
		}
		return errStep(), fmt.Errorf("%w: %w", ErrSyncTerminal, connectors.ErrHygieneReadOnly)
	}

	stepCtx := shared.WithHygieneApplyCursor(ctx, p.Cursor)

	if p.DryRun {
		return r.runDryApplyStep(stepCtx, p, opp, oppKind, provider)
	}

	applyRes, applyErr := provider.ApplyHygiene(stepCtx, opp)
	if errors.Is(applyErr, shared.ErrHygieneAlreadyApplied) {
		applyRes = shared.HygieneApplyResult{
			Applied:        true,
			AlreadyApplied: true,
			Message:        applyErr.Error(),
		}
		applyErr = nil
	}
	if applyErr != nil {
		// Worker shutdown (Stop), lease loss, or durable admin cancellation
		// interrupts the context. Keep status=applying and approved_revision
		// intact here; explicit durable cancellation restores pending in the
		// admin cancel handler.
		if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
			return errStep(), applyErr
		}
		if errors.Is(applyErr, connectors.ErrHygieneReadOnly) {
			_, _ = hygStore.RestoreOpportunityPending(opp.ID)
			r.auditApplyOutcome(opp, oppKind, false)
			return errStep(), fmt.Errorf("%w: %w", ErrSyncTerminal, connectors.ErrHygieneReadOnly)
		}
		terminal, retryAfter, wrapped := classifyHygieneError(applyErr)
		redacted := scrubSignalError(wrapped.Error())
		maxAttempts := job.MaxAttempts
		if maxAttempts <= 0 {
			maxAttempts = syncJobDefaultMaxAttempts
		}
		if terminal || job.Attempts >= maxAttempts {
			_, _ = hygStore.MarkOpportunityFailed(opp.ID, redacted)
			r.auditApplyOutcome(opp, oppKind, false)
			return errStep(), redactHygieneSyncError(wrapped, redacted)
		}
		_, _ = hygStore.RecordOpportunityApplyingError(opp.ID, redacted)
		st := errStep()
		st.RetryAfter = retryAfter
		return st, redactHygieneSyncError(wrapped, redacted)
	}

	defaultEffect := shared.DefaultHygieneEffect(spec)

	// Bounded multi-step apply chain: persist cursor and accumulated progress
	// so long runs resume cleanly after restarts and honor Retry-After pacing.
	if applyRes.NextCursor != "" && !applyRes.Done {
		p.StepsDone++
		p.AppliedSteps++
		p.Cursor = strings.TrimSpace(applyRes.NextCursor)
		p.ModifiedIDs = mergeUniqueStrings(p.ModifiedIDs, applyRes.ModifiedIDs)
		if strings.TrimSpace(applyRes.Message) != "" {
			p.LastMessage = strings.TrimSpace(applyRes.Message)
		}
		if applyRes.AlreadyApplied {
			p.AlreadyApplied = true
		}
		p.Created += applyRes.Created
		p.Updated += applyRes.Updated
		p.Deleted += applyRes.Deleted
		p.Merged += applyRes.Merged
		p.Renamed += applyRes.Renamed
		p.Skipped += applyRes.Skipped
		stepCounts := shared.SyncOperationCounts{
			Examined: len(opp.Items),
			Created:  p.Created,
			Updated:  p.Updated,
			Deleted:  p.Deleted,
			Merged:   p.Merged,
			Renamed:  p.Renamed,
			Skipped:  p.Skipped,
		}
		if !p.AlreadyApplied && stepCounts.Created == 0 && stepCounts.Updated == 0 && stepCounts.Deleted == 0 && stepCounts.Merged == 0 && stepCounts.Renamed == 0 && len(p.ModifiedIDs) > 0 {
			fillFallbackHygieneCounts(&stepCounts, len(p.ModifiedIDs), applyRes.Effect, defaultEffect)
			p.Updated = stepCounts.Updated
			p.Deleted = stepCounts.Deleted
			p.Merged = stepCounts.Merged
		}
		stepEffect := shared.DeriveSyncEffect(applyRes.Effect, false, stepCounts, defaultEffect)
		if p.AlreadyApplied && stepCounts.Created == 0 && stepCounts.Updated == 0 && stepCounts.Deleted == 0 && stepCounts.Merged == 0 && stepCounts.Renamed == 0 {
			stepEffect = shared.SyncEffectRead
		}
		p.Effect = stepEffect
		nextPayload, _ := json.Marshal(p)
		return SyncStep{
			Done:          false,
			Payload:       nextPayload,
			RetryAfter:    applyRes.RetryAfter,
			Effect:        stepEffect,
			DryRun:        false,
			TargetService: opp.Service,
			CheckID:       opp.CheckID,
			Counts:        &stepCounts,
			Progress: map[string]any{
				"opportunity_id":  opp.ID,
				"service":         opp.Service,
				"check_id":        opp.CheckID,
				"kind":            oppKind,
				"effect":          stepEffect,
				"status":          shared.HygieneStatusApplying,
				"steps_done":      p.StepsDone,
				"applied_steps":   p.AppliedSteps,
				"modified_count":  len(p.ModifiedIDs),
				"created":         stepCounts.Created,
				"updated":         stepCounts.Updated,
				"deleted":         stepCounts.Deleted,
				"merged":          stepCounts.Merged,
				"renamed":         stepCounts.Renamed,
				"skipped":         stepCounts.Skipped,
				"already_applied": p.AlreadyApplied,
				"done":            false,
			},
		}, nil
	}

	// Final step: reject non-applied outcomes unless AlreadyApplied is set.
	if !applyRes.Applied && !applyRes.AlreadyApplied {
		msg := strings.TrimSpace(applyRes.Message)
		if msg == "" {
			msg = "cleanup was not applied"
		}
		redacted := scrubSignalError(msg)
		if applyRes.RetryAfter > 0 {
			maxAttempts := job.MaxAttempts
			if maxAttempts <= 0 {
				maxAttempts = syncJobDefaultMaxAttempts
			}
			if job.Attempts < maxAttempts {
				_, _ = hygStore.RecordOpportunityApplyingError(opp.ID, redacted)
				return SyncStep{RetryAfter: applyRes.RetryAfter, TargetService: opp.Service, CheckID: opp.CheckID}, &SyncRetryAfter{
					Err:   errors.New(redacted),
					After: applyRes.RetryAfter,
				}
			}
		}
		_, _ = hygStore.MarkOpportunityFailed(opp.ID, redacted)
		r.auditApplyOutcome(opp, oppKind, false)
		return SyncStep{TargetService: opp.Service, CheckID: opp.CheckID}, fmt.Errorf("%w: %s", ErrSyncTerminal, redacted)
	}

	allModified := mergeUniqueStrings(p.ModifiedIDs, applyRes.ModifiedIDs)
	alreadyApplied := p.AlreadyApplied || applyRes.AlreadyApplied
	message := strings.TrimSpace(applyRes.Message)
	if message == "" {
		message = p.LastMessage
	}

	if _, markErr := hygStore.MarkOpportunityApplied(opp.ID); markErr != nil {
		if cur, exists := hygStore.GetOpportunity(opp.ID); exists && cur.Status == shared.HygieneStatusApplied {
			opp = cur
		} else {
			return errStep(), markErr
		}
	}

	if s.Host != nil {
		if oppKind != "" {
			s.Host.InvalidateLibraryKind(oppKind)
		}
		if opp.Service != "" {
			s.Host.InvalidateService(opp.Service)
		}
	}
	r.auditApplyOutcome(opp, oppKind, true)

	totalCounts := shared.SyncOperationCounts{
		Examined: len(opp.Items),
		Created:  p.Created + applyRes.Created,
		Updated:  p.Updated + applyRes.Updated,
		Deleted:  p.Deleted + applyRes.Deleted,
		Merged:   p.Merged + applyRes.Merged,
		Renamed:  p.Renamed + applyRes.Renamed,
		Skipped:  p.Skipped + applyRes.Skipped,
	}
	if !alreadyApplied && totalCounts.Created == 0 && totalCounts.Updated == 0 && totalCounts.Deleted == 0 && totalCounts.Merged == 0 && totalCounts.Renamed == 0 && len(allModified) > 0 {
		fillFallbackHygieneCounts(&totalCounts, len(allModified), applyRes.Effect, defaultEffect)
	}

	var finalEffect string
	if alreadyApplied && totalCounts.Created == 0 && totalCounts.Updated == 0 && totalCounts.Deleted == 0 && totalCounts.Merged == 0 && totalCounts.Renamed == 0 {
		finalEffect = shared.SyncEffectRead
		if message == "" {
			message = "Already applied upstream (no changes made)"
		}
	} else {
		declared := applyRes.Effect
		if declared == "" {
			declared = p.Effect
		}
		finalEffect = shared.DeriveSyncEffect(declared, false, totalCounts, defaultEffect)
	}

	progress := map[string]any{
		"opportunity_id":  opp.ID,
		"service":         opp.Service,
		"check_id":        opp.CheckID,
		"kind":            oppKind,
		"effect":          finalEffect,
		"status":          shared.HygieneStatusApplied,
		"steps_done":      p.StepsDone + 1,
		"applied_steps":   p.AppliedSteps + 1,
		"modified_count":  len(allModified),
		"created":         totalCounts.Created,
		"updated":         totalCounts.Updated,
		"deleted":         totalCounts.Deleted,
		"merged":          totalCounts.Merged,
		"renamed":         totalCounts.Renamed,
		"skipped":         totalCounts.Skipped,
		"already_applied": alreadyApplied,
	}
	if len(allModified) > 0 {
		progress["modified_ids"] = allModified
	}
	if message != "" {
		progress["message"] = message
		progress["summary"] = message
	}
	return SyncStep{
		Done:          true,
		Effect:        finalEffect,
		DryRun:        false,
		TargetService: opp.Service,
		CheckID:       opp.CheckID,
		Counts:        &totalCounts,
		Summary:       message,
		Progress:      progress,
	}, nil
}

func fillFallbackHygieneCounts(c *shared.SyncOperationCounts, modified int, resultEffect, defaultEffect string) {
	if modified <= 0 {
		return
	}
	eff := resultEffect
	if !shared.IsValidSyncEffect(eff) {
		eff = defaultEffect
	}
	switch shared.NormalizeSyncEffect(eff) {
	case shared.SyncEffectDelete:
		c.Deleted += modified
		c.Merged += modified
	case shared.SyncEffectWriteDelete:
		c.Updated += 1
		if modified > 1 {
			c.Deleted += modified - 1
			c.Merged += modified - 1
		}
	default:
		c.Updated += modified
	}
}

func (r *hygieneApplyRunner) runDryApplyStep(ctx context.Context, p HygieneApplyJobPayload, opp shared.CleanupOpportunity, oppKind string, provider connectors.HygieneProvider) (SyncStep, error) {
	dryErrStep := SyncStep{
		Effect:        shared.SyncEffectRead,
		DryRun:        true,
		TargetService: opp.Service,
		CheckID:       opp.CheckID,
	}
	dryOpp := opp
	if cname := strings.TrimSpace(p.CanonicalName); cname != "" {
		ctx = shared.WithHygieneCanonicalDisplayName(ctx, cname)
		payload := shared.CloneHygieneMap(opp.ActionPayload)
		if payload == nil {
			payload = map[string]any{}
		}
		payload[shared.HygieneCanonicalDisplayNameKey] = cname
		dryOpp.ActionPayload = payload
	}
	var res shared.HygieneApplyResult
	if dr, ok := provider.(connectors.HygieneDryRunner); ok {
		var err error
		res, err = dr.DryRunHygiene(ctx, dryOpp)
		if err != nil {
			terminal, retryAfter, wrapped := classifyHygieneError(err)
			redacted := scrubSignalError(wrapped.Error())
			redactedErr := redactHygieneSyncError(wrapped, redacted)
			dryErrStep.RetryAfter = retryAfter
			if terminal {
				return dryErrStep, redactedErr
			}
			return dryErrStep, redactedErr
		}
		if res.NextCursor != "" && !res.Done {
			p.StepsDone++
			p.Cursor = strings.TrimSpace(res.NextCursor)
			p.ModifiedIDs = mergeUniqueStrings(p.ModifiedIDs, res.ModifiedIDs)
			if strings.TrimSpace(res.Message) != "" {
				p.LastMessage = strings.TrimSpace(res.Message)
			}
			nextPayload, _ := json.Marshal(p)
			wouldCounts := shared.SyncOperationCounts{Examined: len(p.ModifiedIDs)}
			return SyncStep{
				Done:          false,
				Payload:       nextPayload,
				RetryAfter:    res.RetryAfter,
				Effect:        shared.SyncEffectRead,
				DryRun:        true,
				TargetService: opp.Service,
				CheckID:       opp.CheckID,
				Counts:        &wouldCounts,
				Progress: map[string]any{
					"opportunity_id": opp.ID,
					"service":        opp.Service,
					"check_id":       opp.CheckID,
					"kind":           oppKind,
					"effect":         shared.SyncEffectRead,
					"status":         opp.Status,
					"dry_run":        true,
					"steps_done":     p.StepsDone,
					"would_modify":   len(p.ModifiedIDs),
					"done":           false,
				},
			}, nil
		}
	}

	allModified := mergeUniqueStrings(p.ModifiedIDs, res.ModifiedIDs)
	wouldModify := len(allModified)
	if wouldModify == 0 {
		wouldModify = len(opp.Items)
	}
	msg := strings.TrimSpace(res.Message)
	if msg == "" {
		msg = p.LastMessage
	}
	summary := "Dry run: validated cleanup plan"
	if msg != "" {
		summary = "Dry run: " + msg
	} else if opp.ActionLabel != "" {
		summary = "Dry run: " + opp.ActionLabel
	}
	progress := map[string]any{
		"opportunity_id": opp.ID,
		"service":        opp.Service,
		"check_id":       opp.CheckID,
		"kind":           oppKind,
		"effect":         shared.SyncEffectRead,
		"status":         opp.Status,
		"dry_run":        true,
		"would_apply":    true,
		"would_modify":   wouldModify,
		"examined":       wouldModify,
		"applied":        false,
		"steps_done":     p.StepsDone + 1,
		"summary":        summary,
	}
	if opp.ActionLabel != "" {
		progress["action_label"] = opp.ActionLabel
	}
	if msg != "" {
		progress["message"] = msg
	}
	if len(allModified) > 0 {
		progress["would_modify_ids"] = allModified
	}
	dryCounts := shared.SyncOperationCounts{Examined: wouldModify}
	return SyncStep{
		Done:          true,
		Effect:        shared.SyncEffectRead,
		DryRun:        true,
		TargetService: opp.Service,
		CheckID:       opp.CheckID,
		Counts:        &dryCounts,
		Summary:       summary,
		Progress:      progress,
	}, nil
}

func (r *hygieneApplyRunner) auditApplyOutcome(opp shared.CleanupOpportunity, oppKind string, succeeded bool) {
	if r == nil || r.run == nil || r.run.Host == nil {
		return
	}
	target := strings.TrimSpace(opp.Service) + "/" + strings.TrimSpace(opp.CheckID)
	action := "hygiene.apply.completed"
	if !succeeded {
		action = "hygiene.apply.failed"
	}
	r.run.Host.AuditSyncAction(target, oppKind, action, succeeded)
}

func resolveHygieneCheckConnector(registry map[string]connectors.ServiceConnector, service, checkID string) (shared.HygieneCheckSpec, connectors.HygieneProvider, error) {
	if len(registry) == 0 {
		return shared.HygieneCheckSpec{}, nil, fmt.Errorf("%w: unknown service %q", ErrSyncTerminal, service)
	}
	conn, hasSvc := registry[service]
	if !hasSvc || conn == nil {
		return shared.HygieneCheckSpec{}, nil, fmt.Errorf("%w: unknown service %q", ErrSyncTerminal, service)
	}
	hp, ok := conn.(connectors.HygieneProvider)
	if !ok || hp == nil {
		return shared.HygieneCheckSpec{}, nil, fmt.Errorf("%w: service %q does not support hygiene checks", ErrSyncTerminal, service)
	}
	spec, provider, found := connectors.FindHygieneCheck(registry, service, checkID)
	if !found {
		return shared.HygieneCheckSpec{}, nil, fmt.Errorf("%w: %w", ErrSyncTerminal, connectors.ErrHygieneCheckNotFound)
	}
	return spec, provider, nil
}

func classifyHygieneError(err error) (terminal bool, retryAfter time.Duration, wrapped error) {
	if err == nil {
		return false, 0, nil
	}
	switch {
	case errors.Is(err, ErrSyncTerminal),
		errors.Is(err, kinds.ErrUnauthorized),
		errors.Is(err, connectors.ErrHygieneCheckNotFound),
		errors.Is(err, connectors.ErrHygieneReadOnly),
		errors.Is(err, shared.ErrHygieneConfig),
		errors.Is(err, hygiene.ErrStoreDisabled),
		isHygieneValidationError(err),
		isUnauthorizedErrorText(err):
		if errors.Is(err, ErrSyncTerminal) {
			return true, 0, err
		}
		return true, 0, fmt.Errorf("%w: %w", ErrSyncTerminal, err)
	}
	var sra *SyncRetryAfter
	if errors.As(err, &sra) {
		return false, sra.After, err
	}
	var hra *shared.HygieneRetryAfter
	if errors.As(err, &hra) {
		after := hra.After
		return false, after, &SyncRetryAfter{Err: err, After: after}
	}
	return false, 0, err
}

type redactedHygieneError struct {
	msg string
	err error
}

func (e *redactedHygieneError) Error() string { return e.msg }
func (e *redactedHygieneError) Unwrap() error { return e.err }

func redactHygieneSyncError(err error, redacted string) error {
	if err == nil {
		return nil
	}
	if redacted == "" {
		redacted = scrubSignalError(err.Error())
	}
	return &redactedHygieneError{msg: redacted, err: err}
}

func isUnauthorizedErrorText(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(strings.TrimSpace(err.Error()))
	return strings.Contains(msg, "unauthorized")
}

func isHygieneValidationError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "requires fingerprint") || strings.Contains(msg, "requires summary")
}

func mergeUniqueStrings(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, raw := range list {
			s := strings.TrimSpace(raw)
			if s == "" || seen[s] {
				continue
			}
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func registerHygieneRunners(reg *RunnerRegistry, run *Runners) {
	if reg == nil || run == nil {
		return
	}
	reg.Register(&hygieneCheckRunner{run: run})
	reg.Register(&hygieneApplyRunner{run: run})
}
