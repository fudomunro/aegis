package connectors

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fudomunro/aegis/internal/shared"

	_ "modernc.org/sqlite"
)

// Local import stores (issue #266): Signal, Quicken, and Timeline read local
// files/SQLite under the data directory instead of an upstream API. They are
// the store transport of the connector family — same provider interfaces,
// capabilities, and maturity surface as services; what differs is transport
// and lifecycle. This file owns the machinery they share: the SQLite
// lifecycle, the item cap, stable synthetic IDs, and batched import writes.

// LibraryItemCap is the max rows a local store listing (Signal, Quicken,
// Timeline) returns in one call. Distinct from shared.LibraryPageCap — that is an
// upstream page-loop valve, not a product slice (issue #185).
const LibraryItemCap = 500

// importBatchRows is the number of rows committed per transaction during an
// import run, so a large export does not pay one fsync per row.
const importBatchRows = 200

// localStore is the shared SQLite lifecycle for local import stores: an
// empty path disables the store, otherwise the file is created under its
// parent directory with WAL journaling.
type localStore struct {
	db   *sql.DB
	path string
	mu   sync.RWMutex
}

// openLocalStore opens (or creates) a local import store at path. An empty
// path leaves s zero (disabled). initSQL installs the store's schema.
func (s *localStore) openLocalStore(path, label, initSQL string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create %s store dir: %w", label, err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		db.Close()
		return err
	}
	if _, err := db.Exec(initSQL); err != nil {
		db.Close()
		return fmt.Errorf("init %s store: %w", label, err)
	}
	s.db, s.path = db, path
	return nil
}

func (s *localStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *localStore) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

func (s *localStore) Enabled() bool { return s != nil && s.db != nil }

// hasRow reports whether query (parameterized on source_id) finds a row.
func (s *localStore) hasRow(query, sourceID string) bool {
	if s == nil || s.db == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var n int
	err := s.db.QueryRow(query, sourceID).Scan(&n)
	return err == nil && n > 0
}

// ImportStore is the seam core's import flags and admin surface use over any
// local import store: open/close, path reporting, and one-shot import runs.
type ImportStore interface {
	Path() string
	Enabled() bool
	Close() error
	// Admin declares the store's admin/CLI copy and behaviors (issue #254).
	// Implementations must be safe on a nil receiver so disabled stores can
	// still describe themselves.
	Admin() ImportAdmin
}

// ImportOutcome is the CLI/admin view of one finished import run. Each
// store's result DTO implements it so core can log and gate exit codes
// without knowing the per-store counter shapes.
type ImportOutcome interface {
	// LogAttrs returns extra slog keyvals beyond path (store-specific).
	LogAttrs() []any
	// Failed reports a run that recorded errors but stored nothing.
	Failed() bool
	// Summary is the one-line human result ("2 stored, 0 skipped, 0
	// errors") the admin panel renders without knowing the counter shape.
	Summary() string
}

