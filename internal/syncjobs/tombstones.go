package syncjobs

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/shared"
)

// Sync tombstones (issue #369): durable SQLite records of affirmative hub
// deletions, co-located with sync_jobs / sync_conflicts / copy_ledger.db so
// tombstones survive the upstream delete they record and remain queryable and
// restorable within their retention window. Provider-free and kind-agnostic.

const (
	// DefaultTombstoneRetention is the default recovery window before a
	// tombstone expires (30 days, matching sync operation retention).
	DefaultTombstoneRetention = time.Duration(shared.DefaultTombstoneRetentionDays) * 24 * time.Hour

	// maxTombstoneSnapshotBytes bounds neutral recovery snapshots stored on a
	// tombstone row so large playlists cannot bloat the SQLite database.
	maxTombstoneSnapshotBytes = 64 * 1024
)

var (
	// ErrTombstoneStoreDisabled is returned by write operations when the store
	// is disabled (empty path / nil database).
	ErrTombstoneStoreDisabled = errors.New("sync tombstone store is disabled")
	// ErrTombstoneNotFound is returned when no tombstone matches id.
	ErrTombstoneNotFound = errors.New("sync tombstone not found")
	// ErrTombstoneExpired is returned when attempting to restore or propagate a
	// tombstone whose recovery window has elapsed.
	ErrTombstoneExpired = errors.New("sync tombstone recovery window has expired")
	// ErrTombstoneAlreadyRestored is returned when attempting to restore a
	// tombstone that was already restored or dismissed.
	ErrTombstoneAlreadyRestored = errors.New("sync tombstone was already resolved")
)

const syncTombstonesSchema = `
CREATE TABLE IF NOT EXISTS sync_tombstones (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  kind TEXT NOT NULL,
  source_service TEXT NOT NULL,
  source_id TEXT NOT NULL DEFAULT '',
  entity_key TEXT NOT NULL,
  item_key TEXT NOT NULL DEFAULT '',
  external_id TEXT NOT NULL DEFAULT '',
  subject TEXT NOT NULL DEFAULT '',
  delete_mode TEXT NOT NULL DEFAULT 'entity',
  status TEXT NOT NULL DEFAULT 'pending',
  source TEXT NOT NULL DEFAULT 'manual',
  reason TEXT NOT NULL DEFAULT '',
  snapshot_json TEXT NOT NULL DEFAULT '',
  member_states_json TEXT NOT NULL DEFAULT '{}',
  retention_days INTEGER NOT NULL DEFAULT 30,
  deleted_at TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  restored_at TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  UNIQUE(kind, source_service, entity_key, item_key)
);
CREATE INDEX IF NOT EXISTS sync_tombstones_status ON sync_tombstones(status, kind);
CREATE INDEX IF NOT EXISTS sync_tombstones_entity ON sync_tombstones(kind, entity_key);
CREATE INDEX IF NOT EXISTS sync_tombstones_expires ON sync_tombstones(status, expires_at);
`

// TombstoneFilter narrows TombstoneStore.List queries.
type TombstoneFilter struct {
	Status         string // "" or "all" returns all; "active" returns pending/propagating/propagated/partial
	Kind           string
	Service        string // matches source_service or any member_states service
	EntityKey      string
	IncludeExpired bool
	Limit          int
}

// TombstoneStore is the durable SQLite-backed store for sync tombstones.
// Co-located with sync_jobs / copy_ledger.db when opened over a shared *sql.DB;
// empty path with nil shared returns a disabled store (fail-open on reads).
type TombstoneStore struct {
	db        *sql.DB
	path      string
	own       bool
	now       func() time.Time
	retention time.Duration
}

