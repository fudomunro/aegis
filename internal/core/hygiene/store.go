// Package hygiene owns the durable SQLite store for data-hygiene check
// configurations and generated cleanup opportunities (issue #433). It is a
// self-contained engine below internal/syncjobs, internal/admin, and the hub.
package hygiene

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/shared"

	_ "modernc.org/sqlite"
)

var (
	// ErrStoreDisabled is returned by write operations when the store is
	// disabled (empty path / nil database).
	ErrStoreDisabled = errors.New("hygiene store is disabled")
	// ErrOpportunityNotFound is returned when no cleanup opportunity matches id.
	ErrOpportunityNotFound = errors.New("cleanup opportunity not found")
	// ErrInvalidTransition is returned when an opportunity cannot transition
	// from its current status to the requested status.
	ErrInvalidTransition = errors.New("invalid cleanup opportunity status transition")
	// ErrRevisionRequired is returned when an approval omits the reviewed revision.
	ErrRevisionRequired = errors.New("reviewed revision is required")
	// ErrRevisionMismatch is returned when an opportunity's current revision does
	// not match the revision reviewed by the caller.
	ErrRevisionMismatch = errors.New("cleanup opportunity changed since review")
)

const hygieneSchema = `
CREATE TABLE IF NOT EXISTS hygiene_check_configs (
  id INTEGER PRIMARY KEY,
  service TEXT NOT NULL,
  check_id TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 0,
  rules_json TEXT NOT NULL DEFAULT '{}',
  every_seconds INTEGER NOT NULL DEFAULT 0,
  last_run_at TEXT NOT NULL DEFAULT '',
  last_error TEXT NOT NULL DEFAULT '',
  last_job_id TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  UNIQUE(service, check_id)
);
CREATE INDEX IF NOT EXISTS hygiene_check_configs_service ON hygiene_check_configs(service);

CREATE TABLE IF NOT EXISTS cleanup_opportunities (
  id TEXT PRIMARY KEY,
  service TEXT NOT NULL,
  kind TEXT NOT NULL,
  check_id TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  revision TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'pending',
  summary TEXT NOT NULL,
  reason TEXT NOT NULL DEFAULT '',
  action_label TEXT NOT NULL DEFAULT '',
  items_json TEXT NOT NULL DEFAULT '[]',
  action_payload_json TEXT NOT NULL DEFAULT '{}',
  error TEXT NOT NULL DEFAULT '',
  approved_revision TEXT NOT NULL DEFAULT '',
  approved_job_id TEXT NOT NULL DEFAULT '',
  detected_at TEXT NOT NULL,
  resolved_at TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  UNIQUE(service, check_id, fingerprint)
);
CREATE INDEX IF NOT EXISTS cleanup_opportunities_lookup ON cleanup_opportunities(service, kind, check_id, status);
CREATE INDEX IF NOT EXISTS cleanup_opportunities_status ON cleanup_opportunities(status, detected_at);
`

// Store persists hygiene check configs and cleanup opportunities in SQLite.
// Co-located with sync_jobs.db / copy_ledger.db when opened over a shared
// *sql.DB; empty path with nil shared returns a disabled store (fail-open on
// reads, ErrStoreDisabled on writes).
type Store struct {
	db   *sql.DB
	path string
	own  bool
	now  func() time.Time
}

// CheckKey identifies one (service, check_id) pair.
type CheckKey struct {
	Service string
	CheckID string
}

// OpportunityFilter narrows ListOpportunities.
type OpportunityFilter struct {
	Service string
	Kind    string
	CheckID string
	Status  string
}

// OpenStore opens the hygiene store. When shared is non-nil the tables are
// initialized in that handle and path is informational; a nil shared with a
// non-empty path opens a standalone SQLite database; an empty path with nil
// shared returns a disabled store.
func OpenStore(shared *sql.DB, path string) (*Store, error) {
	clock := func() time.Time { return time.Now().UTC() }
	if shared != nil {
		if err := initHygieneSchema(shared); err != nil {
			return nil, err
		}
		return &Store{db: shared, path: path, now: clock}, nil
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return &Store{now: clock}, nil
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
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(`PRAGMA busy_timeout=5000`); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := initHygieneSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db, path: path, own: true, now: clock}, nil
}

func initHygieneSchema(db *sql.DB) error {
	if _, err := db.Exec(hygieneSchema); err != nil {
		return fmt.Errorf("hygiene schema: %w", err)
	}
	if err := migrateHygieneColumns(db); err != nil {
		return fmt.Errorf("hygiene schema migration: %w", err)
	}
	return nil
}

