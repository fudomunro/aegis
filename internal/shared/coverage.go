package shared

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Data-coverage seam vocabulary (issue #453). Stdlib-only shapes and pure
// constructors, predicates, and scrubbing helpers shared across the durable
// coverage store and the admin surface.
//
// From the user's point of view, data ownership (ownership.go) and data
// coverage answer the same question ("where is my data?") toward the same
// long-term goal ("put my data in Aegis"). They differ in technical process:
// data ownership owns per-kind completeness and user confirmation ("I have
// all my …"); data coverage builds on ownership to assess missing capture
// across the instance and drive engineering work for data Aegis cannot yet
// capture.

// Coverage gap categories classify why data is missing and which process
// resolves it: operator capture in the admin UI vs Aegis engineering work.
const (
	// CoverageGapSetup is a configured service that needs auth, re-auth,
	// scopes, or configuration (e.g. an active shared OAuth connection with an
	// unconfigured sibling service). Resolved in the admin UI.
	CoverageGapSetup = "setup_gap"
	// CoverageGapCapture is a stale/missing copy freshness rollup, an empty
	// configured import store, or an active mail source with zero archived
	// rows. (Empty or unconfirmed kinds themselves live in OwnershipStatus.)
	CoverageGapCapture = "capture_gap"
	// CoverageGapGrant is captured data that agent data grants deny or that
	// agents were recently denied from accessing. Resolved in the admin UI.
	CoverageGapGrant = "grant_gap"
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

// Coverage access-method tokens describe how missing data can be found or
// exported without relying on free-form LLM parsing.
const (
	CoverageAccessOAuthAPI   = "oauth_api"
	CoverageAccessExportFile = "export_file"
	CoverageAccessLocalFiles = "local_files"
	CoverageAccessProtocol   = "protocol_feed"
	CoverageAccessManual     = "manual_export"
	CoverageAccessOther      = "other"
)

// Structured missing-item dispositions returned by check-in resolution.
const (
	CoverageDispositionCaptureNow   = "capture_now"
	CoverageDispositionNeedsSupport = "needs_support"
)

// Activity class tokens classify how changes in a library kind should be
// prioritized in a daily activity summary. Kinds declare their own class in
// internal/kinds so core and admin never switch on built-in kind IDs.
const (
	// ActivityClassCreation marks deliberate user creation (photos, documents,
	// calendar events, playlists, contacts, user-defined kinds).
	ActivityClassCreation = "active_creation"
	// ActivityClassCorrespondence marks person-to-person communication
	// (messages): sent/authored items are prioritized as active creation;
	// received items are treated as correspondence.
	ActivityClassCorrespondence = "correspondence"
	// ActivityClassPassive marks passively generated streams (locations visited,
	// songs played/saved, bank transactions).
	ActivityClassPassive = "passive"
)

// Activity item action tokens for concise daily summary hints.
const (
	ActivityActionCreated  = "created"
	ActivityActionUpdated  = "updated"
	ActivityActionSent     = "sent"
	ActivityActionReceived = "received"
	ActivityActionVisited  = "visited"
)

// Bounds for daily activity summaries.
const (
	MaxDailyActivityItemsPerGroup = 5
	MaxDailyActivityWindow        = 7 * 24 * time.Hour
)

// Coverage check-in bounds keep stored history and request bodies bounded.
const (
	MaxCoverageCheckInResponseLen = 4000
	MaxCoverageMissingItems       = 25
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
// (Action) or it requires Aegis code work (WorkItem). Per-kind completeness
// and "I have all my …" confirmation live in OwnershipStatus, not here.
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
	AccessMethod string            `json:"access_method,omitempty"`
	LocationHint string            `json:"location_hint,omitempty"`
	Action       *OwnershipAction  `json:"action,omitempty"`
	WorkItem     *CoverageWorkItem `json:"work_item,omitempty"`
	DetectedAt   time.Time         `json:"detected_at,omitempty"`
	TicketNumber int               `json:"ticket_number,omitempty"`
	TicketURL    string            `json:"ticket_url,omitempty"`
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

// CoverageSummary rolls up coverage counts across kinds (from data ownership),
// services, and gaps.
type CoverageSummary struct {
	KindsTotal             int `json:"kinds_total"`
	KindsCapturing         int `json:"kinds_capturing"`
	KindsConfirmed         int `json:"kinds_confirmed"`
	KindsUnconfirmed       int `json:"kinds_unconfirmed"`
	ServicesConnected      int `json:"services_connected"`
	SetupGaps              int `json:"setup_gaps"`
	CaptureGaps            int `json:"capture_gaps"`
	GrantGaps              int `json:"grant_gaps"`
	ConnectorGaps          int `json:"connector_gaps"`
	SupportGaps            int `json:"support_gaps"`
	OperatorActionableGaps int `json:"operator_actionable_gaps"`
	CodeWorkGaps           int `json:"code_work_gaps"`
	DismissedGaps          int `json:"dismissed_gaps"`
	QueuedWorkItems        int `json:"queued_work_items"`
	TicketedWorkItems      int `json:"ticketed_work_items"`
}

// CoverageOption is one declared choice exposed to the admin UI (data
// domains and access-method descriptions) so the UI renders generically
// without hardcoding kind or provider vocabulary.
type CoverageOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// CoverageMissingItem is one structured user requirement describing a piece of
// missing data and where it can be found, captured by the coverage check-in
// wizard without requiring an LLM to parse free-form prose.
type CoverageMissingItem struct {
	DataKind     string `json:"data_kind"`
	DataLabel    string `json:"data_label,omitempty"`
	SourceName   string `json:"source_name"`
	AccessMethod string `json:"access_method,omitempty"`
	LocationHint string `json:"location_hint,omitempty"`
}

// CoverageMatchedItem explains in plain English how one structured missing-data
// entry was resolved during a coverage check-in: immediately actionable in
// Aegis vs noted for future support.
type CoverageMatchedItem struct {
	Item        CoverageMissingItem `json:"item"`
	Disposition string              `json:"disposition"`
	Summary     string              `json:"summary"`
	GapIDs      []string            `json:"gap_ids,omitempty"`
	ServiceID   string              `json:"service_id,omitempty"`
	ServiceName string              `json:"service_name,omitempty"`
	Action      *OwnershipAction    `json:"action,omitempty"`
}

// DailyActivityItem is one concise, scrubbed item hint inside a daily summary
// (e.g. a photo filename/caption, document title, event title, or sent message
// subject). Never contains secrets and is never exported in maintenance bundles.
type DailyActivityItem struct {
	Label    string `json:"label"`
	Source   string `json:"source,omitempty"`
	At       string `json:"at,omitempty"`
	Authored bool   `json:"authored,omitempty"`
	Action   string `json:"action,omitempty"`
}

// DailyActivityGroup summarizes recently modified data for one library kind
// over the activity window (default 24h).
type DailyActivityGroup struct {
	Kind          string               `json:"kind"`
	KindLabel     string               `json:"kind_label"`
	ActivityClass string               `json:"activity_class"`
	AuthoredCount int                  `json:"authored_count,omitempty"`
	ReceivedCount int                  `json:"received_count,omitempty"`
	UpdatedCount  int                  `json:"updated_count,omitempty"`
	DeletedCount  int                  `json:"deleted_count,omitempty"`
	TotalCount    int                  `json:"total_count"`
	Summary       string               `json:"summary"`
	Sources       []string             `json:"sources,omitempty"`
	Items         []DailyActivityItem `json:"items,omitempty"`
}

// DailyActivityGap highlights a known blind spot affecting today's activity
// summary (e.g. expired auth, unreachable source, empty kind, grant off).
type DailyActivityGap struct {
	ID      string           `json:"id"`
	Kind    string           `json:"kind,omitempty"`
	Service string           `json:"service,omitempty"`
	Label   string           `json:"label"`
	Detail  string           `json:"detail,omitempty"`
	Action  *OwnershipAction `json:"action,omitempty"`
}

// DailyActivitySummary is the concise, prioritized summary of what Aegis
// observed in recently modified data over the window (default 24 hours),
// paired with known gaps so the operator can quickly tell if anything was missed.
type DailyActivitySummary struct {
	Window         string               `json:"window"`
	Since          time.Time            `json:"since"`
	Until          time.Time            `json:"until"`
	GeneratedAt    time.Time            `json:"generated_at"`
	Headline       string               `json:"headline"`
	ActiveCreation []DailyActivityGroup `json:"active_creation"`
	Passive        []DailyActivityGroup `json:"passive"`
	KnownGaps      []DailyActivityGap   `json:"known_gaps"`
	TotalModified  int                  `json:"total_modified"`
	SourcesChecked int                  `json:"sources_checked"`
}

// CoverageAssessment is the full live data-coverage view returned by
// GET /v1/admin/coverage. Kinds embeds OwnershipStatus directly so data
// ownership and data coverage share one per-kind completeness model.
type CoverageAssessment struct {
	GeneratedAt   time.Time                `json:"generated_at"`
	Summary       CoverageSummary          `json:"summary"`
	LastCheckInAt *time.Time               `json:"last_checkin_at,omitempty"`
	NeedsCheckIn  bool                     `json:"needs_checkin"`
	Kinds         []OwnershipStatus        `json:"kinds"`
	Services      []ServiceCoverageSummary `json:"services"`
	Gaps          []CoverageGap            `json:"gaps"`
	Domains       []CoverageOption         `json:"domains,omitempty"`
	AccessMethods []CoverageOption         `json:"access_methods,omitempty"`
	Activity      *DailyActivitySummary    `json:"activity,omitempty"`
}

// CoverageCheckInRequest is the body for POST /v1/admin/coverage/checkin.
type CoverageCheckInRequest struct {
	Complete        bool                  `json:"complete,omitempty"`
	SummaryAccurate bool                  `json:"summary_accurate,omitempty"`
	Response        string                `json:"response,omitempty"`
	MissingItems    []CoverageMissingItem `json:"missing_items,omitempty"`
	WantGapIDs      []string              `json:"want_gap_ids,omitempty"`
	DismissGapIDs   []string              `json:"dismiss_gap_ids,omitempty"`
	ConfirmKinds    []string              `json:"confirm_kinds,omitempty"`
}

// CoverageCheckInRecord is one stored operator coverage check-in. Response and
// MissingItems are persisted only locally in coverage.json (0600) and never
// copied into a maintenance CoverageBundle or GitHub issue. Confirmations are
// written directly into ownership.json so data ownership stays the single
// source of truth for "I have all my …".
type CoverageCheckInRecord struct {
	ID              string                `json:"id"`
	At              time.Time             `json:"at"`
	Complete        bool                  `json:"complete"`
	SummaryAccurate bool                  `json:"summary_accurate,omitempty"`
	Response        string                `json:"response,omitempty"`
	MissingItems    []CoverageMissingItem `json:"missing_items,omitempty"`
	ParsedGapIDs    []string              `json:"parsed_gap_ids,omitempty"`
	Parser          string                `json:"parser,omitempty"`
	ConfirmedKinds  []string              `json:"confirmed_kinds,omitempty"`
}

// CoverageCheckInResult is the response to POST /v1/admin/coverage/checkin.
type CoverageCheckInResult struct {
	CheckIn           CoverageCheckInRecord `json:"checkin"`
	Parser            string                `json:"parser"`
	CaptureNow        []CoverageGap         `json:"capture_now"`
	CodeOpportunities []CoverageGap         `json:"code_opportunities"`
	MatchedItems      []CoverageMatchedItem `json:"matched_items,omitempty"`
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
	AccessMethod  string    `json:"access_method,omitempty"`
	LocationHint  string    `json:"location_hint,omitempty"`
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
	case CoverageGapSetup, CoverageGapCapture, CoverageGapGrant,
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
	case CoverageGapSetup, CoverageGapCapture, CoverageGapGrant:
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

// IsValidCoverageAccessMethod reports whether m is a recognized access-method token.
func IsValidCoverageAccessMethod(m string) bool {
	switch strings.TrimSpace(strings.ToLower(m)) {
	case CoverageAccessOAuthAPI, CoverageAccessExportFile, CoverageAccessLocalFiles,
		CoverageAccessProtocol, CoverageAccessManual, CoverageAccessOther:
		return true
	default:
		return false
	}
}

// NormalizeCoverageAccessMethod maps an incoming access method to a known
// token, defaulting to CoverageAccessOther when empty or unrecognized.
func NormalizeCoverageAccessMethod(m string) string {
	v := strings.TrimSpace(strings.ToLower(m))
	if IsValidCoverageAccessMethod(v) {
		return v
	}
	return CoverageAccessOther
}

// CoverageAccessMethodLabel returns the plain-English label for an access method.
func CoverageAccessMethodLabel(m string) string {
	switch NormalizeCoverageAccessMethod(m) {
	case CoverageAccessOAuthAPI:
		return "Online service (API / login)"
	case CoverageAccessExportFile:
		return "Export file or backup download"
	case CoverageAccessLocalFiles:
		return "Local files or folder"
	case CoverageAccessProtocol:
		return "Standard protocol (mail, calendar, or feed)"
	case CoverageAccessManual:
		return "App with manual export"
	default:
		return "Other / not sure"
	}
}

// CoverageAccessMethodOptions returns the declared access-method choices
// rendered by the coverage check-in wizard without hardcoding copy in admin.html.
func CoverageAccessMethodOptions() []CoverageOption {
	return []CoverageOption{
		{ID: CoverageAccessOAuthAPI, Label: "Online service (API / login)", Description: "Cloud account Aegis could connect to directly"},
		{ID: CoverageAccessExportFile, Label: "Export file or backup download", Description: "Can download a ZIP, CSV, JSON, GPX, mbox, or similar export"},
		{ID: CoverageAccessLocalFiles, Label: "Local files or folder", Description: "Files stored on this computer or a local drive"},
		{ID: CoverageAccessProtocol, Label: "Standard protocol (mail, calendar, or feed)", Description: "Accessible through an open mail, calendar, contact, or feed protocol"},
		{ID: CoverageAccessManual, Label: "App with manual export", Description: "Desktop or mobile app where you periodically export your data"},
		{ID: CoverageAccessOther, Label: "Other / not sure", Description: "Another way to access or store this data"},
	}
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
	items, err := NormalizeCoverageMissingItems(req.MissingItems)
	if err != nil {
		return CoverageCheckInRequest{}, err
	}
	req.MissingItems = items
	req.WantGapIDs = trimNonEmpty(req.WantGapIDs)
	req.DismissGapIDs = trimNonEmpty(req.DismissGapIDs)
	req.ConfirmKinds = trimNonEmpty(req.ConfirmKinds)
	return req, nil
}

// NormalizeCoverageMissingItems trims, validates, and bounds structured
// missing-data entries submitted during a coverage check-in.
func NormalizeCoverageMissingItems(items []CoverageMissingItem) ([]CoverageMissingItem, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if len(items) > MaxCoverageMissingItems {
		return nil, fmt.Errorf("too many missing data items (max %d)", MaxCoverageMissingItems)
	}
	out := make([]CoverageMissingItem, 0, len(items))
	for _, raw := range items {
		item := CoverageMissingItem{
			DataKind:     strings.TrimSpace(raw.DataKind),
			DataLabel:    strings.TrimSpace(raw.DataLabel),
			SourceName:   strings.TrimSpace(raw.SourceName),
			AccessMethod: strings.TrimSpace(raw.AccessMethod),
			LocationHint: strings.TrimSpace(raw.LocationHint),
		}
		// Skip completely blank rows so an untouched optional form row does not error.
		if item.DataKind == "" && item.DataLabel == "" && item.SourceName == "" && item.LocationHint == "" {
			continue
		}
		if item.SourceName == "" && item.DataLabel == "" && (item.DataKind == "" || strings.EqualFold(item.DataKind, "other")) {
			return nil, fmt.Errorf("each missing data item needs a data kind, source name, or data label")
		}
		if len([]rune(item.SourceName)) > 160 || len([]rune(item.DataLabel)) > 120 || len([]rune(item.LocationHint)) > 500 || len([]rune(item.DataKind)) > 100 {
			return nil, fmt.Errorf("missing data item field exceeds maximum length")
		}
		if item.DataKind == "" {
			item.DataKind = "other"
		}
		item.AccessMethod = NormalizeCoverageAccessMethod(item.AccessMethod)
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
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

// NormalizeActivityClass normalizes a declared activity class token.
// Empty or unrecognized values return "".
func NormalizeActivityClass(cls string) string {
	switch strings.TrimSpace(strings.ToLower(cls)) {
	case ActivityClassCreation:
		return ActivityClassCreation
	case ActivityClassCorrespondence:
		return ActivityClassCorrespondence
	case ActivityClassPassive:
		return ActivityClassPassive
	default:
		return ""
	}
}

// ActivityClassRank orders activity classes in daily summaries: active creation
// first (0), correspondence next (1), and passive streams last (2).
func ActivityClassRank(cls string) int {
	switch NormalizeActivityClass(cls) {
	case ActivityClassCreation:
		return 0
	case ActivityClassCorrespondence:
		return 1
	default:
		return 2
	}
}

// ParseActivityWindow converts a query window token ("24h", "12h", "48h",
// "7d") into a bounded duration and canonical label. Defaults to 24h.
func ParseActivityWindow(raw string) (time.Duration, string, error) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" || s == "24h" || s == "1d" || s == "day" {
		return 24 * time.Hour, "24h", nil
	}
	if s == "12h" {
		return 12 * time.Hour, "12h", nil
	}
	if s == "48h" || s == "2d" {
		return 48 * time.Hour, "48h", nil
	}
	if s == "72h" || s == "3d" {
		return 72 * time.Hour, "72h", nil
	}
	if s == "7d" || s == "168h" {
		return MaxDailyActivityWindow, "7d", nil
	}
	return 0, "", fmt.Errorf("unsupported activity window %q (allowed: 12h, 24h, 48h, 72h, 7d)", raw)
}

// FormatActivityCount renders a natural English count phrase from a kind's
// declared ActivityLabel and optional verb, without switching on built-in kind
// IDs (e.g. 1 + "photos added" -> "1 photo added"; 2 + "playlists" + "updated"
// -> "2 playlists updated").
func FormatActivityCount(n int, label, verb string) string {
	lbl := strings.TrimSpace(label)
	if lbl == "" {
		lbl = "item"
	}
	suffix := ""
	for _, s := range []string{" played or saved", " added", " visited", " saved", " followed"} {
		if strings.HasSuffix(lbl, s) {
			lbl = strings.TrimSpace(strings.TrimSuffix(lbl, s))
			suffix = s
			break
		}
	}
	noun := lbl
	if n == 1 {
		noun = singularizeActivityNoun(lbl)
	}
	if suffix != "" {
		return fmt.Sprintf("%d %s%s", n, noun, suffix)
	}
	v := strings.TrimSpace(verb)
	if v != "" {
		return fmt.Sprintf("%d %s %s", n, noun, v)
	}
	return fmt.Sprintf("%d %s", n, noun)
}

func singularizeActivityNoun(noun string) string {
	parts := strings.Split(noun, " ")
	if len(parts) == 0 {
		return noun
	}
	last := parts[len(parts)-1]
	lower := strings.ToLower(last)
	switch {
	case strings.HasSuffix(lower, "ies") && len(last) > 3:
		parts[len(parts)-1] = last[:len(last)-3] + last[len(last)-3:len(last)-3] + "y"
		if last[len(last)-3] >= 'A' && last[len(last)-3] <= 'Z' {
			parts[len(parts)-1] = last[:len(last)-3] + "Y"
		}
	case strings.HasSuffix(lower, "s") && !strings.HasSuffix(lower, "ss") && len(last) > 1:
		parts[len(parts)-1] = last[:len(last)-1]
	}
	return strings.Join(parts, " ")
}
