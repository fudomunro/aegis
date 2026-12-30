package shared

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Data-coverage seam vocabulary (issue #453). Stdlib-only shapes and pure
// constructors, predicates, and scrubbing helpers shared across the durable
// coverage store and the admin surface. Distinct from connection maturity
// (connector code coverage), data ownership (per-kind user confirmation), and
// data hygiene (cleanliness on connected services).

// Coverage gap categories classify why data is missing and who resolves it.
const (
	// CoverageGapSetup is a configured service that needs auth, re-auth,
	// scopes, or configuration (e.g. an active shared OAuth connection with an
	// unconfigured sibling service). Resolved in the admin UI.
	CoverageGapSetup = "setup_gap"
	// CoverageGapCapture is an empty library kind, empty local import store,
	// unsynced source, or stale/missing copy freshness. Resolved in the admin UI.
	CoverageGapCapture = "capture_gap"
	// CoverageGapGrant is captured data that agent data grants deny or that
	// agents were recently denied from accessing. Resolved in the admin UI.
	CoverageGapGrant = "grant_gap"
	// CoverageGapOwnership is an unconfirmed kind in ownership.json. Resolved in
	// the admin UI.
	CoverageGapOwnership = "ownership_gap"
	// CoverageGapConnector is an unsupported declared kind or unpopulated
	// neutral-model field on a connected or imported service. Code work.
	CoverageGapConnector = "connector_gap"
	// CoverageGapSupport is a data source or kind the user reported having that
	// Aegis does not support yet. Code work.
	CoverageGapSupport = "support_gap"
)

// Coverage gap priorities order coverage work and prompting.
const (
	// CoveragePriorityP1 is an opportunity explicitly reported by the operator.
	CoveragePriorityP1 = "P1"
	// CoveragePriorityP2 is a gap on a currently connected, imported, or
	// configured source.
	CoveragePriorityP2 = "P2"
	// CoveragePriorityP3 is an empty/unconfirmed kind, grant gap, or unconfigured
	// catalog route.
	CoveragePriorityP3 = "P3"
)

// Coverage gap sources identify how a gap was observed.
const (
	CoverageSourceLiveState      = "live_state"
	CoverageSourceMaturityCatalog = "maturity_catalog"
	CoverageSourceUserCheckIn    = "user_checkin"
)

// Coverage gap lifecycle statuses.
const (
	CoverageStatusOpen      = "open"
	CoverageStatusDismissed = "dismissed"
	CoverageStatusWanted    = "wanted"
	CoverageStatusQueued    = "queued"
	CoverageStatusTicketed  = "ticketed"
	CoverageStatusResolved  = "resolved"
)

// Coverage work item kinds classify engineering work items for automated fix
// and build cycles.
const (
	CoverageWorkConnectorKind  = "connector-kind"
	CoverageWorkConnectorField = "connector-field"
	CoverageWorkNewConnector   = "new-connector"
	CoverageWorkLocalImport    = "local-import"
	CoverageWorkNewKind        = "new-kind"
)

// Coverage work item statuses.
const (
	CoverageWorkStatusProposed = "proposed"
	CoverageWorkStatusQueued   = "queued"
	CoverageWorkStatusTicketed = "ticketed"
)

// Coverage check-in parser identifiers.
const (
	CoverageParserDeclaredRegistry = "declared-registry"
	CoverageParserCustom           = "custom"
)

// Coverage check-in bounds keep stored history and request bodies bounded.
const (
	MaxCoverageCheckInResponseLen = 4000
	MaxCoverageGapIDs             = 100
	MaxCoverageTicketUpdates      = 200
)

// CoverageWorkItem is one scrubbed, generalized engineering proposal ready to
// become a GitHub issue in the public repository. Never carries raw user prose
// or personal identifiers.
type CoverageWorkItem struct {
	Signature     string   `json:"signature"`
	Title         string   `json:"title"`
	WorkKind      string   `json:"work_kind"`
	Service       string   `json:"service,omitempty"`
	ServiceName   string   `json:"service_name,omitempty"`
	Kind          string   `json:"kind,omitempty"`
	KindLabel     string   `json:"kind_label,omitempty"`
	Field         string   `json:"field,omitempty"`
	Transport     string   `json:"transport,omitempty"`
	ProposedScope string   `json:"proposed_scope,omitempty"`
	Acceptance    []string `json:"acceptance,omitempty"`
	Status        string   `json:"status,omitempty"`
	TicketNumber  int      `json:"ticket_number,omitempty"`
	TicketURL     string   `json:"ticket_url,omitempty"`
}

// CoverageGap is one detected missing piece of data capture, classified by
// category so callers know whether the operator can resolve it immediately
// (Action) or it requires Aegis code work (WorkItem).
type CoverageGap struct {
	ID           string            `json:"id"`
	Signature    string            `json:"signature"`
	Category     string            `json:"category"`
	Priority     string            `json:"priority"`
	Source       string            `json:"source"`
	Title        string            `json:"title"`
	Summary      string            `json:"summary,omitempty"`
	Service      string            `json:"service,omitempty"`
	ServiceName  string            `json:"service_name,omitempty"`
	Kind         string            `json:"kind,omitempty"`
	KindLabel    string            `json:"kind_label,omitempty"`
	Field        string            `json:"field,omitempty"`
	Status       string            `json:"status"`
	Action       *OwnershipAction  `json:"action,omitempty"`
	WorkItem     *CoverageWorkItem `json:"work_item,omitempty"`
	DetectedAt   time.Time         `json:"detected_at,omitempty"`
	TicketNumber int               `json:"ticket_number,omitempty"`
	TicketURL    string            `json:"ticket_url,omitempty"`
}

// KindCoverageSummary summarizes one library kind's live capture, grant, and
// ownership posture.
type KindCoverageSummary struct {
	ID               string   `json:"id"`
	Label            string   `json:"label"`
	Builtin          bool     `json:"builtin"`
	UserDefined      bool     `json:"user_defined,omitempty"`
	Confirmed        bool     `json:"confirmed"`
	ConfirmedAt      string   `json:"confirmed_at,omitempty"`
	Note             string   `json:"note,omitempty"`
	AgentAccess      string   `json:"agent_access"`
	SourceCount      int      `json:"source_count"`
	Capturing        bool     `json:"capturing"`
	Sources          []string `json:"sources,omitempty"`
	UnusedRouteCount int      `json:"unused_route_count"`
	GapCount         int      `json:"gap_count"`
}

// ServiceCoverageSummary summarizes one configured or connected service's live
// capture status and declared maturity gaps.
type ServiceCoverageSummary struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Status           string   `json:"status"`
	Connected        bool     `json:"connected"`
	Active           bool     `json:"active"`
	Kinds            []string `json:"kinds,omitempty"`
	UnsupportedKinds []string `json:"unsupported_kinds,omitempty"`
	MissingFields    []string `json:"missing_fields,omitempty"`
	GapCount         int      `json:"gap_count"`
	Transport        string   `json:"transport,omitempty"`
	Connection       string   `json:"connection,omitempty"`
}

