package connectors

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

// Signal local import (issue #168). Signal has no public message API, so
// contacts and chat messages arrive as a file-based export the operator
// prepares (Desktop/Android backup → plaintext SQLite, or a JSONL dump).
// Aegis stores neutral contact + message metadata only — never attachments
// or other media. The local store feeds /me/contacts and
// /me/messages like other file-based import sources.

const (
	SignalServiceID   = "signal"
	SignalServiceName = "Signal"
)

// SignalService is the service card the local Signal import store injects
// into config (issue #266).
func SignalService() LocalStoreService {
	return LocalStoreService{
		ID:          SignalServiceID,
		Name:        SignalServiceName,
		Action:      "inject",
		Description: "Locally imported Signal contacts and messages (Advanced → Signal import).",
	}
}

// signalStoreSpec is the wiring declaration for the Signal import store
// (issue #393 registry).
func signalStoreSpec() LocalImportStoreSpec {
	return LocalImportStoreSpec{
		Service:        SignalService(),
		Stem:           "signal",
		DefaultFile:    "signal.db",
		StoreFlagHelp:  "path to local Signal import store (default: <data-dir>/signal.db; empty disables)",
		ImportFlagHelp: "Signal export file or directory (JSONL/JSON or plaintext SQLite) to import into the local store, then exit",
		Open: func(path string) (ImportStore, error) {
			return OpenSignalStore(path)
		},
		NewConnector: func(st ImportStore) ServiceConnector {
			if st == nil {
				return NewSignalConnector(nil)
			}
			return NewSignalConnector(st.(*SignalStore))
		},
		Maturity: signalMaturity,
	}
}

// Admin declares the Signal import admin surface (issue #254).
func (s *SignalStore) Admin() ImportAdmin {
	return ImportAdmin{
		FlagName:    "-signal-store",
		PathHint:    "a Signal export file or directory",
		SamplePath:  "~/Downloads/signal-export (JSONL, or plaintext .db from signalbackup-tools)",
		LibraryPath: "/me/messages",
		Panel: ImportPanel{
			Heading: "Signal import (read-only)",
			Title:   "Signal contacts and chats",
			Intro:   "Signal has no public message API. Export on your device, decrypt if needed, then import the result here so agents can answer questions about Signal conversations. Text metadata only — attachments and media are never stored. Re-import skips rows already present.",
			Steps: []string{
				"Android: Signal → Settings → Chats → Chat backups → Create backup (remember the passphrase). Decrypt with `signalbackup-tools` to a plaintext `database.sqlite`, then import that file.",
				"Desktop: copy the Signal data directory's `sql/db.sqlite` after decrypting it, or use a community exporter that dumps JSONL.",
				`JSONL: one JSON object per line with "type":"contact" or "type":"message" (also accepts a {"contacts":[],"messages":[]} bundle).`,
			},
			Placeholder: "/path/to/signal-export (JSONL/JSON or plaintext .db)",
		},
		Counts: func() map[string]int {
			if s == nil || !s.Enabled() {
				return nil
			}
			c, m, err := s.Counts()
			if err != nil {
				return nil
			}
			return map[string]int{"contacts": c, "messages": m}
		},
		ArchiveDetail: func(counts map[string]int) string {
			return fmt.Sprintf("%d contacts, %d messages imported", counts["contacts"], counts["messages"])
		},
		AccessorDetail: "File-based Signal export ingest into the local contacts/messages store. Attachments are never stored.",
		Hints: func(state ImportHintState) []string {
			contacts, messages := state.Counts["contacts"], state.Counts["messages"]
			switch {
			case !state.Enabled:
				return []string{"Signal store is disabled — restart with -signal-store <path> (default under the data dir)."}
			case contacts == 0 && messages == 0:
				return []string{
					"Signal has no public chat API. Export on the device, decrypt if needed, then import the files below.",
					"Android: Settings → Chats → Chat backups → Create backup, then decrypt with signalbackup-tools to a plaintext database.sqlite.",
					"Desktop: copy the Signal data directory's sql/db.sqlite after decrypting it (community exporters can dump JSONL).",
					`Aegis also accepts a JSONL export: one object per line with "type":"contact"|"message".`,
					"Re-import is safe: rows already stored are skipped. Attachments are never stored.",
				}
			default:
				return []string{fmt.Sprintf("%d contact(s) and %d message(s) imported. Agents can query them via %s when contacts/messages permissions allow.",
					contacts, messages, state.LibraryURL)}
			}
		},
		Import: func(path string) (ImportOutcome, error) {
			return ImportSignalPath(s, path)
		},
	}
}

// SignalStore is a local SQLite store of imported Signal contacts/messages.
// Empty path disables the store (like mail-archive / quicken / timeline).
type SignalStore struct {
	localStore
}

// SignalImportResult reports one import run.
type SignalImportResult struct {
	Path            string `json:"path"`
	Format          string `json:"format,omitempty"`
	ContactsScanned int    `json:"contacts_scanned"`
	ContactsStored  int    `json:"contacts_stored"`
	ContactsSkipped int    `json:"contacts_skipped"`
	MessagesScanned int    `json:"messages_scanned"`
	MessagesStored  int    `json:"messages_stored"`
	MessagesSkipped int    `json:"messages_skipped"`
	Errors          int    `json:"errors"`
	Done            bool   `json:"done"`
	Error           string `json:"error,omitempty"`
}

// LogAttrs returns slog keyvals for one finished import run.
func (r SignalImportResult) LogAttrs() []any {
	return []any{"format", r.Format,
		"contacts_stored", r.ContactsStored, "messages_stored", r.MessagesStored,
		"contacts_skipped", r.ContactsSkipped, "messages_skipped", r.MessagesSkipped,
		"errors", r.Errors, "done", r.Done}
}

