package admin

import (
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/core/coverage"
	"github.com/fudomunro/aegis/internal/core/ownership"
	"github.com/fudomunro/aegis/internal/shared"
)

// Admin-only data-coverage surface (issue #453). Every route lives behind
// AdminMiddleware (including CSRF protection for mutating routes) and is
// excluded from the published API listener allowlist in internal/core/listener.go.
//
//	GET  /v1/admin/coverage
//	GET  /v1/admin/coverage/activity
//	POST /v1/admin/coverage/checkin
//	POST /v1/admin/coverage/gaps/{id}/dismiss
//	POST /v1/admin/coverage/gaps/{id}/reopen
//	POST /v1/admin/coverage/gaps/{id}/queue
//	POST /v1/admin/coverage/tickets
//	GET  /v1/admin/maintenance/coverage
//	POST /v1/admin/maintenance/coverage

// CoverageTicketBatchRequest is the body for POST /v1/admin/coverage/tickets.
type CoverageTicketBatchRequest struct {
	Updates []shared.CoverageTicketUpdate `json:"updates"`
}

// CoverageTicketBatchResult is the response for POST /v1/admin/coverage/tickets.
type CoverageTicketBatchResult struct {
	Updated int `json:"updated"`
}

// HandleAdminCoverage dispatches /v1/admin/coverage and /v1/admin/coverage/*.
func (h *Handlers) HandleAdminCoverage(w http.ResponseWriter, r *http.Request) {
	rel := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/admin/coverage"), "/")
	if rel == "" {
		switch r.Method {
		case http.MethodGet:
			shared.WriteJSON(w, h.CoverageAssessment())
		case http.MethodPost:
			shared.WriteJSONError(w, http.StatusNotFound, "unknown admin endpoint")
		default:
			shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}

	parts := strings.Split(rel, "/")
	switch {
	case len(parts) == 1 && parts[0] == "activity":
		if r.Method != http.MethodGet {
			shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		h.handleCoverageActivity(w, r)

	case len(parts) == 1 && parts[0] == "checkin":
		if r.Method != http.MethodPost {
			shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		h.handleCoverageCheckIn(w, r)

	case len(parts) == 1 && parts[0] == "tickets":
		if r.Method != http.MethodPost {
			shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		h.handleCoverageRecordTickets(w, r)

	case len(parts) == 3 && parts[0] == "gaps":
		if r.Method != http.MethodPost {
			shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		rawID, err := url.PathUnescape(parts[1])
		if err != nil || strings.TrimSpace(rawID) == "" {
			shared.WriteJSONError(w, http.StatusBadRequest, "invalid coverage gap id")
			return
		}
		switch parts[2] {
		case "dismiss":
			h.handleCoverageDismissGap(w, r, rawID)
		case "reopen":
			h.handleCoverageReopenGap(w, r, rawID)
		case "queue":
			h.handleCoverageQueueGap(w, r, rawID)
		default:
			shared.WriteJSONError(w, http.StatusNotFound, "unknown admin endpoint")
		}

	default:
		shared.WriteJSONError(w, http.StatusNotFound, "unknown admin endpoint")
	}
}

// HandleAdminMaintenanceCoverage serves GET (inspect) and POST (capture to
// <data-dir>/maintenance/coverage-<UTC>.json) for redacted coverage bundles.
func (h *Handlers) HandleAdminMaintenanceCoverage(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		shared.WriteJSON(w, h.BuildCoverageBundle())
	case http.MethodPost:
		if strings.TrimSpace(h.DataDir) == "" {
			shared.WriteJSONError(w, http.StatusInternalServerError, "data directory not configured")
			return
		}
		bundle := h.BuildCoverageBundle()
		path, err := coverage.WriteCoverageBundle(h.DataDir, bundle)
		if err != nil {
			shared.WriteJSONError(w, http.StatusInternalServerError, "capture failed: "+err.Error())
			return
		}
		if h.Host != nil {
			h.Host.AuditAdminAction(r, "maintenance/coverage", "coverage", "coverage.bundle.capture")
		}
		shared.WriteJSON(w, coverage.CoverageCaptureResult{Path: path, Bundle: bundle})
	default:
		shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (h *Handlers) handleCoverageActivity(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	windowRaw := strings.TrimSpace(q.Get("window"))
	refresh := q.Get("refresh") == "1" || strings.EqualFold(q.Get("refresh"), "true")
	allowLive := true
	if v := strings.TrimSpace(strings.ToLower(q.Get("live"))); v == "0" || v == "false" || v == "no" {
		allowLive = false
	}
	summary, err := h.DailyActivity(r.Context(), windowRaw, allowLive, refresh)
	if err != nil {
		shared.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	shared.WriteJSON(w, summary)
}

func (h *Handlers) handleCoverageCheckIn(w http.ResponseWriter, r *http.Request) {
	if h.Coverage == nil {
		shared.WriteJSONError(w, http.StatusServiceUnavailable, "coverage store disabled")
		return
	}
	body, ok := shared.ReadBodyLimited(w, r, shared.MaxAdminBodyBytes)
	if !ok {
		return
	}
	var req shared.CoverageCheckInRequest
	if len(strings.TrimSpace(string(body))) > 0 {
		dec := json.NewDecoder(strings.NewReader(string(body)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			shared.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	}
	req, err := shared.ValidateCoverageCheckInRequest(req)
	if err != nil {
		shared.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	assessment := h.CoverageAssessment()
	gapByID := make(map[string]shared.CoverageGap, len(assessment.Gaps))
	for _, g := range assessment.Gaps {
		gapByID[g.ID] = g
	}

	// Apply explicit dismiss and want selections.
	var dismissed []shared.CoverageGap
	for _, gid := range req.DismissGapIDs {
		g, exists := gapByID[gid]
		if !exists {
			shared.WriteJSONError(w, http.StatusNotFound, "unknown coverage gap "+gid)
			return
		}
		st, err := h.Coverage.DismissGap(gid, gapStateFromGap(g))
		if err != nil {
			shared.WriteJSONError(w, http.StatusInternalServerError, "failed to save gap preference")
			return
		}
		g.Status = st.Status
		dismissed = append(dismissed, g)
	}
	for _, gid := range req.WantGapIDs {
		g, exists := gapByID[gid]
		if !exists {
			shared.WriteJSONError(w, http.StatusNotFound, "unknown coverage gap "+gid)
			return
		}
		st := gapStateFromGap(g)
		st.Status = shared.CoverageStatusWanted
		if _, err := h.Coverage.SetGapState(gid, st); err != nil {
			shared.WriteJSONError(w, http.StatusInternalServerError, "failed to save gap preference")
			return
		}
	}

	// Resolve structured missing-data requirements (no LLM required) and/or
	// parse optional free-text response (unless already affirmed complete).
	parser := h.coverageParser()
	parserName := parser.Name()
	var parseOut CoverageParseOutput
	var matchedItems []shared.CoverageMatchedItem
	if !req.Complete && (req.Response != "" || len(req.MissingItems) > 0) {
		parseCtx := h.buildCoverageParseContext(assessment)
		if len(req.MissingItems) > 0 {
			seenCapture := map[string]bool{}
			seenCode := map[string]bool{}
			addCap := func(g shared.CoverageGap) {
				if g.ID == "" || seenCapture[g.ID] {
					return
				}
				seenCapture[g.ID] = true
				parseOut.CaptureNow = append(parseOut.CaptureNow, g)
			}
			addCode := func(g shared.CoverageGap) {
				if g.ID == "" || seenCode[g.ID] {
					return
				}
				seenCode[g.ID] = true
				parseOut.CodeOpportunities = append(parseOut.CodeOpportunities, g)
			}
			for _, item := range req.MissingItems {
				res := resolveStructuredMissingItem(item, parseCtx)
				matchedItems = append(matchedItems, res.Matched)
				for _, g := range res.CaptureNow {
					addCap(g)
				}
				for _, g := range res.CodeOpps {
					addCode(g)
				}
			}
		}
		if req.Response != "" {
			out, parseErr := parser.Parse(r.Context(), req.Response, parseCtx)
			if parseErr != nil {
				// Fail-open to deterministic parser if a custom parser errors.
				if h.Host != nil {
					h.Host.Logger(r, "coverage_checkin").Warn("custom coverage parser failed; falling back to declared-registry parser", "error", parseErr)
				}
				fallback := declaredRegistryParser{}
				parserName = fallback.Name()
				out, _ = fallback.Parse(r.Context(), req.Response, parseCtx)
			}
			parseOut.AffirmativeComplete = parseOut.AffirmativeComplete || out.AffirmativeComplete
			parseOut.CaptureNow = append(parseOut.CaptureNow, out.CaptureNow...)
			parseOut.CodeOpportunities = append(parseOut.CodeOpportunities, out.CodeOpportunities...)
			parseOut.UnmatchedMentions = append(parseOut.UnmatchedMentions, out.UnmatchedMentions...)
		}
	}

	// Confirm kinds directly in Data Ownership (ownership.json) so "I have all
	// my …" has a single source of truth across the Library tab and coverage
	// check-ins. When complete=true (or an affirmative "yes, all captured"
	// response) and no explicit confirm_kinds are named, confirm every
	// registered library kind (preserving existing user notes).
	var confirmedKinds []string
	if len(req.ConfirmKinds) > 0 {
		for _, kindID := range req.ConfirmKinds {
			if !h.isKnownLibraryKind(kindID) {
				shared.WriteJSONError(w, http.StatusNotFound, "unknown kind "+kindID)
				return
			}
			if h.Ownership != nil {
				if _, err := h.confirmKindPreservingNote(kindID, "confirmed in coverage check-in"); err != nil {
					shared.WriteJSONError(w, http.StatusInternalServerError, "failed to save ownership confirmation")
					return
				}
			}
			confirmedKinds = append(confirmedKinds, kindID)
		}
	} else if (req.Complete || parseOut.AffirmativeComplete) && h.Ownership != nil && h.KindCatalog != nil {
		for _, k := range h.KindCatalog.AllLibraryKinds() {
			if _, err := h.confirmKindPreservingNote(k.ID, "confirmed in coverage check-in"); err != nil {
				shared.WriteJSONError(w, http.StatusInternalServerError, "failed to save ownership confirmation")
				return
			}
			confirmedKinds = append(confirmedKinds, k.ID)
		}
	}

	// Persist code opportunities in the local coverage store (scrubbed).
	var parsedGapIDs []string
	for _, g := range parseOut.CaptureNow {
		parsedGapIDs = append(parsedGapIDs, g.ID)
	}
	for _, g := range parseOut.CodeOpportunities {
		parsedGapIDs = append(parsedGapIDs, g.ID)
		seed := gapStateFromGap(g)
		seed.Source = shared.CoverageSourceUserCheckIn
		seed.Status = shared.CoverageStatusWanted
		if _, err := h.Coverage.AddSupportGap(g.ID, seed); err != nil {
			shared.WriteJSONError(w, http.StatusInternalServerError, "failed to persist parsed coverage gap")
			return
		}
	}

	// Record check-in locally (raw response and structured items stay in 0600
	// coverage.json only and never enter exported maintenance bundles).
	rec, err := h.Coverage.AppendCheckIn(shared.CoverageCheckInRecord{
		At:              time.Now().UTC(),
		Complete:        req.Complete || parseOut.AffirmativeComplete,
		SummaryAccurate: req.SummaryAccurate,
		Response:        req.Response,
		MissingItems:    req.MissingItems,
		ParsedGapIDs:    parsedGapIDs,
		Parser:          parserName,
		ConfirmedKinds:  confirmedKinds,
	})
	if err != nil {
		shared.WriteJSONError(w, http.StatusInternalServerError, "failed to persist coverage check-in")
		return
	}
	if h.Host != nil {
		// Redacted audit entry only — never log or record raw user response text.
		h.Host.AuditAdminAction(r, "coverage", "coverage", "coverage.checkin")
	}

	// Partition current active gaps for immediate UI feedback.
	captureNow := parseOut.CaptureNow
	if captureNow == nil {
		captureNow = []shared.CoverageGap{}
	}
	codeOpps := parseOut.CodeOpportunities
	if codeOpps == nil {
		codeOpps = []shared.CoverageGap{}
	}
	if req.Complete || parseOut.AffirmativeComplete {
		captureNow = []shared.CoverageGap{}
		codeOpps = []shared.CoverageGap{}
		matchedItems = nil
	}
	refreshed := h.CoverageAssessment()
	shared.WriteJSON(w, shared.CoverageCheckInResult{
		CheckIn:           rec,
		Parser:            parserName,
		CaptureNow:        captureNow,
		CodeOpportunities: codeOpps,
		MatchedItems:      matchedItems,
		Dismissed:         dismissed,
		UnmatchedMentions: parseOut.UnmatchedMentions,
		Assessment:        refreshed,
	})
}

func (h *Handlers) handleCoverageDismissGap(w http.ResponseWriter, r *http.Request, gapID string) {
	if h.Coverage == nil {
		shared.WriteJSONError(w, http.StatusServiceUnavailable, "coverage store disabled")
		return
	}
	gap, found := h.findCoverageGap(gapID)
	if !found {
		shared.WriteJSONError(w, http.StatusNotFound, "coverage gap not found")
		return
	}
	st, err := h.Coverage.DismissGap(gapID, gapStateFromGap(gap))
	if err != nil {
		shared.WriteJSONError(w, http.StatusInternalServerError, "failed to dismiss coverage gap")
		return
	}
	if h.Host != nil {
		h.Host.AuditAdminAction(r, gapID, "coverage", "coverage.gap.dismiss")
	}
	gap.Status = st.Status
	gap.TicketNumber = st.TicketNumber
	gap.TicketURL = st.TicketURL
	shared.WriteJSON(w, gap)
}

func (h *Handlers) handleCoverageReopenGap(w http.ResponseWriter, r *http.Request, gapID string) {
	if h.Coverage == nil {
		shared.WriteJSONError(w, http.StatusServiceUnavailable, "coverage store disabled")
		return
	}
	gap, found := h.findCoverageGap(gapID)
	if !found {
		shared.WriteJSONError(w, http.StatusNotFound, "coverage gap not found")
		return
	}
	st, err := h.Coverage.ReopenGap(gapID)
	if err != nil {
		shared.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if h.Host != nil {
		h.Host.AuditAdminAction(r, gapID, "coverage", "coverage.gap.reopen")
	}
	gap.Status = st.Status
	shared.WriteJSON(w, gap)
}

func (h *Handlers) handleCoverageQueueGap(w http.ResponseWriter, r *http.Request, gapID string) {
	if h.Coverage == nil {
		shared.WriteJSONError(w, http.StatusServiceUnavailable, "coverage store disabled")
		return
	}
	gap, found := h.findCoverageGap(gapID)
	if !found {
		shared.WriteJSONError(w, http.StatusNotFound, "coverage gap not found")
		return
	}
	if !shared.IsCodeWorkCategory(gap.Category) || gap.WorkItem == nil {
		shared.WriteJSONError(w, http.StatusBadRequest, "only connector and support gaps can be queued as engineering work items")
		return
	}
	seed := gapStateFromGap(gap)
	seed.Status = shared.CoverageStatusQueued
	st, err := h.Coverage.QueueGap(gapID, seed)
	if err != nil {
		shared.WriteJSONError(w, http.StatusInternalServerError, "failed to queue coverage work item")
		return
	}
	if h.Host != nil {
		h.Host.AuditAdminAction(r, gapID, "coverage", "coverage.gap.queue")
	}
	gap.Status = st.Status
	wi := *gap.WorkItem
	wi.Status = shared.CoverageWorkStatusQueued
	gap.WorkItem = &wi
	shared.WriteJSON(w, gap)
}

func (h *Handlers) handleCoverageRecordTickets(w http.ResponseWriter, r *http.Request) {
	if h.Coverage == nil {
		shared.WriteJSONError(w, http.StatusServiceUnavailable, "coverage store disabled")
		return
	}
	body, ok := shared.ReadBodyLimited(w, r, shared.MaxAdminBodyBytes)
	if !ok {
		return
	}
	var req CoverageTicketBatchRequest
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			shared.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	}
	if len(req.Updates) == 0 || len(req.Updates) > shared.MaxCoverageTicketUpdates {
		shared.WriteJSONError(w, http.StatusBadRequest, "updates must contain between 1 and 200 entries")
		return
	}
	for _, u := range req.Updates {
		if strings.TrimSpace(u.GapID) == "" && strings.TrimSpace(u.Signature) == "" {
			shared.WriteJSONError(w, http.StatusBadRequest, "each ticket update requires gap_id or signature")
			return
		}
		if u.TicketNumber <= 0 {
			shared.WriteJSONError(w, http.StatusBadRequest, "ticket_number must be positive")
			return
		}
	}
	n, err := h.Coverage.RecordTicket(req.Updates)
	if err != nil {
		shared.WriteJSONError(w, http.StatusInternalServerError, "failed to record coverage tickets")
		return
	}
	if h.Host != nil {
		h.Host.AuditAdminAction(r, "coverage/tickets", "coverage", "coverage.tickets.record")
	}
	shared.WriteJSON(w, CoverageTicketBatchResult{Updated: n})
}

func (h *Handlers) coverageParser() CoverageParser {
	if h.CoverageParser != nil {
		return h.CoverageParser
	}
	return declaredRegistryParser{}
}

func (h *Handlers) confirmKindPreservingNote(kindID, fallbackNote string) (ownership.OwnershipEntry, error) {
	note := fallbackNote
	if prev := h.Ownership.Get(kindID); strings.TrimSpace(prev.Note) != "" {
		note = prev.Note
	}
	return h.Ownership.Confirm(kindID, note)
}

func (h *Handlers) findCoverageGap(gapID string) (shared.CoverageGap, bool) {
	assessment := h.CoverageAssessment()
	for _, g := range assessment.Gaps {
		if g.ID == gapID {
			return g, true
		}
	}
	return shared.CoverageGap{}, false
}

func gapStateFromGap(g shared.CoverageGap) shared.CoverageGapState {
	st := shared.CoverageGapState{
		Source:       g.Source,
		Status:       g.Status,
		Service:      g.Service,
		ServiceName:  g.ServiceName,
		Kind:         g.Kind,
		KindLabel:    g.KindLabel,
		Field:        g.Field,
		AccessMethod: g.AccessMethod,
		LocationHint: g.LocationHint,
		TicketNumber: g.TicketNumber,
		TicketURL:    g.TicketURL,
	}
	if g.WorkItem != nil {
		st.WorkKind = g.WorkItem.WorkKind
		st.Title = g.WorkItem.Title
		st.Summary = g.Summary
		st.ProposedScope = g.WorkItem.ProposedScope
	}
	return st
}

// BuildCoverageBundle builds a self-contained, strictly scrubbed maintenance
// coverage bundle suitable for external tooling (aegis-dashboard). Never
// includes raw user check-in prose, hostnames, emails, or local paths.
func (h *Handlers) BuildCoverageBundle() shared.CoverageBundle {
	assessment := h.CoverageAssessment()
	bundle := shared.CoverageBundle{
		CapturedAt:      assessment.GeneratedAt,
		Version:         h.Version,
		Commit:          h.Commit,
		Summary:         assessment.Summary,
		LastCheckInAt:   assessment.LastCheckInAt,
		QueuedWorkItems: []shared.CoverageBundleGap{},
		CandidateGaps:   []shared.CoverageBundleGap{},
		DismissedSigs:   []string{},
	}
	dismissed := map[string]bool{}
	for _, g := range assessment.Gaps {
		if g.Status == shared.CoverageStatusDismissed {
			if g.Signature != "" {
				dismissed[g.Signature] = true
			}
			if g.WorkItem != nil && g.WorkItem.Signature != "" {
				dismissed[g.WorkItem.Signature] = true
			}
			continue
		}
		if !shared.IsCodeWorkCategory(g.Category) || g.WorkItem == nil {
			continue
		}
		entry := bundleGapFromGap(g)
		switch g.Status {
		case shared.CoverageStatusQueued, shared.CoverageStatusTicketed:
			bundle.QueuedWorkItems = append(bundle.QueuedWorkItems, entry)
		case shared.CoverageStatusOpen, shared.CoverageStatusWanted:
			bundle.CandidateGaps = append(bundle.CandidateGaps, entry)
		}
	}
	for sig := range dismissed {
		bundle.DismissedSigs = append(bundle.DismissedSigs, sig)
	}
	sort.Strings(bundle.DismissedSigs)
	return bundle
}

func bundleGapFromGap(g shared.CoverageGap) shared.CoverageBundleGap {
	wi := *g.WorkItem
	wi.Title = shared.ScrubCoverageText(wi.Title)
	wi.ProposedScope = shared.ScrubCoverageText(wi.ProposedScope)
	wi.ServiceName = shared.ScrubCoverageText(wi.ServiceName)
	wi.KindLabel = shared.ScrubCoverageText(wi.KindLabel)
	return shared.CoverageBundleGap{
		Signature:   firstNonEmpty(wi.Signature, g.Signature),
		Priority:    g.Priority,
		Source:      g.Source,
		Title:       shared.ScrubCoverageText(g.Title),
		Summary:     shared.ScrubCoverageText(g.Summary),
		Service:     g.Service,
		ServiceName: shared.ScrubCoverageText(g.ServiceName),
		Kind:        g.Kind,
		KindLabel:   shared.ScrubCoverageText(g.KindLabel),
		Field:       g.Field,
		WorkItem:    &wi,
	}
}