// CoverageSummary rolls up coverage counts across kinds, services, and gaps.
type CoverageSummary struct {
	KindsTotal             int `json:"kinds_total"`
	KindsCapturing         int `json:"kinds_capturing"`
	KindsConfirmed         int `json:"kinds_confirmed"`
	ServicesConnected      int `json:"services_connected"`
	SetupGaps              int `json:"setup_gaps"`
	CaptureGaps            int `json:"capture_gaps"`
	GrantGaps              int `json:"grant_gaps"`
	OwnershipGaps          int `json:"ownership_gaps"`
	ConnectorGaps          int `json:"connector_gaps"`
	SupportGaps            int `json:"support_gaps"`
	OperatorActionableGaps int `json:"operator_actionable_gaps"`
	CodeWorkGaps           int `json:"code_work_gaps"`
	DismissedGaps          int `json:"dismissed_gaps"`
	QueuedWorkItems        int `json:"queued_work_items"`
	TicketedWorkItems      int `json:"ticketed_work_items"`
}

// CoverageAssessment is the full live data-coverage view returned by
// GET /v1/admin/coverage.
type CoverageAssessment struct {
	GeneratedAt   time.Time                `json:"generated_at"`
	Summary       CoverageSummary          `json:"summary"`
	LastCheckInAt *time.Time               `json:"last_checkin_at,omitempty"`
	NeedsCheckIn  bool                     `json:"needs_checkin"`
	Kinds         []KindCoverageSummary    `json:"kinds"`
	Services      []ServiceCoverageSummary `json:"services"`
	Gaps          []CoverageGap            `json:"gaps"`
}