// Failed reports a run that recorded errors but stored nothing.
func (r SignalImportResult) Failed() bool {
	return r.Errors > 0 && r.ContactsStored == 0 && r.MessagesStored == 0
}

// Summary is the one-line run result the admin panel renders.
func (r SignalImportResult) Summary() string {
	return fmt.Sprintf("%d contact(s) and %d message(s) stored, %d skipped, %d errors",
		r.ContactsStored, r.MessagesStored, r.ContactsSkipped+r.MessagesSkipped, r.Errors)
}

// OperationReports reports bounded per-kind import counters for the sync
// operation log.
func (r SignalImportResult) OperationReports() []ImportOperationReport {
	hasContacts := r.ContactsScanned > 0 || r.ContactsStored > 0 || r.ContactsSkipped > 0
	hasMessages := r.MessagesScanned > 0 || r.MessagesStored > 0 || r.MessagesSkipped > 0
	var reports []ImportOperationReport
	if hasContacts || !hasMessages {
		reports = append(reports, ImportOperationReport{
			Kind:     "contacts",
			Examined: r.ContactsScanned,
			Stored:   r.ContactsStored,
			Skipped:  r.ContactsSkipped,
			Failed:   r.Errors,
			Partial:  r.Errors > 0 && (r.ContactsStored > 0 || r.MessagesStored > 0),
			Done:     r.Done,
			Summary:  fmt.Sprintf("%d contacts stored, %d skipped, %d errors", r.ContactsStored, r.ContactsSkipped, r.Errors),
			Error:    r.Error,
		})
	}
	if hasMessages {
		msgErrors := 0
		if !hasContacts {
			msgErrors = r.Errors
		}
		reports = append(reports, ImportOperationReport{
			Kind:     "messages",
			Examined: r.MessagesScanned,
			Stored:   r.MessagesStored,
			Skipped:  r.MessagesSkipped,
			Failed:   msgErrors,
			Partial:  r.Errors > 0 && (r.ContactsStored > 0 || r.MessagesStored > 0),
			Done:     r.Done,
			Summary:  fmt.Sprintf("%d messages stored, %d skipped, %d errors", r.MessagesStored, r.MessagesSkipped, msgErrors),
			Error:    r.Error,
		})
	}
	return reports
}

var _ ImportStore = (*SignalStore)(nil)
var _ ImportOutcome = SignalImportResult{}
var _ ImportOperationReporter = SignalImportResult{}

// OpenSignalStore opens (or creates) the local Signal SQLite store.
// An empty path returns nil (disabled).
func OpenSignalStore(path string) (*SignalStore, error) {
	s := &SignalStore{}
	if err := s.openLocalStore(path, "signal", signalSchema); err != nil {
		return nil, err
	}
	if !s.Enabled() {
		return nil, nil
	}
	return s, nil
}

// signalSchema installs the imported contact/message tables.
const signalSchema = `

CREATE TABLE IF NOT EXISTS signal_contacts (
  source_id TEXT PRIMARY KEY,
  file_path TEXT NOT NULL,
  name TEXT,
  phones TEXT,
  emails TEXT,
  handles TEXT,
  organization TEXT,
  raw_json TEXT
);
CREATE TABLE IF NOT EXISTS signal_messages (
  source_id TEXT PRIMARY KEY,
  file_path TEXT NOT NULL,
  thread_id TEXT,
  sent_at TEXT,
  received_at TEXT,
  direction TEXT,
  body_snippet TEXT,
  from_name TEXT,
  from_phone TEXT,
  raw_json TEXT
);
CREATE INDEX IF NOT EXISTS signal_messages_sent ON signal_messages(sent_at);
CREATE INDEX IF NOT EXISTS signal_messages_thread ON signal_messages(thread_id);
`

func (s *SignalStore) Enabled() bool { return s != nil && s.db != nil }

// Path and Close are re-declared on each concrete store: embedded-field
// promotion panics on a typed-nil receiver, and disabled stores must stay
// describable through ImportStore (issue #393).
func (s *SignalStore) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

