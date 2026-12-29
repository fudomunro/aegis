package mail

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/library/search"
	"github.com/fudomunro/aegis/internal/shared"
	_ "modernc.org/sqlite"
)

// ingestBatchSize is how many buffered ingest rows share one commit
// before the write path flushes on its own. Bounds both transaction size
// and the memory a walk can hold while it parses.
const ingestBatchSize = 500

// Archive is Aegis's local queryable mail mirror.
//
// Design (issue: local compressed mailbox for agents):
//   - Gmail (or another named provider) stays canonical for the home copy and
//     any writes (issue #16). This store is a local archive/index so agents can
//     search history without paging the provider on every turn.
//   - Metadata lives in SQLite columns; body text is FTS5-indexed; the full
//     provider payload is gzip-compressed for cheap retention.
//   - Path is a single file (default <data-dir>/mail-archive.db). Empty path disables the
//     archive and the messages library source is unavailable.
//
// Optimized for Aegis/agent queries (search, filter, fetch by id) rather
// than for offline mail clients.
type Archive struct {
	db   *sql.DB
	path string
	// mu guards pending. Rows buffered by Store wait here for the next
	// batched commit (see withPending).
	mu      sync.Mutex
	pending []Record
}

// Record is one archived message. Neutral Message fields are
// denormalized for SQL filters; PayloadGzip holds the provider full payload.
type Record struct {
	Service     string
	ServiceName string
	ID          string
	ThreadID    string
	MessageID   string
	Mailbox     string
	Labels      []string
	Subject     string
	Snippet     string
	FromName    string
	FromEmail   string
	To          []kinds.Contact
	CC          []kinds.Contact
	SentAt      string
	ReceivedAt  string
	Direction   string
	Read        bool
	BodyText    string
	PayloadGzip []byte
	// Attachments are the MIME attachment summaries parsed from the stored
	// payload (issue #215). nil means not yet examined (legacy rows); an
	// empty non-nil slice means examined and none were found.
	Attachments []kinds.AttachmentRef
	// Dataset is the data-scope partition id (docs/data-scopes.md). Empty is
	// the owner/default partition.
	Dataset string
}

// Message converts the row into the neutral library shape (body included when
// BodyText is non-empty).
func (r Record) Message() kinds.Message {
	var from *kinds.Contact
	if r.FromName != "" || r.FromEmail != "" {
		c := kinds.NewContact(r.Service, r.ServiceName, "", r.FromName, []string{r.FromEmail}, nil)
		if r.FromName == "" && r.FromEmail == "" {
			c = kinds.Contact{}
		}
		if c.Name != "" || len(c.Emails) > 0 {
			from = &c
		}
	}
	// Canonical-ness is declared beside the ingest (issue #16/#286): the
	// live provider is the mailbox home, a read-only export never is.
	src := kinds.MessageSource{
		Service:     r.Service,
		ServiceName: r.ServiceName,
		ID:          r.ID,
		ThreadID:    r.ThreadID,
		Mailbox:     r.Mailbox,
		Canonical:   connectors.MailSourceFor(r.Service).Canonical,
	}
	if r.MessageID != "" {
		src.Extra = map[string]any{"message_id": r.MessageID}
	}
	if r.Snippet != "" {
		if src.Extra == nil {
			src.Extra = map[string]any{}
		}
		src.Extra["snippet"] = r.Snippet
	}
	if len(r.Attachments) > 0 {
		if src.Extra == nil {
			src.Extra = map[string]any{}
		}
		src.Extra["attachments"] = r.Attachments
	}
	return kinds.Message{
		Channel:    kinds.MessageChannelEmail,
		Subject:    r.Subject,
		Snippet:    r.Snippet,
		Body:       r.BodyText,
		From:       from,
		To:         r.To,
		CC:         r.CC,
		SentAt:     r.SentAt,
		ReceivedAt: r.ReceivedAt,
		Direction:  r.Direction,
		Read:       r.Read,
		ThreadID:   r.ThreadID,
		EntityID:   r.MessageID,
		Labels:     r.Labels,
		Sources:    []kinds.MessageSource{src},
	}
}

// SearchQuery filters an archive search. Q is an FTS5 match expression
// (or plain words — the store tokenizes safely). Empty Q lists by filters.
type SearchQuery struct {
	Q        string
	From     string
	To       string
	After    string // RFC3339 or date prefix, inclusive lower bound on sent_at
	Before   string // RFC3339 or date prefix, exclusive upper bound on sent_at
	Labels   []string
	Limit    int
	Offset   int
	WithBody bool
	// Sort is "desc" (default, newest first) or "asc" (oldest first).
	Sort string
	// All returns the full merged match set instead of one page (issue
	// #311). Limit/Offset are ignored; Truncated reports that the SQL
	// merge window filled.
	All bool
	// Dataset, when non-empty, restricts results to one data-scope
	// partition (docs/data-scopes.md). Empty sees every row.
	Dataset string
}

