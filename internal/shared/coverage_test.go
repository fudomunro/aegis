package shared

import (
	"strings"
	"testing"
)

func TestCoveragePredicates(t *testing.T) {
	if !IsValidCoverageGapCategory(CoverageGapSetup) || !IsValidCoverageGapCategory(CoverageGapSupport) ||
		IsValidCoverageGapCategory("ownership_gap") || IsValidCoverageGapCategory("other") {
		t.Fatal("IsValidCoverageGapCategory failed")
	}
	if !IsOperatorActionableCategory(CoverageGapSetup) || !IsOperatorActionableCategory(CoverageGapCapture) ||
		!IsOperatorActionableCategory(CoverageGapGrant) ||
		IsOperatorActionableCategory(CoverageGapConnector) || IsOperatorActionableCategory(CoverageGapSupport) {
		t.Fatal("IsOperatorActionableCategory failed")
	}
	if !IsCodeWorkCategory(CoverageGapConnector) || !IsCodeWorkCategory(CoverageGapSupport) ||
		IsCodeWorkCategory(CoverageGapSetup) || IsCodeWorkCategory(CoverageGapCapture) {
		t.Fatal("IsCodeWorkCategory failed")
	}
	if !IsValidCoverageGapPriority(CoveragePriorityP1) || IsValidCoverageGapPriority("P9") {
		t.Fatal("IsValidCoverageGapPriority failed")
	}
	if !IsValidCoverageGapStatus(CoverageStatusQueued) || IsValidCoverageGapStatus("bogus") {
		t.Fatal("IsValidCoverageGapStatus failed")
	}
	if !IsValidCoverageWorkKind(CoverageWorkConnectorField) || IsValidCoverageWorkKind("other") {
		t.Fatal("IsValidCoverageWorkKind failed")
	}
}

func TestCoverageGapIDAndSignature(t *testing.T) {
	id := CoverageGapID(CoverageGapConnector, "immich", "albums", "", "")
	if id != "connector-gap:immich:albums" {
		t.Fatalf("id = %q, want connector-gap:immich:albums", id)
	}
	if got := CoverageGapID("", "", "", "", ""); got != "gap" {
		t.Fatalf("empty id = %q, want gap", got)
	}
	sig := CoverageSignature(CoverageWorkConnectorKind, "immich", "albums")
	if sig != "coverage|connector-kind|immich|albums" {
		t.Fatalf("sig = %q, want coverage|connector-kind|immich|albums", sig)
	}
	if got := CoverageSignature("", "", ""); got != "coverage|coverage|general|support" {
		t.Fatalf("empty sig = %q", got)
	}
}

func TestScrubCoverageText(t *testing.T) {
	raw := "Missing my notes from alice@your-tailnet.ts.net using Bearer abcd1234 token=secret123 at /Users/alice/Documents/private.md and ~/Library/foo.db and C:\\Users\\alice\\file.txt and ghp_1234567890abcdef1234"
	got := ScrubCoverageText(raw)
	for _, leaked := range []string{"alice@your-tailnet.ts.net", "abcd1234", "secret123", "/Users/alice", "~/Library", "C:\\Users\\alice", "ghp_1234567890abcdef1234"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("ScrubCoverageText leaked %q in %q", leaked, got)
		}
	}
	if !strings.Contains(got, "user@example.com") || !strings.Contains(got, "[local-path]") || !strings.Contains(got, "REDACTED") {
		t.Fatalf("expected placeholders in %q", got)
	}
	if ScrubCoverageText("   ") != "" {
		t.Fatal("empty scrub should stay empty")
	}
	long := strings.Repeat("a", 300)
	scrubbedLong := ScrubCoverageText(long)
	if !strings.HasSuffix(scrubbedLong, "…") || len([]rune(scrubbedLong)) != 241 {
		t.Fatalf("long scrub len=%d", len([]rune(scrubbedLong)))
	}
}

func TestValidateCoverageCheckInRequest(t *testing.T) {
	req, err := ValidateCoverageCheckInRequest(CoverageCheckInRequest{
		Response:      "  missing notes  ",
		WantGapIDs:    []string{" a ", "", "a", "b "},
		DismissGapIDs: []string{" d "},
		ConfirmKinds:  []string{" messages ", "messages"},
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if req.Response != "missing notes" || len(req.WantGapIDs) != 2 || len(req.ConfirmKinds) != 1 || req.ConfirmKinds[0] != "messages" {
		t.Fatalf("unexpected normalized req: %+v", req)
	}

	tooLong := CoverageCheckInRequest{Response: strings.Repeat("x", MaxCoverageCheckInResponseLen+1)}
	if _, err := ValidateCoverageCheckInRequest(tooLong); err == nil {
		t.Fatal("expected error for overly long response")
	}
	tooMany := make([]string, MaxCoverageGapIDs+1)
	for i := range tooMany {
		tooMany[i] = "g"
	}
	if _, err := ValidateCoverageCheckInRequest(CoverageCheckInRequest{WantGapIDs: tooMany}); err == nil {
		t.Fatal("expected error for too many gap IDs")
	}

	// Structured missing items validation & normalization.
	reqWithItems, err := ValidateCoverageCheckInRequest(CoverageCheckInRequest{
		MissingItems: []CoverageMissingItem{
			{DataKind: " notes ", SourceName: " Apple Notes ", AccessMethod: "export_file", LocationHint: " Markdown folder "},
			{DataKind: "", DataLabel: "Voice memos", SourceName: "Phone app", AccessMethod: "unknown_mode"},
			{}, // blank row ignored
		},
	})
	if err != nil {
		t.Fatalf("unexpected missing items err: %v", err)
	}
	if len(reqWithItems.MissingItems) != 2 {
		t.Fatalf("expected 2 normalized missing items, got %+v", reqWithItems.MissingItems)
	}
	if reqWithItems.MissingItems[0].SourceName != "Apple Notes" || reqWithItems.MissingItems[0].AccessMethod != CoverageAccessExportFile {
		t.Fatalf("unexpected first item: %+v", reqWithItems.MissingItems[0])
	}
	if reqWithItems.MissingItems[1].DataKind != "other" || reqWithItems.MissingItems[1].AccessMethod != CoverageAccessOther {
		t.Fatalf("unexpected second item: %+v", reqWithItems.MissingItems[1])
	}
	if _, err := ValidateCoverageCheckInRequest(CoverageCheckInRequest{
		MissingItems: []CoverageMissingItem{{DataKind: "other"}},
	}); err == nil {
		t.Fatal("expected error when missing item has data_kind=other and neither source_name nor data_label")
	}
	if okKindOnly, err := ValidateCoverageCheckInRequest(CoverageCheckInRequest{
		MissingItems: []CoverageMissingItem{{DataKind: "contacts"}},
	}); err != nil || len(okKindOnly.MissingItems) != 1 {
		t.Fatalf("expected data_kind-only missing item to validate, got %+v err=%v", okKindOnly, err)
	}
	if !IsValidCoverageAccessMethod(CoverageAccessOAuthAPI) || IsValidCoverageAccessMethod("bogus") {
		t.Fatal("IsValidCoverageAccessMethod failed")
	}
	if len(CoverageAccessMethodOptions()) != 6 || CoverageAccessMethodLabel(CoverageAccessLocalFiles) == "" {
		t.Fatalf("unexpected access method options: %+v", CoverageAccessMethodOptions())
	}
}