func (s *SignalStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// upsertSignalContactTx stores or replaces one imported contact keyed by
// source_id.
func upsertSignalContactTx(tx *sql.Tx, filePath string, c kinds.Contact) error {
	id := signalContactSourceID(c)
	if id == "" {
		return fmt.Errorf("signal contact missing source id")
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`
INSERT INTO signal_contacts(
  source_id, file_path, name, phones, emails, handles, organization, raw_json
) VALUES (?,?,?,?,?,?,?,?)
ON CONFLICT(source_id) DO UPDATE SET
  file_path=excluded.file_path,
  name=excluded.name,
  phones=excluded.phones,
  emails=excluded.emails,
  handles=excluded.handles,
  organization=excluded.organization,
  raw_json=excluded.raw_json
`,
		id, filePath, c.Name,
		strings.Join(c.Phones, "\n"),
		strings.Join(c.Emails, "\n"),
		strings.Join(c.Handles, "\n"),
		c.Organization, string(raw),
	)
	return err
}

// upsertSignalMessageTx stores or replaces one imported message keyed by
// source_id.
func upsertSignalMessageTx(tx *sql.Tx, filePath string, m kinds.Message) error {
	id := signalMessageSourceID(m)
	if id == "" {
		return fmt.Errorf("signal message missing source id")
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	fromName, fromPhone := "", ""
	if m.From != nil {
		fromName = m.From.Name
		if len(m.From.Phones) > 0 {
			fromPhone = m.From.Phones[0]
		}
	}
	snippet := m.Snippet
	if snippet == "" {
		snippet = m.Body
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
	}
	_, err = tx.Exec(`
INSERT INTO signal_messages(
  source_id, file_path, thread_id, sent_at, received_at, direction,
  body_snippet, from_name, from_phone, raw_json
) VALUES (?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(source_id) DO UPDATE SET
  file_path=excluded.file_path,
  thread_id=excluded.thread_id,
  sent_at=excluded.sent_at,
  received_at=excluded.received_at,
  direction=excluded.direction,
  body_snippet=excluded.body_snippet,
  from_name=excluded.from_name,
  from_phone=excluded.from_phone,
  raw_json=excluded.raw_json
`,
		id, filePath, m.ThreadID, m.SentAt, m.ReceivedAt, m.Direction,
		snippet, fromName, fromPhone, string(raw),
	)
	return err
}

// UpsertContact stores or replaces one imported contact keyed by source_id.
func (s *SignalStore) UpsertContact(filePath string, c kinds.Contact) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("signal store disabled")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := upsertSignalContactTx(tx, filePath, c); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// UpsertMessage stores or replaces one imported message keyed by source_id.
func (s *SignalStore) UpsertMessage(filePath string, m kinds.Message) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("signal store disabled")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := upsertSignalMessageTx(tx, filePath, m); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

const (
	signalContactHasQuery = `SELECT COUNT(1) FROM signal_contacts WHERE source_id = ?`
	signalMessageHasQuery = `SELECT COUNT(1) FROM signal_messages WHERE source_id = ?`
)

// HasContact reports whether the contact source_id is already stored.
func (s *SignalStore) HasContact(sourceID string) bool {
	return s.hasRow(`SELECT COUNT(1) FROM signal_contacts WHERE source_id = ?`, sourceID)
}

// HasMessage reports whether the message source_id is already stored.
func (s *SignalStore) HasMessage(sourceID string) bool {
	return s.hasRow(`SELECT COUNT(1) FROM signal_messages WHERE source_id = ?`, sourceID)
}

// ListContacts returns stored contacts (name order).
func (s *SignalStore) ListContacts(limit int) ([]kinds.Contact, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("signal store disabled")
	}
	if limit <= 0 || limit > LibraryItemCap {
		limit = LibraryItemCap
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`
SELECT raw_json FROM signal_contacts
ORDER BY name ASC, source_id ASC
LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []kinds.Contact
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var c kinds.Contact
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			continue
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListMessages returns stored messages (newest first).
func (s *SignalStore) ListMessages(limit int) ([]kinds.Message, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("signal store disabled")
	}
	if limit <= 0 || limit > LibraryItemCap {
		limit = LibraryItemCap
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`
SELECT raw_json FROM signal_messages
ORDER BY sent_at DESC, source_id ASC
LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []kinds.Message
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var m kinds.Message
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			continue
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// RecentActivity returns stored Signal messages inside [since, until].
func (s *SignalStore) RecentActivity(since, until time.Time) []RecentActivityResult {
	if s == nil || s.db == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	lo := since.UTC().Format(time.RFC3339)
	hi := until.UTC().Format(time.RFC3339)
	rows, err := s.db.Query(`
SELECT raw_json FROM signal_messages
WHERE sent_at >= ? AND sent_at <= ?
ORDER BY sent_at DESC, source_id ASC
LIMIT 200`, lo, hi)
	if err != nil {
		return nil
	}
	defer rows.Close()
	res := RecentActivityResult{
		Kind:          "messages",
		KindLabel:     "messages",
		ActivityClass: shared.ActivityClassCorrespondence,
		Source:        "Signal",
	}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			continue
		}
		var m kinds.Message
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			continue
		}
		ts, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(m.SentAt))
		if err != nil {
			ts, err = time.Parse(time.RFC3339, strings.TrimSpace(m.SentAt))
		}
		if err != nil {
			continue
		}
		ts = ts.UTC()
		if ts.Before(since) || ts.After(until) {
			continue
		}
		res.TotalCount++
		outbound := strings.EqualFold(strings.TrimSpace(m.Direction), "outbound")
		if outbound {
			res.AuthoredCount++
		} else {
			res.ReceivedCount++
		}
		if len(res.Items) < shared.MaxDailyActivityItemsPerGroup {
			lbl := strings.TrimSpace(m.Subject)
			if lbl == "" && m.Snippet != "" {
				lbl = strings.TrimSpace(m.Snippet)
			}
			if lbl == "" {
				lbl = "Signal message"
			}
			act := shared.ActivityActionReceived
			if outbound {
				act = shared.ActivityActionSent
			}
			res.Items = append(res.Items, shared.DailyActivityItem{
				Label:    shared.ScrubCoverageText(lbl),
				Source:   "Signal",
				At:       strings.TrimSpace(m.SentAt),
				Authored: outbound,
				Action:   act,
			})
		}
	}
	if res.TotalCount == 0 {
		return nil
	}
	switch {
	case res.AuthoredCount > 0 && res.ReceivedCount > 0:
		res.Summary = fmt.Sprintf("%d sent, %d received", res.AuthoredCount, res.ReceivedCount)
	case res.AuthoredCount > 0:
		res.Summary = fmt.Sprintf("%d message%s sent", res.AuthoredCount, pluralSuffix(res.AuthoredCount))
	default:
		res.Summary = fmt.Sprintf("%d message%s received", res.ReceivedCount, pluralSuffix(res.ReceivedCount))
	}
	return []RecentActivityResult{res}
}