// CoverageCheckInRequest is the body for POST /v1/admin/coverage/checkin.
type CoverageCheckInRequest struct {
	Complete      bool     `json:"complete,omitempty"`
	Response      string   `json:"response,omitempty"`
	WantGapIDs    []string `json:"want_gap_ids,omitempty"`
	DismissGapIDs []string `json:"dismiss_gap_ids,omitempty"`
	ConfirmKinds  []string `json:"confirm_kinds,omitempty"`
}

// CoverageCheckInRecord is one stored operator coverage check-in. Response is
// persisted only locally in coverage.json (0600) and never copied into a
// maintenance CoverageBundle or GitHub issue.
type CoverageCheckInRecord struct {
	ID             string    `json:"id"`
	At             time.Time `json:"at"`
	Complete       bool      `json:"complete"`
	Response       string    `json:"response,omitempty"`
	ParsedGapIDs   []string  `json:"parsed_gap_ids,omitempty"`
	Parser         string    `json:"parser,omitempty"`
	ConfirmedKinds []string  `json:"confirmed_kinds,omitempty"`
}

// CoverageCheckInResult is the response to POST /v1/admin/coverage/checkin.
type CoverageCheckInResult struct {
	CheckIn           CoverageCheckInRecord `json:"checkin"`
	Parser            string                `json:"parser"`
	CaptureNow        []CoverageGap         `json:"capture_now"`
	CodeOpportunities []CoverageGap         `json:"code_opportunities"`
	Dismissed         []CoverageGap         `json:"dismissed,omitempty"`
	UnmatchedMentions []string              `json:"unmatched_mentions,omitempty"`
	Assessment        CoverageAssessment    `json:"assessment"`
}

// CoverageGapState stores persisted per-gap operator preferences and ticket
// pointers inside coverage.json (0600).
type CoverageGapState struct {
	Source        string    `json:"source,omitempty"`
	Status        string    `json:"status,omitempty"`
	UpdatedAt     time.Time `json:"updated_at,omitempty"`
	Service       string    `json:"service,omitempty"`
	ServiceName   string    `json:"service_name,omitempty"`
	Kind          string    `json:"kind,omitempty"`
	KindLabel     string    `json:"kind_label,omitempty"`
	Field         string    `json:"field,omitempty"`
	WorkKind      string    `json:"work_kind,omitempty"`
	Title         string    `json:"title,omitempty"`
	Summary       string    `json:"summary,omitempty"`
	ProposedScope string    `json:"proposed_scope,omitempty"`
	TicketNumber  int       `json:"ticket_number,omitempty"`
	TicketURL     string    `json:"ticket_url,omitempty"`
}

// CoverageTicketUpdate records a GitHub issue created for a coverage gap.
type CoverageTicketUpdate struct {
	GapID        string `json:"gap_id,omitempty"`
	Signature    string `json:"signature,omitempty"`
	TicketNumber int    `json:"ticket_number"`
	TicketURL    string `json:"ticket_url"`
}