func migrateHygieneColumns(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(cleanup_opportunities)`)
	if err != nil {
		return err
	}
	cols := map[string]bool{}
	for rows.Next() {
		var (
			cid               int
			name, ctype       string
			notNull, pk       int
			dfltValue         any
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dfltValue, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if len(cols) > 0 && !cols["revision"] {
		if _, err := db.Exec(`ALTER TABLE cleanup_opportunities ADD COLUMN revision TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if len(cols) > 0 && !cols["approved_revision"] {
		if _, err := db.Exec(`ALTER TABLE cleanup_opportunities ADD COLUMN approved_revision TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if len(cols) > 0 && !cols["approved_job_id"] {
		if _, err := db.Exec(`ALTER TABLE cleanup_opportunities ADD COLUMN approved_job_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return backfillMissingRevisions(db)
}

func backfillMissingRevisions(db *sql.DB) error {
	rows, err := db.Query(`SELECT ` + opportunityColumns + ` FROM cleanup_opportunities WHERE revision=''`)
	if err != nil {
		return err
	}
	var toUpdate []shared.CleanupOpportunity
	for rows.Next() {
		opp, err := scanOpportunityRaw(rows)
		if err != nil {
			continue
		}
		toUpdate = append(toUpdate, opp)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	for _, opp := range toUpdate {
		rev := shared.HygieneOpportunityRevision(opp)
		if _, err := db.Exec(`UPDATE cleanup_opportunities SET revision=? WHERE id=? AND revision=''`, rev, opp.ID); err != nil {
			return err
		}
	}
	return nil
}

// Close releases the database handle when this store owns it.
func (s *Store) Close() error {
	if s == nil || s.db == nil || !s.own {
		return nil
	}
	return s.db.Close()
}

// Enabled reports whether the store can persist rows.
func (s *Store) Enabled() bool {
	return s != nil && s.db != nil
}

// Path returns the on-disk database path ("" when disabled or shared without path).
func (s *Store) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// DB returns the underlying handle, or nil when disabled.
func (s *Store) DB() *sql.DB {
	if s == nil {
		return nil
	}
	return s.db
}

func (s *Store) clock() time.Time {
	if s == nil || s.now == nil {
		return time.Now().UTC()
	}
	return s.now().UTC()
}

// Now returns the store's current UTC clock timestamp.
func (s *Store) Now() time.Time {
	return s.clock()
}

// --- Check configurations ---

// SaveCheckConfig upserts the persisted configuration for (service, checkID).
// Existing run metadata (LastRunAt, LastError, LastJobID) and CreatedAt are
// preserved when already stored so editing rules or cadence never clobbers
// execution history.
func (s *Store) SaveCheckConfig(cfg shared.HygieneCheckConfig) (shared.HygieneCheckConfig, error) {
	if !s.Enabled() {
		return shared.HygieneCheckConfig{}, ErrStoreDisabled
	}
	cfg.Service = strings.TrimSpace(cfg.Service)
	cfg.CheckID = strings.TrimSpace(cfg.CheckID)
	if cfg.Service == "" || cfg.CheckID == "" {
		return shared.HygieneCheckConfig{}, fmt.Errorf("hygiene check config requires service and check_id")
	}
	if err := shared.ValidateHygieneCadence(cfg.EverySeconds); err != nil {
		return shared.HygieneCheckConfig{}, err
	}
	rules := shared.CloneHygieneMap(cfg.Rules)
	if rules == nil {
		rules = map[string]any{}
	}
	rulesJSON, err := json.Marshal(rules)
	if err != nil {
		return shared.HygieneCheckConfig{}, fmt.Errorf("marshal hygiene rules: %w", err)
	}

	now := s.clock()
	nowS := formatHygieneTime(now)
	enabledInt := 0
	if cfg.Enabled {
		enabledInt = 1
	}

	prev, exists := s.GetCheckConfig(cfg.Service, cfg.CheckID)
	createdS := nowS
	lastRunS := ""
	lastErr := strings.TrimSpace(cfg.LastError)
	lastJob := strings.TrimSpace(cfg.LastJobID)
	if exists {
		if !prev.CreatedAt.IsZero() {
			createdS = formatHygieneTime(prev.CreatedAt)
		}
		if !prev.LastRunAt.IsZero() {
			lastRunS = formatHygieneTime(prev.LastRunAt)
		}
		if lastErr == "" && prev.LastError != "" {
			lastErr = prev.LastError
		}
		if lastJob == "" && prev.LastJobID != "" {
			lastJob = prev.LastJobID
		}
	} else if !cfg.LastRunAt.IsZero() {
		lastRunS = formatHygieneTime(cfg.LastRunAt)
	}

	_, err = s.db.Exec(`
INSERT INTO hygiene_check_configs (
  service, check_id, enabled, rules_json, every_seconds,
  last_run_at, last_error, last_job_id, created_at, updated_at
) VALUES (?,?,?,?,?, ?,?,?,?,?)
ON CONFLICT(service, check_id) DO UPDATE SET
  enabled=excluded.enabled,
  rules_json=excluded.rules_json,
  every_seconds=excluded.every_seconds,
  last_run_at=excluded.last_run_at,
  last_error=excluded.last_error,
  last_job_id=excluded.last_job_id,
  updated_at=excluded.updated_at
`, cfg.Service, cfg.CheckID, enabledInt, string(rulesJSON), cfg.EverySeconds,
		lastRunS, lastErr, lastJob, createdS, nowS)
	if err != nil {
		return shared.HygieneCheckConfig{}, err
	}
	saved, ok := s.GetCheckConfig(cfg.Service, cfg.CheckID)
	if !ok {
		return shared.HygieneCheckConfig{}, fmt.Errorf("failed to read saved hygiene check config")
	}
	return saved, nil
}

// RecordCheckRun updates execution metadata (LastRunAt, LastError, LastJobID)
// for (service, checkID), creating a disabled config row if one did not yet
// exist.
func (s *Store) RecordCheckRun(service, checkID string, ranAt time.Time, lastErr, lastJobID string) (shared.HygieneCheckConfig, error) {
	if !s.Enabled() {
		return shared.HygieneCheckConfig{}, ErrStoreDisabled
	}
	service = strings.TrimSpace(service)
	checkID = strings.TrimSpace(checkID)
	if service == "" || checkID == "" {
		return shared.HygieneCheckConfig{}, fmt.Errorf("hygiene check run requires service and check_id")
	}
	now := s.clock()
	nowS := formatHygieneTime(now)
	if ranAt.IsZero() {
		ranAt = now
	}
	ranS := formatHygieneTime(ranAt.UTC())
	lastErr = strings.TrimSpace(lastErr)
	lastJobID = strings.TrimSpace(lastJobID)

	_, err := s.db.Exec(`
INSERT INTO hygiene_check_configs (
  service, check_id, enabled, rules_json, every_seconds,
  last_run_at, last_error, last_job_id, created_at, updated_at
) VALUES (?,?,0,'{}',0, ?,?,?,?,?)
ON CONFLICT(service, check_id) DO UPDATE SET
  last_run_at=excluded.last_run_at,
  last_error=excluded.last_error,
  last_job_id=excluded.last_job_id,
  updated_at=excluded.updated_at
`, service, checkID, ranS, lastErr, lastJobID, nowS, nowS)
	if err != nil {
		return shared.HygieneCheckConfig{}, err
	}
	cfg, ok := s.GetCheckConfig(service, checkID)
	if !ok {
		return shared.HygieneCheckConfig{}, fmt.Errorf("failed to read hygiene check config")
	}
	return cfg, nil
}

// UpdateCheckLastJob records the most recently queued job ID for (service,
// checkID) without modifying LastRunAt or LastError.
func (s *Store) UpdateCheckLastJob(service, checkID, lastJobID string) error {
	if !s.Enabled() {
		return ErrStoreDisabled
	}
	service = strings.TrimSpace(service)
	checkID = strings.TrimSpace(checkID)
	lastJobID = strings.TrimSpace(lastJobID)
	if service == "" || checkID == "" {
		return fmt.Errorf("hygiene check job update requires service and check_id")
	}
	nowS := formatHygieneTime(s.clock())
	_, err := s.db.Exec(`
INSERT INTO hygiene_check_configs (
  service, check_id, enabled, rules_json, every_seconds,
  last_run_at, last_error, last_job_id, created_at, updated_at
) VALUES (?,?,0,'{}',0, '', '', ?, ?, ?)
ON CONFLICT(service, check_id) DO UPDATE SET
  last_job_id=excluded.last_job_id,
  updated_at=excluded.updated_at
`, service, checkID, lastJobID, nowS, nowS)
	return err
}

// RecordCheckError records a redacted check-run failure and job ID for
// (service, checkID) while preserving the previous LastRunAt timestamp.
func (s *Store) RecordCheckError(service, checkID, lastErr, lastJobID string) error {
	if !s.Enabled() {
		return ErrStoreDisabled
	}
	service = strings.TrimSpace(service)
	checkID = strings.TrimSpace(checkID)
	if service == "" || checkID == "" {
		return fmt.Errorf("hygiene check error requires service and check_id")
	}
	nowS := formatHygieneTime(s.clock())
	lastErr = strings.TrimSpace(lastErr)
	lastJobID = strings.TrimSpace(lastJobID)
	_, err := s.db.Exec(`
INSERT INTO hygiene_check_configs (
  service, check_id, enabled, rules_json, every_seconds,
  last_run_at, last_error, last_job_id, created_at, updated_at
) VALUES (?,?,0,'{}',0, '', ?, ?, ?, ?)
ON CONFLICT(service, check_id) DO UPDATE SET
  last_error=excluded.last_error,
  last_job_id=excluded.last_job_id,
  updated_at=excluded.updated_at
`, service, checkID, lastErr, lastJobID, nowS, nowS)
	return err
}

// GetCheckConfig returns the persisted configuration for (service, checkID).
// Fail-open on nil/disabled store or read error.
func (s *Store) GetCheckConfig(service, checkID string) (shared.HygieneCheckConfig, bool) {
	if !s.Enabled() {
		return shared.HygieneCheckConfig{}, false
	}
	service = strings.TrimSpace(service)
	checkID = strings.TrimSpace(checkID)
	if service == "" || checkID == "" {
		return shared.HygieneCheckConfig{}, false
	}
	row := s.db.QueryRow(`SELECT `+checkConfigColumns+` FROM hygiene_check_configs WHERE service=? AND check_id=?`, service, checkID)
	cfg, err := scanCheckConfig(row)
	if err != nil {
		return shared.HygieneCheckConfig{}, false
	}
	return cfg, true
}

// ListCheckConfigs returns every persisted check configuration sorted by
// (service, check_id). Fail-open on nil/disabled store or read error.
func (s *Store) ListCheckConfigs() []shared.HygieneCheckConfig {
	if !s.Enabled() {
		return nil
	}
	rows, err := s.db.Query(`SELECT ` + checkConfigColumns + ` FROM hygiene_check_configs ORDER BY service ASC, check_id ASC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []shared.HygieneCheckConfig
	for rows.Next() {
		cfg, err := scanCheckConfig(rows)
		if err != nil {
			break
		}
		out = append(out, cfg)
	}
	return out
}

const checkConfigColumns = `service, check_id, enabled, rules_json, every_seconds, last_run_at, last_error, last_job_id, created_at, updated_at`

func scanCheckConfig(sc interface{ Scan(...any) error }) (shared.HygieneCheckConfig, error) {
	var (
		cfg                        shared.HygieneCheckConfig
		enabledInt                 int
		rulesJSON                  string
		lastRunS, createdS, updS   string
	)
	if err := sc.Scan(&cfg.Service, &cfg.CheckID, &enabledInt, &rulesJSON, &cfg.EverySeconds,
		&lastRunS, &cfg.LastError, &cfg.LastJobID, &createdS, &updS); err != nil {
		return shared.HygieneCheckConfig{}, err
	}
	cfg.Enabled = enabledInt != 0
	if rulesJSON != "" && rulesJSON != "{}" {
		var m map[string]any
		if err := json.Unmarshal([]byte(rulesJSON), &m); err != nil {
			return shared.HygieneCheckConfig{}, err
		}
		if len(m) > 0 {
			cfg.Rules = m
		}
	}
	cfg.LastRunAt = parseHygieneTime(lastRunS)
	cfg.CreatedAt = parseHygieneTime(createdS)
	cfg.UpdatedAt = parseHygieneTime(updS)
	return cfg, nil
}

// --- Cleanup opportunities ---

// SyncCheckOpportunities reconciles detected cleanup opportunities from one
// check run against the durable store inside a single transaction:
//   - inserts newly detected opportunities as pending,
//   - preserves applied, dismissed, failed, or in-flight applying rows for
//     unchanged fingerprints (so dismissed suggestions stay dismissed),
//   - updates still-pending opportunities whose details changed (preserving id
//     and detected_at),
//   - removes stale pending opportunities for (service, check_id) that were
//     no longer detected upstream, leaving applied / dismissed / failed history
//     intact.
func (s *Store) SyncCheckOpportunities(service, checkID, kind string, detected []shared.CleanupOpportunity) ([]shared.CleanupOpportunity, error) {
	if !s.Enabled() {
		return nil, ErrStoreDisabled
	}
	service = strings.TrimSpace(service)
	checkID = strings.TrimSpace(checkID)
	kind = strings.TrimSpace(kind)
	if service == "" || checkID == "" || kind == "" {
		return nil, fmt.Errorf("sync hygiene opportunities requires service, check_id, and kind")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	now := s.clock()
	nowS := formatHygieneTime(now)
	seen := make(map[string]bool, len(detected))

	for _, raw := range detected {
		opp := normalizeOpportunityForUpsert(raw, service, checkID, kind, now)
		if opp.Fingerprint == "" {
			return nil, fmt.Errorf("cleanup opportunity requires fingerprint")
		}
		if opp.Summary == "" {
			return nil, fmt.Errorf("cleanup opportunity requires summary")
		}
		if seen[opp.Fingerprint] {
			continue
		}
		seen[opp.Fingerprint] = true

		existing, found, err := getOpportunityByFingerprintTx(tx, service, checkID, opp.Fingerprint)
		if err != nil {
			return nil, err
		}
		if !found {
			if _, err := insertOpportunityTx(tx, opp, nowS); err != nil {
				return nil, err
			}
			continue
		}
		switch existing.Status {
		case shared.HygieneStatusPending:
			// Refresh mutable details and revision on still-pending opportunities
			// while preserving the stable ID and initial DetectedAt timestamp.
			itemsJSON, payloadJSON, err := marshalOpportunityJSON(opp)
			if err != nil {
				return nil, err
			}
			_, err = tx.Exec(`
UPDATE cleanup_opportunities SET
  kind=?, summary=?, reason=?, action_label=?, items_json=?, action_payload_json=?,
  revision=?, error='', resolved_at='', updated_at=?
WHERE id=? AND status=?
`, opp.Kind, opp.Summary, opp.Reason, opp.ActionLabel, itemsJSON, payloadJSON, opp.Revision, nowS,
				existing.ID, shared.HygieneStatusPending)
			if err != nil {
				return nil, err
			}
		default:
			// applied, dismissed, failed, and in-flight applying rows stay
			// intact so re-runs never resurrect dismissed items or erase history.
		}
	}

	// Remove stale pending opportunities for (service, check_id) that were no
	// longer detected upstream.
	rows, err := tx.Query(`SELECT id, fingerprint FROM cleanup_opportunities WHERE service=? AND check_id=? AND status=?`,
		service, checkID, shared.HygieneStatusPending)
	if err != nil {
		return nil, err
	}
	var staleIDs []string
	for rows.Next() {
		var id, fp string
		if err := rows.Scan(&id, &fp); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !seen[fp] {
			staleIDs = append(staleIDs, id)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	for _, id := range staleIDs {
		if _, err := tx.Exec(`DELETE FROM cleanup_opportunities WHERE id=? AND status=?`, id, shared.HygieneStatusPending); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return s.ListOpportunities(OpportunityFilter{Service: service, CheckID: checkID}), nil
}

// UpsertOpportunity inserts or refreshes a single cleanup opportunity without
// removing unrelated pending rows.
func (s *Store) UpsertOpportunity(raw shared.CleanupOpportunity) (shared.CleanupOpportunity, error) {
	if !s.Enabled() {
		return shared.CleanupOpportunity{}, ErrStoreDisabled
	}
	now := s.clock()
	opp := normalizeOpportunityForUpsert(raw, raw.Service, raw.CheckID, raw.Kind, now)
	if err := shared.ValidateCleanupOpportunity(opp); err != nil {
		return shared.CleanupOpportunity{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	existing, found, err := getOpportunityByFingerprintTx(tx, opp.Service, opp.CheckID, opp.Fingerprint)
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	if !found {
		insertedID, err := insertOpportunityTx(tx, opp, formatHygieneTime(now))
		if err != nil {
			return shared.CleanupOpportunity{}, err
		}
		opp.ID = insertedID
		if err := tx.Commit(); err != nil {
			return shared.CleanupOpportunity{}, err
		}
		committed = true
		saved, ok := s.GetOpportunity(opp.ID)
		if !ok {
			return shared.CleanupOpportunity{}, fmt.Errorf("failed to read inserted opportunity")
		}
		return saved, nil
	}
	if existing.Status == shared.HygieneStatusPending {
		itemsJSON, payloadJSON, err := marshalOpportunityJSON(opp)
		if err != nil {
			return shared.CleanupOpportunity{}, err
		}
		if _, err := tx.Exec(`
UPDATE cleanup_opportunities SET
  kind=?, summary=?, reason=?, action_label=?, items_json=?, action_payload_json=?,
  revision=?, error='', resolved_at='', updated_at=?
WHERE id=? AND status=?
`, opp.Kind, opp.Summary, opp.Reason, opp.ActionLabel, itemsJSON, payloadJSON, opp.Revision, formatHygieneTime(now),
			existing.ID, shared.HygieneStatusPending); err != nil {
			return shared.CleanupOpportunity{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return shared.CleanupOpportunity{}, err
	}
	committed = true
	saved, ok := s.GetOpportunity(existing.ID)
	if !ok {
		return shared.CleanupOpportunity{}, fmt.Errorf("failed to read upserted opportunity")
	}
	return saved, nil
}

// GetOpportunity returns one cleanup opportunity by ID. Fail-open on nil or
// disabled store.
func (s *Store) GetOpportunity(id string) (shared.CleanupOpportunity, bool) {
	if !s.Enabled() {
		return shared.CleanupOpportunity{}, false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return shared.CleanupOpportunity{}, false
	}
	row := s.db.QueryRow(`SELECT `+opportunityColumns+` FROM cleanup_opportunities WHERE id=?`, id)
	opp, err := scanOpportunity(row)
	if err != nil {
		return shared.CleanupOpportunity{}, false
	}
	return opp, true
}

// ListOpportunities returns cleanup opportunities matching f, newest first.
// Fail-open on nil/disabled store or read error.
func (s *Store) ListOpportunities(f OpportunityFilter) []shared.CleanupOpportunity {
	if !s.Enabled() {
		return nil
	}
	q := `SELECT ` + opportunityColumns + ` FROM cleanup_opportunities`
	var where []string
	var args []any
	if v := strings.TrimSpace(f.Service); v != "" {
		where = append(where, "service=?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.Kind); v != "" {
		where = append(where, "kind=?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.CheckID); v != "" {
		where = append(where, "check_id=?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.Status); v != "" {
		where = append(where, "status=?")
		args = append(args, v)
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY detected_at DESC, id DESC"
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]shared.CleanupOpportunity, 0)
	for rows.Next() {
		opp, err := scanOpportunity(rows)
		if err != nil {
			break
		}
		out = append(out, opp)
	}
	return out
}

// PendingCountsByCheck returns pending opportunity counts keyed by (service, check_id).
// Fail-open on nil/disabled store or read error.
func (s *Store) PendingCountsByCheck() map[CheckKey]int {
	if !s.Enabled() {
		return nil
	}
	rows, err := s.db.Query(`
SELECT service, check_id, COUNT(*)
FROM cleanup_opportunities
WHERE status=?
GROUP BY service, check_id`, shared.HygieneStatusPending)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := map[CheckKey]int{}
	for rows.Next() {
		var k CheckKey
		var cnt int
		if err := rows.Scan(&k.Service, &k.CheckID, &cnt); err != nil {
			break
		}
		out[k] = cnt
	}
	return out
}

// PendingCount returns the number of pending cleanup opportunities for
// (service, checkID). Fail-open on nil/disabled store or read error.
func (s *Store) PendingCount(service, checkID string) int {
	if !s.Enabled() {
		return 0
	}
	service = strings.TrimSpace(service)
	checkID = strings.TrimSpace(checkID)
	if service == "" || checkID == "" {
		return 0
	}
	var cnt int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM cleanup_opportunities WHERE service=? AND check_id=? AND status=?`,
		service, checkID, shared.HygieneStatusPending).Scan(&cnt); err != nil {
		return 0
	}
	return cnt
}

// DismissOpportunity marks a pending or failed opportunity as dismissed.
// Dismissing an already-dismissed opportunity succeeds idempotently.
func (s *Store) DismissOpportunity(id string) (shared.CleanupOpportunity, error) {
	if !s.Enabled() {
		return shared.CleanupOpportunity{}, ErrStoreDisabled
	}
	id = strings.TrimSpace(id)
	opp, ok := s.GetOpportunity(id)
	if !ok {
		return shared.CleanupOpportunity{}, ErrOpportunityNotFound
	}
	if opp.Status == shared.HygieneStatusDismissed {
		return opp, nil
	}
	if opp.Status != shared.HygieneStatusPending && opp.Status != shared.HygieneStatusFailed {
		return shared.CleanupOpportunity{}, ErrInvalidTransition
	}
	nowS := formatHygieneTime(s.clock())
	res, err := s.db.Exec(`
UPDATE cleanup_opportunities SET status=?, error='', approved_revision='', approved_job_id='', resolved_at=?, updated_at=?
WHERE id=? AND status IN (?, ?)
`, shared.HygieneStatusDismissed, nowS, nowS, id, shared.HygieneStatusPending, shared.HygieneStatusFailed)
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	if n == 0 {
		if cur, exists := s.GetOpportunity(id); !exists {
			return shared.CleanupOpportunity{}, ErrOpportunityNotFound
		} else if cur.Status == shared.HygieneStatusDismissed {
			return cur, nil
		}
		return shared.CleanupOpportunity{}, ErrInvalidTransition
	}
	updated, ok := s.GetOpportunity(id)
	if !ok {
		return shared.CleanupOpportunity{}, ErrOpportunityNotFound
	}
	return updated, nil
}

// ClaimOpportunityApplying atomically verifies expectedRevision and claims a
// pending or failed opportunity for applying, persisting approved_revision so
// every subsequent worker step verifies the exact proposal reviewed by the
// admin. Returns ErrRevisionRequired if expectedRevision is empty,
// ErrOpportunityNotFound if id does not exist, ErrInvalidTransition if the row
// is no longer pending/failed, and ErrRevisionMismatch if the opportunity's
// current revision or content differs from expectedRevision.
func (s *Store) ClaimOpportunityApplying(id, expectedRevision string) (shared.CleanupOpportunity, error) {
	return s.ClaimOpportunityApplyingWithPayload(id, expectedRevision, nil)
}

// ClaimOpportunityApplyingWithPayload atomically verifies expectedRevision and
// claims a pending or failed opportunity for applying. When updatedPayload is
// non-nil, it replaces the opportunity's action_payload in the same transaction
// and folds the change into both revision and approved_revision so the worker
// executes the exact reviewed proposal plus the admin's explicit override.
func (s *Store) ClaimOpportunityApplyingWithPayload(id, expectedRevision string, updatedPayload map[string]any) (shared.CleanupOpportunity, error) {
	if !s.Enabled() {
		return shared.CleanupOpportunity{}, ErrStoreDisabled
	}
	tx, err := s.db.Begin()
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	claimed, err := s.ClaimOpportunityApplyingWithPayloadTx(tx, id, expectedRevision, updatedPayload, s.clock())
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	if err := tx.Commit(); err != nil {
		return shared.CleanupOpportunity{}, err
	}
	committed = true
	return claimed, nil
}

// ClaimOpportunityApplyingTx atomically verifies expectedRevision and claims a
// pending or failed opportunity for applying within an existing SQLite
// transaction, persisting approved_revision and clearing approved_job_id.
func (s *Store) ClaimOpportunityApplyingTx(tx *sql.Tx, id, expectedRevision string, now time.Time) (shared.CleanupOpportunity, error) {
	return s.ClaimOpportunityApplyingWithPayloadTx(tx, id, expectedRevision, nil, now)
}

// ClaimOpportunityApplyingWithPayloadTx atomically verifies expectedRevision
// and claims a pending or failed opportunity for applying within an existing
// SQLite transaction. When updatedPayload is non-nil, it updates
// action_payload_json and recomputes revision and approved_revision atomically.
func (s *Store) ClaimOpportunityApplyingWithPayloadTx(tx *sql.Tx, id, expectedRevision string, updatedPayload map[string]any, now time.Time) (shared.CleanupOpportunity, error) {
	if tx == nil {
		return shared.CleanupOpportunity{}, ErrStoreDisabled
	}
	id = strings.TrimSpace(id)
	expectedRevision = strings.TrimSpace(expectedRevision)
	if expectedRevision == "" {
		return shared.CleanupOpportunity{}, ErrRevisionRequired
	}

	row := tx.QueryRow(`SELECT `+opportunityColumns+` FROM cleanup_opportunities WHERE id=?`, id)
	cur, err := scanOpportunity(row)
	if errors.Is(err, sql.ErrNoRows) {
		return shared.CleanupOpportunity{}, ErrOpportunityNotFound
	}
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	if cur.Status != shared.HygieneStatusPending && cur.Status != shared.HygieneStatusFailed {
		return shared.CleanupOpportunity{}, ErrInvalidTransition
	}
	actualRevision := shared.HygieneOpportunityRevision(cur)
	if cur.Revision != expectedRevision || actualRevision != expectedRevision {
		return shared.CleanupOpportunity{}, ErrRevisionMismatch
	}

	nowS := formatHygieneTime(now)
	if updatedPayload != nil {
		cur.ActionPayload = shared.CloneHygieneMap(updatedPayload)
		newRevision := shared.HygieneOpportunityRevision(cur)
		payloadJSON, err := marshalOpportunityActionPayload(cur.ActionPayload)
		if err != nil {
			return shared.CleanupOpportunity{}, err
		}
		res, err := tx.Exec(`
UPDATE cleanup_opportunities SET status=?, action_payload_json=?, revision=?, error='', approved_revision=?, approved_job_id='', updated_at=?
WHERE id=? AND status IN (?, ?) AND revision=?
`, shared.HygieneStatusApplying, payloadJSON, newRevision, newRevision, nowS, id,
			shared.HygieneStatusPending, shared.HygieneStatusFailed, expectedRevision)
		if err != nil {
			return shared.CleanupOpportunity{}, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return shared.CleanupOpportunity{}, err
		}
		if n == 0 {
			return shared.CleanupOpportunity{}, ErrRevisionMismatch
		}
		cur.Revision = newRevision
		cur.Status = shared.HygieneStatusApplying
		cur.Error = ""
		cur.UpdatedAt = now.UTC()
		return cur, nil
	}

	res, err := tx.Exec(`
UPDATE cleanup_opportunities SET status=?, error='', approved_revision=?, approved_job_id='', updated_at=?
WHERE id=? AND status IN (?, ?) AND revision=?
`, shared.HygieneStatusApplying, expectedRevision, nowS, id, shared.HygieneStatusPending, shared.HygieneStatusFailed, expectedRevision)
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	if n == 0 {
		return shared.CleanupOpportunity{}, ErrRevisionMismatch
	}
	cur.Status = shared.HygieneStatusApplying
	cur.Error = ""
	cur.UpdatedAt = now.UTC()
	return cur, nil
}

// SetOpportunityApprovedJobTx records the queued hygiene_apply job ID inside an
// existing SQLite transaction.
func (s *Store) SetOpportunityApprovedJobTx(tx *sql.Tx, id, jobID string, now time.Time) error {
	if tx == nil {
		return ErrStoreDisabled
	}
	id = strings.TrimSpace(id)
	jobID = strings.TrimSpace(jobID)
	nowS := formatHygieneTime(now)
	_, err := tx.Exec(`
UPDATE cleanup_opportunities SET approved_job_id=?, updated_at=?
WHERE id=? AND status=?
`, jobID, nowS, id, shared.HygieneStatusApplying)
	return err
}

// SetOpportunityApprovedJobID records the queued hygiene_apply job ID for an
// applying opportunity.
func (s *Store) SetOpportunityApprovedJobID(id, jobID string) error {
	if !s.Enabled() {
		return ErrStoreDisabled
	}
	nowS := formatHygieneTime(s.clock())
	_, err := s.db.Exec(`
UPDATE cleanup_opportunities SET approved_job_id=?, updated_at=?
WHERE id=? AND status=?
`, strings.TrimSpace(jobID), nowS, strings.TrimSpace(id), shared.HygieneStatusApplying)
	return err
}

// GetOpportunityApproval returns the persisted approved_revision and
// approved_job_id for an opportunity ID.
func (s *Store) GetOpportunityApproval(id string) (approvedRevision, approvedJobID string, ok bool) {
	if !s.Enabled() {
		return "", "", false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return "", "", false
	}
	err := s.db.QueryRow(`SELECT approved_revision, approved_job_id FROM cleanup_opportunities WHERE id=?`, id).
		Scan(&approvedRevision, &approvedJobID)
	if err != nil {
		return "", "", false
	}
	return strings.TrimSpace(approvedRevision), strings.TrimSpace(approvedJobID), true
}

// RecoverOrphanedApplying checks every applying opportunity against
// hasActiveJob and atomically restores any claim that lacks an active apply job
// back to pending (clearing error, approved_revision, and approved_job_id).
// Returns the number of recovered opportunities.
//
// hasActiveJob is evaluated without holding an open transaction on s.db so
// co-located callers that query a shared MaxOpenConns(1) SQLite handle inside
// hasActiveJob cannot deadlock.
func (s *Store) RecoverOrphanedApplying(hasActiveJob func(opp shared.CleanupOpportunity, approvedRevision, approvedJobID string) bool) (int, error) {
	if !s.Enabled() {
		return 0, ErrStoreDisabled
	}
	if hasActiveJob == nil {
		return 0, nil
	}

	rows, err := s.db.Query(`SELECT `+opportunityColumns+`, approved_revision, approved_job_id FROM cleanup_opportunities WHERE status=?`,
		shared.HygieneStatusApplying)
	if err != nil {
		return 0, err
	}
	type applyingRow struct {
		opp        shared.CleanupOpportunity
		approvedRv string
		jobID      string
	}
	var applying []applyingRow
	for rows.Next() {
		var (
			opp         shared.CleanupOpportunity
			itemsJSON   string
			payloadJSON string
			detectedS   string
			resolvedS   string
			updS        string
			approvedRev string
			approvedJob string
		)
		if err := rows.Scan(&opp.ID, &opp.Service, &opp.Kind, &opp.CheckID, &opp.Fingerprint, &opp.Revision,
			&opp.Status, &opp.Summary, &opp.Reason, &opp.ActionLabel,
			&itemsJSON, &payloadJSON, &opp.Error,
			&detectedS, &resolvedS, &updS, &approvedRev, &approvedJob); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if itemsJSON != "" && itemsJSON != "[]" {
			var items []shared.HygieneItemRef
			if err := shared.DecodeHygieneJSON([]byte(itemsJSON), &items); err == nil {
				opp.Items = items
			}
		}
		if payloadJSON != "" && payloadJSON != "{}" {
			var payload map[string]any
			if err := shared.DecodeHygieneJSON([]byte(payloadJSON), &payload); err == nil {
				opp.ActionPayload = payload
			}
		}
		opp.DetectedAt = parseHygieneTime(detectedS)
		opp.ResolvedAt = parseHygieneTime(resolvedS)
		opp.UpdatedAt = parseHygieneTime(updS)
		applying = append(applying, applyingRow{
			opp:        opp,
			approvedRv: strings.TrimSpace(approvedRev),
			jobID:      strings.TrimSpace(approvedJob),
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	var orphans []applyingRow
	for _, row := range applying {
		if !hasActiveJob(row.opp, row.approvedRv, row.jobID) {
			orphans = append(orphans, row)
		}
	}
	if len(orphans) == 0 {
		return 0, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	nowS := formatHygieneTime(s.clock())
	recovered := 0
	for _, o := range orphans {
		res, err := tx.Exec(`
UPDATE cleanup_opportunities
SET status=?, error='', resolved_at='', approved_revision='', approved_job_id='', updated_at=?
WHERE id=? AND status=? AND approved_revision=? AND approved_job_id=?
`, shared.HygieneStatusPending, nowS, o.opp.ID, shared.HygieneStatusApplying, o.approvedRv, o.jobID)
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			recovered += int(n)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	committed = true
	return recovered, nil
}

// RestoreOpportunityPending returns an applying opportunity back to pending
// (for example on explicit durable job cancellation, orphaned claim recovery,
// or when a connector reports ErrHygieneReadOnly at apply time).
func (s *Store) RestoreOpportunityPending(id string) (shared.CleanupOpportunity, error) {
	if !s.Enabled() {
		return shared.CleanupOpportunity{}, ErrStoreDisabled
	}
	id = strings.TrimSpace(id)
	nowS := formatHygieneTime(s.clock())
	res, err := s.db.Exec(`
UPDATE cleanup_opportunities SET status=?, error='', resolved_at='', approved_revision='', approved_job_id='', updated_at=?
WHERE id=? AND status=?
`, shared.HygieneStatusPending, nowS, id, shared.HygieneStatusApplying)
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	if n == 0 {
		if _, exists := s.GetOpportunity(id); !exists {
			return shared.CleanupOpportunity{}, ErrOpportunityNotFound
		}
		return shared.CleanupOpportunity{}, ErrInvalidTransition
	}
	updated, ok := s.GetOpportunity(id)
	if !ok {
		return shared.CleanupOpportunity{}, ErrOpportunityNotFound
	}
	return updated, nil
}

// MarkOpportunityApplied transitions a pending or applying opportunity to
// applied.
func (s *Store) MarkOpportunityApplied(id string) (shared.CleanupOpportunity, error) {
	if !s.Enabled() {
		return shared.CleanupOpportunity{}, ErrStoreDisabled
	}
	id = strings.TrimSpace(id)
	nowS := formatHygieneTime(s.clock())
	res, err := s.db.Exec(`
UPDATE cleanup_opportunities SET status=?, error='', approved_job_id='', resolved_at=?, updated_at=?
WHERE id=? AND status IN (?, ?)
`, shared.HygieneStatusApplied, nowS, nowS, id, shared.HygieneStatusApplying, shared.HygieneStatusPending)
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	if n == 0 {
		if _, exists := s.GetOpportunity(id); !exists {
			return shared.CleanupOpportunity{}, ErrOpportunityNotFound
		}
		return shared.CleanupOpportunity{}, ErrInvalidTransition
	}
	updated, ok := s.GetOpportunity(id)
	if !ok {
		return shared.CleanupOpportunity{}, ErrOpportunityNotFound
	}
	return updated, nil
}

// MarkOpportunityFailed transitions a pending or applying opportunity to
// failed, recording the error text.
func (s *Store) MarkOpportunityFailed(id, errMsg string) (shared.CleanupOpportunity, error) {
	if !s.Enabled() {
		return shared.CleanupOpportunity{}, ErrStoreDisabled
	}
	id = strings.TrimSpace(id)
	nowS := formatHygieneTime(s.clock())
	res, err := s.db.Exec(`
UPDATE cleanup_opportunities SET status=?, error=?, approved_revision='', approved_job_id='', resolved_at=?, updated_at=?
WHERE id=? AND status IN (?, ?)
`, shared.HygieneStatusFailed, strings.TrimSpace(errMsg), nowS, nowS, id, shared.HygieneStatusApplying, shared.HygieneStatusPending)
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	if n == 0 {
		if _, exists := s.GetOpportunity(id); !exists {
			return shared.CleanupOpportunity{}, ErrOpportunityNotFound
		}
		return shared.CleanupOpportunity{}, ErrInvalidTransition
	}
	updated, ok := s.GetOpportunity(id)
	if !ok {
		return shared.CleanupOpportunity{}, ErrOpportunityNotFound
	}
	return updated, nil
}

// RecordOpportunityApplyingError records a redacted retry error summary on an
// opportunity that remains in the applying state while retrying.
func (s *Store) RecordOpportunityApplyingError(id, errMsg string) (shared.CleanupOpportunity, error) {
	if !s.Enabled() {
		return shared.CleanupOpportunity{}, ErrStoreDisabled
	}
	id = strings.TrimSpace(id)
	nowS := formatHygieneTime(s.clock())
	res, err := s.db.Exec(`
UPDATE cleanup_opportunities SET error=?, updated_at=?
WHERE id=? AND status=?
`, strings.TrimSpace(errMsg), nowS, id, shared.HygieneStatusApplying)
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	if n == 0 {
		if _, exists := s.GetOpportunity(id); !exists {
			return shared.CleanupOpportunity{}, ErrOpportunityNotFound
		}
		return shared.CleanupOpportunity{}, ErrInvalidTransition
	}
	updated, ok := s.GetOpportunity(id)
	if !ok {
		return shared.CleanupOpportunity{}, ErrOpportunityNotFound
	}
	return updated, nil
}

const opportunityColumns = `id, service, kind, check_id, fingerprint, revision, status, summary, reason, action_label, items_json, action_payload_json, error, detected_at, resolved_at, updated_at`

func normalizeOpportunityForUpsert(raw shared.CleanupOpportunity, service, checkID, kind string, now time.Time) shared.CleanupOpportunity {
	opp := raw
	if s := strings.TrimSpace(service); s != "" {
		opp.Service = s
	} else {
		opp.Service = strings.TrimSpace(opp.Service)
	}
	if c := strings.TrimSpace(checkID); c != "" {
		opp.CheckID = c
	} else {
		opp.CheckID = strings.TrimSpace(opp.CheckID)
	}
	if k := strings.TrimSpace(opp.Kind); k != "" {
		opp.Kind = k
	} else {
		opp.Kind = strings.TrimSpace(kind)
	}
	opp.ID = strings.TrimSpace(opp.ID)
	if strings.Contains(opp.ID, "/") {
		opp.ID = ""
	}
	opp.Fingerprint = strings.TrimSpace(opp.Fingerprint)
	opp.Summary = strings.TrimSpace(opp.Summary)
	opp.Reason = strings.TrimSpace(opp.Reason)
	opp.ActionLabel = strings.TrimSpace(opp.ActionLabel)
	opp.ActionPayload = shared.CloneHygieneMap(opp.ActionPayload)
	if len(opp.Items) > 0 {
		items := make([]shared.HygieneItemRef, len(opp.Items))
		copy(items, opp.Items)
		opp.Items = items
	} else {
		opp.Items = nil
	}
	// Review state (status, error, resolved_at) and revision are strictly
	// store-owned: detection inputs never set review state on insert or update.
	opp.Status = shared.HygieneStatusPending
	opp.Error = ""
	opp.ResolvedAt = time.Time{}
	opp.Revision = shared.HygieneOpportunityRevision(opp)
	if opp.DetectedAt.IsZero() {
		opp.DetectedAt = now
	} else {
		opp.DetectedAt = opp.DetectedAt.UTC()
	}
	opp.UpdatedAt = now
	return opp
}

func getOpportunityByFingerprintTx(tx *sql.Tx, service, checkID, fingerprint string) (shared.CleanupOpportunity, bool, error) {
	row := tx.QueryRow(`SELECT `+opportunityColumns+` FROM cleanup_opportunities WHERE service=? AND check_id=? AND fingerprint=?`,
		service, checkID, fingerprint)
	opp, err := scanOpportunity(row)
	if errors.Is(err, sql.ErrNoRows) {
		return shared.CleanupOpportunity{}, false, nil
	}
	if err != nil {
		return shared.CleanupOpportunity{}, false, err
	}
	return opp, true, nil
}

func insertOpportunityTx(tx *sql.Tx, opp shared.CleanupOpportunity, nowS string) (string, error) {
	id := opp.ID
	if id == "" {
		var err error
		id, err = allocateOpportunityIDTx(tx)
		if err != nil {
			return "", err
		}
	} else {
		// If caller supplied an ID that already exists on a different fingerprint,
		// allocate a fresh ID rather than failing the insert.
		var existingFP string
		err := tx.QueryRow(`SELECT fingerprint FROM cleanup_opportunities WHERE id=?`, id).Scan(&existingFP)
		if err == nil && existingFP != opp.Fingerprint {
			id, err = allocateOpportunityIDTx(tx)
			if err != nil {
				return "", err
			}
		}
	}
	itemsJSON, payloadJSON, err := marshalOpportunityJSON(opp)
	if err != nil {
		return "", err
	}
	detectedS := formatHygieneTime(opp.DetectedAt)
	// Newly detected rows always begin as pending with no error or resolved_at.
	_, err = tx.Exec(`
INSERT INTO cleanup_opportunities (
  id, service, kind, check_id, fingerprint, revision, status, summary, reason,
  action_label, items_json, action_payload_json, error,
  detected_at, resolved_at, created_at, updated_at
) VALUES (?,?,?,?,?,?, 'pending', ?,?,?,?,?, '', ?, '', ?,?)
`, id, opp.Service, opp.Kind, opp.CheckID, opp.Fingerprint, opp.Revision, opp.Summary, opp.Reason,
		opp.ActionLabel, itemsJSON, payloadJSON,
		detectedS, nowS, nowS)
	if err != nil {
		return "", err
	}
	return id, nil
}

func allocateOpportunityIDTx(tx *sql.Tx) (string, error) {
	for i := 0; i < 8; i++ {
		candidate, err := randomOpportunityID()
		if err != nil {
			return "", err
		}
		var dummy string
		err = tx.QueryRow(`SELECT id FROM cleanup_opportunities WHERE id=?`, candidate).Scan(&dummy)
		if errors.Is(err, sql.ErrNoRows) {
			return candidate, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("failed to allocate unique cleanup opportunity id")
}

func randomOpportunityID() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return "hyg_" + hex.EncodeToString(buf[:]), nil
}

func marshalOpportunityActionPayload(payload map[string]any) (string, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	pb, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal opportunity action payload: %w", err)
	}
	return string(pb), nil
}

func marshalOpportunityJSON(opp shared.CleanupOpportunity) (itemsJSON, payloadJSON string, err error) {
	items := opp.Items
	if items == nil {
		items = []shared.HygieneItemRef{}
	}
	ib, err := json.Marshal(items)
	if err != nil {
		return "", "", fmt.Errorf("marshal opportunity items: %w", err)
	}
	pbStr, err := marshalOpportunityActionPayload(opp.ActionPayload)
	if err != nil {
		return "", "", err
	}
	return string(ib), pbStr, nil
}

func scanOpportunity(sc interface{ Scan(...any) error }) (shared.CleanupOpportunity, error) {
	opp, err := scanOpportunityRaw(sc)
	if err != nil {
		return shared.CleanupOpportunity{}, err
	}
	if strings.TrimSpace(opp.Revision) == "" {
		opp.Revision = shared.HygieneOpportunityRevision(opp)
	}
	return opp, nil
}

func scanOpportunityRaw(sc interface{ Scan(...any) error }) (shared.CleanupOpportunity, error) {
	var (
		opp                        shared.CleanupOpportunity
		itemsJSON, payloadJSON     string
		detectedS, resolvedS, updS string
	)
	if err := sc.Scan(&opp.ID, &opp.Service, &opp.Kind, &opp.CheckID, &opp.Fingerprint, &opp.Revision,
		&opp.Status, &opp.Summary, &opp.Reason, &opp.ActionLabel,
		&itemsJSON, &payloadJSON, &opp.Error,
		&detectedS, &resolvedS, &updS); err != nil {
		return shared.CleanupOpportunity{}, err
	}
	if itemsJSON != "" && itemsJSON != "[]" {
		var items []shared.HygieneItemRef
		if err := shared.DecodeHygieneJSON([]byte(itemsJSON), &items); err != nil {
			return shared.CleanupOpportunity{}, err
		}
		opp.Items = items
	}
	if payloadJSON != "" && payloadJSON != "{}" {
		var payload map[string]any
		if err := shared.DecodeHygieneJSON([]byte(payloadJSON), &payload); err != nil {
			return shared.CleanupOpportunity{}, err
		}
		opp.ActionPayload = payload
	}
	opp.DetectedAt = parseHygieneTime(detectedS)
	opp.ResolvedAt = parseHygieneTime(resolvedS)
	opp.UpdatedAt = parseHygieneTime(updS)
	return opp, nil
}

func formatHygieneTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseHygieneTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	return time.Time{}
}