func pluralSuffix(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// Counts returns stored contact and message totals.
func (s *SignalStore) Counts() (contacts, messages int, err error) {
	if s == nil || s.db == nil {
		return 0, 0, fmt.Errorf("signal store disabled")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err = s.db.QueryRow(`SELECT COUNT(1) FROM signal_contacts`).Scan(&contacts); err != nil {
		return 0, 0, err
	}
	if err = s.db.QueryRow(`SELECT COUNT(1) FROM signal_messages`).Scan(&messages); err != nil {
		return contacts, 0, err
	}
	return contacts, messages, nil
}

func signalContactSourceID(c kinds.Contact) string {
	if len(c.Sources) > 0 {
		if id := strings.TrimSpace(c.Sources[0].ID); id != "" {
			return id
		}
	}
	if k := kinds.PrimaryContactKey(c); k != "" {
		return k
	}
	return ""
}

func signalMessageSourceID(m kinds.Message) string {
	if len(m.Sources) > 0 {
		if id := strings.TrimSpace(m.Sources[0].ID); id != "" {
			return id
		}
	}
	if id := strings.TrimSpace(m.EntityID); id != "" {
		return id
	}
	// Stable fallback so re-imports still dedupe.
	parts := []string{m.ThreadID, m.SentAt, m.Direction, m.Body, m.Snippet}
	return "sig-" + shortHash(strings.Join(parts, "\x00"))
}

func newSignalContact(id, name string, phones, emails, handles []string, organization string) kinds.Contact {
	c := kinds.NewContact(SignalServiceID, SignalServiceName, id, name, emails, phones)
	if c.Name == "" && len(c.Phones) == 0 && len(c.Emails) == 0 && len(handles) == 0 {
		return kinds.Contact{}
	}
	c.Handles = kinds.NormalizeHandleList(handles)
	if organization != "" {
		c.Organization = organization
	}
	if id != "" && len(c.Sources) == 1 {
		if c.Sources[0].Extra == nil {
			c.Sources[0].Extra = map[string]any{}
		}
		c.Sources[0].Extra["id"] = id
	}
	return c
}

func newSignalMessage(rec signalMessageRecord) kinds.Message {
	id := strings.TrimSpace(rec.ID)
	if id == "" {
		id = "sig-" + shortHash(strings.Join([]string{rec.ThreadID, rec.SentAt, rec.Direction, rec.Body}, "\x00"))
	}
	from := rec.From
	if from != nil {
		// Normalize into a Signal-sourced contact spelling.
		nc := kinds.NewContact(SignalServiceID, SignalServiceName, "", from.Name, from.Emails, from.Phones)
		if nc.Name != "" || len(nc.Phones) > 0 || len(nc.Emails) > 0 {
			from = &nc
		} else {
			from = nil
		}
	}
	to := make([]kinds.Contact, 0, len(rec.To))
	for _, t := range rec.To {
		nc := kinds.NewContact(SignalServiceID, SignalServiceName, "", t.Name, t.Emails, t.Phones)
		if nc.Name != "" || len(nc.Phones) > 0 || len(nc.Emails) > 0 {
			to = append(to, nc)
		}
	}
	snippet := rec.Snippet
	if snippet == "" && rec.Body != "" {
		snippet = rec.Body
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
	}
	src := kinds.MessageSource{
		Service:     SignalServiceID,
		ServiceName: SignalServiceName,
		ID:          id,
		ThreadID:    rec.ThreadID,
		Canonical:   true,
	}
	// Signal has no RFC Message-ID; the service-local id is the durable key.
	return kinds.Message{
		Channel:    kinds.MessageChannelSignal,
		Subject:    rec.Subject,
		Snippet:    snippet,
		Body:       rec.Body,
		From:       from,
		To:         to,
		SentAt:     rec.SentAt,
		ReceivedAt: rec.ReceivedAt,
		Direction:  normalizeSignalDirection(rec.Direction, rec.FromMe),
		Read:       rec.Read,
		ThreadID:   rec.ThreadID,
		Labels:     rec.Labels,
		Sources:    []kinds.MessageSource{src},
	}
}

func normalizeSignalDirection(direction string, fromMe bool) string {
	d := strings.ToLower(strings.TrimSpace(direction))
	switch d {
	case "inbound", "in", "incoming", "received":
		return "inbound"
	case "outbound", "out", "outgoing", "sent":
		return "outbound"
	case "unknown":
		return "unknown"
	}
	if fromMe {
		return "outbound"
	}
	if d != "" {
		return "unknown"
	}
	return "unknown"
}

// signalMessageRecord is the intermediate shape parsers fill before the
// neutral Message is built (issue #168).
type signalMessageRecord struct {
	ID         string
	Subject    string
	Body       string
	Snippet    string
	SentAt     string
	ReceivedAt string
	Direction  string
	FromMe     bool
	Read       bool
	ThreadID   string
	From       *kinds.Contact
	To         []kinds.Contact
	Labels     []string
}

// --- Import ---

// signalJSONLLine is one JSONL record. Type is "contact" or "message".
type signalJSONLLine struct {
	Type         string          `json:"type"`
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Phones       []string        `json:"phones"`
	Emails       []string        `json:"emails"`
	Handles      []string        `json:"handles"`
	Organization string          `json:"organization"`
	Subject      string          `json:"subject"`
	Body         string          `json:"body"`
	Snippet      string          `json:"snippet"`
	SentAt       string          `json:"sent_at"`
	ReceivedAt   string          `json:"received_at"`
	Direction    string          `json:"direction"`
	FromMe       bool            `json:"from_me"`
	Read         bool            `json:"read"`
	ThreadID     string          `json:"thread_id"`
	From         *signalPerson   `json:"from"`
	To           []signalPerson  `json:"to"`
	Labels       []string        `json:"labels"`
	Extra        json.RawMessage `json:"extra"`
}

// signalPerson is a participant spelling in JSON exports.
type signalPerson struct {
	Name   string   `json:"name"`
	Phones []string `json:"phones"`
	Emails []string `json:"emails"`
}

// signalJSONBundle is a single JSON object export with contacts[] + messages[].
type signalJSONBundle struct {
	Contacts []signalJSONLLine `json:"contacts"`
	Messages []signalJSONLLine `json:"messages"`
}

func (p signalPerson) contact() kinds.Contact {
	return kinds.NewContact(SignalServiceID, SignalServiceName, "", p.Name, p.Emails, p.Phones)
}

func (l signalJSONLLine) toContact() kinds.Contact {
	return newSignalContact(l.ID, l.Name, l.Phones, l.Emails, l.Handles, l.Organization)
}

func (l signalJSONLLine) toMessage() kinds.Message {
	rec := signalMessageRecord{
		ID:         l.ID,
		Subject:    l.Subject,
		Body:       l.Body,
		Snippet:    l.Snippet,
		SentAt:     l.SentAt,
		ReceivedAt: l.ReceivedAt,
		Direction:  l.Direction,
		FromMe:     l.FromMe,
		Read:       l.Read,
		ThreadID:   l.ThreadID,
		Labels:     l.Labels,
	}
	if l.From != nil {
		c := l.From.contact()
		if c.Name != "" || len(c.Phones) > 0 || len(c.Emails) > 0 {
			rec.From = &c
		}
	}
	for _, t := range l.To {
		c := t.contact()
		if c.Name != "" || len(c.Phones) > 0 || len(c.Emails) > 0 {
			rec.To = append(rec.To, c)
		}
	}
	return newSignalMessage(rec)
}

// ImportSignalPath imports a Signal export file or directory.
//
// Accepted inputs:
//   - .jsonl / .ndjson: one JSON object per line (type=contact|message)
//   - .json: either JSONL-style array/bundle with contacts[]/messages[]
//   - .db / .sqlite / .sqlite3: plaintext Signal Desktop or Android dump
//     (from signalbackup-tools / a decrypted Desktop copy) — never the
//     encrypted app database
//   - a directory of the above (non-recursive)
//
// Re-import is safe: rows already stored are skipped.
func ImportSignalPath(store *SignalStore, path string) (SignalImportResult, error) {
	res := SignalImportResult{Path: path}
	if store == nil || !store.Enabled() {
		return res, fmt.Errorf("signal store disabled")
	}
	info, err := os.Stat(path)
	if err != nil {
		return res, err
	}
	var files []string
	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return res, err
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(e.Name()))
			switch ext {
			case ".jsonl", ".ndjson", ".json", ".db", ".sqlite", ".sqlite3":
				files = append(files, filepath.Join(path, e.Name()))
			}
		}
	} else {
		files = []string{path}
	}
	if len(files) == 0 {
		return res, fmt.Errorf("no importable Signal export files in %s (.jsonl, .json, or plaintext .db/.sqlite)", path)
	}
	for _, file := range files {
		if err := importSignalFile(store, file, &res); err != nil {
			res.Errors++
			slog.Warn("signal import file failed", "path", file, "error", err)
		}
	}
	res.Done = true
	return res, nil
}

