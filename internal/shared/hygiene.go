package shared

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Data-hygiene seam vocabulary (issue #433). Stdlib-only shapes and pure
// constructors/predicates shared across connectors, the durable store, and
// the admin surface. No state, no I/O, no Host, and no provider paths.

// HygieneKindScope is the fallback sync-job kind token when a hygiene check or
// cleanup opportunity does not specify a library kind. It is engine vocabulary,
// never a built-in library kind.
const HygieneKindScope = "hygiene"

var (
	// ErrHygieneAlreadyApplied is returned by ApplyHygiene when the targeted
	// upstream item was already deleted or merged before execution (for
	// example, after a restart or manual cleanup). Callers treat it as an
	// idempotent success.
	ErrHygieneAlreadyApplied = errors.New("cleanup already applied upstream")

	// ErrHygieneConfig is returned when a hygiene check or cleanup opportunity
	// is misconfigured in a way retrying cannot resolve.
	ErrHygieneConfig = errors.New("hygiene check misconfigured")
)

// HygieneRetryAfter wraps a retryable hygiene failure with a suggested backoff
// (for example, an upstream HTTP 429 Retry-After header). Connectors sit below
// internal/syncjobs, so they surface rate-limit pacing through this shared error
// type; the sync runners convert it to a retry delay.
type HygieneRetryAfter struct {
	Err   error
	After time.Duration
}

func (e *HygieneRetryAfter) Error() string {
	if e == nil || e.Err == nil {
		return "hygiene retry"
	}
	return e.Err.Error()
}

func (e *HygieneRetryAfter) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

type hygieneApplyCursorKey struct{}
type hygieneCanonicalDisplayNameKey struct{}

// HygieneCanonicalDisplayNameKey is the generic action_payload key used when an
// admin supplies a custom clean display name for the surviving item during
// cleanup approval. HygieneCanonicalRoleKey and HygieneCanonicalRoleValue mark
// the proposed surviving canonical item inside CleanupOpportunity.Items[].Extra.
const (
	HygieneCanonicalDisplayNameKey = "canonical_display_name"
	HygieneCanonicalRoleKey         = "role"
	HygieneCanonicalRoleValue       = "canonical"
)

// MaxHygieneCanonicalNameLen bounds admin-supplied canonical display names.
const MaxHygieneCanonicalNameLen = 200

// WithHygieneApplyCursor attaches the durable sub-step continuation cursor to
// ctx for a chained ApplyHygiene or DryRunHygiene call without mutating the
// reviewed opportunity's ActionPayload or revision.
func WithHygieneApplyCursor(ctx context.Context, cursor string) context.Context {
	cursor = strings.TrimSpace(cursor)
	if cursor == "" {
		return ctx
	}
	return context.WithValue(ctx, hygieneApplyCursorKey{}, cursor)
}

// HygieneApplyCursor extracts the sub-step continuation cursor from ctx, or ""
// when this is the first step.
func HygieneApplyCursor(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	s, _ := ctx.Value(hygieneApplyCursorKey{}).(string)
	return s
}

// WithHygieneCanonicalDisplayName attaches an admin-supplied canonical display
// name override to ctx for in-memory dry-run previews without mutating the
// stored opportunity.
func WithHygieneCanonicalDisplayName(ctx context.Context, name string) context.Context {
	name = strings.TrimSpace(name)
	if name == "" {
		return ctx
	}
	return context.WithValue(ctx, hygieneCanonicalDisplayNameKey{}, name)
}

// HygieneCanonicalDisplayName extracts an admin-supplied canonical display name
// override from ctx, or "" when none was provided.
func HygieneCanonicalDisplayName(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	s, _ := ctx.Value(hygieneCanonicalDisplayNameKey{}).(string)
	return s
}

// HygieneOpportunityCanonicalNames returns the default surviving item display
// name and any custom canonical display name override currently recorded on opp.
func HygieneOpportunityCanonicalNames(opp CleanupOpportunity) (defaultName, customName string) {
	if opp.ActionPayload != nil {
		if s, ok := opp.ActionPayload[HygieneCanonicalDisplayNameKey].(string); ok {
			customName = strings.TrimSpace(s)
		}
		if s, ok := opp.ActionPayload["canonical_name"].(string); ok {
			defaultName = strings.TrimSpace(s)
		}
	}
	for _, item := range opp.Items {
		if item.Extra == nil {
			continue
		}
		if role, _ := item.Extra[HygieneCanonicalRoleKey].(string); role == HygieneCanonicalRoleValue {
			if lbl := strings.TrimSpace(item.Label); lbl != "" {
				defaultName = lbl
				break
			}
		}
	}
	if defaultName == "" {
		defaultName = customName
	}
	return defaultName, customName
}

// Hygiene rule input field types.
const (
	HygieneRuleTypeBool        = "bool"
	HygieneRuleTypeString      = "string"
	HygieneRuleTypeInt         = "int"
	HygieneRuleTypeStringSlice = "string[]"
)

// Cleanup opportunity lifecycle statuses.
const (
	HygieneStatusPending   = "pending"
	HygieneStatusApplying  = "applying"
	HygieneStatusApplied   = "applied"
	HygieneStatusDismissed = "dismissed"
	HygieneStatusFailed    = "failed"
)

// HygieneRuleField declares one configurable rule input on a hygiene check.
// The admin UI renders controls generically from these declarations without
// restating provider-specific copy in HTML.
type HygieneRuleField struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Type        string `json:"type"`
	Default     any    `json:"default,omitempty"`
	Placeholder string `json:"placeholder,omitempty"`
}