// OpenTombstoneStore opens the sync_tombstones table. When shared is non-nil
// the table is created in that handle and path is informational; a nil shared
// with a non-empty path opens a standalone database; empty path with nil shared
// returns a disabled store.
func OpenTombstoneStore(shared *sql.DB, path string) (*TombstoneStore, error) {
	clock := func() time.Time { return time.Now().UTC() }
	if shared != nil {
		if err := initSyncTombstonesSchema(shared); err != nil {
			return nil, err
		}
		return &TombstoneStore{db: shared, path: path, now: clock, retention: DefaultTombstoneRetention}, nil
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return &TombstoneStore{now: clock, retention: DefaultTombstoneRetention}, nil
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
	if err := initSyncTombstonesSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	return &TombstoneStore{db: db, path: path, own: true, now: clock, retention: DefaultTombstoneRetention}, nil
}

func initSyncTombstonesSchema(db *sql.DB) error {
	if _, err := db.Exec(syncTombstonesSchema); err != nil {
		return fmt.Errorf("sync tombstones schema: %w", err)
	}
	return nil
}

// Close releases the handle when this store owns it.
func (s *TombstoneStore) Close() error {
	if s == nil || s.db == nil || !s.own {
		return nil
	}
	return s.db.Close()
}

// Enabled reports whether the store can persist rows.
func (s *TombstoneStore) Enabled() bool {
	return s != nil && s.db != nil
}

// Path returns the on-disk location ("" when disabled).
func (s *TombstoneStore) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// SetNow overrides the store clock (used by SyncWorker housekeeping so tests
// with synthetic clocks stay deterministic).
func (s *TombstoneStore) SetNow(fn func() time.Time) {
	if s != nil && fn != nil {
		s.now = fn
	}
}

// SetRetention configures the default recovery window for newly created tombstones.
func (s *TombstoneStore) SetRetention(d time.Duration) {
	if s == nil || d <= 0 {
		return
	}
	s.retention = d
}

// Retention returns the configured default recovery window.
func (s *TombstoneStore) Retention() time.Duration {
	if s == nil || s.retention <= 0 {
		return DefaultTombstoneRetention
	}
	return s.retention
}

func (s *TombstoneStore) clock() time.Time {
	if s == nil || s.now == nil {
		return time.Now().UTC()
	}
	return s.now().UTC()
}

// Upsert records or refreshes a sync tombstone keyed on
// (kind, source_service, entity_key, item_key). A restored, dismissed, or
// expired row reopens as a fresh active tombstone with a new retention window;
// an already-active row preserves its propagation status unless explicitly
// set to pending with a new delete.
func (s *TombstoneStore) Upsert(rec shared.SyncTombstone) (shared.SyncTombstone, error) {
	rec.Kind = strings.ToLower(strings.TrimSpace(rec.Kind))
	rec.SourceService = strings.TrimSpace(rec.SourceService)
	rec.SourceID = strings.TrimSpace(rec.SourceID)
	rec.EntityKey = strings.TrimSpace(rec.EntityKey)
	rec.ItemKey = strings.TrimSpace(rec.ItemKey)
	rec.ExternalID = strings.TrimSpace(rec.ExternalID)
	rec.Subject = strings.TrimSpace(rec.Subject)
	if rec.ExternalID == "" {
		rec.ExternalID = rec.SourceID
	}
	rec.DeleteMode = strings.ToLower(strings.TrimSpace(rec.DeleteMode))
	if !shared.IsValidTombstoneDeleteMode(rec.DeleteMode) {
		rec.DeleteMode = shared.TombstoneDeleteModeEntity
	}
	rec.Status = shared.NormalizeTombstoneStatus(rec.Status)
	rec.Source = shared.NormalizeTombstoneSource(rec.Source)
	rec.Reason = scrubOperationText(rec.Reason, maxOpSummaryLen)
	rec.Snapshot = sanitizeTombstoneSnapshot(rec.Snapshot)
	if rec.Kind == "" || rec.SourceService == "" || rec.EntityKey == "" {
		return shared.SyncTombstone{}, fmt.Errorf("sync tombstone requires kind, source_service, and entity_key")
	}
	if !s.Enabled() {
		return shared.SyncTombstone{}, ErrTombstoneStoreDisabled
	}
	now := s.clock()
	if rec.RetentionDays <= 0 {
		rec.RetentionDays = int(s.Retention() / (24 * time.Hour))
		if rec.RetentionDays <= 0 {
			rec.RetentionDays = shared.DefaultTombstoneRetentionDays
		}
	}
	if rec.DeletedAt.IsZero() {
		rec.DeletedAt = now
	} else {
		rec.DeletedAt = rec.DeletedAt.UTC()
	}
	if rec.ExpiresAt.IsZero() {
		rec.ExpiresAt = rec.DeletedAt.Add(time.Duration(rec.RetentionDays) * 24 * time.Hour)
	} else {
		rec.ExpiresAt = rec.ExpiresAt.UTC()
	}
	if rec.MemberStates == nil {
		rec.MemberStates = map[string]shared.TombstoneMemberResult{}
	}
	nowS := formatSyncTime(now)

	// Check existing row at this logical tombstone locus.
	if prev, err := s.getByLocus(rec.Kind, rec.SourceService, rec.EntityKey, rec.ItemKey); err == nil {
		if shared.IsActiveTombstoneStatus(prev.Status) {
			// Keep active propagation state intact; enrich missing subject/source_id/snapshot.
			if rec.Subject == "" {
				rec.Subject = prev.Subject
			}
			if rec.SourceID == "" {
				rec.SourceID = prev.SourceID
			}
			if rec.ExternalID == "" {
				rec.ExternalID = prev.ExternalID
			}
			if len(rec.Snapshot) == 0 && len(prev.Snapshot) > 0 {
				rec.Snapshot = prev.Snapshot
			}
			// Preserve active status (propagating/propagated/partial) unless caller explicitly set a non-pending status.
			if rec.Status == shared.TombstoneStatusPending && prev.Status != shared.TombstoneStatusPending {
				rec.Status = prev.Status
			}
			if len(rec.MemberStates) == 0 && len(prev.MemberStates) > 0 {
				rec.MemberStates = prev.MemberStates
			}
			rec.DeletedAt = prev.DeletedAt
			rec.ExpiresAt = prev.ExpiresAt
			rec.RetentionDays = prev.RetentionDays
		}
	}

	snapJSON := ""
	if len(rec.Snapshot) > 0 {
		snapJSON = string(rec.Snapshot)
	}
	memberJSON := "{}"
	if len(rec.MemberStates) > 0 {
		if b, err := json.Marshal(rec.MemberStates); err == nil {
			memberJSON = string(b)
		}
	}
	var id int64
	err := s.db.QueryRow(`
INSERT INTO sync_tombstones (
  kind, source_service, source_id, entity_key, item_key, external_id,
  subject, delete_mode, status, source, reason, snapshot_json,
  member_states_json, retention_days, deleted_at, expires_at, restored_at,
  created_at, updated_at
) VALUES (?,?,?,?,?,?, ?,?,?,?,?,?, ?,?,?,?,?, ?,?)
ON CONFLICT(kind, source_service, entity_key, item_key) DO UPDATE SET
  source_id=excluded.source_id,
  external_id=excluded.external_id,
  subject=excluded.subject,
  delete_mode=excluded.delete_mode,
  status=excluded.status,
  source=excluded.source,
  reason=excluded.reason,
  snapshot_json=excluded.snapshot_json,
  member_states_json=excluded.member_states_json,
  retention_days=excluded.retention_days,
  deleted_at=excluded.deleted_at,
  expires_at=excluded.expires_at,
  restored_at=excluded.restored_at,
  updated_at=excluded.updated_at
RETURNING id
`,
		rec.Kind, rec.SourceService, rec.SourceID, rec.EntityKey, rec.ItemKey, rec.ExternalID,
		rec.Subject, rec.DeleteMode, rec.Status, rec.Source, rec.Reason, snapJSON,
		memberJSON, rec.RetentionDays, formatSyncTime(rec.DeletedAt), formatSyncTime(rec.ExpiresAt), "",
		nowS, nowS,
	).Scan(&id)
	if err != nil {
		return shared.SyncTombstone{}, err
	}
	rec.ID = fmt.Sprint(id)
	if out, ok := s.Get(rec.ID); ok {
		return out, nil
	}
	return rec, nil
}

// Get returns one tombstone by id.
func (s *TombstoneStore) Get(id string) (shared.SyncTombstone, bool) {
	if !s.Enabled() {
		return shared.SyncTombstone{}, false
	}
	row := s.db.QueryRow(`SELECT `+syncTombstoneColumns+` FROM sync_tombstones WHERE id=?`, strings.TrimSpace(id))
	rec, err := scanSyncTombstone(row)
	if err != nil {
		return shared.SyncTombstone{}, false
	}
	return rec, true
}

// FindActive looks up an active (non-restored, non-dismissed, non-expired)
// tombstone for (kind, sourceService, entityKey, itemKey). When sourceService
// is empty, matches any source_service for that (kind, entityKey, itemKey).
func (s *TombstoneStore) FindActive(kind, sourceService, entityKey, itemKey string) (shared.SyncTombstone, bool) {
	if !s.Enabled() {
		return shared.SyncTombstone{}, false
	}
	kind = strings.TrimSpace(kind)
	sourceService = strings.TrimSpace(sourceService)
	entityKey = strings.TrimSpace(entityKey)
	itemKey = strings.TrimSpace(itemKey)
	if kind == "" || entityKey == "" {
		return shared.SyncTombstone{}, false
	}
	q := `SELECT ` + syncTombstoneColumns + ` FROM sync_tombstones
WHERE kind=? AND entity_key=? AND status IN ('pending','propagating','propagated','partial')`
	args := []any{kind, entityKey}
	if sourceService != "" {
		q += ` AND source_service=?`
		args = append(args, sourceService)
	}
	if itemKey != "" {
		q += ` AND item_key=?`
		args = append(args, itemKey)
	} else {
		q += ` AND item_key=''`
	}
	q += ` ORDER BY id DESC LIMIT 1`
	row := s.db.QueryRow(q, args...)
	rec, err := scanSyncTombstone(row)
	if err != nil {
		return shared.SyncTombstone{}, false
	}
	if rec.IsExpired(s.clock()) {
		return shared.SyncTombstone{}, false
	}
	return rec, true
}

// FindActiveForEntity looks up any active tombstone for (kind, entityKey)
// regardless of source_service or item_key (used by freshness checks to
// distinguish deleted-on-purpose copies from unexplained missing copies).
func (s *TombstoneStore) FindActiveForEntity(kind, entityKey string) (shared.SyncTombstone, bool) {
	if !s.Enabled() {
		return shared.SyncTombstone{}, false
	}
	kind = strings.TrimSpace(kind)
	entityKey = strings.TrimSpace(entityKey)
	if kind == "" || entityKey == "" {
		return shared.SyncTombstone{}, false
	}
	row := s.db.QueryRow(`SELECT `+syncTombstoneColumns+` FROM sync_tombstones
WHERE kind=? AND entity_key=? AND status IN ('pending','propagating','propagated','partial')
ORDER BY id DESC LIMIT 1`, kind, entityKey)
	rec, err := scanSyncTombstone(row)
	if err != nil {
		return shared.SyncTombstone{}, false
	}
	if rec.IsExpired(s.clock()) {
		return shared.SyncTombstone{}, false
	}
	return rec, true
}

// List returns tombstones newest-first matching f.
func (s *TombstoneStore) List(f TombstoneFilter) []shared.SyncTombstone {
	if !s.Enabled() {
		return nil
	}
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := `SELECT ` + syncTombstoneColumns + ` FROM sync_tombstones`
	var where []string
	var args []any
	st := strings.ToLower(strings.TrimSpace(f.Status))
	switch st {
	case "", "all":
		if !f.IncludeExpired {
			where = append(where, "status <> ?")
			args = append(args, shared.TombstoneStatusExpired)
		}
	case "active":
		where = append(where, "status IN ('pending','propagating','propagated','partial')")
	case "restorable":
		where = append(where, "status IN ('pending','propagating','propagated','partial')")
	case "expired":
		where = append(where, "status='expired'")
	default:
		where = append(where, "status=?")
		args = append(args, st)
	}
	if k := strings.ToLower(strings.TrimSpace(f.Kind)); k != "" {
		where = append(where, "kind=?")
		args = append(args, k)
	}
	if ek := strings.TrimSpace(f.EntityKey); ek != "" {
		where = append(where, "entity_key=?")
		args = append(args, ek)
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY deleted_at DESC, id DESC LIMIT ?"
	// Over-fetch when filtering in Go by service or restorable status so the
	// limit applies accurately after exact matching.
	queryLimit := limit
	if strings.TrimSpace(f.Service) != "" || st == "restorable" {
		queryLimit = 500
	}
	args = append(args, queryLimit)

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	now := s.clock()
	wantService := strings.TrimSpace(f.Service)
	out := make([]shared.SyncTombstone, 0, 8)
	for rows.Next() {
		rec, serr := scanSyncTombstone(rows)
		if serr != nil {
			break
		}
		if wantService != "" && !tombstoneMatchesService(rec, wantService) {
			continue
		}
		if st == "restorable" && !rec.CanRestore(now) {
			continue
		}
		out = append(out, rec)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func tombstoneMatchesService(rec shared.SyncTombstone, service string) bool {
	if rec.SourceService == service {
		return true
	}
	if rec.MemberStates != nil {
		if _, ok := rec.MemberStates[service]; ok {
			return true
		}
	}
	return false
}

// UpdateStatus transitions a tombstone's status and optional reason.
func (s *TombstoneStore) UpdateStatus(id, status, reason string) (shared.SyncTombstone, error) {
	if !s.Enabled() {
		return shared.SyncTombstone{}, ErrTombstoneStoreDisabled
	}
	if !shared.IsValidTombstoneStatus(status) {
		return shared.SyncTombstone{}, fmt.Errorf("unknown tombstone status %q", status)
	}
	rec, ok := s.Get(id)
	if !ok {
		return shared.SyncTombstone{}, ErrTombstoneNotFound
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = rec.Reason
	}
	nowS := formatSyncTime(s.clock())
	res, err := s.db.Exec(`UPDATE sync_tombstones SET status=?, reason=?, updated_at=? WHERE id=?`,
		shared.NormalizeTombstoneStatus(status), scrubOperationText(reason, maxOpSummaryLen), nowS, strings.TrimSpace(id))
	if err != nil {
		return shared.SyncTombstone{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return shared.SyncTombstone{}, ErrTombstoneNotFound
	}
	out, ok := s.Get(id)
	if !ok {
		return shared.SyncTombstone{}, ErrTombstoneNotFound
	}
	return out, nil
}

// UpdateMemberState atomically merges one member's propagation outcome onto
// the tombstone inside a SQLite transaction and updates its aggregate status
// when newStatus is non-empty.
func (s *TombstoneStore) UpdateMemberState(id string, member shared.TombstoneMemberResult, newStatus string) (shared.SyncTombstone, error) {
	if !s.Enabled() {
		return shared.SyncTombstone{}, ErrTombstoneStoreDisabled
	}
	member.Service = strings.TrimSpace(member.Service)
	if member.Service == "" {
		return shared.SyncTombstone{}, fmt.Errorf("member result requires service")
	}
	now := s.clock()
	if member.PropagatedAt.IsZero() {
		member.PropagatedAt = now
	} else {
		member.PropagatedAt = member.PropagatedAt.UTC()
	}
	member.Error = scrubSignalError(member.Error)
	member.ConflictReason = scrubOperationText(member.ConflictReason, maxOpSummaryLen)

	tx, err := s.db.Begin()
	if err != nil {
		return shared.SyncTombstone{}, err
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRow(`SELECT `+syncTombstoneColumns+` FROM sync_tombstones WHERE id=?`, strings.TrimSpace(id))
	rec, err := scanSyncTombstone(row)
	if errors.Is(err, sql.ErrNoRows) {
		return shared.SyncTombstone{}, ErrTombstoneNotFound
	}
	if err != nil {
		return shared.SyncTombstone{}, err
	}
	if rec.MemberStates == nil {
		rec.MemberStates = map[string]shared.TombstoneMemberResult{}
	}
	rec.MemberStates[member.Service] = member

	status := rec.Status
	if ns := strings.TrimSpace(newStatus); ns != "" && shared.IsValidTombstoneStatus(ns) {
		status = shared.NormalizeTombstoneStatus(ns)
	}
	b, err := json.Marshal(rec.MemberStates)
	if err != nil {
		return shared.SyncTombstone{}, err
	}
	nowS := formatSyncTime(now)
	if _, err := tx.Exec(`UPDATE sync_tombstones SET member_states_json=?, status=?, updated_at=? WHERE id=?`,
		string(b), status, nowS, strings.TrimSpace(id)); err != nil {
		return shared.SyncTombstone{}, err
	}
	if err := tx.Commit(); err != nil {
		return shared.SyncTombstone{}, err
	}
	out, ok := s.Get(id)
	if !ok {
		return shared.SyncTombstone{}, ErrTombstoneNotFound
	}
	return out, nil
}

// MarkRestored transitions an active tombstone to restored.
func (s *TombstoneStore) MarkRestored(id, note string, at time.Time) (shared.SyncTombstone, error) {
	if !s.Enabled() {
		return shared.SyncTombstone{}, ErrTombstoneStoreDisabled
	}
	rec, ok := s.Get(id)
	if !ok {
		return shared.SyncTombstone{}, ErrTombstoneNotFound
	}
	if !shared.IsActiveTombstoneStatus(rec.Status) {
		return shared.SyncTombstone{}, ErrTombstoneAlreadyRestored
	}
	if at.IsZero() {
		at = s.clock()
	}
	note = strings.TrimSpace(note)
	if note == "" {
		note = rec.Reason
	}
	nowS := formatSyncTime(s.clock())
	if _, err := s.db.Exec(`UPDATE sync_tombstones SET status=?, reason=?, restored_at=?, updated_at=? WHERE id=?`,
		shared.TombstoneStatusRestored, scrubOperationText(note, maxOpSummaryLen),
		formatSyncTime(at), nowS, strings.TrimSpace(id)); err != nil {
		return shared.SyncTombstone{}, err
	}
	out, ok := s.Get(id)
	if !ok {
		return shared.SyncTombstone{}, ErrTombstoneNotFound
	}
	return out, nil
}

// MarkDismissed transitions a pending tombstone to dismissed.
func (s *TombstoneStore) MarkDismissed(id, note string) (shared.SyncTombstone, error) {
	if !s.Enabled() {
		return shared.SyncTombstone{}, ErrTombstoneStoreDisabled
	}
	rec, ok := s.Get(id)
	if !ok {
		return shared.SyncTombstone{}, ErrTombstoneNotFound
	}
	if rec.Status != shared.TombstoneStatusPending {
		return shared.SyncTombstone{}, fmt.Errorf("%w: only pending tombstones can be dismissed (current status: %s)", ErrSyncTerminal, rec.Status)
	}
	note = strings.TrimSpace(note)
	if note == "" {
		note = "dismissed by operator"
	}
	nowS := formatSyncTime(s.clock())
	if _, err := s.db.Exec(`UPDATE sync_tombstones SET status=?, reason=?, updated_at=? WHERE id=?`,
		shared.TombstoneStatusDismissed, scrubOperationText(note, maxOpSummaryLen), nowS, strings.TrimSpace(id)); err != nil {
		return shared.SyncTombstone{}, err
	}
	out, ok := s.Get(id)
	if !ok {
		return shared.SyncTombstone{}, ErrTombstoneNotFound
	}
	return out, nil
}

// ExpireDue transitions active tombstones whose expires_at <= now to expired.
func (s *TombstoneStore) ExpireDue(now time.Time) (int, error) {
	if !s.Enabled() {
		return 0, nil
	}
	if now.IsZero() {
		now = s.clock()
	}
	nowS := formatSyncTime(now)
	res, err := s.db.Exec(`
UPDATE sync_tombstones
SET status=?, updated_at=?
WHERE status IN ('pending','propagating','propagated','partial')
  AND expires_at <> '' AND expires_at <= ?
`, shared.TombstoneStatusExpired, nowS, nowS)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// Prune removes terminal (restored, dismissed, expired) tombstones older than
// retain. Active tombstones are never pruned by retention.
func (s *TombstoneStore) Prune(retain time.Duration) (int, error) {
	if !s.Enabled() {
		return 0, nil
	}
	if retain <= 0 {
		retain = s.Retention()
	}
	cutoff := formatSyncTime(s.clock().Add(-retain))
	res, err := s.db.Exec(`
DELETE FROM sync_tombstones
WHERE status IN ('restored','dismissed','expired')
  AND updated_at <> '' AND updated_at < ?
`, cutoff)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ActiveCount returns how many active tombstones are currently stored.
func (s *TombstoneStore) ActiveCount() int {
	if !s.Enabled() {
		return 0
	}
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_tombstones WHERE status IN ('pending','propagating','propagated','partial')`).Scan(&n)
	if err != nil {
		return 0
	}
	return n
}

func (s *TombstoneStore) getByLocus(kind, sourceService, entityKey, itemKey string) (shared.SyncTombstone, error) {
	row := s.db.QueryRow(`SELECT `+syncTombstoneColumns+` FROM sync_tombstones
WHERE kind=? AND source_service=? AND entity_key=? AND item_key=?`,
		kind, sourceService, entityKey, itemKey)
	return scanSyncTombstone(row)
}

const syncTombstoneColumns = `id, kind, source_service, source_id, entity_key, item_key,
  external_id, subject, delete_mode, status, source, reason,
  snapshot_json, member_states_json, retention_days,
  deleted_at, expires_at, restored_at, created_at, updated_at`

func scanSyncTombstone(row shared.RowScanner) (shared.SyncTombstone, error) {
	var (
		rec                           shared.SyncTombstone
		id                            int64
		snapJSON, memberJSON          string
		deletedS, expiresS, restoredS string
		createdS, updatedS            string
	)
	err := row.Scan(
		&id, &rec.Kind, &rec.SourceService, &rec.SourceID, &rec.EntityKey, &rec.ItemKey,
		&rec.ExternalID, &rec.Subject, &rec.DeleteMode, &rec.Status, &rec.Source, &rec.Reason,
		&snapJSON, &memberJSON, &rec.RetentionDays,
		&deletedS, &expiresS, &restoredS, &createdS, &updatedS,
	)
	if err != nil {
		return shared.SyncTombstone{}, err
	}
	rec.ID = fmt.Sprint(id)
	if strings.TrimSpace(snapJSON) != "" {
		rec.Snapshot = json.RawMessage(snapJSON)
	}
	if strings.TrimSpace(memberJSON) != "" && memberJSON != "{}" && memberJSON != "null" {
		var ms map[string]shared.TombstoneMemberResult
		if err := json.Unmarshal([]byte(memberJSON), &ms); err == nil && len(ms) > 0 {
			rec.MemberStates = ms
		}
	}
	rec.DeletedAt = parseSyncTime(deletedS)
	rec.ExpiresAt = parseSyncTime(expiresS)
	rec.RestoredAt = parseSyncTime(restoredS)
	rec.CreatedAt = parseSyncTime(createdS)
	rec.UpdatedAt = parseSyncTime(updatedS)
	return rec, nil
}

func sanitizeTombstoneSnapshot(raw json.RawMessage) json.RawMessage {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "{}" || s == "null" {
		return nil
	}
	if len(s) > maxTombstoneSnapshotBytes {
		return nil
	}
	// Validate well-formed JSON so corrupt payloads cannot poison recovery storage.
	if !json.Valid([]byte(s)) {
		return nil
	}
	return json.RawMessage(s)
}