// CoverageBundleGap is one redacted, generalized code-coverage entry written
// to <data-dir>/maintenance/coverage-<UTC>.json for external tooling.
type CoverageBundleGap struct {
	Signature   string            `json:"signature"`
	Priority    string            `json:"priority"`
	Source      string            `json:"source"`
	Title       string            `json:"title"`
	Summary     string            `json:"summary,omitempty"`
	Service     string            `json:"service,omitempty"`
	ServiceName string            `json:"service_name,omitempty"`
	Kind        string            `json:"kind,omitempty"`
	KindLabel   string            `json:"kind_label,omitempty"`
	Field       string            `json:"field,omitempty"`
	WorkItem    *CoverageWorkItem `json:"work_item"`
}

// CoverageBundle is the self-contained, redacted coverage snapshot written to
// <data-dir>/maintenance/coverage-<UTC>.json. Contains zero tokens, zero raw
// user check-in prose, zero hostnames, and zero personal identifiers.
type CoverageBundle struct {
	CapturedAt      time.Time           `json:"captured_at"`
	Version         string              `json:"version,omitempty"`
	Commit          string              `json:"commit,omitempty"`
	Summary         CoverageSummary     `json:"summary"`
	LastCheckInAt   *time.Time          `json:"last_checkin_at,omitempty"`
	QueuedWorkItems []CoverageBundleGap `json:"queued_work_items"`
	CandidateGaps   []CoverageBundleGap `json:"candidate_gaps"`
	DismissedSigs   []string            `json:"dismissed_signatures,omitempty"`
}

