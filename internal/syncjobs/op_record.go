package syncjobs

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/shared"
)

// Provider-free, built-in-kind-free operation recording helpers (issue #443).
// Runners may optionally implement SyncEffectDeclarer or populate structured
// fields on SyncStep / standardized keys on SyncStep.Progress so the operation
// log stays generic across current and future sync paths.

// SyncEffectDeclarer is an optional interface a SyncRunner may implement to
// declare its default upstream effect ("read", "write", "delete", or
// "write_delete") for a job.
type SyncEffectDeclarer interface {
	DefaultEffect(job SyncJob) string
}

// defaultJobTypeEffect returns the default upstream effect for a known generic
// job type. Never names any provider or built-in library kind.
func defaultJobTypeEffect(jobType string) string {
	switch strings.TrimSpace(jobType) {
	case SyncJobTypeIngest, SyncJobTypeImport, SyncJobTypeLocalImport, SyncJobTypeFreshness,
		SyncJobTypeCanary, SyncJobTypeHygieneCheck, SyncJobTypeConflictReject,
		SyncJobTypeTombstoneDismiss:
		return shared.SyncEffectRead
	case SyncJobTypeMirror, SyncJobTypeRepair, SyncJobTypeConverge, SyncJobTypeConflictAccept,
		SyncJobTypeTombstoneRestore:
		return shared.SyncEffectWrite
	case SyncJobTypeHygieneApply, SyncJobTypeDeletePropagate, SyncJobTypeTombstoneCreate:
		return shared.SyncEffectDelete
	default:
		return shared.SyncEffectRead
	}
}

func runnerDefaultEffect(runner SyncRunner, job SyncJob) string {
	if d, ok := runner.(SyncEffectDeclarer); ok && d != nil {
		if eff := strings.ToLower(strings.TrimSpace(d.DefaultEffect(job))); shared.IsValidSyncEffect(eff) {
			return eff
		}
	}
	return defaultJobTypeEffect(job.JobType)
}

func normalizeJobTrigger(raw, jobType string, isApproval bool) string {
	if isApproval {
		return shared.SyncTriggerApproval
	}
	if s := strings.TrimSpace(raw); s != "" {
		return shared.NormalizeSyncTrigger(s)
	}
	if jobType == SyncJobTypeHygieneApply {
		return shared.SyncTriggerApproval
	}
	return shared.SyncTriggerSystem
}

func effectiveJobKind(job SyncJob, prog map[string]any) string {
	if k := progressString(prog, "kind"); k != "" {
		return k
	}
	if k := strings.TrimSpace(job.Kind); k != "" {
		return k
	}
	if k := payloadString(job.Payload, "kind"); k != "" {
		return k
	}
	return ""
}

