package syncjobs

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/shared"
)

// Durable, append-only sync operation log (issue #443). Co-located in the sync
// SQLite database (copy_ledger.db / sync_jobs.db) so every sync execution
// survives queue re-enqueues and 7-day job pruning. Fail-open on write: a
// disabled or broken store never blocks sync runners or library reads.

const (
	// DefaultSyncOpRetention is how long recorded sync operations stay
	// queryable before housekeeping prunes them (distinct from the 7-day
	// finished sync_jobs queue retention).
	DefaultSyncOpRetention = 30 * 24 * time.Hour

	// DefaultSyncOpListLimit and MaxSyncOpListLimit bound page sizes.
	DefaultSyncOpListLimit = 50
	MaxSyncOpListLimit     = 200

	// defaultRecentMutationsLimit bounds the recent_mutations list in summaries.
	defaultRecentMutationsLimit = 10

	// maxOpSummaryLen bounds human-readable summary text.
	maxOpSummaryLen = 280

	// maxOpExtraKeys bounds extra summary counters persisted per operation.
	maxOpExtraKeys = 16
)

const syncOperationsSchema = `
CREATE TABLE IF NOT EXISTS sync_operations (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  job_id TEXT NOT NULL DEFAULT '',
  trigger TEXT NOT NULL DEFAULT 'system',
  service TEXT NOT NULL DEFAULT '',
  source_service TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL DEFAULT '',
  job_type TEXT NOT NULL,
  check_id TEXT NOT NULL DEFAULT '',
  effect TEXT NOT NULL DEFAULT 'read',
  outcome TEXT NOT NULL DEFAULT 'succeeded',
  dry_run INTEGER NOT NULL DEFAULT 0,
  examined INTEGER NOT NULL DEFAULT 0,
  created INTEGER NOT NULL DEFAULT 0,
  updated INTEGER NOT NULL DEFAULT 0,
  deleted INTEGER NOT NULL DEFAULT 0,
  skipped INTEGER NOT NULL DEFAULT 0,
  failed INTEGER NOT NULL DEFAULT 0,
  merged INTEGER NOT NULL DEFAULT 0,
  renamed INTEGER NOT NULL DEFAULT 0,
  extra_counts TEXT NOT NULL DEFAULT '{}',
  summary TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  error_class TEXT NOT NULL DEFAULT '',
  started_at TEXT NOT NULL,
  finished_at TEXT NOT NULL,
  duration_ms INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS sync_operations_finished ON sync_operations(finished_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS sync_operations_service ON sync_operations(service, finished_at DESC);
CREATE INDEX IF NOT EXISTS sync_operations_kind ON sync_operations(kind, finished_at DESC);
CREATE INDEX IF NOT EXISTS sync_operations_job_type ON sync_operations(job_type, finished_at DESC);
CREATE INDEX IF NOT EXISTS sync_operations_effect ON sync_operations(effect, finished_at DESC);
CREATE INDEX IF NOT EXISTS sync_operations_outcome ON sync_operations(outcome, finished_at DESC);
`

// SyncOperation is one durable, append-only record of a sync execution or
// per-target fan-out leg (canonical product term: sync operation).
type SyncOperation struct {
	ID            string                     `json:"id"`
	JobID         string                     `json:"job_id,omitempty"`
	Trigger       string                     `json:"trigger"`
	Service       string                     `json:"service,omitempty"`
	SourceService string                     `json:"source_service,omitempty"`
	Kind          string                     `json:"kind,omitempty"`
	JobType       string                     `json:"job_type"`
	CheckID       string                     `json:"check_id,omitempty"`
	Effect        string                     `json:"effect"`
	Outcome       string                     `json:"outcome"`
	DryRun        bool                       `json:"dry_run,omitempty"`
	Counts        shared.SyncOperationCounts `json:"counts"`
	Summary       string                     `json:"summary,omitempty"`
	Error         string                     `json:"error,omitempty"`
	ErrorClass    string                     `json:"error_class,omitempty"`
	StartedAt     time.Time                  `json:"started_at"`
	FinishedAt    time.Time                  `json:"finished_at"`
	DurationMS    int64                      `json:"duration_ms"`
}

// SyncOperationFilter narrows ListOperations queries (issue #443).
type SyncOperationFilter struct {
	Service  string
	Services []string
	Kind     string
	Kinds    []string
	JobTypes []string
	Effect   string
	Outcome  string
	Window   string
	Since    time.Time
	Until    time.Time
	Limit    int
	Offset   int
}