// SearchResponse is the agent-facing search/list result.
// Paging matches the library contract (issue #185): limit + opaque
// cursor/next_cursor. offset remains accepted for admin UI callers.
type SearchResponse struct {
	Messages []kinds.Message `json:"messages"`
	// Total is the merged match count inside the loaded window — the full
	// filtered count only while Truncated is false. The window is sized to
	// the page (see searchWindow), so a deep page or a big result set loads
	// more rows and reports a bigger Total.
	Total  int `json:"total"`
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
	// NextCursor continues the walk; omitted at the end (issue #185).
	NextCursor string `json:"next_cursor,omitempty"`
	Query      string `json:"query,omitempty"`
	// Truncated reports that the load window filled — more matches may
	// exist beyond Total (issue #311).
	Truncated bool `json:"truncated,omitempty"`
}

// Status reports store health for agents and admin.
type Status struct {
	Enabled       bool              `json:"enabled"`
	Path          string            `json:"path,omitempty"`
	MessageCount  int               `json:"message_count"`
	ByService     map[string]int    `json:"by_service,omitempty"`
	LastSyncAt    string            `json:"last_sync_at,omitempty"`
	LastSyncError string            `json:"last_sync_error,omitempty"`
	SyncPageToken map[string]string `json:"sync_page_token,omitempty"`
	SyncDone      map[string]bool   `json:"sync_done,omitempty"`
	// TakeoutPath is the configured read-only Google Takeout export location.
	TakeoutPath string `json:"takeout_path,omitempty"`
}

// Open opens (creating if needed) the SQLite mail archive at path.
// An empty path returns (nil, nil) so callers can treat the archive as disabled.
func Open(path string) (*Archive, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, nil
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
	// Single-process writer; keep the connection simple and avoid SQLITE_BUSY
	// surprises under concurrent agent reads + background sync.
	db.SetMaxOpenConns(1)
	// WAL lets the long-running Takeout importer share the file with a live
	// server instead of blocking on a full schema lock.
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(`PRAGMA busy_timeout=5000`); err != nil {
		db.Close()
		return nil, err
	}
	a := &Archive{db: db, path: path}
	if err := a.init(); err != nil {
		db.Close()
		return nil, err
	}
	return a, nil
}

// Close commits any rows still buffered by Store and releases the database
// handle.
func (a *Archive) Close() error {
	if a == nil || a.db == nil {
		return nil
	}
	flushErr := a.Flush()
	dbErr := a.db.Close()
	if flushErr != nil {
		return flushErr
	}
	return dbErr
}

// Path returns the on-disk location ("" when disabled).
func (a *Archive) Path() string {
	if a == nil {
		return ""
	}
	return a.path
}

func (a *Archive) init() error {
	schema := `
CREATE TABLE IF NOT EXISTS mail_messages (
  id INTEGER PRIMARY KEY,
  service TEXT NOT NULL,
  service_msg_id TEXT NOT NULL,
  thread_id TEXT NOT NULL DEFAULT '',
  message_id TEXT NOT NULL DEFAULT '',
  mailbox TEXT NOT NULL DEFAULT '',
  labels_json TEXT NOT NULL DEFAULT '[]',
  subject TEXT NOT NULL DEFAULT '',
  snippet TEXT NOT NULL DEFAULT '',
  from_name TEXT NOT NULL DEFAULT '',
  from_email TEXT NOT NULL DEFAULT '',
  to_json TEXT NOT NULL DEFAULT '[]',
  cc_json TEXT NOT NULL DEFAULT '[]',
  sent_at TEXT NOT NULL DEFAULT '',
  received_at TEXT NOT NULL DEFAULT '',
  direction TEXT NOT NULL DEFAULT '',
  is_read INTEGER NOT NULL DEFAULT 1,
  body_text TEXT NOT NULL DEFAULT '',
  payload_gzip BLOB,
  attachments_json TEXT,
  dataset TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL DEFAULT '',
  UNIQUE(service, service_msg_id)
);
CREATE INDEX IF NOT EXISTS mail_messages_sent ON mail_messages(sent_at);
CREATE INDEX IF NOT EXISTS mail_messages_thread ON mail_messages(service, thread_id);
CREATE INDEX IF NOT EXISTS mail_messages_from ON mail_messages(from_email);
CREATE INDEX IF NOT EXISTS mail_messages_message_id ON mail_messages(message_id);
CREATE VIRTUAL TABLE IF NOT EXISTS mail_fts USING fts5(
  subject,
  from_email,
  participants,
  body_text
);
CREATE TABLE IF NOT EXISTS mail_meta (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
`
	if _, err := a.db.Exec(schema); err != nil {
		return fmt.Errorf("mail archive schema: %w", err)
	}
	// Older archives predate dataset partitioning (docs/data-scopes.md).
	// The dataset index must come after the column exists — CREATE TABLE
	// IF NOT EXISTS is a no-op on old DBs, and indexing a missing column
	// aborts the schema script before ALTER could run.
	if _, err := a.db.Exec(`ALTER TABLE mail_messages ADD COLUMN dataset TEXT NOT NULL DEFAULT ''`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column") {
		return fmt.Errorf("mail archive dataset column: %w", err)
	}
	// Older archives predate attachment summaries (issue #215). NULL marks
	// an unexamined row — distinct from '[]' ("examined, none found") so the
	// documents listing can backfill legacy payloads once.
	if _, err := a.db.Exec(`ALTER TABLE mail_messages ADD COLUMN attachments_json TEXT`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column") {
		return fmt.Errorf("mail archive attachments column: %w", err)
	}
	if _, err := a.db.Exec(`CREATE INDEX IF NOT EXISTS mail_messages_dataset ON mail_messages(dataset)`); err != nil {
		return fmt.Errorf("mail archive dataset index: %w", err)
	}
	return nil
}