// HygieneCheckSpec is a connector-owned declaration of one data-hygiene check.
type HygieneCheckSpec struct {
	ID                     string             `json:"id"`
	Service                string             `json:"service"`
	Kind                   string             `json:"kind"`
	Label                  string             `json:"label"`
	Description            string             `json:"description,omitempty"`
	CanApply               bool               `json:"can_apply"`
	// Effect declares the upstream effect of applying this check ("write",
	// "delete", or "write_delete"). Empty defaults to "delete" when CanApply
	// is true and "read" when CanApply is false.
	Effect                 string             `json:"effect,omitempty"`
	SupportsCanonicalRename bool              `json:"supports_canonical_rename,omitempty"`
	Rules                  []HygieneRuleField `json:"rules,omitempty"`
	DefaultEverySeconds    int                `json:"default_every_seconds,omitempty"`
}

// HygieneCheckConfig is the persisted per-(service, check_id) configuration.
type HygieneCheckConfig struct {
	Service      string         `json:"service"`
	CheckID      string         `json:"check_id"`
	Enabled      bool           `json:"enabled"`
	Rules        map[string]any `json:"rules,omitempty"`
	EverySeconds int            `json:"every_seconds,omitempty"`
	LastRunAt    time.Time      `json:"last_run_at,omitempty"`
	LastError    string         `json:"last_error,omitempty"`
	LastJobID    string         `json:"last_job_id,omitempty"`
	CreatedAt    time.Time      `json:"created_at,omitempty"`
	UpdatedAt    time.Time      `json:"updated_at,omitempty"`
}

// HygieneItemRef identifies one service-local item involved in a cleanup
// opportunity. Extra carries non-secret display metadata only.
type HygieneItemRef struct {
	ID     string         `json:"id"`
	Label  string         `json:"label"`
	Detail string         `json:"detail,omitempty"`
	URL    string         `json:"url,omitempty"`
	Extra  map[string]any `json:"extra,omitempty"`
}

// CleanupOpportunity is one candidate fix generated by running an enabled
// hygiene check and stored durably until an admin approves or dismisses it.
// Fingerprint stays stable across re-runs for dismissal history; Revision
// changes whenever the reviewed/executable proposal changes and must match on
// approval.
type CleanupOpportunity struct {
	ID            string           `json:"id"`
	Service       string           `json:"service"`
	Kind          string           `json:"kind"`
	CheckID       string           `json:"check_id"`
	Fingerprint   string           `json:"fingerprint"`
	Revision      string           `json:"revision"`
	Summary       string           `json:"summary"`
	Reason        string           `json:"reason,omitempty"`
	Items         []HygieneItemRef `json:"items,omitempty"`
	ActionLabel   string           `json:"action_label,omitempty"`
	ActionPayload map[string]any   `json:"action_payload,omitempty"`
	Status        string           `json:"status"`
	Error         string           `json:"error,omitempty"`
	DetectedAt    time.Time        `json:"detected_at"`
	ResolvedAt    time.Time        `json:"resolved_at,omitempty"`
	UpdatedAt     time.Time        `json:"updated_at,omitempty"`
}