func decodeProgressMap(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

func decodePayloadMap(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

func progressIntFrom(prog map[string]any, keys ...string) int {
	for _, k := range keys {
		if v, ok := prog[k]; ok {
			if n := progressInt(v); n != 0 {
				return n
			}
		}
	}
	return 0
}

func progressBool(prog map[string]any, key string) bool {
	if prog == nil {
		return false
	}
	b, _ := prog[key].(bool)
	return b
}

func progressString(prog map[string]any, key string) string {
	if prog == nil {
		return ""
	}
	s, _ := prog[key].(string)
	return strings.TrimSpace(s)
}

func payloadBool(raw json.RawMessage, key string) bool {
	m := decodePayloadMap(raw)
	if m == nil {
		return false
	}
	b, _ := m[key].(bool)
	return b
}

func payloadString(raw json.RawMessage, key string) string {
	m := decodePayloadMap(raw)
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}

func extractOperationCounts(prog map[string]any, explicit *shared.SyncOperationCounts) shared.SyncOperationCounts {
	var c shared.SyncOperationCounts
	if prog != nil {
		c.Examined = progressIntFrom(prog, shared.SyncProgressExamined, "checked", "listed", "planned")
		c.Created = progressIntFrom(prog, shared.SyncProgressCreated, "copied")
		c.Updated = progressIntFrom(prog, shared.SyncProgressUpdated, "modified_count")
		c.Deleted = progressIntFrom(prog, shared.SyncProgressDeleted, "deleted_count")
		c.Skipped = progressIntFrom(prog, shared.SyncProgressSkipped, "skipped")
		c.Failed = progressIntFrom(prog, shared.SyncProgressFailed, "failed")
		c.Merged = progressIntFrom(prog, shared.SyncProgressMerged, "merged_count")
		c.Renamed = progressIntFrom(prog, shared.SyncProgressRenamed)
		// Don't treat hygiene_check's modified_count as updated/deleted if absent,
		// and don't count would_modify (dry run) as actual mutation counts.
		if progressBool(prog, shared.SyncProgressDryRun) || progressBool(prog, "would_apply") {
			c.Created = 0
			c.Updated = 0
			c.Deleted = 0
			c.Merged = 0
			c.Renamed = 0
		}
		extra := make(map[string]int)
		for _, k := range []string{
			"stored", "listed", "in_sync", "stale", "missing", "total",
			"opportunities_found", "opportunities_new", "opportunities_cleared",
			"conflicts", "matched", "would_conflict", "would_create", "would_modify",
			"would_copy",
		} {
			if v := progressIntFrom(prog, k); v > 0 {
				extra[k] = v
			}
		}
		if len(extra) > 0 {
			c.Extra = extra
		}
	}
	if explicit != nil {
		if explicit.Examined != 0 {
			c.Examined = explicit.Examined
		}
		if explicit.Created != 0 {
			c.Created = explicit.Created
		}
		if explicit.Updated != 0 {
			c.Updated = explicit.Updated
		}
		if explicit.Deleted != 0 {
			c.Deleted = explicit.Deleted
		}
		if explicit.Skipped != 0 {
			c.Skipped = explicit.Skipped
		}
		if explicit.Failed != 0 {
			c.Failed = explicit.Failed
		}
		if explicit.Merged != 0 {
			c.Merged = explicit.Merged
		}
		if explicit.Renamed != 0 {
			c.Renamed = explicit.Renamed
		}
		if len(explicit.Extra) > 0 {
			if c.Extra == nil {
				c.Extra = make(map[string]int, len(explicit.Extra))
			}
			for k, v := range explicit.Extra {
				if v != 0 {
					c.Extra[k] = v
				}
			}
		}
	}
	return c
}

func formatOperationSummary(jobType, effect string, dryRun bool, outcome string, counts shared.SyncOperationCounts, prog map[string]any) string {
	if outcome == shared.SyncOutcomeFailed || outcome == shared.SyncOutcomeCanceled {
		return ""
	}
	switch jobType {
	case SyncJobTypeIngest, SyncJobTypeImport:
		stored := progressIntFrom(prog, "stored")
		listed := progressIntFrom(prog, "listed")
		skipped := counts.Skipped
		verb := "Ingested"
		if jobType == SyncJobTypeImport {
			verb = "Imported"
		}
		if stored > 0 {
			if skipped > 0 {
				return fmt.Sprintf("%s %d (%d listed, %d skipped)", verb, stored, listed, skipped)
			}
			return fmt.Sprintf("%s %d (%d listed)", verb, stored, listed)
		}
		if listed > 0 || skipped > 0 {
			return fmt.Sprintf("Listed %d (%d skipped)", listed, skipped)
		}
		return verb + " completed"

	case SyncJobTypeFreshness:
		checked := progressIntFrom(prog, "checked")
		inSync := progressIntFrom(prog, "in_sync")
		stale := progressIntFrom(prog, "stale")
		missing := progressIntFrom(prog, "missing")
		if checked > 0 || counts.Skipped > 0 {
			s := fmt.Sprintf("Checked %d (%d in sync, %d stale, %d missing)", checked, inSync, stale, missing)
			if counts.Skipped > 0 {
				s += fmt.Sprintf(", %d skipped", counts.Skipped)
			}
			return s
		}
		return "Freshness check completed"

	case SyncJobTypeCanary:
		listed := progressIntFrom(prog, "listed")
		total := progressIntFrom(prog, "total")
		if total > 0 || listed > 0 {
			return fmt.Sprintf("Checked upstream response (%d/%d items)", listed, total)
		}
		return "Canary check passed"

	case SyncJobTypeHygieneCheck:
		if progressBool(prog, "skipped") {
			return "Hygiene check disabled — skipped"
		}
		found := progressIntFrom(prog, "opportunities_found")
		newCount := progressIntFrom(prog, "opportunities_new")
		cleared := progressIntFrom(prog, "opportunities_cleared")
		s := fmt.Sprintf("Found %d open (%d new, %d cleared)", found, newCount, cleared)
		return s

	case SyncJobTypeHygieneApply:
		if progressBool(prog, "already_applied") {
			return "Already applied upstream (no changes made)"
		}
		if dryRun {
			if msg := progressString(prog, "message"); msg != "" {
				return "Dry run: " + msg
			}
			would := progressIntFrom(prog, "would_modify")
			if would > 0 {
				return fmt.Sprintf("Dry run: validated plan (%d would change)", would)
			}
			if action := progressString(prog, "action_label"); action != "" {
				return "Dry run: " + action
			}
			return "Dry run: validated cleanup plan"
		}
		if msg := progressString(prog, "message"); msg != "" {
			return msg
		}
		return formatCountsPhrase("Applied cleanup", counts)

	case SyncJobTypeMirror, SyncJobTypeRepair:
		if dryRun {
			planned := counts.Examined
			if planned == 0 {
				planned = progressIntFrom(prog, "planned")
			}
			return fmt.Sprintf("Dry run: %d planned, %d skipped", planned, counts.Skipped)
		}
		verb := "Mirrored"
		if jobType == SyncJobTypeRepair {
			verb = "Repaired"
		}
		return formatCountsPhrase(verb, counts)

	case SyncJobTypeConverge:
		if note := progressString(prog, "note"); note != "" {
			return note
		}
		if dryRun {
			wouldCreate := progressIntFrom(prog, "would_create")
			matched := progressIntFrom(prog, "matched")
			wouldConflict := progressIntFrom(prog, "would_conflict")
			s := fmt.Sprintf("Dry run: %d to create, %d matched", wouldCreate, matched)
			if wouldConflict > 0 {
				s += fmt.Sprintf(", %d would conflict", wouldConflict)
			}
			return s
		}
		return formatCountsPhrase("Converged", counts)
	}

	if dryRun {
		return formatCountsPhrase("Dry run", counts)
	}
	if shared.IsMutatingSyncEffect(effect) {
		return formatCountsPhrase("Updated upstream", counts)
	}
	if !counts.IsZero() {
		return formatCountsPhrase("Completed", counts)
	}
	return ""
}

func formatCountsPhrase(prefix string, c shared.SyncOperationCounts) string {
	var parts []string
	if c.Created > 0 {
		parts = append(parts, fmt.Sprintf("%d created", c.Created))
	}
	if c.Updated > 0 {
		parts = append(parts, fmt.Sprintf("%d updated", c.Updated))
	}
	if c.Deleted > 0 {
		parts = append(parts, fmt.Sprintf("%d deleted", c.Deleted))
	}
	if c.Merged > 0 {
		parts = append(parts, fmt.Sprintf("%d merged", c.Merged))
	}
	if c.Renamed > 0 {
		parts = append(parts, fmt.Sprintf("%d renamed", c.Renamed))
	}
	if c.Skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", c.Skipped))
	}
	if c.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", c.Failed))
	}
	if len(parts) == 0 {
		if c.Examined > 0 {
			return fmt.Sprintf("%s (%d examined)", prefix, c.Examined)
		}
		return prefix
	}
	return prefix + ": " + strings.Join(parts, ", ")
}