// SyncOperationPage is a paginated newest-first list of sync operations.
type SyncOperationPage struct {
	Operations []SyncOperation `json:"operations"`
	Total      int             `json:"total"`
	Limit      int             `json:"limit"`
	Offset     int             `json:"offset"`
	HasMore    bool            `json:"has_more"`
}

// SyncOperationSummaryFilter scopes SummarizeOperations rollups.
type SyncOperationSummaryFilter struct {
	Window  string
	Service string
	Kind    string
	Since   time.Time
	Until   time.Time
}

// SyncEffectCounts holds rolled-up operation and item counts for a total or
// breakdown bucket.
type SyncEffectCounts struct {
	Total       int `json:"total"`
	Succeeded   int `json:"succeeded"`
	Partial     int `json:"partial"`
	Failed      int `json:"failed"`
	Canceled    int `json:"canceled"`
	ReadOnly    int `json:"read_only"`
	Mutating    int `json:"mutating"`
	Writes      int `json:"writes"`
	Deletes     int `json:"deletes"`
	Examined    int `json:"examined"`
	Created     int `json:"created"`
	Updated     int `json:"updated"`
	Deleted     int `json:"deleted"`
	Merged      int `json:"merged"`
	Renamed     int `json:"renamed"`
	Skipped     int `json:"skipped"`
	FailedItems int `json:"failed_items"`
}

// SyncGroupSummary is one bucket in a sync activity breakdown (by service,
// library kind, or job type).
type SyncGroupSummary struct {
	Key    string          `json:"key"`
	Label  string          `json:"label,omitempty"`
	Counts SyncEffectCounts `json:"counts"`
}

// SyncActivitySummary is the rolled-up sync activity summary over a time window
// (canonical product term: sync activity summary).
type SyncActivitySummary struct {
	Window          string             `json:"window"`
	Since           time.Time          `json:"since,omitempty"`
	Until           time.Time          `json:"until,omitempty"`
	Service         string             `json:"service,omitempty"`
	Kind            string             `json:"kind,omitempty"`
	Totals          SyncEffectCounts   `json:"totals"`
	ByService       []SyncGroupSummary `json:"by_service"`
	ByKind          []SyncGroupSummary `json:"by_kind"`
	ByJobType       []SyncGroupSummary `json:"by_job_type"`
	RecentMutations []SyncOperation    `json:"recent_mutations"`
}

// SyncFacetCount is one observed facet value and its recorded operation count.
type SyncFacetCount struct {
	ID    string `json:"id"`
	Count int    `json:"count"`
}

// SyncObservedFacets holds distinct non-empty services, kinds, and job types
// recorded in sync_operations history.
type SyncObservedFacets struct {
	Services []SyncFacetCount `json:"services"`
	Kinds    []SyncFacetCount `json:"kinds"`
	JobTypes []SyncFacetCount `json:"job_types"`
}

// OperationStore persists and queries the append-only sync_operations table.
// Empty path and nil db disable persistence (fail-open).
type OperationStore struct {
	db       *sql.DB
	path     string
	own      bool
	now      func() time.Time
	retention time.Duration
}