// HygieneApplyResult reports the outcome of applying an approved cleanup
// opportunity upstream.
type HygieneApplyResult struct {
	Applied     bool           `json:"applied"`
	Message     string         `json:"message,omitempty"`
	ModifiedIDs []string       `json:"modified_ids,omitempty"`
	Extra       map[string]any `json:"extra,omitempty"`
	// Effect reports the actual upstream mutation effect performed ("read",
	// "write", "delete", or "write_delete"). Empty lets the sync runner infer it
	// from mutation counters or the check's declared effect.
	Effect string `json:"effect,omitempty"`
	// Standardized bounded mutation counters (no raw payloads).
	Created int `json:"created,omitempty"`
	Updated int `json:"updated,omitempty"`
	Deleted int `json:"deleted,omitempty"`
	Skipped int `json:"skipped,omitempty"`
	Failed  int `json:"failed,omitempty"`
	Merged  int `json:"merged,omitempty"`
	Renamed int `json:"renamed,omitempty"`
	// Done reports whether a multi-step apply completed. When false and
	// NextCursor is non-empty, the sync runner chains another leased step.
	// Zero value with empty NextCursor is treated as done for single-shot
	// connectors.
	Done bool `json:"done"`
	// NextCursor carries durable continuation state for bounded multi-step
	// apply operations.
	NextCursor string `json:"next_cursor,omitempty"`
	// RetryAfter asks the sync runner to pace the next chained step when the
	// upstream provider enforces a rate-limit window. Runner contract only —
	// never serialized.
	RetryAfter time.Duration `json:"-"`
	// AlreadyApplied marks an idempotent success where the target upstream
	// items were already deleted or merged before this step ran.
	AlreadyApplied bool `json:"already_applied,omitempty"`
}

// DefaultHygieneEffect returns the declared upstream apply effect for spec,
// defaulting to "delete" for apply-capable checks and "read" otherwise.
func DefaultHygieneEffect(spec HygieneCheckSpec) string {
	if !spec.CanApply {
		return SyncEffectRead
	}
	if eff := strings.ToLower(strings.TrimSpace(spec.Effect)); IsValidSyncEffect(eff) && eff != SyncEffectRead {
		return eff
	}
	return SyncEffectDelete
}

// IsValidHygieneRuleType reports whether t is a supported rule field type.
func IsValidHygieneRuleType(t string) bool {
	switch t {
	case HygieneRuleTypeBool, HygieneRuleTypeString, HygieneRuleTypeInt, HygieneRuleTypeStringSlice:
		return true
	default:
		return false
	}
}

// IsValidHygieneStatus reports whether s is a valid cleanup opportunity status.
func IsValidHygieneStatus(s string) bool {
	switch s {
	case HygieneStatusPending, HygieneStatusApplying, HygieneStatusApplied, HygieneStatusDismissed, HygieneStatusFailed:
		return true
	default:
		return false
	}
}

// CanTransitionHygieneStatus reports whether an opportunity may transition
// from one status to another.
func CanTransitionHygieneStatus(from, to string) bool {
	if !IsValidHygieneStatus(from) || !IsValidHygieneStatus(to) {
		return false
	}
	switch from {
	case HygieneStatusPending:
		return to == HygieneStatusApplying || to == HygieneStatusApplied || to == HygieneStatusDismissed || to == HygieneStatusFailed
	case HygieneStatusApplying:
		return to == HygieneStatusPending || to == HygieneStatusApplied || to == HygieneStatusFailed
	case HygieneStatusFailed:
		return to == HygieneStatusPending || to == HygieneStatusApplying || to == HygieneStatusApplied || to == HygieneStatusDismissed
	default:
		// applied and dismissed are terminal states.
		return false
	}
}

// AsStringSlice coerces a decoded string list ([]string or []any of strings)
// into a []string.
func AsStringSlice(v any) ([]string, bool) {
	switch s := v.(type) {
	case []string:
		out := make([]string, len(s))
		copy(out, s)
		return out, true
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			str, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, str)
		}
		return out, true
	default:
		return nil, false
	}
}

// CloneHygieneMap returns a shallow-cloned copy of m (recursing into nested
// maps and string slices) so callers cannot alias each other's rule or
// payload maps.
func CloneHygieneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneHygieneValue(v)
	}
	return out
}

func cloneHygieneValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return CloneHygieneMap(val)
	case []string:
		cp := make([]string, len(val))
		copy(cp, val)
		return cp
	case []any:
		cp := make([]any, len(val))
		for i, item := range val {
			cp[i] = cloneHygieneValue(item)
		}
		return cp
	default:
		return v
	}
}

// DefaultHygieneRules returns the declared default rule values for spec, or
// nil when no rule declares a default.
func DefaultHygieneRules(spec HygieneCheckSpec) map[string]any {
	var out map[string]any
	for _, f := range spec.Rules {
		if f.Default == nil || strings.TrimSpace(f.Key) == "" {
			continue
		}
		coerced, err := coerceHygieneRuleValue(f, f.Default)
		if err != nil {
			continue
		}
		if out == nil {
			out = make(map[string]any, len(spec.Rules))
		}
		out[f.Key] = coerced
	}
	return out
}