func resolveOperationOutcome(explicit string, step SyncStep, err error, counts shared.SyncOperationCounts) string {
	if err != nil {
		if strings.TrimSpace(explicit) != "" && shared.IsValidSyncOutcome(explicit) {
			return shared.NormalizeSyncOutcome(explicit)
		}
		return shared.SyncOutcomeFailed
	}
	if strings.TrimSpace(step.Outcome) != "" && shared.IsValidSyncOutcome(step.Outcome) {
		return shared.NormalizeSyncOutcome(step.Outcome)
	}
	if strings.TrimSpace(explicit) != "" && shared.IsValidSyncOutcome(explicit) {
		return shared.NormalizeSyncOutcome(explicit)
	}
	if step.Partial || progressBool(step.Progress, shared.SyncProgressPartial) || progressBool(step.Progress, "partial") {
		return shared.SyncOutcomePartial
	}
	if counts.Failed > 0 {
		return shared.SyncOutcomePartial
	}
	return shared.SyncOutcomeSucceeded
}

func buildJobOperation(job SyncJob, runner SyncRunner, step SyncStep, runErr error, outcome string, startedAt, finishedAt time.Time) SyncOperation {
	prog := step.Progress
	if len(prog) == 0 {
		prog = decodeProgressMap(job.Progress)
	}
	dryRun := step.DryRun || progressBool(prog, shared.SyncProgressDryRun) || payloadBool(job.Payload, "dry_run")
	counts := extractOperationCounts(prog, step.Counts)
	if dryRun {
		// Dry runs never count as upstream writes or deletes.
		counts.Created = 0
		counts.Updated = 0
		counts.Deleted = 0
		counts.Merged = 0
		counts.Renamed = 0
	}

	declaredEffect := strings.TrimSpace(step.Effect)
	if declaredEffect == "" {
		declaredEffect = progressString(prog, shared.SyncProgressEffect)
	}
	fallbackEffect := runnerDefaultEffect(runner, job)

	var effect string
	alreadyAppliedNoop := runErr == nil && progressBool(prog, "already_applied") &&
		counts.Created == 0 && counts.Updated == 0 && counts.Deleted == 0 &&
		counts.Merged == 0 && counts.Renamed == 0
	if alreadyAppliedNoop {
		effect = shared.SyncEffectRead
	} else {
		effect = shared.DeriveSyncEffect(declaredEffect, dryRun, counts, fallbackEffect)
	}

	service := strings.TrimSpace(step.TargetService)
	if service == "" {
		service = progressString(prog, shared.SyncProgressTargetService)
	}
	if service == "" {
		service = progressString(prog, shared.SyncProgressTarget)
	}
	if service == "" {
		service = progressString(prog, "service")
	}
	if service == "" {
		service = payloadString(job.Payload, "target_service")
	}
	if service == "" {
		service = strings.TrimSpace(job.Service)
	}

	sourceService := strings.TrimSpace(step.SourceService)
	if sourceService == "" {
		sourceService = progressString(prog, shared.SyncProgressSourceService)
	}
	if sourceService == "" {
		sourceService = payloadString(job.Payload, "source_service")
	}

	checkID := strings.TrimSpace(step.CheckID)
	if checkID == "" {
		checkID = progressString(prog, shared.SyncProgressCheckID)
	}
	if checkID == "" {
		checkID = payloadString(job.Payload, "check_id")
	}

	kind := effectiveJobKind(job, prog)
	opOutcome := resolveOperationOutcome(outcome, step, runErr, counts)

	summary := strings.TrimSpace(step.Summary)
	if summary == "" {
		summary = progressString(prog, shared.SyncProgressSummary)
	}
	if summary == "" {
		summary = formatOperationSummary(job.JobType, effect, dryRun, opOutcome, counts, prog)
	}

	var errText, errClass string
	if runErr != nil {
		errText = runErr.Error()
		errClass, _ = ClassifyError(runErr, job.Attempts, step.RetryAfter)
	}

	if startedAt.IsZero() {
		startedAt = job.StartedAt
	}
	if startedAt.IsZero() {
		startedAt = finishedAt
	}
	durMS := int64(0)
	if !startedAt.IsZero() && finishedAt.After(startedAt) {
		durMS = finishedAt.Sub(startedAt).Milliseconds()
	}

	return SyncOperation{
		JobID:         job.ID,
		Trigger:       normalizeJobTrigger(job.Trigger, job.JobType, job.JobType == SyncJobTypeHygieneApply),
		Service:       service,
		SourceService: sourceService,
		Kind:          kind,
		JobType:       job.JobType,
		CheckID:       checkID,
		Effect:        effect,
		Outcome:       opOutcome,
		DryRun:        dryRun,
		Counts:        counts,
		Summary:       summary,
		Error:         errText,
		ErrorClass:    errClass,
		StartedAt:     startedAt,
		FinishedAt:    finishedAt,
		DurationMS:    durMS,
	}
}