// OpenOperationStore opens the sync_operations table. When shared is non-nil
// the table is created in that handle (co-located with sync_jobs); a nil shared
// handle with a non-empty path opens its own SQLite database. Empty path with
// nil shared returns a disabled store.
func OpenOperationStore(shared *sql.DB, path string) (*OperationStore, error) {
	clock := func() time.Time { return time.Now().UTC() }
	if shared != nil {
		if err := initSyncOperationsSchema(shared); err != nil {
			return nil, err
		}
		return &OperationStore{db: shared, path: path, now: clock, retention: DefaultSyncOpRetention}, nil
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return &OperationStore{now: clock, retention: DefaultSyncOpRetention}, nil
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil && !os.IsExist(err) {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(`PRAGMA busy_timeout=5000`); err != nil {
		db.Close()
		return nil, err
	}
	if err := initSyncOperationsSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	return &OperationStore{db: db, path: path, own: true, now: clock, retention: DefaultSyncOpRetention}, nil
}

func initSyncOperationsSchema(db *sql.DB) error {
	if _, err := db.Exec(syncOperationsSchema); err != nil {
		return fmt.Errorf("sync operations schema: %w", err)
	}
	return nil
}

// Close releases the handle when this store owns it.
func (s *OperationStore) Close() error {
	if s == nil || s.db == nil || !s.own {
		return nil
	}
	return s.db.Close()
}

// Enabled reports whether the store can persist and query operations.
func (s *OperationStore) Enabled() bool {
	return s != nil && s.db != nil
}

// Path returns the on-disk SQLite path ("" when disabled).
func (s *OperationStore) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// SetRetention configures how long recorded operations are retained before
// pruning. Non-positive values keep the default retention.
func (s *OperationStore) SetRetention(d time.Duration) {
	if s == nil || d <= 0 {
		return
	}
	s.retention = d
}

// Retention returns the configured retention window.
func (s *OperationStore) Retention() time.Duration {
	if s == nil || s.retention <= 0 {
		return DefaultSyncOpRetention
	}
	return s.retention
}

func (s *OperationStore) clock() time.Time {
	if s == nil || s.now == nil {
		return time.Now().UTC()
	}
	return s.now()
}

// RecordOperation appends one sync operation record. Fail-open when disabled.
func (s *OperationStore) RecordOperation(op SyncOperation) (SyncOperation, error) {
	if !s.Enabled() {
		return normalizeSyncOperation(op, time.Now().UTC())
	}
	return recordSyncOperationOn(s.db, op, s.clock())
}

// ListOperations returns matching operations newest-first with pagination.
func (s *OperationStore) ListOperations(f SyncOperationFilter) (SyncOperationPage, error) {
	if !s.Enabled() {
		limit := f.Limit
		if limit <= 0 || limit > MaxSyncOpListLimit {
			limit = DefaultSyncOpListLimit
		}
		return SyncOperationPage{Operations: []SyncOperation{}, Limit: limit, Offset: max0(f.Offset)}, nil
	}
	return listSyncOperationsOn(s.db, f, s.clock())
}

// SummarizeOperations computes rolled-up sync activity totals and breakdowns.
func (s *OperationStore) SummarizeOperations(f SyncOperationSummaryFilter) (SyncActivitySummary, error) {
	if !s.Enabled() {
		return emptySyncActivitySummary(f, s.clock())
	}
	return summarizeSyncOperationsOn(s.db, f, s.clock())
}

// ObservedFacets returns distinct non-empty services, library kinds, and job
// types recorded in sync_operations history.
func (s *OperationStore) ObservedFacets() SyncObservedFacets {
	if !s.Enabled() {
		return SyncObservedFacets{
			Services: []SyncFacetCount{},
			Kinds:    []SyncFacetCount{},
			JobTypes: []SyncFacetCount{},
		}
	}
	return queryObservedFacetsOn(s.db)
}

// PruneOperations drops sync operations older than retain (or configured
// retention when retain <= 0).
func (s *OperationStore) PruneOperations(retain time.Duration) (int, error) {
	if !s.Enabled() {
		return 0, nil
	}
	if retain <= 0 {
		retain = s.Retention()
	}
	return pruneSyncOperationsOn(s.db, s.clock(), retain)
}

// --- JobStore convenience methods (co-located sync_operations) ---

// SetOperationRetention configures how long recorded sync operations stay in
// the sync database before housekeeping prunes them.
func (s *JobStore) SetOperationRetention(d time.Duration) {
	if s == nil || d <= 0 {
		return
	}
	s.opRetention = d
}

// OperationRetention returns the configured sync operation retention window.
func (s *JobStore) OperationRetention() time.Duration {
	if s == nil || s.opRetention <= 0 {
		return DefaultSyncOpRetention
	}
	return s.opRetention
}

// SetTombstoneRetention configures the recovery window for sync tombstones
// before housekeeping expires/prunes them (issue #369).
func (s *JobStore) SetTombstoneRetention(d time.Duration) {
	if s == nil || d <= 0 {
		return
	}
	s.tombstoneRetention = d
}

// TombstoneRetention returns the configured sync tombstone recovery window.
func (s *JobStore) TombstoneRetention() time.Duration {
	if s == nil || s.tombstoneRetention <= 0 {
		return DefaultTombstoneRetention
	}
	return s.tombstoneRetention
}

// RecordOperation appends one sync operation record to sync_operations.
// Fail-open when disabled or when the table cannot be written.
func (s *JobStore) RecordOperation(op SyncOperation) (SyncOperation, error) {
	if !s.Enabled() {
		return normalizeSyncOperation(op, time.Now().UTC())
	}
	return recordSyncOperationOn(s.db, op, s.clock())
}

// ListOperations returns matching sync operations newest-first with pagination.
func (s *JobStore) ListOperations(f SyncOperationFilter) (SyncOperationPage, error) {
	limit := f.Limit
	if limit <= 0 || limit > MaxSyncOpListLimit {
		limit = DefaultSyncOpListLimit
	}
	offset := max0(f.Offset)
	if !s.Enabled() {
		return SyncOperationPage{Operations: []SyncOperation{}, Limit: limit, Offset: offset}, nil
	}
	return listSyncOperationsOn(s.db, f, s.clock())
}

// SummarizeOperations rolls up recorded sync operations over a time window.
func (s *JobStore) SummarizeOperations(f SyncOperationSummaryFilter) (SyncActivitySummary, error) {
	if !s.Enabled() {
		return emptySyncActivitySummary(f, s.clock())
	}
	return summarizeSyncOperationsOn(s.db, f, s.clock())
}

// ObservedOperationFacets returns distinct non-empty services, kinds, and job
// types present in recorded sync_operations rows.
func (s *JobStore) ObservedOperationFacets() SyncObservedFacets {
	if !s.Enabled() {
		return SyncObservedFacets{
			Services: []SyncFacetCount{},
			Kinds:    []SyncFacetCount{},
			JobTypes: []SyncFacetCount{},
		}
	}
	return queryObservedFacetsOn(s.db)
}

// PruneOperations drops sync operations older than retain (or the store's
// configured operation retention when retain <= 0).
func (s *JobStore) PruneOperations(retain time.Duration) (int, error) {
	if !s.Enabled() {
		return 0, nil
	}
	if retain <= 0 {
		retain = s.OperationRetention()
	}
	return pruneSyncOperationsOn(s.db, s.clock(), retain)
}

// --- shared SQLite implementation ---

func normalizeSyncOperation(op SyncOperation, now time.Time) (SyncOperation, error) {
	op.JobID = strings.TrimSpace(op.JobID)
	op.Service = strings.TrimSpace(op.Service)
	op.SourceService = strings.TrimSpace(op.SourceService)
	op.Kind = strings.TrimSpace(op.Kind)
	op.JobType = strings.TrimSpace(op.JobType)
	op.CheckID = strings.TrimSpace(op.CheckID)
	if op.JobType == "" {
		return op, fmt.Errorf("sync operation requires job_type")
	}
	op.Trigger = shared.NormalizeSyncTrigger(op.Trigger)
	op.Outcome = shared.NormalizeSyncOutcome(op.Outcome)
	op.Effect = shared.NormalizeSyncEffect(op.Effect)
	if op.DryRun {
		// Dry-run executions never mutate upstream services.
		op.Effect = shared.SyncEffectRead
	}
	op.Counts = sanitizeOpCounts(op.Counts)
	op.Summary = scrubOperationText(op.Summary, maxOpSummaryLen)
	op.Error = scrubSignalError(op.Error)
	op.ErrorClass = strings.TrimSpace(op.ErrorClass)
	if op.StartedAt.IsZero() && op.FinishedAt.IsZero() {
		op.FinishedAt = now.UTC()
		op.StartedAt = op.FinishedAt
	} else if op.FinishedAt.IsZero() {
		op.FinishedAt = now.UTC()
		if op.StartedAt.After(op.FinishedAt) {
			op.StartedAt = op.FinishedAt
		}
	} else if op.StartedAt.IsZero() {
		op.StartedAt = op.FinishedAt
	} else {
		op.StartedAt = op.StartedAt.UTC()
		op.FinishedAt = op.FinishedAt.UTC()
	}
	if op.DurationMS < 0 {
		op.DurationMS = 0
	}
	if op.DurationMS == 0 && op.FinishedAt.After(op.StartedAt) {
		op.DurationMS = op.FinishedAt.Sub(op.StartedAt).Milliseconds()
	}
	return op, nil
}

func sanitizeOpCounts(c shared.SyncOperationCounts) shared.SyncOperationCounts {
	if c.Examined < 0 {
		c.Examined = 0
	}
	if c.Created < 0 {
		c.Created = 0
	}
	if c.Updated < 0 {
		c.Updated = 0
	}
	if c.Deleted < 0 {
		c.Deleted = 0
	}
	if c.Skipped < 0 {
		c.Skipped = 0
	}
	if c.Failed < 0 {
		c.Failed = 0
	}
	if c.Merged < 0 {
		c.Merged = 0
	}
	if c.Renamed < 0 {
		c.Renamed = 0
	}
	if len(c.Extra) > 0 {
		keys := make([]string, 0, len(c.Extra))
		for k, v := range c.Extra {
			k = strings.TrimSpace(k)
			if k == "" || len(k) > 64 || v <= 0 {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(keys) > maxOpExtraKeys {
			keys = keys[:maxOpExtraKeys]
		}
		if len(keys) == 0 {
			c.Extra = nil
		} else {
			clean := make(map[string]int, len(keys))
			for _, k := range keys {
				clean[k] = c.Extra[k]
			}
			c.Extra = clean
		}
	}
	return c
}

func scrubOperationText(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = scrubSignalError(s)
	if maxLen > 0 {
		runes := []rune(s)
		if len(runes) > maxLen {
			s = string(runes[:maxLen]) + "…"
		}
	}
	return s
}

func recordSyncOperationOn(db *sql.DB, op SyncOperation, now time.Time) (SyncOperation, error) {
	if db == nil {
		return op, nil
	}
	op, err := normalizeSyncOperation(op, now)
	if err != nil {
		return op, err
	}
	extraJSON := "{}"
	if len(op.Counts.Extra) > 0 {
		if b, merr := json.Marshal(op.Counts.Extra); merr == nil {
			extraJSON = string(b)
		}
	}
	dryRunInt := 0
	if op.DryRun {
		dryRunInt = 1
	}
	var id int64
	err = db.QueryRow(`
INSERT INTO sync_operations (
  job_id, trigger, service, source_service, kind, job_type, check_id,
  effect, outcome, dry_run,
  examined, created, updated, deleted, skipped, failed, merged, renamed,
  extra_counts, summary, error, error_class,
  started_at, finished_at, duration_ms
) VALUES (?,?,?,?,?,?,?, ?,?,?, ?,?,?,?,?,?,?,?, ?,?,?,?, ?,?,?)
RETURNING id
`,
		op.JobID, op.Trigger, op.Service, op.SourceService, op.Kind, op.JobType, op.CheckID,
		op.Effect, op.Outcome, dryRunInt,
		op.Counts.Examined, op.Counts.Created, op.Counts.Updated, op.Counts.Deleted,
		op.Counts.Skipped, op.Counts.Failed, op.Counts.Merged, op.Counts.Renamed,
		extraJSON, op.Summary, op.Error, op.ErrorClass,
		formatSyncTime(op.StartedAt), formatSyncTime(op.FinishedAt), op.DurationMS,
	).Scan(&id)
	if err != nil {
		return op, err
	}
	op.ID = fmt.Sprint(id)
	return op, nil
}

const syncOperationColumns = `id, job_id, trigger, service, source_service, kind, job_type, check_id,
  effect, outcome, dry_run,
  examined, created, updated, deleted, skipped, failed, merged, renamed,
  extra_counts, summary, error, error_class,
  started_at, finished_at, duration_ms`

func scanSyncOperation(row shared.RowScanner) (SyncOperation, error) {
	var (
		op                     SyncOperation
		id                     int64
		dryRun                 int
		extraJSON              string
		startedS, finishedS    string
	)
	err := row.Scan(
		&id, &op.JobID, &op.Trigger, &op.Service, &op.SourceService, &op.Kind, &op.JobType, &op.CheckID,
		&op.Effect, &op.Outcome, &dryRun,
		&op.Counts.Examined, &op.Counts.Created, &op.Counts.Updated, &op.Counts.Deleted,
		&op.Counts.Skipped, &op.Counts.Failed, &op.Counts.Merged, &op.Counts.Renamed,
		&extraJSON, &op.Summary, &op.Error, &op.ErrorClass,
		&startedS, &finishedS, &op.DurationMS,
	)
	if err != nil {
		return SyncOperation{}, err
	}
	op.ID = fmt.Sprint(id)
	op.DryRun = dryRun != 0
	if extraJSON != "" && extraJSON != "{}" && extraJSON != "null" {
		var extra map[string]int
		if err := json.Unmarshal([]byte(extraJSON), &extra); err == nil && len(extra) > 0 {
			op.Counts.Extra = extra
		}
	}
	op.StartedAt = parseSyncTime(startedS)
	op.FinishedAt = parseSyncTime(finishedS)
	return op, nil
}

// ResolveSyncWindow maps "24h", "7d", "30d", or "all" to a lower-bound
// timestamp relative to now. Empty returns a zero time and empty normalized
// window (unbounded).
func ResolveSyncWindow(window string, now time.Time) (time.Time, string, error) {
	w := strings.ToLower(strings.TrimSpace(window))
	switch w {
	case "":
		return time.Time{}, "", nil
	case "all":
		return time.Time{}, "all", nil
	case "24h":
		return now.UTC().Add(-24 * time.Hour), "24h", nil
	case "7d":
		return now.UTC().Add(-7 * 24 * time.Hour), "7d", nil
	case "30d":
		return now.UTC().Add(-30 * 24 * time.Hour), "30d", nil
	default:
		return time.Time{}, "", fmt.Errorf("invalid window %q (allowed: 24h, 7d, 30d, all)", window)
	}
}

func parseEffectWhere(effect string) (clause string, args []any, err error) {
	eff := strings.ToLower(strings.TrimSpace(effect))
	switch eff {
	case "", shared.SyncEffectFilterAll:
		return "", nil, nil
	case shared.SyncEffectFilterMutating:
		return "effect IN ('write','delete','write_delete')", nil, nil
	case shared.SyncEffectRead:
		return "effect = 'read'", nil, nil
	case shared.SyncEffectWrite:
		return "effect IN ('write','write_delete')", nil, nil
	case shared.SyncEffectDelete:
		return "effect IN ('delete','write_delete')", nil, nil
	case shared.SyncEffectWriteDelete:
		return "effect = 'write_delete'", nil, nil
	default:
		return "", nil, fmt.Errorf("invalid effect filter %q (allowed: all, read, write, delete, write_delete, mutating)", effect)
	}
}

func parseOutcomeWhere(outcome string) (clause string, args []any, err error) {
	out := strings.ToLower(strings.TrimSpace(outcome))
	switch out {
	case "", shared.SyncEffectFilterAll:
		return "", nil, nil
	case shared.SyncOutcomeSucceeded, shared.SyncOutcomePartial, shared.SyncOutcomeFailed, shared.SyncOutcomeCanceled:
		return "outcome = ?", []any{out}, nil
	default:
		return "", nil, fmt.Errorf("invalid outcome filter %q (allowed: succeeded, partial, failed, canceled)", outcome)
	}
}

func collectFilterValues(single string, multi []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(raw string) {
		for _, part := range strings.Split(raw, ",") {
			p := strings.TrimSpace(part)
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}
	add(single)
	for _, m := range multi {
		add(m)
	}
	return out
}

func buildOperationWhere(f SyncOperationFilter, now time.Time) ([]string, []any, error) {
	var where []string
	var args []any

	since := f.Since
	if strings.TrimSpace(f.Window) != "" && since.IsZero() {
		ws, _, err := ResolveSyncWindow(f.Window, now)
		if err != nil {
			return nil, nil, err
		}
		since = ws
	}
	if !since.IsZero() {
		where = append(where, "finished_at >= ?")
		args = append(args, formatSyncTime(since))
	}
	if !f.Until.IsZero() {
		where = append(where, "finished_at <= ?")
		args = append(args, formatSyncTime(f.Until))
	}
	if effClause, effArgs, err := parseEffectWhere(f.Effect); err != nil {
		return nil, nil, err
	} else if effClause != "" {
		where = append(where, effClause)
		args = append(args, effArgs...)
	}
	if outClause, outArgs, err := parseOutcomeWhere(f.Outcome); err != nil {
		return nil, nil, err
	} else if outClause != "" {
		where = append(where, outClause)
		args = append(args, outArgs...)
	}
	if svcs := collectFilterValues(f.Service, f.Services); len(svcs) > 0 {
		where = append(where, "service IN ("+sqlPlaceholders(len(svcs))+")")
		for _, s := range svcs {
			args = append(args, s)
		}
	}
	if ks := collectFilterValues(f.Kind, f.Kinds); len(ks) > 0 {
		where = append(where, "kind IN ("+sqlPlaceholders(len(ks))+")")
		for _, k := range ks {
			args = append(args, k)
		}
	}
	if jts := collectFilterValues("", f.JobTypes); len(jts) > 0 {
		where = append(where, "job_type IN ("+sqlPlaceholders(len(jts))+")")
		for _, jt := range jts {
			args = append(args, jt)
		}
	}
	return where, args, nil
}

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "?"
	}
	return strings.Join(parts, ",")
}

func listSyncOperationsOn(db *sql.DB, f SyncOperationFilter, now time.Time) (SyncOperationPage, error) {
	limit := f.Limit
	if limit <= 0 || limit > MaxSyncOpListLimit {
		limit = DefaultSyncOpListLimit
	}
	offset := max0(f.Offset)

	where, args, err := buildOperationWhere(f, now)
	if err != nil {
		return SyncOperationPage{}, err
	}
	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}

	var total int
	if err := db.QueryRow("SELECT COUNT(*) FROM sync_operations"+whereSQL, args...).Scan(&total); err != nil {
		return SyncOperationPage{}, err
	}

	q := "SELECT " + syncOperationColumns + " FROM sync_operations" + whereSQL + " ORDER BY finished_at DESC, id DESC LIMIT ? OFFSET ?"
	listArgs := append(append([]any(nil), args...), limit, offset)
	rows, err := db.Query(q, listArgs...)
	if err != nil {
		return SyncOperationPage{}, err
	}
	defer rows.Close()

	ops := make([]SyncOperation, 0, min(limit, total))
	for rows.Next() {
		op, serr := scanSyncOperation(rows)
		if serr != nil {
			break
		}
		ops = append(ops, op)
	}
	return SyncOperationPage{
		Operations: ops,
		Total:      total,
		Limit:      limit,
		Offset:     offset,
		HasMore:    offset+len(ops) < total,
	}, nil
}

func emptySyncActivitySummary(f SyncOperationSummaryFilter, now time.Time) (SyncActivitySummary, error) {
	window := strings.ToLower(strings.TrimSpace(f.Window))
	var since time.Time
	if window == "" {
		if f.Since.IsZero() {
			window = "24h"
			since = now.UTC().Add(-24 * time.Hour)
		} else {
			window = "custom"
			since = f.Since.UTC()
		}
	} else if !f.Since.IsZero() {
		since = f.Since.UTC()
	} else {
		ws, norm, err := ResolveSyncWindow(window, now)
		if err != nil {
			return SyncActivitySummary{}, err
		}
		window = norm
		since = ws
	}
	return SyncActivitySummary{
		Window:          window,
		Since:           since,
		Until:           f.Until,
		Service:         strings.TrimSpace(f.Service),
		Kind:            strings.TrimSpace(f.Kind),
		ByService:       []SyncGroupSummary{},
		ByKind:          []SyncGroupSummary{},
		ByJobType:       []SyncGroupSummary{},
		RecentMutations: []SyncOperation{},
	}, nil
}

func summarizeSyncOperationsOn(db *sql.DB, f SyncOperationSummaryFilter, now time.Time) (SyncActivitySummary, error) {
	summary, err := emptySyncActivitySummary(f, now)
	if err != nil {
		return summary, err
	}

	since := f.Since
	if since.IsZero() {
		since = summary.Since
	}
	lf := SyncOperationFilter{
		Service: f.Service,
		Kind:    f.Kind,
		Since:   since,
		Until:   f.Until,
	}
	where, args, err := buildOperationWhere(lf, now)
	if err != nil {
		return summary, err
	}
	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}

	rows, err := db.Query("SELECT "+syncOperationColumns+" FROM sync_operations"+whereSQL+" ORDER BY finished_at DESC, id DESC", args...)
	if err != nil {
		return summary, err
	}
	defer rows.Close()

	byService := make(map[string]SyncEffectCounts)
	byKind := make(map[string]SyncEffectCounts)
	byJobType := make(map[string]SyncEffectCounts)
	recentMutations := make([]SyncOperation, 0, defaultRecentMutationsLimit)

	for rows.Next() {
		op, serr := scanSyncOperation(rows)
		if serr != nil {
			break
		}
		bumpEffectCounts(&summary.Totals, op)

		svcKey := strings.TrimSpace(op.Service)
		svcC := byService[svcKey]
		bumpEffectCounts(&svcC, op)
		byService[svcKey] = svcC

		kindKey := strings.TrimSpace(op.Kind)
		kindC := byKind[kindKey]
		bumpEffectCounts(&kindC, op)
		byKind[kindKey] = kindC

		jtKey := strings.TrimSpace(op.JobType)
		jtC := byJobType[jtKey]
		bumpEffectCounts(&jtC, op)
		byJobType[jtKey] = jtC

		if shared.IsMutatingSyncEffect(op.Effect) && len(recentMutations) < defaultRecentMutationsLimit {
			recentMutations = append(recentMutations, op)
		}
	}

	summary.ByService = sortedGroupSummaries(byService)
	summary.ByKind = sortedGroupSummaries(byKind)
	summary.ByJobType = sortedGroupSummaries(byJobType)
	summary.RecentMutations = recentMutations
	return summary, nil
}

func bumpEffectCounts(c *SyncEffectCounts, op SyncOperation) {
	c.Total++
	switch shared.NormalizeSyncOutcome(op.Outcome) {
	case shared.SyncOutcomeSucceeded:
		c.Succeeded++
	case shared.SyncOutcomePartial:
		c.Partial++
	case shared.SyncOutcomeFailed:
		c.Failed++
	case shared.SyncOutcomeCanceled:
		c.Canceled++
	}

	eff := shared.NormalizeSyncEffect(op.Effect)
	switch eff {
	case shared.SyncEffectRead:
		c.ReadOnly++
	case shared.SyncEffectWrite:
		c.Mutating++
		c.Writes++
		c.Created += op.Counts.Created
		c.Updated += op.Counts.Updated
		c.Renamed += op.Counts.Renamed
	case shared.SyncEffectDelete:
		c.Mutating++
		c.Deletes++
		c.Deleted += op.Counts.Deleted
		c.Merged += op.Counts.Merged
	case shared.SyncEffectWriteDelete:
		c.Mutating++
		c.Writes++
		c.Deletes++
		c.Created += op.Counts.Created
		c.Updated += op.Counts.Updated
		c.Deleted += op.Counts.Deleted
		c.Merged += op.Counts.Merged
		c.Renamed += op.Counts.Renamed
	}
	c.Examined += op.Counts.Examined
	c.Skipped += op.Counts.Skipped
	c.FailedItems += op.Counts.Failed
}

func sortedGroupSummaries(m map[string]SyncEffectCounts) []SyncGroupSummary {
	out := make([]SyncGroupSummary, 0, len(m))
	for k, v := range m {
		out = append(out, SyncGroupSummary{Key: k, Counts: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Counts.Total != out[j].Counts.Total {
			return out[i].Counts.Total > out[j].Counts.Total
		}
		if out[i].Counts.Mutating != out[j].Counts.Mutating {
			return out[i].Counts.Mutating > out[j].Counts.Mutating
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func queryObservedFacetsOn(db *sql.DB) SyncObservedFacets {
	out := SyncObservedFacets{
		Services: []SyncFacetCount{},
		Kinds:    []SyncFacetCount{},
		JobTypes: []SyncFacetCount{},
	}
	if db == nil {
		return out
	}
	scanFacetCol := func(col string) []SyncFacetCount {
		rows, err := db.Query(`SELECT ` + col + `, COUNT(*) FROM sync_operations WHERE ` + col + ` <> '' GROUP BY ` + col + ` ORDER BY ` + col + ` ASC`)
		if err != nil {
			return []SyncFacetCount{}
		}
		defer rows.Close()
		res := make([]SyncFacetCount, 0, 8)
		for rows.Next() {
			var item SyncFacetCount
			if err := rows.Scan(&item.ID, &item.Count); err != nil {
				break
			}
			res = append(res, item)
		}
		return res
	}
	out.Services = scanFacetCol("service")
	out.Kinds = scanFacetCol("kind")
	out.JobTypes = scanFacetCol("job_type")
	return out
}

func pruneSyncOperationsOn(db *sql.DB, now time.Time, retain time.Duration) (int, error) {
	if db == nil {
		return 0, nil
	}
	if retain <= 0 {
		retain = DefaultSyncOpRetention
	}
	cutoff := formatSyncTime(now.UTC().Add(-retain))
	res, err := db.Exec(`DELETE FROM sync_operations WHERE finished_at <> '' AND finished_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

func max0(n int) int {
	if n < 0 {
		return 0
	}
	return n
}