// Upsert stores or replaces one message and refreshes its FTS row, in its
// own transaction. Ingest paths use Store instead so a batch of messages
// shares one commit.
func (a *Archive) Upsert(rec Record) error {
	if a == nil || a.db == nil {
		return fmt.Errorf("mail archive disabled")
	}
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := a.upsertRecord(tx, rec); err != nil {
		return err
	}
	return tx.Commit()
}

// Store buffers one ingested message for the next batched commit. Rows
// land in one transaction at a flush point — ingestBatchSize of them, or
// the cursor/meta persistence that closes an ingest batch (see
// withPending) — instead of paying a commit per message.
func (a *Archive) Store(rec Record) error {
	if a == nil || a.db == nil {
		return fmt.Errorf("mail archive disabled")
	}
	if rec.Service == "" || rec.ID == "" {
		return fmt.Errorf("mail archive store requires service and id")
	}
	a.mu.Lock()
	a.pending = append(a.pending, rec)
	full := len(a.pending) >= ingestBatchSize
	a.mu.Unlock()
	if full {
		return a.Flush()
	}
	return nil
}

// Flush commits any messages buffered by Store in one transaction.
func (a *Archive) Flush() error {
	return a.withPending(func(dbtx) error { return nil })
}

// withPending commits the buffered ingest rows together with fn's writes
// in one transaction, so a durable ingest position never runs ahead of the
// rows it covers: either both land or neither does. With an empty buffer
// fn runs against the connection directly. A failed call keeps the buffer
// for the next attempt — upserts are idempotent and the caller's cursor
// does not advance, so nothing is lost.
func (a *Archive) withPending(fn func(ex dbtx) error) error {
	if a == nil || a.db == nil {
		return fmt.Errorf("mail archive disabled")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.pending) == 0 {
		return fn(a.db)
	}
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, rec := range a.pending {
		if err := a.upsertRecord(tx, rec); err != nil {
			return err
		}
	}
	if err := fn(tx); err != nil {
		return err
	}
	a.pending = nil
	return tx.Commit()
}

// dbtx is the write-path subset of *sql.DB and *sql.Tx.
type dbtx interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