// RecordLocalImportOperation appends a durable read-only sync operation record
// for a synchronous admin local-import-store call (POST /v1/admin/{store}/import).
// Fail-open when the job store is disabled.
func (r *Runners) RecordLocalImportOperation(res shared.LocalImportOperationResult, runErr error, startedAt, finishedAt time.Time) {
	if r == nil || r.Jobs == nil || !r.Jobs.Enabled() {
		return
	}
	r.Jobs.RecordLocalImportOperation(res, runErr, startedAt, finishedAt)
}

// RecordLocalImportOperation appends a durable read-only sync operation record
// for a synchronous local-import-store execution (fail-open).
func (s *JobStore) RecordLocalImportOperation(res shared.LocalImportOperationResult, runErr error, startedAt, finishedAt time.Time) {
	if s == nil || !s.Enabled() {
		return
	}
	service := strings.TrimSpace(res.Service)
	kind := strings.TrimSpace(res.Kind)
	jobType := SyncJobTypeLocalImport
	outcome := shared.SyncOutcomeSucceeded
	var errText, errClass string
	switch {
	case runErr != nil:
		outcome = shared.SyncOutcomeFailed
		errText = runErr.Error()
		errClass, _ = ClassifyError(runErr, 1, 0)
	case strings.TrimSpace(res.Error) != "" && res.Stored == 0:
		outcome = shared.SyncOutcomeFailed
		errText = strings.TrimSpace(res.Error)
		errClass = SyncErrorClassTerminal
	case res.Partial || (res.Failed > 0 && res.Stored > 0):
		outcome = shared.SyncOutcomePartial
		if strings.TrimSpace(res.Error) != "" {
			errText = strings.TrimSpace(res.Error)
		}
	case res.Failed > 0 && res.Stored == 0:
		outcome = shared.SyncOutcomeFailed
		errText = strings.TrimSpace(res.Error)
		errClass = SyncErrorClassTerminal
	}
	counts := shared.SyncOperationCounts{
		Examined: res.Examined,
		Skipped:  res.Skipped,
		Failed:   res.Failed,
	}
	if res.Stored > 0 {
		counts.Extra = map[string]int{"stored": res.Stored}
	}
	summary := strings.TrimSpace(res.Summary)
	if summary == "" {
		prog := map[string]any{"stored": res.Stored, "skipped": res.Skipped, "failed": res.Failed}
		summary = formatOperationSummary(jobType, shared.SyncEffectRead, false, outcome, counts, prog)
	}
	var durMS int64
	if finishedAt.After(startedAt) {
		durMS = finishedAt.Sub(startedAt).Milliseconds()
	}
	_, _ = s.RecordOperation(SyncOperation{
		Trigger:    shared.SyncTriggerManual,
		Service:    service,
		Kind:       kind,
		JobType:    jobType,
		Effect:     shared.SyncEffectRead,
		Outcome:    outcome,
		Counts:     counts,
		Summary:    summary,
		Error:      errText,
		ErrorClass: errClass,
		StartedAt:  startedAt,
		FinishedAt: finishedAt,
		DurationMS: durMS,
	})
}
