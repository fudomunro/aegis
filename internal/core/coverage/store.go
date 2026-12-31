// Package coverage owns Aegis-internal persistence for data-coverage
// check-ins, per-gap operator preferences (dismissals, queued work items,
// ticket reference pointers), and redacted maintenance coverage bundles
// (issue #453).
//
// This is NOT a parallel defect tracker: GitHub issues remain the single work
// tracker for engineering tasks. Raw operator check-in prose stays strictly
// local in coverage.json (0600) and is never written into exported coverage
// bundles.
package coverage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fudomunro/aegis/internal/shared"
)

const (
	fileVersion = 1
	// maxCheckIns bounds locally persisted operator coverage check-in history.
	maxCheckIns = 50
	// maintenanceSubdir is the bundle directory under <data-dir>.
	maintenanceSubdir = "maintenance"
)

// CoverageCaptureResult is the POST /v1/admin/maintenance/coverage response.
type CoverageCaptureResult struct {
	Path   string                 `json:"path"`
	Bundle shared.CoverageBundle  `json:"bundle"`
}

type storeFile struct {
	Version       int                                `json:"version"`
	LastCheckInAt time.Time                          `json:"last_checkin_at,omitempty"`
	CheckIns      []shared.CoverageCheckInRecord     `json:"checkins,omitempty"`
	Gaps          map[string]shared.CoverageGapState `json:"gaps,omitempty"`
}

// Store holds local coverage check-ins and per-gap preferences, backed by
// coverage.json (0600) when path is non-empty. Empty path disables disk
// persistence and keeps entries in memory for the process lifetime.
type Store struct {
	mu            sync.RWMutex
	path          string
	lastCheckInAt time.Time
	checkIns      []shared.CoverageCheckInRecord
	gaps          map[string]shared.CoverageGapState
	now           func() time.Time
}

// NewStore loads coverage.json. A missing file starts an empty store; an
// empty path disables persistence.
func NewStore(path string) (*Store, error) {
	s := &Store{
		path: path,
		gaps: make(map[string]shared.CoverageGapState),
		now:  func() time.Time { return time.Now().UTC() },
	}
	if strings.TrimSpace(path) == "" {
		return s, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, err
	}
	var f storeFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("parse coverage.json: %w", err)
	}
	if f.Version != 0 && f.Version != fileVersion {
		return nil, fmt.Errorf("unsupported coverage.json version %d", f.Version)
	}
	s.lastCheckInAt = f.LastCheckInAt
	if len(f.CheckIns) > maxCheckIns {
		s.checkIns = append([]shared.CoverageCheckInRecord(nil), f.CheckIns[len(f.CheckIns)-maxCheckIns:]...)
	} else if len(f.CheckIns) > 0 {
		s.checkIns = append([]shared.CoverageCheckInRecord(nil), f.CheckIns...)
	}
	for id, st := range f.Gaps {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		s.gaps[id] = st
	}
	return s, nil
}

// Path returns the on-disk path backing this store ("" when disabled).
func (s *Store) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// ListGapStates returns a shallow copy of all persisted per-gap states.
func (s *Store) ListGapStates() map[string]shared.CoverageGapState {
	out := make(map[string]shared.CoverageGapState)
	if s == nil {
		return out
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for k, v := range s.gaps {
		out[k] = v
	}
	return out
}

// GetGapState returns one gap's persisted state, or false when absent.
func (s *Store) GetGapState(id string) (shared.CoverageGapState, bool) {
	if s == nil {
		return shared.CoverageGapState{}, false
	}
	id = strings.TrimSpace(id)
	s.mu.RLock()
	defer s.mu.RUnlock()
	st, ok := s.gaps[id]
	return st, ok
}

// SetGapState upserts one gap's persisted state and writes coverage.json.
func (s *Store) SetGapState(id string, st shared.CoverageGapState) (shared.CoverageGapState, error) {
	if s == nil {
		return shared.CoverageGapState{}, errors.New("coverage store disabled")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return shared.CoverageGapState{}, errors.New("gap id is required")
	}
	if st.Status != "" && !shared.IsValidCoverageGapStatus(st.Status) {
		return shared.CoverageGapState{}, fmt.Errorf("invalid coverage gap status %q", st.Status)
	}
	st.UpdatedAt = s.clock()
	st.Title = shared.ScrubCoverageText(st.Title)
	st.Summary = shared.ScrubCoverageText(st.Summary)
	st.ProposedScope = shared.ScrubCoverageText(st.ProposedScope)

	s.mu.Lock()
	prev, existed := s.gaps[id]
	s.gaps[id] = st
	s.mu.Unlock()
	if err := s.persist(); err != nil {
		s.mu.Lock()
		if existed {
			s.gaps[id] = prev
		} else {
			delete(s.gaps, id)
		}
		s.mu.Unlock()
		return shared.CoverageGapState{}, err
	}
	return st, nil
}

// DismissGap marks a gap dismissed so it stops prompting and is excluded from
// candidate work bundles.
func (s *Store) DismissGap(id string, seed shared.CoverageGapState) (shared.CoverageGapState, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return shared.CoverageGapState{}, errors.New("gap id is required")
	}
	cur, ok := s.GetGapState(id)
	if !ok {
		cur = seed
	}
	cur.Status = shared.CoverageStatusDismissed
	return s.SetGapState(id, cur)
}