// upsertRecord writes one message row and its FTS entry against ex, which
// is either the connection or an open batch transaction.
func (a *Archive) upsertRecord(ex dbtx, rec Record) error {
	if rec.Service == "" || rec.ID == "" {
		return fmt.Errorf("mail archive upsert requires service and id")
	}
	// Store Message-ID in the same normalized form identity matching uses so
	// Gmail and Takeout copies of one message join (issue #139).
	rec.MessageID = kinds.NormalizeMessageID(rec.MessageID)
	if rec.Labels == nil {
		rec.Labels = []string{}
	}
	labelsJSON, err := json.Marshal(rec.Labels)
	if err != nil {
		return err
	}
	toJSON, err := json.Marshal(rec.To)
	if err != nil {
		return err
	}
	ccJSON, err := json.Marshal(rec.CC)
	if err != nil {
		return err
	}
	// nil Attachments stores SQL NULL (unexamined); an empty slice stores
	// '[]' (examined, none found). The conflict path preserves the prior
	// value on a NULL re-upsert, like the payload.
	var attachmentsJSON any
	if rec.Attachments != nil {
		buf, err := json.Marshal(rec.Attachments)
		if err != nil {
			return err
		}
		attachmentsJSON = string(buf)
	}
	read := 0
	if rec.Read {
		read = 1
	}
	now := time.Now().UTC().Format(time.RFC3339)
	participants := mailParticipantsText(rec)

	if _, err := ex.Exec(`
INSERT INTO mail_messages (
  service, service_msg_id, thread_id, message_id, mailbox, labels_json,
  subject, snippet, from_name, from_email, to_json, cc_json,
  sent_at, received_at, direction, is_read, body_text, payload_gzip, attachments_json, dataset, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(service, service_msg_id) DO UPDATE SET
  thread_id=excluded.thread_id,
  message_id=excluded.message_id,
  mailbox=excluded.mailbox,
  labels_json=excluded.labels_json,
  subject=excluded.subject,
  snippet=excluded.snippet,
  from_name=excluded.from_name,
  from_email=excluded.from_email,
  to_json=excluded.to_json,
  cc_json=excluded.cc_json,
  sent_at=excluded.sent_at,
  received_at=excluded.received_at,
  direction=excluded.direction,
  is_read=excluded.is_read,
  body_text=excluded.body_text,
  payload_gzip=COALESCE(excluded.payload_gzip, mail_messages.payload_gzip),
  attachments_json=COALESCE(excluded.attachments_json, mail_messages.attachments_json),
  dataset=excluded.dataset,
  updated_at=excluded.updated_at
`, rec.Service, rec.ID, rec.ThreadID, rec.MessageID, rec.Mailbox, string(labelsJSON),
		rec.Subject, rec.Snippet, rec.FromName, strings.ToLower(rec.FromEmail),
		string(toJSON), string(ccJSON), rec.SentAt, rec.ReceivedAt, rec.Direction,
		read, rec.BodyText, rec.PayloadGzip, attachmentsJSON, rec.Dataset, now); err != nil {
		return err
	}

	// ON CONFLICT DO UPDATE keeps the original rowid; re-read it for FTS.
	var id int64
	if err := ex.QueryRow(`SELECT id FROM mail_messages WHERE service=? AND service_msg_id=?`,
		rec.Service, rec.ID).Scan(&id); err != nil {
		return err
	}

	if _, err := ex.Exec(`DELETE FROM mail_fts WHERE rowid=?`, id); err != nil {
		return err
	}
	if _, err := ex.Exec(`INSERT INTO mail_fts(rowid, subject, from_email, participants, body_text) VALUES (?,?,?,?,?)`,
		id, rec.Subject, strings.ToLower(rec.FromEmail), participants, rec.BodyText); err != nil {
		return err
	}
	return nil
}

// Get returns one archived message by service-local id.
func (a *Archive) Get(service, id string) (Record, error) {
	if a == nil || a.db == nil {
		return Record{}, fmt.Errorf("mail archive disabled")
	}
	row := a.db.QueryRow(`
SELECT `+mailRowColumns(true)+`
FROM mail_messages m WHERE m.service=? AND m.service_msg_id=?`, service, id)
	rec, err := scanMailRecord(row, true)
	if err != nil {
		return Record{}, err
	}
	var payload []byte
	if err := a.db.QueryRow(`SELECT payload_gzip FROM mail_messages WHERE service=? AND service_msg_id=?`,
		service, id).Scan(&payload); err == nil {
		rec.PayloadGzip = payload
	}
	return rec, nil
}

// GetMerged returns one archived message with body and every sibling
// source that shares its identity merged into a single collection entry
// (issue #311): fetch-by-id sees the same merged identity space as search,
// regardless of which source copy is named. ok=false when the row is
// missing or outside the dataset partition.
func (a *Archive) GetMerged(dataset, service, id string) (kinds.Message, bool) {
	rec, err := a.Get(service, id)
	if err != nil {
		return kinds.Message{}, false
	}
	// Data-scope isolation: a partitioned principal cannot fetch rows from
	// another dataset even with a direct id (docs/data-scopes.md).
	if dataset != "" && rec.Dataset != dataset {
		return kinds.Message{}, false
	}
	msg := rec.Message()
	merged := kinds.MergeMessages(a.hydrateMessageSiblings([]kinds.Message{msg}, dataset))
	if len(merged) == 0 {
		return msg, true
	}
	return merged[0], true
}

// mailSearchMergeCap bounds how many matching source rows are loaded before
// multi-source identity merge, so pagination applies to user-facing messages
// rather than raw (service, id) copies (issue #139).
const mailSearchMergeCap = 5000

// Page loads are windowed rather than always fetching the full merge cap:
// a page of 50 results should not read every matching row. Merging
// collapses multi-source copies, so the window needs more raw rows than the
// page has messages, and it grows with the offset so a walk cannot stall on
// collapse. Total reports the merged count inside the window — a lower
// bound once the window fills (Truncated).
const (
	mailSearchPageWindowFactor = 4
	mailSearchPageWindowFloor  = 200
)

// searchWindow returns how many raw rows one request may load: grown with
// the page and its offset, floored so small pages still merge a useful
// window, and bounded by mailSearchMergeCap. All-queries load the full
// window (they return the whole match set).
func searchWindow(offset, limit int, all bool) int {
	if all {
		return mailSearchMergeCap
	}
	w := (offset + limit) * mailSearchPageWindowFactor
	if w < mailSearchPageWindowFloor {
		w = mailSearchPageWindowFloor
	}
	if w > mailSearchMergeCap {
		w = mailSearchMergeCap
	}
	return w
}