// ValidateHygieneCheckSpec verifies that a connector's declared check spec is
// well-formed and free of duplicate or invalid rule declarations.
func ValidateHygieneCheckSpec(spec HygieneCheckSpec) error {
	if strings.TrimSpace(spec.ID) == "" {
		return fmt.Errorf("hygiene check requires non-empty id")
	}
	if strings.TrimSpace(spec.Service) == "" {
		return fmt.Errorf("hygiene check %q requires non-empty service", spec.ID)
	}
	if strings.TrimSpace(spec.Kind) == "" {
		return fmt.Errorf("hygiene check %q requires non-empty kind", spec.ID)
	}
	if strings.TrimSpace(spec.Label) == "" {
		return fmt.Errorf("hygiene check %q requires non-empty label", spec.ID)
	}
	if spec.DefaultEverySeconds < 0 {
		return fmt.Errorf("hygiene check %q has negative default cadence", spec.ID)
	}
	if eff := strings.TrimSpace(spec.Effect); eff != "" {
		if !IsValidSyncEffect(eff) {
			return fmt.Errorf("hygiene check %q has unsupported effect %q", spec.ID, eff)
		}
		if spec.CanApply && NormalizeSyncEffect(eff) == SyncEffectRead {
			return fmt.Errorf("hygiene check %q cannot apply with read effect", spec.ID)
		}
		if !spec.CanApply && NormalizeSyncEffect(eff) != SyncEffectRead {
			return fmt.Errorf("hygiene check %q is read-only and cannot declare %q effect", spec.ID, eff)
		}
	}
	seen := make(map[string]bool, len(spec.Rules))
	for _, f := range spec.Rules {
		key := strings.TrimSpace(f.Key)
		if key == "" {
			return fmt.Errorf("hygiene check %q has rule with empty key", spec.ID)
		}
		if seen[key] {
			return fmt.Errorf("hygiene check %q declares duplicate rule key %q", spec.ID, key)
		}
		seen[key] = true
		if strings.TrimSpace(f.Label) == "" {
			return fmt.Errorf("hygiene check %q rule %q requires non-empty label", spec.ID, key)
		}
		if !IsValidHygieneRuleType(f.Type) {
			return fmt.Errorf("hygiene check %q rule %q has unsupported type %q", spec.ID, key, f.Type)
		}
		if f.Default != nil {
			if _, err := coerceHygieneRuleValue(f, f.Default); err != nil {
				return fmt.Errorf("hygiene check %q rule %q default: %w", spec.ID, key, err)
			}
		}
	}
	return nil
}

// ValidateHygieneCadence validates a check's cadence in seconds. Zero means
// manual only; negative values are rejected.
func ValidateHygieneCadence(everySeconds int) error {
	if everySeconds < 0 {
		return fmt.Errorf("every_seconds must be zero or positive")
	}
	return nil
}

// ValidateHygieneRules validates and normalizes user-supplied rule values
// against the rule fields declared on spec. Unknown keys and type mismatches
// return an error; omitted declared fields with defaults receive those values.
func ValidateHygieneRules(spec HygieneCheckSpec, rules map[string]any) (map[string]any, error) {
	declared := make(map[string]HygieneRuleField, len(spec.Rules))
	for _, f := range spec.Rules {
		declared[f.Key] = f
	}
	for k := range rules {
		if _, ok := declared[k]; !ok {
			return nil, fmt.Errorf("unknown hygiene rule %q", k)
		}
	}
	var out map[string]any
	set := func(k string, v any) {
		if out == nil {
			out = make(map[string]any, len(spec.Rules))
		}
		out[k] = v
	}
	for _, f := range spec.Rules {
		if rules != nil {
			if raw, exists := rules[f.Key]; exists {
				coerced, err := coerceHygieneRuleValue(f, raw)
				if err != nil {
					return nil, fmt.Errorf("rule %q: %w", f.Key, err)
				}
				set(f.Key, coerced)
				continue
			}
		}
		if f.Default != nil {
			coerced, err := coerceHygieneRuleValue(f, f.Default)
			if err != nil {
				return nil, fmt.Errorf("rule %q default: %w", f.Key, err)
			}
			set(f.Key, coerced)
		}
	}
	return out, nil
}