// ReopenGap returns a dismissed gap back to open status.
func (s *Store) ReopenGap(id string) (shared.CoverageGapState, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return shared.CoverageGapState{}, errors.New("gap id is required")
	}
	cur, ok := s.GetGapState(id)
	if !ok {
		return shared.CoverageGapState{}, errors.New("coverage gap not found")
	}
	if cur.Status == shared.CoverageStatusTicketed && cur.TicketNumber > 0 {
		return shared.CoverageGapState{}, errors.New("gap already has an open GitHub issue")
	}
	cur.Status = shared.CoverageStatusOpen
	return s.SetGapState(id, cur)
}

// QueueGap marks a code-coverage gap as queued (approved to become a work item).
func (s *Store) QueueGap(id string, seed shared.CoverageGapState) (shared.CoverageGapState, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return shared.CoverageGapState{}, errors.New("gap id is required")
	}
	cur, ok := s.GetGapState(id)
	if !ok {
		cur = seed
	}
	cur.Status = shared.CoverageStatusQueued
	return s.SetGapState(id, cur)
}

// AddSupportGap records a user-reported support gap from a coverage check-in.
// If a gap with the same ID already exists, non-empty fields enrich it while
// preserving existing ticket links.
func (s *Store) AddSupportGap(id string, state shared.CoverageGapState) (shared.CoverageGapState, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return shared.CoverageGapState{}, errors.New("gap id is required")
	}
	cur, exists := s.GetGapState(id)
	if exists {
		if cur.Service == "" {
			cur.Service = state.Service
		}
		if cur.ServiceName == "" {
			cur.ServiceName = state.ServiceName
		}
		if cur.Kind == "" {
			cur.Kind = state.Kind
		}
		if cur.KindLabel == "" {
			cur.KindLabel = state.KindLabel
		}
		if cur.WorkKind == "" {
			cur.WorkKind = state.WorkKind
		}
		if state.AccessMethod != "" {
			cur.AccessMethod = state.AccessMethod
		}
		if state.LocationHint != "" {
			cur.LocationHint = state.LocationHint
		}
		if cur.Title == "" {
			cur.Title = state.Title
		}
		if state.Summary != "" {
			cur.Summary = state.Summary
		}
		if state.ProposedScope != "" {
			cur.ProposedScope = state.ProposedScope
		}
		if cur.Status == "" || cur.Status == shared.CoverageStatusDismissed {
			cur.Status = shared.CoverageStatusWanted
		}
	} else {
		cur = state
		if cur.Status == "" {
			cur.Status = shared.CoverageStatusWanted
		}
	}
	return s.SetGapState(id, cur)
}