// Search runs FTS + structured filters. Limit defaults to 25 (cap
// kinds.MaxPageLimit). Source rows that share an identity (RFC Message-ID,
// else subject+from+sent_at) are merged into one Message with multi-source
// sources[] before pagination.
func (a *Archive) Search(q SearchQuery) (SearchResponse, error) {
	if a == nil || a.db == nil {
		return SearchResponse{}, fmt.Errorf("mail archive disabled")
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 25
	}
	if limit > kinds.MaxPageLimit {
		limit = kinds.MaxPageLimit
	}
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}
	// Oldest-first is a first-class query ("what is the earliest email?").
	// Default remains newest-first to match live provider listings.
	// Rows with empty sent_at sort last in both directions so they cannot
	// win "oldest"/"newest" answers (issue #77 edge-missing-sent).
	// DESC (the default) needs no CASE to push dateless rows last: '' sorts
	// below every timestamp, so ORDER BY can follow the mail_messages_sent
	// index instead of sorting every match. ASC still needs the CASE, or ''
	// would win "oldest" (issue #77 edge-missing-sent). The message_id
	// tiebreak mirrors the merge sort (MessageIdentityKey is "msgid:"+id),
	// so rows arrive in the order the merge will rank them: the load window
	// stays a stable prefix as it grows and a cursor walk cannot reshuffle
	// pages. Rows without a Message-ID rank by their fallback key instead —
	// rare, and only a tie group straddling a window edge can wobble.
	orderBy := `m.sent_at DESC, m.message_id DESC, m.id DESC`
	if strings.EqualFold(strings.TrimSpace(q.Sort), "asc") {
		orderBy = `CASE WHEN m.sent_at = '' THEN 1 ELSE 0 END, m.sent_at ASC, m.message_id ASC, m.id ASC`
	}

	where := []string{"1=1"}
	args := []any{}
	if ds := strings.TrimSpace(q.Dataset); ds != "" {
		where = append(where, "m.dataset = ?")
		args = append(args, ds)
	}
	if q.After != "" {
		where = append(where, "m.sent_at >= ?")
		args = append(args, normalizeMailTimeBound(q.After, true))
	}
	if q.Before != "" {
		where = append(where, "m.sent_at < ?")
		args = append(args, normalizeMailTimeBound(q.Before, false))
	}
	if from := strings.TrimSpace(q.From); from != "" {
		where = append(where, "(m.from_email = ? OR m.from_email LIKE ? OR m.from_name LIKE ?)")
		lf := strings.ToLower(from)
		args = append(args, lf, "%"+lf+"%", "%"+from+"%")
	}
	if to := strings.TrimSpace(q.To); to != "" {
		where = append(where, "(m.to_json LIKE ? OR m.cc_json LIKE ?)")
		lt := strings.ToLower(to)
		args = append(args, "%"+lt+"%", "%"+lt+"%")
	}
	for _, label := range q.Labels {
		label = strings.TrimSpace(label)
		if label == "" {
			continue
		}
		where = append(where, "m.labels_json LIKE ?")
		args = append(args, `%"`+label+`"%`)
	}

	fts := strings.TrimSpace(q.Q)
	querySQL := `SELECT ` + mailRowColumns(q.WithBody) + ` `
	queryArgs := args
	if fts != "" {
		match, _ := mailFTSMatch(fts)
		if match == "" {
			match = `""`
		}
		querySQL += `FROM mail_fts f JOIN mail_messages m ON m.id = f.rowid WHERE mail_fts MATCH ? AND ` +
			strings.Join(where, " AND ")
		queryArgs = append([]any{match}, args...)
	} else {
		querySQL += `FROM mail_messages m WHERE ` + strings.Join(where, " AND ")
	}
	window := searchWindow(offset, limit, q.All)
	querySQL += ` ORDER BY ` + orderBy + ` LIMIT ?`
	queryArgs = append(queryArgs, window)

	rows, err := a.db.Query(querySQL, queryArgs...)
	if err != nil {
		return SearchResponse{}, err
	}
	msgs := make([]kinds.Message, 0, limit)
	for rows.Next() {
		rec, err := scanMailRows(rows, q.WithBody)
		if err != nil {
			rows.Close()
			return SearchResponse{}, err
		}
		msgs = append(msgs, rec.Message())
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return SearchResponse{}, err
	}
	rows.Close()

	// Collapse gmail + takeout (and other) source rows into one collection entry.
	// FTS/filters may hit only one source; pull Message-ID siblings so the
	// user still sees every source of that message (issue #139).
	merged := kinds.MergeMessages(a.hydrateMessageSiblings(msgs, q.Dataset))
	sortMailMessages(merged, strings.EqualFold(strings.TrimSpace(q.Sort), "asc"))
	total := len(merged)
	// The window filled: Total is a lower bound and the walk may have more.
	windowFilled := len(msgs) >= window
	if q.All {
		if merged == nil {
			merged = []kinds.Message{}
		}
		return SearchResponse{
			Messages:  merged,
			Total:     total,
			Limit:     total,
			Query:     fts,
			Truncated: windowFilled,
		}, nil
	}
	if offset >= total {
		return SearchResponse{Messages: []kinds.Message{}, Total: total, Limit: limit, Offset: offset, Query: fts, Truncated: windowFilled}, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	resp := SearchResponse{Messages: merged[offset:end], Total: total, Limit: limit, Offset: offset, Query: fts}
	resp.Truncated = windowFilled
	// A filled window means more matches may exist beyond Total, so the
	// walk continues even when this window's page is exhausted.
	if end < total || windowFilled {
		resp.NextCursor = kinds.EncodeCursor(end)
	}
	return resp, nil
}