func importSignalFile(store *SignalStore, file string, res *SignalImportResult) error {
	batch := &signalBatch{file: file}
	var err error
	ext := strings.ToLower(filepath.Ext(file))
	switch ext {
	case ".db", ".sqlite", ".sqlite3":
		if res.Format == "" {
			res.Format = "sqlite"
		} else if res.Format != "sqlite" {
			res.Format = "mixed"
		}
		err = importSignalSQLite(store, file, res, batch)
	case ".jsonl", ".ndjson":
		if res.Format == "" {
			res.Format = "jsonl"
		} else if res.Format != "jsonl" {
			res.Format = "mixed"
		}
		err = importSignalJSONL(store, file, res, batch)
	case ".json":
		if res.Format == "" {
			res.Format = "json"
		} else if res.Format != "json" {
			res.Format = "mixed"
		}
		err = importSignalJSON(store, file, res, batch)
	default:
		err = fmt.Errorf("unsupported Signal export type %q", ext)
	}
	batch.flush(store, res)
	return err
}

func importSignalJSONL(store *SignalStore, file string, res *SignalImportResult, batch *signalBatch) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var rec signalJSONLLine
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			res.Errors++
			slog.Warn("signal jsonl line parse failed", "path", file, "line", lineNo, "error", err)
			continue
		}
		if err := storeSignalRecord(rec, res, batch); err != nil {
			res.Errors++
			slog.Warn("signal jsonl store failed", "path", file, "line", lineNo, "error", err)
		}
	}
	return sc.Err()
}