// ImportOperationReport describes one local-import run in provider- and
// kind-neutral terms for the durable sync operation log (fail-open).
type ImportOperationReport struct {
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

// ImportOperationReporter is optionally implemented by local-import result
// types to expose bounded counts for the durable sync operation log.
type ImportOperationReporter interface {
	OperationReports() []ImportOperationReport
}

// RecentActivityResult summarizes one kind's items found in a local import store
// within [since, until].
type RecentActivityResult struct {
	Kind          string
	KindLabel     string
	ActivityClass string
	AuthoredCount int
	ReceivedCount int
	TotalCount    int
	Summary       string
	Source        string
	Items         []shared.DailyActivityItem
}

// RecentActivityProvider is optionally implemented by local import stores to
// contribute recently modified rows to daily activity summaries without
// network calls.
type RecentActivityProvider interface {
	RecentActivity(since, until time.Time) []RecentActivityResult
}

// ImportPanel is the admin.html copy for one local import store (issue
// #265 pattern: declare, don't render). Plain text; the renderer escapes
// it and turns `backticks` into code spans. Never HTML or JS — a connector
// ships declarations only.
type ImportPanel struct {
	// Heading is the section heading, e.g. "Signal import (read-only)".
	Heading string `json:"heading"`
	// Title is the help-box subheading, e.g. "Signal contacts and chats".
	Title string `json:"title"`
	// Intro is the help-box paragraph under the title.
	Intro string `json:"intro"`
	// Steps are the "how to produce an export" list items, in order.
	Steps []string `json:"steps,omitempty"`
	// Placeholder is the import path input placeholder.
	Placeholder string `json:"placeholder"`
}

// ImportAdmin is the declared admin surface of a local import store
// (issue #265 pattern: declare, don't render). Core serves the status and
// import routes generically and renders admin.html; every provider-facing
// string — flag name, path hint, sample path, hint lines, panel copy —
// lives here beside the store it describes (issue #254).
type ImportAdmin struct {
	// FlagName is the disabling flag, e.g. "-quicken-store".
	FlagName string
	// PathHint is the error copy for a missing import path.
	PathHint string
	// SamplePath tells the operator where a typical export lives.
	SamplePath string
	// LibraryPath is the agent library route this store feeds,
	// e.g. "/me/transactions".
	LibraryPath string
	// BareResult returns the import result without the {result,status}
	// envelope (Timeline's historical response shape).
	BareResult bool
	// Panel is the admin.html section copy for this store.
	Panel ImportPanel
	// Counts reports live row counts by counter name ("count", "contacts",
	// "messages"). Counters a store does not use are absent. nil when the
	// store is disabled.
	Counts func() map[string]int
	// ArchiveDetail phrases the ownership-evidence line from live counts,
	// e.g. "3 connections imported". nil when the store has no ownership
	// surface.
	ArchiveDetail func(counts map[string]int) string
	// AccessorDetail describes this import source in the admin
	// permissions overview ("QIF/QFX/OFX import into the local
	// transaction store."). The kind rows are derived from the
	// connector's ProvidedTypes.
	AccessorDetail string
	// Hints phrases the state-dependent provider-facing hint lines.
	Hints func(state ImportHintState) []string
	// Import runs a one-shot import from path into the store. The returned
	// outcome carries the store-specific counters and log attrs.
	Import func(path string) (ImportOutcome, error)
}

// ImportHintState is what ImportAdmin.Hints needs to phrase its copy.
type ImportHintState struct {
	Enabled    bool
	Counts     map[string]int
	LibraryURL string
}

// ImportStoreStatus is the admin status DTO for a local import store. The
// counter fields are per-store — Quicken reports count, Signal reports
// contacts and messages — so one shape carries all of them; unused counters
// stay zero. admin.html reads the fields it needs and ignores the rest.
type ImportStoreStatus struct {
	Enabled    bool     `json:"enabled"`
	Path       string   `json:"path,omitempty"`
	Count      int      `json:"count"`
	Contacts   int      `json:"contacts"`
	Messages   int      `json:"messages"`
	StoreEmpty bool     `json:"store_empty"`
	LibraryURL string   `json:"library_url,omitempty"`
	SamplePath string   `json:"sample_hint,omitempty"`
	Hints      []string `json:"hints,omitempty"`
}

// LocalStoreService is the service card a local import store injects into
// config so /me fan-in sees it as a source (issue #266). Declared
// beside the store so registration and naming read one table.
type LocalStoreService struct {
	ID          string
	Name        string
	Action      string
	Description string
}

// ImportStats counts one import run. Store-specific result DTOs wrap these.
type ImportStats struct {
	Scanned int `json:"scanned"`
	Stored  int `json:"stored"`
	Skipped int `json:"skipped"`
	Errors  int `json:"errors"`
}

// upsertRows folds parsed rows into a local import store: rows the store
// already has (by sourceID, checked with hasQuery) are skipped; the rest are
// upserted in transactions of importBatchRows rows (issue #266). Counters are
// applied per committed batch so a failed transaction reports its rows as
// errors, never as stored.
func upsertRows[T any](s *localStore, stats *ImportStats, rows []T, sourceID func(T) string, hasQuery string, upsert func(*sql.Tx, T) error) {
	for start := 0; start < len(rows); start += importBatchRows {
		end := min(start+importBatchRows, len(rows))
		batch := rows[start:end]
		var stored, skipped, errs int
		s.mu.Lock()
		err := func() error {
			tx, err := s.db.Begin()
			if err != nil {
				return err
			}
			for _, row := range batch {
				if id := sourceID(row); id != "" && rowExists(tx, hasQuery, id) {
					skipped++
					continue
				}
				if err := upsert(tx, row); err != nil {
					errs++
					continue
				}
				stored++
			}
			return tx.Commit()
		}()
		s.mu.Unlock()
		if err != nil {
			errs = len(batch)
			stored, skipped = 0, 0
		}
		stats.Scanned += len(batch)
		stats.Stored += stored
		stats.Skipped += skipped
		stats.Errors += errs
	}
}

func rowExists(tx *sql.Tx, query, sourceID string) bool {
	var n int
	if err := tx.QueryRow(query, sourceID).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// shortHash is a tiny non-crypto fingerprint for stable synthetic IDs.
func shortHash(s string) string {
	var h uint64 = 1469598103934665603
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return fmt.Sprintf("%016x", h)
}

// importCountsSummary phrases the one-line run result most store outcomes
// share; stores with per-kind counters phrase their own.
func importCountsSummary(stored, skipped, errs int) string {
	return fmt.Sprintf("%d stored, %d skipped, %d errors", stored, skipped, errs)
}