// sortMailMessages orders merged messages like the SQL sent_at sort, with
// empty timestamps last and a stable identity tiebreak (issue #139).
func sortMailMessages(msgs []kinds.Message, asc bool) {
	sort.SliceStable(msgs, func(i, j int) bool {
		si, sj := msgs[i].SentAt, msgs[j].SentAt
		ei, ej := si == "", sj == ""
		if ei != ej {
			return ej // empty sent_at sorts last
		}
		if si != sj {
			if asc {
				return si < sj
			}
			return si > sj
		}
		ki, kj := kinds.MessageIdentityKey(msgs[i]), kinds.MessageIdentityKey(msgs[j])
		if asc {
			return ki < kj
		}
		return ki > kj
	})
}

// hydrateMessageSiblings loads other source rows that share an RFC Message-ID
// with any message already selected, so multi-source identity survives
// filter/FTS that only matched one copy (issue #139). dataset, when non-empty,
// keeps siblings inside one data-scope partition (docs/data-scopes.md).
func (a *Archive) hydrateMessageSiblings(msgs []kinds.Message, dataset string) []kinds.Message {
	if len(msgs) == 0 {
		return msgs
	}
	want := map[string]bool{}
	have := map[string]bool{}
	for _, m := range msgs {
		for _, src := range m.Sources {
			if src.Service != "" && src.ID != "" {
				have[src.Service+"\x00"+src.ID] = true
			}
		}
		if id := kinds.NormalizeMessageID(m.EntityID); id != "" {
			want[id] = true
			continue
		}
		for _, src := range m.Sources {
			if id := kinds.NormalizeMessageID(kinds.ExtraString(src.Extra, "message_id")); id != "" {
				want[id] = true
			}
		}
	}
	if len(want) == 0 {
		return msgs
	}
	placeholders := make([]string, 0, len(want))
	args := make([]any, 0, len(want))
	for id := range want {
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	// Siblings are merge participants, not page content: never select
	// body_text here — it doubles the bytes for every search.
	querySQL := `SELECT ` + mailRowColumns(false) + `
       FROM mail_messages m WHERE m.message_id IN (` + strings.Join(placeholders, ",") + `)`
	if dataset != "" {
		querySQL += ` AND m.dataset = ?`
		args = append(args, dataset)
	}
	rows, err := a.db.Query(querySQL, args...)
	if err != nil {
		return msgs
	}
	defer rows.Close()
	out := msgs
	for rows.Next() {
		rec, err := scanMailRows(rows, false)
		if err != nil {
			return msgs
		}
		key := rec.Service + "\x00" + rec.ID
		if have[key] {
			continue
		}
		have[key] = true
		out = append(out, rec.Message())
	}
	return out
}

// Status summarizes the archive for the admin status panel and the
// messages library source overview.
func (a *Archive) Status() (Status, error) {
	st := Status{
		Enabled:       a != nil && a.db != nil,
		SyncPageToken: map[string]string{},
		SyncDone:      map[string]bool{},
	}
	if !st.Enabled {
		return st, nil
	}
	st.Path = a.path
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM mail_messages`).Scan(&st.MessageCount); err != nil {
		return st, err
	}
	st.ByService = map[string]int{}
	rows, err := a.db.Query(`SELECT service, COUNT(*) FROM mail_messages GROUP BY service`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var svc string
		var n int
		if err := rows.Scan(&svc, &n); err != nil {
			return st, err
		}
		st.ByService[svc] = n
	}
	if err := rows.Err(); err != nil {
		return st, err
	}
	st.LastSyncAt, _ = a.GetMeta("sync:last_at")
	st.LastSyncError, _ = a.GetMeta("sync:last_error")
	// The export location is ingest-owned meta (issue #286); the status
	// response field shape stays.
	st.TakeoutPath, _ = a.GetMeta(connectors.TakeoutPathMetaKey)
	metaRows, err := a.db.Query(`SELECT key, value FROM mail_meta WHERE key LIKE 'sync:%:page_token' OR key LIKE 'sync:%:done'`)
	if err != nil {
		return st, err
	}
	defer metaRows.Close()
	for metaRows.Next() {
		var k, v string
		if err := metaRows.Scan(&k, &v); err != nil {
			return st, err
		}
		switch {
		case strings.HasSuffix(k, ":page_token"):
			svc := strings.TrimSuffix(strings.TrimPrefix(k, "sync:"), ":page_token")
			st.SyncPageToken[svc] = v
		case strings.HasSuffix(k, ":done"):
			svc := strings.TrimSuffix(strings.TrimPrefix(k, "sync:"), ":done")
			st.SyncDone[svc] = v == "1"
		}
	}
	return st, metaRows.Err()
}

// LoadSyncCursor reads the durable ingest cursor for a service.
func (a *Archive) LoadSyncCursor(service string) (shared.MailIngestCursor, error) {
	var cur shared.MailIngestCursor
	if a == nil || a.db == nil {
		return cur, fmt.Errorf("mail archive disabled")
	}
	cur.PageToken, _ = a.GetMeta("sync:" + service + ":page_token")
	done, _ := a.GetMeta("sync:" + service + ":done")
	cur.Done = done == "1"
	cur.LastSyncAt, _ = a.GetMeta("sync:" + service + ":last_at")
	cur.Error, _ = a.GetMeta("sync:" + service + ":error")
	return cur, nil
}

// SaveSyncCursor persists ingest progress (fail-open callers still record
// errors). All cursor keys and any rows buffered by Store commit in one
// transaction — progress is never durable ahead of the messages it covers.
func (a *Archive) SaveSyncCursor(service string, cur shared.MailIngestCursor) error {
	done := "0"
	if cur.Done {
		done = "1"
	}
	kvs := [][2]string{
		{"sync:" + service + ":page_token", cur.PageToken},
		{"sync:" + service + ":done", done},
		{"sync:" + service + ":error", cur.Error},
		{"sync:last_error", cur.Error},
	}
	if cur.LastSyncAt != "" {
		kvs = append(kvs,
			[2]string{"sync:" + service + ":last_at", cur.LastSyncAt},
			[2]string{"sync:last_at", cur.LastSyncAt},
		)
	}
	return a.withPending(func(ex dbtx) error {
		for _, kv := range kvs {
			if err := setMeta(ex, kv[0], kv[1]); err != nil {
				return err
			}
		}
		return nil
	})
}

func (a *Archive) GetMeta(key string) (string, error) {
	if a == nil || a.db == nil {
		return "", fmt.Errorf("mail archive disabled")
	}
	var v string
	err := a.db.QueryRow(`SELECT value FROM mail_meta WHERE key=?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

// SetMeta persists ingest-private state. Any rows buffered by Store commit
// in the same transaction, so a saved position never runs ahead of the
// messages it covers.
func (a *Archive) SetMeta(key, value string) error {
	return a.withPending(func(ex dbtx) error { return setMeta(ex, key, value) })
}

func setMeta(ex dbtx, key, value string) error {
	_, err := ex.Exec(`
INSERT INTO mail_meta(key, value) VALUES(?,?)
ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// Payload decompresses the stored provider payload JSON.
func (r Record) Payload() ([]byte, error) {
	if len(r.PayloadGzip) == 0 {
		return nil, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(r.PayloadGzip))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(zr)
}

// GzipPayload compresses provider JSON for storage.
func GzipPayload(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func mailParticipantsText(rec Record) string {
	var b strings.Builder
	writeContacts := func(cs []kinds.Contact) {
		for _, c := range cs {
			if c.Name != "" {
				b.WriteString(c.Name)
				b.WriteByte(' ')
			}
			for _, e := range c.Emails {
				b.WriteString(strings.ToLower(e))
				b.WriteByte(' ')
			}
		}
	}
	b.WriteString(strings.ToLower(rec.FromEmail))
	if rec.FromName != "" {
		b.WriteByte(' ')
		b.WriteString(rec.FromName)
	}
	b.WriteByte(' ')
	writeContacts(rec.To)
	writeContacts(rec.CC)
	return strings.TrimSpace(b.String())
}

// mailFTSMatch turns user text into a safe FTS5 MATCH expression. Shared
// with the search index (issue #178): both stores must strip operator
// characters so agents cannot inject NEAR/OR/column filters.
func mailFTSMatch(q string) (string, []any) {
	return search.FTSMatchExpr(q)
}

func normalizeMailTimeBound(raw string, lower bool) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		if lower {
			return t.UTC().Format(time.RFC3339)
		}
		return t.UTC().Add(24 * time.Hour).Format(time.RFC3339)
	}
	return raw
}

// mailRowColumns lists the columns scanMailRecord reads, in scan order.
// body_text is large and the driver materializes every column a query
// returns even when the scan ignores it, so it is only selected when the
// caller wants the body — a page of results rarely does.
func mailRowColumns(withBody bool) string {
	cols := `m.service, m.service_msg_id, m.thread_id, m.message_id, m.mailbox, m.labels_json,
       m.subject, m.snippet, m.from_name, m.from_email, m.to_json, m.cc_json,
       m.sent_at, m.received_at, m.direction, m.is_read`
	if withBody {
		cols += `, m.body_text`
	}
	return cols + `, m.dataset, COALESCE(m.attachments_json, '')`
}

func scanMailRecord(row shared.RowScanner, withBody bool) (Record, error) {
	var (
		rec            Record
		labelsJSON     string
		toJSON         string
		ccJSON         string
		attachmentsStr string
		isRead         int
		body           string
	)
	scanDest := []any{
		&rec.Service, &rec.ID, &rec.ThreadID, &rec.MessageID, &rec.Mailbox, &labelsJSON,
		&rec.Subject, &rec.Snippet, &rec.FromName, &rec.FromEmail, &toJSON, &ccJSON,
		&rec.SentAt, &rec.ReceivedAt, &rec.Direction, &isRead,
	}
	if withBody {
		scanDest = append(scanDest, &body)
	}
	scanDest = append(scanDest, &rec.Dataset, &attachmentsStr)
	if err := row.Scan(scanDest...); err != nil {
		return Record{}, err
	}
	rec.Read = isRead == 1
	if withBody {
		rec.BodyText = body
	} else {
		rec.BodyText = ""
	}
	if labelsJSON != "" {
		_ = json.Unmarshal([]byte(labelsJSON), &rec.Labels)
	}
	if toJSON != "" {
		_ = json.Unmarshal([]byte(toJSON), &rec.To)
	}
	if ccJSON != "" {
		_ = json.Unmarshal([]byte(ccJSON), &rec.CC)
	}
	if attachmentsStr != "" {
		_ = json.Unmarshal([]byte(attachmentsStr), &rec.Attachments)
	}
	rec.ServiceName = rec.Service
	if name, ok := connectors.ServiceName(rec.Service); ok {
		rec.ServiceName = name
	}
	return rec, nil
}

func scanMailRows(rows *sql.Rows, withBody bool) (Record, error) {
	return scanMailRecord(rows, withBody)
}

// hasSourceRecord reports whether *this* source already stores the message.
// Cross-service Message-ID matches are source attachment, not duplicates:
// Gmail and Takeout may both hold the same RFC Message-ID as separate sources
// (issue #139).
func (a *Archive) hasSourceRecord(rec Record) (bool, error) {
	if a == nil || a.db == nil {
		return false, fmt.Errorf("mail archive disabled")
	}
	if id := kinds.NormalizeMessageID(rec.MessageID); id != "" {
		var n int
		err := a.db.QueryRow(`SELECT COUNT(*) FROM mail_messages WHERE message_id=? AND service=?`,
			id, rec.Service).Scan(&n)
		return n > 0, err
	}
	var n int
	err := a.db.QueryRow(`SELECT COUNT(*) FROM mail_messages WHERE service=? AND service_msg_id=?`,
		rec.Service, rec.ID).Scan(&n)
	return n > 0, err
}

// RecordFromMessage builds an archive row from a neutral Message plus optional
// gzip provider payload. Missing fields stay empty rather than failing ingest.
func RecordFromMessage(service, serviceName string, msg kinds.Message, payloadGzip []byte) Record {
	id := ""
	if len(msg.Sources) > 0 {
		id = msg.Sources[0].ID
		if serviceName == "" {
			serviceName = msg.Sources[0].ServiceName
		}
		if service == "" {
			service = msg.Sources[0].Service
		}
	}
	rec := Record{
		Service:     service,
		ServiceName: serviceName,
		ID:          id,
		ThreadID:    msg.ThreadID,
		MessageID:   msg.EntityID,
		Subject:     msg.Subject,
		Snippet:     msg.Snippet,
		To:          msg.To,
		CC:          msg.CC,
		SentAt:      msg.SentAt,
		ReceivedAt:  msg.ReceivedAt,
		Direction:   msg.Direction,
		Read:        msg.Read,
		BodyText:    msg.Body,
		PayloadGzip: payloadGzip,
		Labels:      msg.Labels,
	}
	if len(msg.Sources) > 0 {
		rec.Mailbox = msg.Sources[0].Mailbox
		// Ingest-provided attachment summaries (the live-Gmail and Takeout
		// shapes) persist as the row's examined state; nil stays nil so the
		// documents listing can examine legacy payloads (issue #215).
		if raw, ok := msg.Sources[0].Extra["attachments"]; ok && raw != nil {
			if buf, err := json.Marshal(raw); err == nil {
				var atts []kinds.AttachmentRef
				if err := json.Unmarshal(buf, &atts); err == nil && atts != nil {
					rec.Attachments = atts
				}
			}
		}
	}
	if msg.From != nil {
		rec.FromName = msg.From.Name
		if len(msg.From.Emails) > 0 {
			rec.FromEmail = msg.From.Emails[0]
		}
	}
	if rec.Labels == nil {
		rec.Labels = []string{}
	}
	return rec
}