func importSignalJSON(store *SignalStore, file string, res *SignalImportResult, batch *signalBatch) error {
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil
	}
	// Bundle form: {"contacts":[...],"messages":[...]}
	var bundle signalJSONBundle
	if err := json.Unmarshal(raw, &bundle); err == nil && (len(bundle.Contacts) > 0 || len(bundle.Messages) > 0) {
		for _, rec := range bundle.Contacts {
			rec.Type = "contact"
			if err := storeSignalRecord(rec, res, batch); err != nil {
				res.Errors++
			}
		}
		for _, rec := range bundle.Messages {
			rec.Type = "message"
			if err := storeSignalRecord(rec, res, batch); err != nil {
				res.Errors++
			}
		}
		return nil
	}
	// Array form: [{...},{...}]
	var lines []signalJSONLLine
	if err := json.Unmarshal(raw, &lines); err == nil && len(lines) > 0 {
		for _, rec := range lines {
			if err := storeSignalRecord(rec, res, batch); err != nil {
				res.Errors++
			}
		}
		return nil
	}
	// Single object
	var one signalJSONLLine
	if err := json.Unmarshal(raw, &one); err == nil && (one.Type != "" || one.Body != "" || one.Name != "") {
		return storeSignalRecord(one, res, batch)
	}
	return fmt.Errorf("unrecognized Signal JSON shape in %s", file)
}

// signalBatch collects parsed rows for one import file so contacts and
// messages are written in batched transactions (issue #266).
type signalBatch struct {
	file     string
	contacts []kinds.Contact
	messages []kinds.Message
}

// flush writes the collected rows and folds per-kind counters into res.
func (b *signalBatch) flush(store *SignalStore, res *SignalImportResult) {
	if store == nil || !store.Enabled() {
		return
	}
	if len(b.contacts) > 0 {
		var st ImportStats
		upsertRows(&store.localStore, &st, b.contacts, signalContactSourceID, signalContactHasQuery,
			func(tx *sql.Tx, c kinds.Contact) error { return upsertSignalContactTx(tx, b.file, c) })
		res.ContactsStored += st.Stored
		res.ContactsSkipped += st.Skipped
		res.Errors += st.Errors
		b.contacts = nil
	}
	if len(b.messages) > 0 {
		var st ImportStats
		upsertRows(&store.localStore, &st, b.messages, signalMessageSourceID, signalMessageHasQuery,
			func(tx *sql.Tx, m kinds.Message) error { return upsertSignalMessageTx(tx, b.file, m) })
		res.MessagesStored += st.Stored
		res.MessagesSkipped += st.Skipped
		res.Errors += st.Errors
		b.messages = nil
	}
}

func storeSignalRecord(rec signalJSONLLine, res *SignalImportResult, b *signalBatch) error {
	switch strings.ToLower(strings.TrimSpace(rec.Type)) {
	case "contact", "recipient", "person":
		res.ContactsScanned++
		c := rec.toContact()
		if signalContactSourceID(c) == "" {
			return fmt.Errorf("contact missing id/identity")
		}
		b.contacts = append(b.contacts, c)
		return nil
	case "message", "chat", "sms":
		res.MessagesScanned++
		m := rec.toMessage()
		if signalMessageSourceID(m) == "" {
			return fmt.Errorf("message missing id")
		}
		b.messages = append(b.messages, m)
		return nil
	default:
		return fmt.Errorf("unknown Signal record type %q", rec.Type)
	}
}