// DecodeHygieneJSON decodes a JSON byte slice into dst while preserving
// numeric precision via json.Number (so 64-bit integers never round through
// float64 during revision normalization or SQLite scans).
func DecodeHygieneJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(dst)
}

// HygieneOpportunityRevision computes a deterministic SHA-256 hex digest over
// every reviewed and executable field of opp (service, kind, check_id,
// fingerprint, summary, reason, items, action_label, and action_payload).
// Both typed in-memory values (such as structs with declaration-ordered fields)
// and JSON-decoded maps are normalized through the same UseNumber JSON
// representation before hashing so immediate claims match stored rows.
func HygieneOpportunityRevision(opp CleanupOpportunity) string {
	items := opp.Items
	if items == nil {
		items = []HygieneItemRef{}
	}
	payload := opp.ActionPayload
	if payload == nil {
		payload = map[string]any{}
	}
	canon := struct {
		Service       string           `json:"service"`
		Kind          string           `json:"kind"`
		CheckID       string           `json:"check_id"`
		Fingerprint   string           `json:"fingerprint"`
		Summary       string           `json:"summary"`
		Reason        string           `json:"reason"`
		Items         []HygieneItemRef `json:"items"`
		ActionLabel   string           `json:"action_label"`
		ActionPayload map[string]any   `json:"action_payload"`
	}{
		Service:       strings.TrimSpace(opp.Service),
		Kind:          strings.TrimSpace(opp.Kind),
		CheckID:       strings.TrimSpace(opp.CheckID),
		Fingerprint:   strings.TrimSpace(opp.Fingerprint),
		Summary:       strings.TrimSpace(opp.Summary),
		Reason:        strings.TrimSpace(opp.Reason),
		Items:         items,
		ActionLabel:   strings.TrimSpace(opp.ActionLabel),
		ActionPayload: payload,
	}
	raw, err := json.Marshal(canon)
	if err != nil {
		raw = []byte(fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%#v\x00%#v",
			canon.Service, canon.Kind, canon.CheckID, canon.Fingerprint,
			canon.Summary, canon.Reason, canon.ActionLabel, canon.Items, canon.ActionPayload))
	} else {
		var normalized any
		if derr := DecodeHygieneJSON(raw, &normalized); derr == nil {
			if normBytes, merr := json.Marshal(normalized); merr == nil {
				raw = normBytes
			}
		}
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ValidateCleanupOpportunity verifies required identifying fields and status
// (when set) on a cleanup opportunity.
func ValidateCleanupOpportunity(opp CleanupOpportunity) error {
	if strings.TrimSpace(opp.Service) == "" {
		return fmt.Errorf("cleanup opportunity requires non-empty service")
	}
	if strings.TrimSpace(opp.Kind) == "" {
		return fmt.Errorf("cleanup opportunity requires non-empty kind")
	}
	if strings.TrimSpace(opp.CheckID) == "" {
		return fmt.Errorf("cleanup opportunity requires non-empty check_id")
	}
	if strings.TrimSpace(opp.Fingerprint) == "" {
		return fmt.Errorf("cleanup opportunity requires non-empty fingerprint")
	}
	if strings.TrimSpace(opp.Summary) == "" {
		return fmt.Errorf("cleanup opportunity requires non-empty summary")
	}
	if opp.Status != "" && !IsValidHygieneStatus(opp.Status) {
		return fmt.Errorf("cleanup opportunity has unsupported status %q", opp.Status)
	}
	return nil
}

func coerceHygieneRuleValue(field HygieneRuleField, raw any) (any, error) {
	if raw == nil {
		return nil, fmt.Errorf("expected %s, got null", field.Type)
	}
	switch field.Type {
	case HygieneRuleTypeBool:
		b, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("expected bool, got %T", raw)
		}
		return b, nil
	case HygieneRuleTypeString:
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("expected string, got %T", raw)
		}
		return s, nil
	case HygieneRuleTypeInt:
		n, ok := asStrictInt(raw)
		if !ok {
			return nil, fmt.Errorf("expected int, got %T", raw)
		}
		return n, nil
	case HygieneRuleTypeStringSlice:
		s, ok := AsStringSlice(raw)
		if !ok {
			return nil, fmt.Errorf("expected string[], got %T", raw)
		}
		return s, nil
	default:
		return nil, fmt.Errorf("unsupported rule type %q", field.Type)
	}
}

func asStrictInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int32:
		return int(n), true
	case int64:
		return int(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, false
		}
		return int(n), true
	case json.Number:
		iv, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return int(iv), true
	default:
		return 0, false
	}
}
