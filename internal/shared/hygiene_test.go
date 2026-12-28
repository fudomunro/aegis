package shared

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func sampleHygieneSpec() HygieneCheckSpec {
	return HygieneCheckSpec{
		ID:                  "duplicate-payees",
		Service:             "example-svc",
		Kind:                "records",
		Label:               "Duplicate payees",
		Description:         "Find payees with similar names.",
		CanApply:            true,
		DefaultEverySeconds: 86400,
		Rules: []HygieneRuleField{
			{Key: "include_transfer_payees", Label: "Include transfers", Type: HygieneRuleTypeBool, Default: false},
			{Key: "min_similarity", Label: "Minimum similarity", Type: HygieneRuleTypeInt, Default: 85},
			{Key: "prefix_filter", Label: "Prefix filter", Type: HygieneRuleTypeString, Default: ""},
			{Key: "ignore_names", Label: "Ignored names", Type: HygieneRuleTypeStringSlice, Default: []string{}},
		},
	}
}

func TestIsValidHygieneRuleType(t *testing.T) {
	for _, ok := range []string{HygieneRuleTypeBool, HygieneRuleTypeString, HygieneRuleTypeInt, HygieneRuleTypeStringSlice} {
		if !IsValidHygieneRuleType(ok) {
			t.Errorf("IsValidHygieneRuleType(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "float", "string[int]", "BOOL"} {
		if IsValidHygieneRuleType(bad) {
			t.Errorf("IsValidHygieneRuleType(%q) = true, want false", bad)
		}
	}
}

func TestIsValidHygieneStatus(t *testing.T) {
	for _, ok := range []string{
		HygieneStatusPending,
		HygieneStatusApplying,
		HygieneStatusApplied,
		HygieneStatusDismissed,
		HygieneStatusFailed,
	} {
		if !IsValidHygieneStatus(ok) {
			t.Errorf("IsValidHygieneStatus(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "open", "approved", "PENDING"} {
		if IsValidHygieneStatus(bad) {
			t.Errorf("IsValidHygieneStatus(%q) = true, want false", bad)
		}
	}
}

func TestCanTransitionHygieneStatus(t *testing.T) {
	cases := []struct {
		from, to string
		want     bool
	}{
		{HygieneStatusPending, HygieneStatusApplying, true},
		{HygieneStatusPending, HygieneStatusApplied, true},
		{HygieneStatusPending, HygieneStatusDismissed, true},
		{HygieneStatusPending, HygieneStatusFailed, true},
		{HygieneStatusApplying, HygieneStatusApplied, true},
		{HygieneStatusApplying, HygieneStatusFailed, true},
		{HygieneStatusApplying, HygieneStatusPending, true},
		{HygieneStatusFailed, HygieneStatusPending, true},
		{HygieneStatusFailed, HygieneStatusApplying, true},
		{HygieneStatusFailed, HygieneStatusDismissed, true},
		{HygieneStatusApplied, HygieneStatusPending, false},
		{HygieneStatusApplied, HygieneStatusDismissed, false},
		{HygieneStatusDismissed, HygieneStatusPending, false},
		{HygieneStatusDismissed, HygieneStatusApplied, false},
		{HygieneStatusPending, "unknown", false},
		{"unknown", HygieneStatusPending, false},
	}
	for _, tc := range cases {
		if got := CanTransitionHygieneStatus(tc.from, tc.to); got != tc.want {
			t.Errorf("CanTransitionHygieneStatus(%q, %q) = %v, want %v", tc.from, tc.to, got, tc.want)
		}
	}
}

func TestAsStringSlice(t *testing.T) {
	got, ok := AsStringSlice([]string{"a", "b"})
	if !ok || len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("[]string = %v, %v", got, ok)
	}
	// Mutating returned slice does not alias input.
	got[0] = "z"
	orig := []string{"x", "y"}
	got, ok = AsStringSlice(orig)
	if !ok || got[0] != "x" {
		t.Fatalf("copy failed: %v", got)
	}

	got, ok = AsStringSlice([]any{"one", "two"})
	if !ok || len(got) != 2 || got[1] != "two" {
		t.Fatalf("[]any strings = %v, %v", got, ok)
	}
	if _, ok := AsStringSlice([]any{"ok", 42}); ok {
		t.Fatal("mixed []any must fail")
	}
	if _, ok := AsStringSlice("not-a-slice"); ok {
		t.Fatal("string must fail")
	}
	if _, ok := AsStringSlice(nil); ok {
		t.Fatal("nil must fail")
	}
}

func TestCloneHygieneMap(t *testing.T) {
	if CloneHygieneMap(nil) != nil {
		t.Fatal("nil map must clone to nil")
	}
	orig := map[string]any{
		"flag":   true,
		"tags":   []string{"a", "b"},
		"nested": map[string]any{"k": "v"},
	}
	cp := CloneHygieneMap(orig)
	cp["flag"] = false
	cp["tags"].([]string)[0] = "changed"
	cp["nested"].(map[string]any)["k"] = "changed"
	cp["added"] = 1
	if orig["flag"] != true || orig["tags"].([]string)[0] != "a" || orig["nested"].(map[string]any)["k"] != "v" {
		t.Fatalf("clone mutated original: %+v", orig)
	}
	if _, exists := orig["added"]; exists {
		t.Fatal("clone leaked new key into original")
	}
}

func TestDefaultHygieneRules(t *testing.T) {
	spec := sampleHygieneSpec()
	got := DefaultHygieneRules(spec)
	if len(got) != 4 {
		t.Fatalf("got %d defaults, want 4: %+v", len(got), got)
	}
	if got["include_transfer_payees"] != false || got["min_similarity"] != 85 || got["prefix_filter"] != "" {
		t.Fatalf("unexpected defaults: %+v", got)
	}
	if sl, ok := got["ignore_names"].([]string); !ok || len(sl) != 0 {
		t.Fatalf("ignore_names default = %#v", got["ignore_names"])
	}
	if DefaultHygieneRules(HygieneCheckSpec{}) != nil {
		t.Fatal("empty spec should have nil defaults")
	}
}

func TestValidateHygieneCheckSpec(t *testing.T) {
	if err := ValidateHygieneCheckSpec(sampleHygieneSpec()); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}

	badCases := []struct {
		name string
		mod  func(*HygieneCheckSpec)
	}{
		{"empty id", func(s *HygieneCheckSpec) { s.ID = " " }},
		{"empty service", func(s *HygieneCheckSpec) { s.Service = "" }},
		{"empty kind", func(s *HygieneCheckSpec) { s.Kind = "" }},
		{"empty label", func(s *HygieneCheckSpec) { s.Label = "" }},
		{"negative cadence", func(s *HygieneCheckSpec) { s.DefaultEverySeconds = -1 }},
		{"empty rule key", func(s *HygieneCheckSpec) { s.Rules = []HygieneRuleField{{Key: "", Label: "X", Type: HygieneRuleTypeBool}} }},
		{"dup rule key", func(s *HygieneCheckSpec) {
			s.Rules = []HygieneRuleField{
				{Key: "k", Label: "A", Type: HygieneRuleTypeBool},
				{Key: "k", Label: "B", Type: HygieneRuleTypeBool},
			}
		}},
		{"empty rule label", func(s *HygieneCheckSpec) { s.Rules = []HygieneRuleField{{Key: "k", Label: "", Type: HygieneRuleTypeBool}} }},
		{"bad rule type", func(s *HygieneCheckSpec) { s.Rules = []HygieneRuleField{{Key: "k", Label: "K", Type: "float"}} }},
		{"bad default type", func(s *HygieneCheckSpec) { s.Rules = []HygieneRuleField{{Key: "k", Label: "K", Type: HygieneRuleTypeInt, Default: "nope"}} }},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			spec := sampleHygieneSpec()
			tc.mod(&spec)
			if err := ValidateHygieneCheckSpec(spec); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestValidateHygieneCadence(t *testing.T) {
	if err := ValidateHygieneCadence(0); err != nil {
		t.Fatalf("0 cadence (manual) rejected: %v", err)
	}
	if err := ValidateHygieneCadence(3600); err != nil {
		t.Fatalf("positive cadence rejected: %v", err)
	}
	if err := ValidateHygieneCadence(-5); err == nil {
		t.Fatal("negative cadence must be rejected")
	}
}

func TestValidateHygieneRules(t *testing.T) {
	spec := sampleHygieneSpec()

	// Empty input fills declared defaults.
	defs, err := ValidateHygieneRules(spec, nil)
	if err != nil {
		t.Fatalf("nil rules: %v", err)
	}
	if defs["min_similarity"] != 85 || defs["include_transfer_payees"] != false {
		t.Fatalf("defaults = %+v", defs)
	}

	// JSON-decoded numbers are float64 — accepted for int rules and normalized to int.
	var decoded map[string]any
	if err := json.Unmarshal([]byte(`{"include_transfer_payees":true,"min_similarity":92,"prefix_filter":"SQ","ignore_names":["Cash","ATM"]}`), &decoded); err != nil {
		t.Fatal(err)
	}
	got, err := ValidateHygieneRules(spec, decoded)
	if err != nil {
		t.Fatalf("valid rules rejected: %v", err)
	}
	if got["include_transfer_payees"] != true || got["min_similarity"] != 92 || got["prefix_filter"] != "SQ" {
		t.Fatalf("unexpected validated rules: %+v", got)
	}
	if sl, ok := got["ignore_names"].([]string); !ok || len(sl) != 2 || sl[0] != "Cash" {
		t.Fatalf("ignore_names = %#v", got["ignore_names"])
	}

	// Rejections.
	invalid := []struct {
		name  string
		rules map[string]any
	}{
		{"unknown key", map[string]any{"nope": true}},
		{"bool mismatch", map[string]any{"include_transfer_payees": "yes"}},
		{"string mismatch", map[string]any{"prefix_filter": 123}},
		{"int mismatch string", map[string]any{"min_similarity": "85"}},
		{"int fractional float64", map[string]any{"min_similarity": 85.5}},
		{"int NaN", map[string]any{"min_similarity": math.NaN()}},
		{"int Inf", map[string]any{"min_similarity": math.Inf(1)}},
		{"int json.Number bad", map[string]any{"min_similarity": json.Number("1.5")}},
		{"slice mismatch", map[string]any{"ignore_names": "Cash"}},
		{"slice bad element", map[string]any{"ignore_names": []any{"Cash", 7}}},
		{"null value", map[string]any{"prefix_filter": nil}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ValidateHygieneRules(spec, tc.rules); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	// json.Number integer is accepted.
	numGot, err := ValidateHygieneRules(spec, map[string]any{"min_similarity": json.Number("77")})
	if err != nil || numGot["min_similarity"] != 77 {
		t.Fatalf("json.Number int = %+v, %v", numGot, err)
	}

	// Spec with no rules accepts empty/nil and rejects unknown.
	emptySpec := HygieneCheckSpec{ID: "c", Service: "s", Kind: "k", Label: "C"}
	if out, err := ValidateHygieneRules(emptySpec, nil); err != nil || out != nil {
		t.Fatalf("empty spec nil rules = %+v, %v", out, err)
	}
	if _, err := ValidateHygieneRules(emptySpec, map[string]any{"x": 1}); err == nil {
		t.Fatal("empty spec must reject unknown keys")
	}
}

func TestValidateCleanupOpportunity(t *testing.T) {
	valid := CleanupOpportunity{
		ID:          "opp-1",
		Service:     "example-svc",
		Kind:        "records",
		CheckID:     "duplicate-payees",
		Fingerprint: "fp-1",
		Summary:     "Two similar payees",
		Status:      HygieneStatusPending,
		DetectedAt:  time.Now().UTC(),
	}
	if err := ValidateCleanupOpportunity(valid); err != nil {
		t.Fatalf("valid opportunity rejected: %v", err)
	}

	badCases := []struct {
		name string
		mod  func(*CleanupOpportunity)
	}{
		{"missing service", func(o *CleanupOpportunity) { o.Service = "" }},
		{"missing kind", func(o *CleanupOpportunity) { o.Kind = "" }},
		{"missing check_id", func(o *CleanupOpportunity) { o.CheckID = "" }},
		{"missing fingerprint", func(o *CleanupOpportunity) { o.Fingerprint = " " }},
		{"missing summary", func(o *CleanupOpportunity) { o.Summary = "" }},
		{"invalid status", func(o *CleanupOpportunity) { o.Status = "bogus" }},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			opp := valid
			tc.mod(&opp)
			if err := ValidateCleanupOpportunity(opp); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestHygieneShapes_JSONRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	opp := CleanupOpportunity{
		ID:          "opp-42",
		Service:     "example-svc",
		Kind:        "records",
		CheckID:     "duplicate-payees",
		Fingerprint: "abc123",
		Summary:     "Merge duplicate payees",
		Reason:      "normalized name match",
		Items: []HygieneItemRef{
			{ID: "p1", Label: "Blue Bottle", Detail: "12 uses", URL: "https://example.com/p1", Extra: map[string]any{"count": 12}},
		},
		ActionLabel:   "Merge into Blue Bottle Coffee",
		ActionPayload: map[string]any{"keeper_id": "p1", "merge_ids": []string{"p2"}},
		Status:        HygieneStatusPending,
		DetectedAt:    now,
		UpdatedAt:     now,
	}
	raw, err := json.Marshal(opp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, key := range []string{`"id":"opp-42"`, `"check_id":"duplicate-payees"`, `"fingerprint":"abc123"`, `"action_label":`, `"action_payload":`, `"detected_at":`} {
		if !strings.Contains(string(raw), key) {
			t.Errorf("JSON missing %s in %s", key, string(raw))
		}
	}
	var back CleanupOpportunity
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.ID != opp.ID || back.Fingerprint != opp.Fingerprint || len(back.Items) != 1 || back.ActionPayload["keeper_id"] != "p1" {
		t.Fatalf("round-trip mismatch: %+v", back)
	}
}

func TestHygieneOpportunityRevision(t *testing.T) {
	base := CleanupOpportunity{
		Service:       "example-svc",
		Kind:          "records",
		CheckID:       "duplicate-payees",
		Fingerprint:   "fp-ab",
		Summary:       "Duplicate payees",
		Reason:        "name match",
		Items:         []HygieneItemRef{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}},
		ActionLabel:   "Merge B into A",
		ActionPayload: map[string]any{"keeper_id": "a", "count": 1},
	}
	revA := HygieneOpportunityRevision(base)
	if len(revA) != 64 {
		t.Fatalf("revision length = %d, want 64", len(revA))
	}

	// JSON round-trip (int -> float64, nil -> empty) produces identical revision.
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	var decoded CleanupOpportunity
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := HygieneOpportunityRevision(decoded); got != revA {
		t.Fatalf("JSON round-trip revision drifted: %q vs %q", got, revA)
	}

	// nil vs empty items/payload produces identical revision.
	nilForm := CleanupOpportunity{Service: "s", Kind: "k", CheckID: "c", Fingerprint: "f", Summary: "sum"}
	emptyForm := CleanupOpportunity{
		Service: "s", Kind: "k", CheckID: "c", Fingerprint: "f", Summary: "sum",
		Items: []HygieneItemRef{}, ActionPayload: map[string]any{},
	}
	if HygieneOpportunityRevision(nilForm) != HygieneOpportunityRevision(emptyForm) {
		t.Fatal("nil vs empty items/payload must yield identical revision")
	}

	// Swapping the survivor (same fingerprint, different action payload/label) MUST change revision.
	swapped := base
	swapped.ActionLabel = "Merge A into B"
	swapped.ActionPayload = map[string]any{"keeper_id": "b", "count": 1}
	revB := HygieneOpportunityRevision(swapped)
	if revB == revA {
		t.Fatal("swapped survivor must produce a different revision")
	}

	// Changing only payload, only item order, or only summary MUST also change revision.
	payloadOnly := base
	payloadOnly.ActionPayload = map[string]any{"keeper_id": "b", "count": 1}
	if HygieneOpportunityRevision(payloadOnly) == revA {
		t.Fatal("payload-only change must change revision")
	}
	reordered := base
	reordered.Items = []HygieneItemRef{{ID: "b", Label: "B"}, {ID: "a", Label: "A"}}
	if HygieneOpportunityRevision(reordered) == revA {
		t.Fatal("item order change must change revision")
	}

	// Nested typed structs (declaration-ordered fields) normalize identically
	// before and after JSON round-trip.
	type zA struct {
		Z string
		A string
	}
	type yX struct {
		Y int
		X int
	}
	typed := CleanupOpportunity{
		Service:     "example-svc",
		Kind:        "records",
		CheckID:     "duplicate-payees",
		Fingerprint: "fp-typed",
		Summary:     "Typed payload",
		Items: []HygieneItemRef{{
			ID:    "1",
			Label: "Item",
			Extra: map[string]any{"meta": zA{"mz", "ma"}, "num": 42},
		}},
		ActionLabel: "Apply typed fix",
		ActionPayload: map[string]any{
			"fix":    zA{"z", "a"},
			"nested": []yX{{Y: 2, X: 1}},
		},
	}
	revTyped := HygieneOpportunityRevision(typed)
	rawTyped, err := json.Marshal(typed)
	if err != nil {
		t.Fatal(err)
	}
	var decodedUseNum CleanupOpportunity
	if err := DecodeHygieneJSON(rawTyped, &decodedUseNum); err != nil {
		t.Fatal(err)
	}
	if got := HygieneOpportunityRevision(decodedUseNum); got != revTyped {
		t.Fatalf("typed payload UseNumber round-trip revision drifted: %q vs %q", got, revTyped)
	}
	var decodedPlain CleanupOpportunity
	if err := json.Unmarshal(rawTyped, &decodedPlain); err != nil {
		t.Fatal(err)
	}
	if got := HygieneOpportunityRevision(decodedPlain); got != revTyped {
		t.Fatalf("typed payload plain JSON round-trip revision drifted: %q vs %q", got, revTyped)
	}

	// 64-bit integers (>2^53) preserve exact precision through UseNumber decoding
	// so distinct values beyond float64 mantissa hash differently.
	typedBig := typed
	typedBig.ActionPayload = map[string]any{
		"fix":       zA{"z", "a"},
		"nested":    []yX{{Y: 2, X: 1}},
		"preciseID": int64(9007199254740993),
	}
	revBig := HygieneOpportunityRevision(typedBig)
	rawBig, err := json.Marshal(typedBig)
	if err != nil {
		t.Fatal(err)
	}
	var decodedBig CleanupOpportunity
	if err := DecodeHygieneJSON(rawBig, &decodedBig); err != nil {
		t.Fatal(err)
	}
	if got := HygieneOpportunityRevision(decodedBig); got != revBig {
		t.Fatalf("64-bit UseNumber round-trip revision drifted: %q vs %q", got, revBig)
	}
	typedBigPlusOne := typed
	typedBigPlusOne.ActionPayload = map[string]any{
		"fix":       zA{"z", "a"},
		"nested":    []yX{{Y: 2, X: 1}},
		"preciseID": int64(9007199254740992),
	}
	if HygieneOpportunityRevision(typedBigPlusOne) == revBig {
		t.Fatal("64-bit precision loss: 9007199254740993 and 9007199254740992 hashed identically")
	}
	// DecodeHygieneJSON preserves json.Number directly.
	var m map[string]any
	if err := DecodeHygieneJSON([]byte(`{"n":9007199254740993}`), &m); err != nil {
		t.Fatal(err)
	}
	if n, ok := m["n"].(json.Number); !ok || n.String() != "9007199254740993" {
		t.Fatalf("DecodeHygieneJSON precision = %#v", m["n"])
	}
}

func TestHygieneRetryAfterAndErrors(t *testing.T) {
	inner := errors.New("429 too many requests")
	ra := &HygieneRetryAfter{Err: inner, After: 45 * time.Second}
	if ra.Error() != "429 too many requests" || !errors.Is(ra, inner) || ra.After != 45*time.Second {
		t.Fatalf("HygieneRetryAfter = %+v", ra)
	}
	var nilRA *HygieneRetryAfter
	if nilRA.Error() != "hygiene retry" || nilRA.Unwrap() != nil {
		t.Fatalf("nil HygieneRetryAfter = %q %v", nilRA.Error(), nilRA.Unwrap())
	}
	if !errors.Is(ErrHygieneAlreadyApplied, ErrHygieneAlreadyApplied) {
		t.Fatal("ErrHygieneAlreadyApplied must match itself")
	}
	if !errors.Is(ErrHygieneConfig, ErrHygieneConfig) {
		t.Fatal("ErrHygieneConfig must match itself")
	}
}

func TestHygieneApplyCursorContext(t *testing.T) {
	ctx := context.Background()
	if got := HygieneApplyCursor(ctx); got != "" {
		t.Fatalf("empty ctx cursor = %q", got)
	}
	var nilCtx context.Context
	if got := HygieneApplyCursor(nilCtx); got != "" {
		t.Fatalf("nil ctx cursor = %q", got)
	}
	if got := HygieneApplyCursor(WithHygieneApplyCursor(ctx, "   ")); got != "" {
		t.Fatalf("blank cursor = %q", got)
	}
	ctx = WithHygieneApplyCursor(ctx, "  page-2  ")
	if got := HygieneApplyCursor(ctx); got != "page-2" {
		t.Fatalf("cursor = %q, want page-2", got)
	}
}

func TestHygieneCanonicalDisplayNameContext(t *testing.T) {
	ctx := context.Background()
	if got := HygieneCanonicalDisplayName(ctx); got != "" {
		t.Fatalf("empty ctx name = %q", got)
	}
	var nilCtx context.Context
	if got := HygieneCanonicalDisplayName(nilCtx); got != "" {
		t.Fatalf("nil ctx name = %q", got)
	}
	if got := HygieneCanonicalDisplayName(WithHygieneCanonicalDisplayName(ctx, "   ")); got != "" {
		t.Fatalf("blank name = %q", got)
	}
	ctx = WithHygieneCanonicalDisplayName(ctx, "  Blue Bottle Coffee  ")
	if got := HygieneCanonicalDisplayName(ctx); got != "Blue Bottle Coffee" {
		t.Fatalf("name = %q, want Blue Bottle Coffee", got)
	}
}

func TestHygieneOpportunityCanonicalNames(t *testing.T) {
	opp := CleanupOpportunity{
		Items: []HygieneItemRef{
			{ID: "d1", Label: "Duplicate", Extra: map[string]any{HygieneCanonicalRoleKey: "duplicate"}},
			{ID: "c1", Label: "Original Name", Extra: map[string]any{HygieneCanonicalRoleKey: HygieneCanonicalRoleValue}},
		},
		ActionPayload: map[string]any{
			"canonical_name": "Fallback Name",
		},
	}
	def, custom := HygieneOpportunityCanonicalNames(opp)
	if def != "Original Name" || custom != "" {
		t.Fatalf("without override = (%q, %q), want (Original Name, \"\")", def, custom)
	}

	// Custom override in action_payload is returned alongside original default name.
	opp.ActionPayload[HygieneCanonicalDisplayNameKey] = "  Clean Name  "
	def, custom = HygieneOpportunityCanonicalNames(opp)
	if def != "Original Name" || custom != "Clean Name" {
		t.Fatalf("with override = (%q, %q), want (Original Name, Clean Name)", def, custom)
	}

	// Falls back to canonical_name in payload when no canonical-role item exists.
	opp2 := CleanupOpportunity{
		ActionPayload: map[string]any{"canonical_name": "Payload Default"},
	}
	def, custom = HygieneOpportunityCanonicalNames(opp2)
	if def != "Payload Default" || custom != "" {
		t.Fatalf("payload fallback = (%q, %q)", def, custom)
	}

	// When only canonical_display_name exists, default falls back to it.
	opp3 := CleanupOpportunity{
		ActionPayload: map[string]any{HygieneCanonicalDisplayNameKey: "Only Custom"},
	}
	def, custom = HygieneOpportunityCanonicalNames(opp3)
	if def != "Only Custom" || custom != "Only Custom" {
		t.Fatalf("custom-only fallback = (%q, %q)", def, custom)
	}
}

func TestHygieneApplyResult_MultiStepAndAlreadyAppliedJSON(t *testing.T) {
	res := HygieneApplyResult{
		Applied:        true,
		Done:           false,
		NextCursor:     "cur-2",
		RetryAfter:     5 * time.Second,
		AlreadyApplied: true,
		ModifiedIDs:    []string{"m1"},
		Message:        "step done",
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["next_cursor"] != "cur-2" || decoded["already_applied"] != true || decoded["done"] != false {
		t.Fatalf("decoded = %+v", decoded)
	}
	if _, exists := decoded["RetryAfter"]; exists {
		t.Fatal("RetryAfter must not be serialized")
	}
}