// RecordTicket updates matching gap states to ticketed with their GitHub issue
// number and URL. Matching prefers GapID, falling back to the deterministic
// support-gap ID derived from a "coverage|..." signature when present.
func (s *Store) RecordTicket(updates []shared.CoverageTicketUpdate) (int, error) {
	if s == nil {
		return 0, errors.New("coverage store disabled")
	}
	if len(updates) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	prevGaps := make(map[string]shared.CoverageGapState, len(s.gaps))
	for k, v := range s.gaps {
		prevGaps[k] = v
	}
	now := s.clock()
	updated := 0
	for _, u := range updates {
		id := strings.TrimSpace(u.GapID)
		if id == "" && strings.TrimSpace(u.Signature) != "" {
			id = gapIDFromSignature(u.Signature)
		}
		if id == "" || u.TicketNumber <= 0 {
			continue
		}
		cur := s.gaps[id]
		if cur.Title == "" && strings.TrimSpace(u.Signature) != "" {
			cur = seedStateFromSignature(u.Signature)
		}
		cur.Status = shared.CoverageStatusTicketed
		cur.TicketNumber = u.TicketNumber
		cur.TicketURL = strings.TrimSpace(u.TicketURL)
		cur.UpdatedAt = now
		s.gaps[id] = cur
		updated++
	}
	s.mu.Unlock()
	if updated == 0 {
		return 0, nil
	}
	if err := s.persist(); err != nil {
		s.mu.Lock()
		s.gaps = prevGaps
		s.mu.Unlock()
		return 0, err
	}
	return updated, nil
}

// AppendCheckIn records an operator coverage check-in locally in coverage.json.
// The raw Response stays on the instance (0600) and is never exported in a
// maintenance CoverageBundle.
func (s *Store) AppendCheckIn(rec shared.CoverageCheckInRecord) (shared.CoverageCheckInRecord, error) {
	if s == nil {
		return shared.CoverageCheckInRecord{}, errors.New("coverage store disabled")
	}
	now := s.clock()
	if rec.At.IsZero() {
		rec.At = now
	}
	if strings.TrimSpace(rec.ID) == "" {
		rec.ID = "checkin-" + rec.At.UTC().Format("20060102T150405.000000000Z")
	}
	prevLast := s.lastCheckInAt
	prevLen := len(s.checkIns)

	s.mu.Lock()
	s.checkIns = append(s.checkIns, rec)
	if len(s.checkIns) > maxCheckIns {
		s.checkIns = append([]shared.CoverageCheckInRecord(nil), s.checkIns[len(s.checkIns)-maxCheckIns:]...)
	}
	s.lastCheckInAt = rec.At
	s.mu.Unlock()

	if err := s.persist(); err != nil {
		s.mu.Lock()
		s.lastCheckInAt = prevLast
		if prevLen <= maxCheckIns {
			s.checkIns = s.checkIns[:prevLen]
		} else if len(s.checkIns) > 0 {
			s.checkIns = s.checkIns[1:]
		}
		s.mu.Unlock()
		return shared.CoverageCheckInRecord{}, err
	}
	return rec, nil
}