// importSignalSQLite reads a plaintext Signal dump. It auto-detects the
// Signal Desktop schema (conversations/messages) or the Android /
// signalbackup-tools schema (recipient/message/thread). Encrypted app
// databases are not supported — decrypt or export first.
func importSignalSQLite(store *SignalStore, file string, res *SignalImportResult, batch *signalBatch) error {
	db, err := sql.Open("sqlite", file)
	if err != nil {
		return err
	}
	defer db.Close()
	// Read-only view of the export; do not let sqlite create sidecars.
	if _, err := db.Exec(`PRAGMA query_only=1`); err != nil {
		return err
	}
	tables := map[string]bool{}
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		return fmt.Errorf("not a plaintext Signal SQLite dump: %w", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		tables[strings.ToLower(name)] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	switch {
	case tables["messages"] && tables["conversations"]:
		return importSignalDesktopSQLite(db, store, file, res, batch)
	case tables["message"] && tables["recipient"]:
		return importSignalAndroidSQLite(db, store, file, res, batch)
	default:
		return fmt.Errorf("unrecognized Signal SQLite schema in %s (want Desktop conversations/messages or Android recipient/message)", file)
	}
}

func importSignalDesktopSQLite(db *sql.DB, store *SignalStore, file string, res *SignalImportResult, batch *signalBatch) error {
	// Conversations → contacts (private chats with a phone / name).
	crows, err := db.Query(`
SELECT id, IFNULL(name,''), IFNULL(e164,''), IFNULL(serviceId,''), IFNULL(type,''), IFNULL(profileName,'')
FROM conversations`)
	if err != nil {
		return err
	}
	for crows.Next() {
		var id, name, e164, serviceID, typ, profile string
		if err := crows.Scan(&id, &name, &e164, &serviceID, &typ, &profile); err != nil {
			crows.Close()
			return err
		}
		if strings.EqualFold(typ, "group") {
			continue
		}
		display := name
		if display == "" {
			display = profile
		}
		var phones []string
		if e164 != "" {
			phones = []string{e164}
		}
		var handles []string
		if serviceID != "" {
			handles = []string{serviceID}
		}
		rec := signalJSONLLine{
			Type:    "contact",
			ID:      id,
			Name:    display,
			Phones:  phones,
			Handles: handles,
		}
		if err := storeSignalRecord(rec, res, batch); err != nil {
			res.Errors++
		}
	}
	crows.Close()
	if err := crows.Err(); err != nil {
		return err
	}

	mrows, err := db.Query(`
SELECT id, conversationId, IFNULL(type,''), IFNULL(body,''),
       IFNULL(timestamp,0), IFNULL(sent_at,0), IFNULL(received_at,0)
FROM messages`)
	if err != nil {
		return err
	}
	defer mrows.Close()
	for mrows.Next() {
		var id, convID, typ, body string
		var ts, sentAt, recvAt int64
		if err := mrows.Scan(&id, &convID, &typ, &body, &ts, &sentAt, &recvAt); err != nil {
			return err
		}
		if body == "" {
			continue // skip system / attachment-only rows
		}
		direction := "unknown"
		fromMe := false
		switch strings.ToLower(typ) {
		case "incoming":
			direction = "inbound"
		case "outgoing", "outgoing_call", "outgoing_video_call":
			direction = "outbound"
			fromMe = true
		}
		sent := signalMillisRFC3339(sentAt)
		if sent == "" {
			sent = signalMillisRFC3339(ts)
		}
		recv := signalMillisRFC3339(recvAt)
		rec := signalJSONLLine{
			Type:       "message",
			ID:         id,
			Body:       body,
			SentAt:     sent,
			ReceivedAt: recv,
			Direction:  direction,
			FromMe:     fromMe,
			ThreadID:   convID,
			Read:       true,
		}
		if err := storeSignalRecord(rec, res, batch); err != nil {
			res.Errors++
		}
	}
	return mrows.Err()
}

func importSignalAndroidSQLite(db *sql.DB, store *SignalStore, file string, res *SignalImportResult, batch *signalBatch) error {
	// recipient → contacts
	rrows, err := db.Query(`
SELECT _id, IFNULL(display_name,''), IFNULL(phone,'')
FROM recipient`)
	if err != nil {
		return err
	}
	for rrows.Next() {
		var id int64
		var name, phone string
		if err := rrows.Scan(&id, &name, &phone); err != nil {
			rrows.Close()
			return err
		}
		var phones []string
		if phone != "" {
			phones = []string{phone}
		}
		rec := signalJSONLLine{
			Type:   "contact",
			ID:     strconv.FormatInt(id, 10),
			Name:   name,
			Phones: phones,
		}
		if err := storeSignalRecord(rec, res, batch); err != nil {
			res.Errors++
		}
	}
	rrows.Close()
	if err := rrows.Err(); err != nil {
		return err
	}

	// thread → map thread_id to recipient for participant lookup
	threadToRecipient := map[int64]int64{}
	if trows, err := db.Query(`SELECT _id, IFNULL(recipient_id,0) FROM thread`); err == nil {
		for trows.Next() {
			var tid, rid int64
			if err := trows.Scan(&tid, &rid); err == nil {
				threadToRecipient[tid] = rid
			}
		}
		trows.Close()
	}

	// recipient phone/name by id
	recipients := map[int64]signalPerson{}
	if r2, err := db.Query(`SELECT _id, IFNULL(display_name,''), IFNULL(phone,'') FROM recipient`); err == nil {
		for r2.Next() {
			var id int64
			var name, phone string
			if err := r2.Scan(&id, &name, &phone); err == nil {
				recipients[id] = signalPerson{Name: name, Phones: nonEmpty(phone)}
			}
		}
		r2.Close()
	}

	mrows, err := db.Query(`
SELECT _id, thread_id, IFNULL(address_id,0), IFNULL(date_sent,0), IFNULL(date,0),
       IFNULL(type,0), IFNULL(body,'')
FROM message`)
	if err != nil {
		return err
	}
	defer mrows.Close()
	for mrows.Next() {
		var id, threadID, addrID, dateSent, date, typ int64
		var body string
		if err := mrows.Scan(&id, &threadID, &addrID, &dateSent, &date, &typ, &body); err != nil {
			return err
		}
		if body == "" {
			continue
		}
		direction, fromMe := androidMessageDirection(typ)
		sent := signalMillisRFC3339(dateSent)
		if sent == "" {
			sent = signalMillisRFC3339(date)
		}
		var from *signalPerson
		if p, ok := recipients[addrID]; ok && (p.Name != "" || len(p.Phones) > 0) {
			from = &p
		} else if rid, ok := threadToRecipient[threadID]; ok {
			if p, ok := recipients[rid]; ok && (p.Name != "" || len(p.Phones) > 0) {
				from = &p
			}
		}
		rec := signalJSONLLine{
			Type:      "message",
			ID:        strconv.FormatInt(id, 10),
			Body:      body,
			SentAt:    sent,
			Direction: direction,
			FromMe:    fromMe,
			ThreadID:  strconv.FormatInt(threadID, 10),
			Read:      true,
		}
		if from != nil {
			rec.From = from
		}
		if err := storeSignalRecord(rec, res, batch); err != nil {
			res.Errors++
		}
	}
	return mrows.Err()
}

func androidMessageDirection(typ int64) (direction string, fromMe bool) {
	// Signal/Android message type: bit0 inbox, bit1 sent (plus status flags).
	const baseInbox, baseSent = 1, 2
	if typ&baseSent != 0 {
		return "outbound", true
	}
	if typ&baseInbox != 0 {
		return "inbound", false
	}
	return "unknown", false
}

func signalMillisRFC3339(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

func nonEmpty(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return []string{s}
}

// --- Connector ---

// SignalConnector lists imported Signal contacts/messages from the local store.
type SignalConnector struct {
	store *SignalStore
}

// NewSignalConnector wraps the local Signal import store.
func NewSignalConnector(store *SignalStore) *SignalConnector {
	return &SignalConnector{store: store}
}

func (c *SignalConnector) Capabilities() shared.ServiceCapabilities {
	return shared.ServiceCapabilities{
		Kinds: []shared.KindCapability{
			{
				Name:        "contacts",
				Description: "Imported Signal contacts (names and phones from a local export)",
				Operations: []shared.Operation{
					{
						Name:        "list_contacts",
						Description: "Imported Signal contacts (permission key: contacts)",
						Method:      "GET",
						Path:        "/me/contacts",
						Response: shared.ResponseSpec{
							Description: "Neutral contacts with sources[]",
							Fields:      []string{"contacts", "total"},
						},
					},
				},
			},
			{
				Name:        "messages",
				Description: "Imported Signal chat messages (text metadata only; attachments are never stored)",
				Operations: []shared.Operation{
					{
						Name:        "list_messages",
						Description: "Imported Signal messages (permission key: messages)",
						Method:      "GET",
						Path:        "/me/messages",
						Parameters: []shared.Parameter{
							{Name: "after", In: "query", Type: "string", Description: "On/after sent time (RFC3339 or YYYY-MM-DD)"},
							{Name: "before", In: "query", Type: "string", Description: "Before sent time"},
						},
						Response: shared.ResponseSpec{
							Description: "Neutral messages with sources[]",
							Fields:      []string{"messages", "total"},
						},
					},
					{
						Name:        "import_status",
						Description: "Count of imported Signal contacts and messages",
						Method:      "GET",
						Path:        "/import/status",
						Response: shared.ResponseSpec{
							Description: "Imported row counts",
							Fields:      []string{"contacts", "messages"},
						},
					},
				},
			},
		},
	}
}

func (c *SignalConnector) SystemInstructions(baseURL string) string {
	root := strings.TrimRight(baseURL, "/")
	return fmt.Sprintf(`When the user's request involves Signal chats or Signal contacts, use Aegis. Imported Signal history is available through GET %s/me/messages and GET %s/me/contacts (source service "signal"). Attachments and media are never stored — text metadata only. Signal has no live API here: if history is missing, ask the operator to import an export (Advanced → Signal import).
`, root, root)
}

func (c *SignalConnector) HandleProxy(w http.ResponseWriter, r *http.Request, remainingPath string) {
	store := c.store
	if store == nil || !store.Enabled() {
		shared.WriteJSONError(w, http.StatusNotFound, "signal store disabled")
		return
	}
	path := strings.Trim(remainingPath, "/")
	if path == "" {
		path = strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/services/"+SignalServiceID), "/")
	}
	switch {
	case r.Method == http.MethodGet && (path == "import/status"):
		contacts, messages, err := store.Counts()
		if err != nil {
			shared.WriteJSONError(w, http.StatusInternalServerError, "signal store error")
			return
		}
		shared.WriteJSON(w, map[string]any{"contacts": contacts, "messages": messages, "path": store.Path()})
	case r.Method == http.MethodGet && (path == "messages" || path == "messages/"):
		limit := LibraryItemCap
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				limit = n
			}
		}
		list, err := store.ListMessages(limit)
		if err != nil {
			shared.WriteJSONError(w, http.StatusInternalServerError, "signal store error")
			return
		}
		shared.WriteJSON(w, kinds.MessageList{Messages: list, LibraryListMeta: kinds.LibraryListMeta{Total: len(list), Synced: true}})
	case r.Method == http.MethodGet && (path == "contacts" || path == "contacts/" || path == "me/contacts"):
		limit := LibraryItemCap
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				limit = n
			}
		}
		list, err := store.ListContacts(limit)
		if err != nil {
			shared.WriteJSONError(w, http.StatusInternalServerError, "signal store error")
			return
		}
		shared.WriteJSON(w, kinds.ContactList{Contacts: list, LibraryListMeta: kinds.LibraryListMeta{Total: len(list), Synced: true}})
	case r.Method == http.MethodPost && path == "import":
		var req struct {
			Path string `json:"path"`
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err := json.Unmarshal(body, &req); err != nil || strings.TrimSpace(req.Path) == "" {
			shared.WriteJSONError(w, http.StatusBadRequest, "path is required")
			return
		}
		res, err := ImportSignalPath(store, req.Path)
		if err != nil {
			shared.WriteJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		shared.WriteJSON(w, res)
	default:
		shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// ListUserContacts returns imported Signal contacts as a ContactProvider.
func (c *SignalConnector) ListUserContacts(ctx context.Context) (contacts []kinds.Contact, truncated bool, err error) {
	store := c.store
	if store == nil || !store.Enabled() {
		return nil, false, kinds.ErrUnauthorized
	}
	list, err := store.ListContacts(LibraryItemCap)
	if err != nil {
		return nil, false, err
	}
	if contactsN, _, cerr := store.Counts(); cerr == nil && contactsN > len(list) {
		truncated = true
	}
	return list, truncated, nil
}

// ListMessages returns imported Signal messages as a MessageProvider.
func (c *SignalConnector) ListMessages(ctx context.Context) (messages []kinds.Message, truncated bool, err error) {
	store := c.store
	if store == nil || !store.Enabled() {
		return nil, false, kinds.ErrUnauthorized
	}
	list, err := store.ListMessages(LibraryItemCap)
	if err != nil {
		return nil, false, err
	}
	if _, msgN, cerr := store.Counts(); cerr == nil && msgN > len(list) {
		truncated = true
	}
	// Mark canonical: the Signal export is the historical home for these rows.
	for i := range list {
		for j := range list[i].Sources {
			list[i].Sources[j].Canonical = true
		}
	}
	return list, truncated, nil
}

var (
	_ ServiceConnector      = (*SignalConnector)(nil)
	_ kinds.MessageProvider = (*SignalConnector)(nil)
	_ kinds.ContactProvider = (*SignalConnector)(nil)
)