var (
	coverageTokenRe       = regexp.MustCompile(`[^a-z0-9]+`)
	coverageEmailRe       = regexp.MustCompile(`[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}`)
	coverageBearerRe      = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[a-z0-9._\-+/=]{4,}`)
	coverageSecretKVRe    = regexp.MustCompile(`(?i)\b((?:access_)?token|api_?key|apikey|secret|signature|password|passwd)"?\s*[=:]\s*["']?[^\s"',;&]{2,}`)
	coverageOAuthTokRe    = regexp.MustCompile(`\b(?:ya29\.[a-z0-9._\-]+|sk-[a-zA-Z0-9_\-]{8,}|gh[pousr]_[a-zA-Z0-9_]{12,})\b`)
	coverageUnixHomeRe    = regexp.MustCompile(`(?i)(?:/Users/|/home/)[a-zA-Z0-9._\-]+(?:/[^\s"',;]*)?`)
	coverageTildePathRe   = regexp.MustCompile(`(?:^|\s)~/(?:[^\s"',;]+)`)
	coverageWinUserPathRe = regexp.MustCompile(`(?i)C:\\Users\\[^\s"',;]+`)
	coverageHeaderValRe   = regexp.MustCompile(`(?i)\b(tailscale-user-login|x-api-key)\s*[:=]\s*[^\s,;]+`)
)

// IsValidCoverageGapCategory reports whether cat is a recognized gap category.
func IsValidCoverageGapCategory(cat string) bool {
	switch cat {
	case CoverageGapSetup, CoverageGapCapture, CoverageGapGrant, CoverageGapOwnership,
		CoverageGapConnector, CoverageGapSupport:
		return true
	default:
		return false
	}
}

// IsOperatorActionableCategory reports whether a gap category is resolved by
// the operator in the admin UI rather than by Aegis code changes.
func IsOperatorActionableCategory(cat string) bool {
	switch cat {
	case CoverageGapSetup, CoverageGapCapture, CoverageGapGrant, CoverageGapOwnership:
		return true
	default:
		return false
	}
}

// IsCodeWorkCategory reports whether a gap category represents missing Aegis
// software support eligible for GitHub issues and automated fix cycles.
func IsCodeWorkCategory(cat string) bool {
	return cat == CoverageGapConnector || cat == CoverageGapSupport
}

// IsValidCoverageGapPriority reports whether p is a recognized priority token.
func IsValidCoverageGapPriority(p string) bool {
	switch p {
	case CoveragePriorityP1, CoveragePriorityP2, CoveragePriorityP3:
		return true
	default:
		return false
	}
}

// IsValidCoverageGapStatus reports whether s is a recognized gap status.
func IsValidCoverageGapStatus(s string) bool {
	switch s {
	case CoverageStatusOpen, CoverageStatusDismissed, CoverageStatusWanted,
		CoverageStatusQueued, CoverageStatusTicketed, CoverageStatusResolved:
		return true
	default:
		return false
	}
}

// IsValidCoverageWorkKind reports whether k is a recognized work item kind.
func IsValidCoverageWorkKind(k string) bool {
	switch k {
	case CoverageWorkConnectorKind, CoverageWorkConnectorField,
		CoverageWorkNewConnector, CoverageWorkLocalImport, CoverageWorkNewKind:
		return true
	default:
		return false
	}
}

// NormalizeCoverageToken normalizes a free-form label into a stable lowercase
// hyphenated identifier suitable for gap IDs and coverage signatures.
func NormalizeCoverageToken(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = coverageTokenRe.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}

// CoverageGapID builds a deterministic gap identifier from its parts.
func CoverageGapID(category, service, kind, field, extra string) string {
	parts := make([]string, 0, 5)
	for _, p := range []string{category, service, kind, field, extra} {
		n := NormalizeCoverageToken(p)
		if n != "" {
			parts = append(parts, n)
		}
	}
	if len(parts) == 0 {
		return "gap"
	}
	return strings.Join(parts, ":")
}

// CoverageSignature builds a stable GitHub issue dedup signature for a
// coverage work item: "coverage|<work_kind>|<service_or_domain>|<target>".
func CoverageSignature(workKind, serviceOrDomain, target string) string {
	wk := NormalizeCoverageToken(workKind)
	if wk == "" {
		wk = "coverage"
	}
	sd := NormalizeCoverageToken(serviceOrDomain)
	if sd == "" {
		sd = "general"
	}
	tgt := NormalizeCoverageToken(target)
	if tgt == "" {
		tgt = "support"
	}
	return "coverage|" + wk + "|" + sd + "|" + tgt
}

// ScrubCoverageText removes personal identifiers (emails, credentials, tokens,
// local filesystem paths, tailnet headers) and bounds length so coverage work
// items and maintenance bundles stay safe for public GitHub issues.
func ScrubCoverageText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = coverageEmailRe.ReplaceAllString(s, "user@example.com")
	s = coverageBearerRe.ReplaceAllString(s, "$1 REDACTED")
	s = coverageSecretKVRe.ReplaceAllString(s, "${1}=REDACTED")
	s = coverageOAuthTokRe.ReplaceAllString(s, "REDACTED")
	s = coverageHeaderValRe.ReplaceAllString(s, "$1:REDACTED")
	s = coverageUnixHomeRe.ReplaceAllString(s, "[local-path]")
	s = coverageWinUserPathRe.ReplaceAllString(s, "[local-path]")
	s = coverageTildePathRe.ReplaceAllString(s, " [local-path]")
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > 240 {
		s = string(runes[:240]) + "…"
	}
	return s
}

// ValidateCoverageCheckInRequest validates and trims an incoming check-in
// payload at the admin HTTP boundary.
func ValidateCoverageCheckInRequest(req CoverageCheckInRequest) (CoverageCheckInRequest, error) {
	req.Response = strings.TrimSpace(req.Response)
	if len([]rune(req.Response)) > MaxCoverageCheckInResponseLen {
		return CoverageCheckInRequest{}, fmt.Errorf("response exceeds maximum length of %d characters", MaxCoverageCheckInResponseLen)
	}
	if len(req.WantGapIDs) > MaxCoverageGapIDs || len(req.DismissGapIDs) > MaxCoverageGapIDs || len(req.ConfirmKinds) > MaxCoverageGapIDs {
		return CoverageCheckInRequest{}, fmt.Errorf("too many gap or kind IDs (max %d)", MaxCoverageGapIDs)
	}
	req.WantGapIDs = trimNonEmpty(req.WantGapIDs)
	req.DismissGapIDs = trimNonEmpty(req.DismissGapIDs)
	req.ConfirmKinds = trimNonEmpty(req.ConfirmKinds)
	return req, nil
}

func trimNonEmpty(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