// LastCheckIn returns the most recent check-in timestamp, if any.
func (s *Store) LastCheckIn() (time.Time, bool) {
	if s == nil {
		return time.Time{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.lastCheckInAt.IsZero() {
		return time.Time{}, false
	}
	return s.lastCheckInAt, true
}

// RecentCheckIns returns up to limit newest check-ins (newest last).
func (s *Store) RecentCheckIns(limit int) []shared.CoverageCheckInRecord {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.checkIns) == 0 {
		return nil
	}
	start := 0
	if limit > 0 && len(s.checkIns) > limit {
		start = len(s.checkIns) - limit
	}
	out := make([]shared.CoverageCheckInRecord, len(s.checkIns)-start)
	copy(out, s.checkIns[start:])
	return out
}

func (s *Store) clock() time.Time {
	if s == nil || s.now == nil {
		return time.Now().UTC()
	}
	return s.now().UTC()
}

func (s *Store) persist() error {
	if s == nil || strings.TrimSpace(s.path) == "" {
		return nil
	}
	s.mu.RLock()
	f := storeFile{
		Version:       fileVersion,
		LastCheckInAt: s.lastCheckInAt,
		CheckIns:      append([]shared.CoverageCheckInRecord(nil), s.checkIns...),
		Gaps:          make(map[string]shared.CoverageGapState, len(s.gaps)),
	}
	for k, v := range s.gaps {
		f.Gaps[k] = v
	}
	s.mu.RUnlock()
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return shared.AtomicWriteFile(s.path, append(raw, '\n'), 0o600)
}

// WriteCoverageBundle writes a scrubbed CoverageBundle as a 0600 JSON file
// under <dataDir>/maintenance/coverage-<UTC>.json and returns its path. Every
// free-text field is scrubbed before serialization as defense-in-depth so raw
// personal text can never leak into an exported maintenance file.
func WriteCoverageBundle(dataDir string, bundle shared.CoverageBundle) (string, error) {
	if strings.TrimSpace(dataDir) == "" {
		return "", errors.New("empty maintenance directory")
	}
	dir := filepath.Join(dataDir, maintenanceSubdir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", err
	}
	bundle = scrubCoverageBundle(bundle)
	if bundle.CapturedAt.IsZero() {
		bundle.CapturedAt = time.Now().UTC()
	}
	name := "coverage-" + bundle.CapturedAt.UTC().Format("20060102T150405Z") + ".json"
	path := filepath.Join(dir, name)
	data, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return "", err
	}
	if err := shared.AtomicWriteFile(path, append(data, '\n'), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// scrubCoverageBundle scrubs every free-text field inside bundle and ensures
// raw user check-in prose cannot enter the exported artifact.
func scrubCoverageBundle(b shared.CoverageBundle) shared.CoverageBundle {
	b.Version = shared.ScrubCoverageText(b.Version)
	b.Commit = shared.ScrubCoverageText(b.Commit)
	b.QueuedWorkItems = scrubBundleGaps(b.QueuedWorkItems)
	b.CandidateGaps = scrubBundleGaps(b.CandidateGaps)
	if len(b.DismissedSigs) > 0 {
		out := make([]string, 0, len(b.DismissedSigs))
		seen := map[string]bool{}
		for _, s := range b.DismissedSigs {
			s = strings.TrimSpace(s)
			if s == "" || seen[s] {
				continue
			}
			seen[s] = true
			out = append(out, s)
		}
		sort.Strings(out)
		b.DismissedSigs = out
	}
	return b
}

func scrubBundleGaps(in []shared.CoverageBundleGap) []shared.CoverageBundleGap {
	if len(in) == 0 {
		return []shared.CoverageBundleGap{}
	}
	out := make([]shared.CoverageBundleGap, 0, len(in))
	for _, g := range in {
		g.Title = shared.ScrubCoverageText(g.Title)
		g.Summary = shared.ScrubCoverageText(g.Summary)
		g.ServiceName = shared.ScrubCoverageText(g.ServiceName)
		g.KindLabel = shared.ScrubCoverageText(g.KindLabel)
		if g.WorkItem != nil {
			wi := *g.WorkItem
			wi.Title = shared.ScrubCoverageText(wi.Title)
			wi.ProposedScope = shared.ScrubCoverageText(wi.ProposedScope)
			wi.ServiceName = shared.ScrubCoverageText(wi.ServiceName)
			wi.KindLabel = shared.ScrubCoverageText(wi.KindLabel)
			g.WorkItem = &wi
		}
		out = append(out, g)
	}
	return out
}

// gapIDFromSignature maps a "coverage|<work_kind>|<service_or_domain>|<target>"
// signature back to a deterministic coverage gap ID when gap_id was omitted.
func gapIDFromSignature(sig string) string {
	parts := strings.Split(strings.TrimSpace(sig), "|")
	if len(parts) != 4 || parts[0] != "coverage" {
		return ""
	}
	workKind := parts[1]
	target := parts[3]
	// Field signatures are formatted "<kind>.<field>" or "<kind>-<field>".
	if workKind == shared.CoverageWorkConnectorField {
		kind, field, ok := strings.Cut(target, ".")
		if !ok {
			kind, field, ok = strings.Cut(target, "-")
		}
		if ok && kind != "" && field != "" {
			return shared.CoverageGapID(shared.CoverageGapConnector, parts[2], kind, field, "")
		}
	}
	if parts[2] != "general" && parts[2] != "" {
		return shared.CoverageGapID(shared.CoverageGapConnector, parts[2], target, "", "")
	}
	return shared.CoverageGapID(shared.CoverageGapSupport, "", target, "", "")
}

func seedStateFromSignature(sig string) shared.CoverageGapState {
	parts := strings.Split(strings.TrimSpace(sig), "|")
	if len(parts) != 4 || parts[0] != "coverage" {
		return shared.CoverageGapState{}
	}
	st := shared.CoverageGapState{WorkKind: parts[1]}
	if parts[2] != "general" && parts[2] != "" {
		st.Service = parts[2]
		st.ServiceName = parts[2]
	}
	if parts[3] != "support" && parts[3] != "" {
		st.Kind = parts[3]
		st.KindLabel = parts[3]
	}
	return st
}
