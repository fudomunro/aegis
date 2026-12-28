package connectors

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/fudomunro/aegis/internal/shared"
)

type stubBasicConnector struct{}

func (stubBasicConnector) Capabilities() shared.ServiceCapabilities        { return shared.ServiceCapabilities{} }
func (stubBasicConnector) SystemInstructions(string) string               { return "" }
func (stubBasicConnector) HandleProxy(http.ResponseWriter, *http.Request, string) {}

type stubHygieneConnector struct {
	specs []shared.HygieneCheckSpec
}

func (s stubHygieneConnector) Capabilities() shared.ServiceCapabilities        { return shared.ServiceCapabilities{} }
func (s stubHygieneConnector) SystemInstructions(string) string               { return "" }
func (s stubHygieneConnector) HandleProxy(http.ResponseWriter, *http.Request, string) {}

func (s stubHygieneConnector) HygieneChecks() []shared.HygieneCheckSpec { return s.specs }
func (s stubHygieneConnector) DetectHygiene(context.Context, string, map[string]any) ([]shared.CleanupOpportunity, error) {
	return nil, nil
}
func (s stubHygieneConnector) ApplyHygiene(context.Context, shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	return shared.HygieneApplyResult{}, ErrHygieneReadOnly
}

var (
	_ ServiceConnector = stubBasicConnector{}
	_ HygieneProvider  = stubHygieneConnector{}
)

func TestCollectHygieneChecks_DeterministicAndNormalized(t *testing.T) {
	reg := map[string]ServiceConnector{
		"plain":   stubBasicConnector{},
		"nilconn": nil,
		"zeta": stubHygieneConnector{
			specs: []shared.HygieneCheckSpec{
				{ID: "dup-b", Kind: "items", Label: "Dup B", CanApply: false},
				{ID: "dup-a", Service: "zeta", Kind: "items", Label: "Dup A", CanApply: true},
			},
		},
		"alpha": stubHygieneConnector{
			specs: []shared.HygieneCheckSpec{
				{ID: "dup-1", Service: "alpha", Kind: "items", Label: "Dup 1", CanApply: true},
			},
		},
	}

	got := CollectHygieneChecks(reg)
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3: %+v", len(got), got)
	}
	if got[0].Service != "alpha" || got[0].ID != "dup-1" {
		t.Fatalf("got[0] = %+v", got[0])
	}
	if got[1].Service != "zeta" || got[1].ID != "dup-a" {
		t.Fatalf("got[1] = %+v", got[1])
	}
	if got[2].Service != "zeta" || got[2].ID != "dup-b" {
		t.Fatalf("got[2] should inherit service key 'zeta': %+v", got[2])
	}

	if empty := CollectHygieneChecks(nil); empty == nil || len(empty) != 0 {
		t.Fatalf("nil registry = %#v, want non-nil empty slice", empty)
	}
}

func TestFindHygieneCheck(t *testing.T) {
	hp := stubHygieneConnector{
		specs: []shared.HygieneCheckSpec{
			{ID: "dup-payees", Kind: "transactions", Label: "Duplicate payees", CanApply: true},
		},
	}
	reg := map[string]ServiceConnector{
		"svc":   hp,
		"plain": stubBasicConnector{},
	}

	spec, gotHP, ok := FindHygieneCheck(reg, " svc ", "dup-payees")
	if !ok || gotHP == nil || spec.Service != "svc" || spec.ID != "dup-payees" {
		t.Fatalf("FindHygieneCheck hit = (%+v, %v, %v)", spec, gotHP, ok)
	}

	misses := []struct {
		svc, chk string
	}{
		{"", "dup-payees"},
		{"svc", ""},
		{"plain", "dup-payees"},
		{"missing", "dup-payees"},
		{"svc", "other"},
	}
	for _, tc := range misses {
		if _, _, ok := FindHygieneCheck(reg, tc.svc, tc.chk); ok {
			t.Errorf("FindHygieneCheck(%q, %q) = true, want false", tc.svc, tc.chk)
		}
	}
	if _, _, ok := FindHygieneCheck(nil, "svc", "dup-payees"); ok {
		t.Fatal("nil registry should miss")
	}
}

func TestValidateHygieneProviderSpecs(t *testing.T) {
	good := []shared.HygieneCheckSpec{
		{ID: "c1", Kind: "items", Label: "Check 1", CanApply: true},
		{ID: "c2", Service: "svc", Kind: "items", Label: "Check 2", CanApply: false},
	}
	if err := ValidateHygieneProviderSpecs("svc", good); err != nil {
		t.Fatalf("valid specs rejected: %v", err)
	}

	if err := ValidateHygieneProviderSpecs("", good); err == nil {
		t.Fatal("empty service id must fail")
	}
	if err := ValidateHygieneProviderSpecs("svc", []shared.HygieneCheckSpec{
		{ID: "c1", Service: "other", Kind: "items", Label: "Check 1"},
	}); err == nil {
		t.Fatal("mismatched service must fail")
	}
	if err := ValidateHygieneProviderSpecs("svc", []shared.HygieneCheckSpec{
		{ID: "c1", Kind: "items", Label: "Check 1"},
		{ID: "c1", Kind: "items", Label: "Check 1 dup"},
	}); err == nil {
		t.Fatal("duplicate check id must fail")
	}
	if err := ValidateHygieneProviderSpecs("svc", []shared.HygieneCheckSpec{
		{ID: "", Kind: "items", Label: "No ID"},
	}); err == nil {
		t.Fatal("invalid spec must fail")
	}
}

func TestErrHygieneSentinels(t *testing.T) {
	if !errors.Is(ErrHygieneReadOnly, ErrHygieneReadOnly) {
		t.Fatal("ErrHygieneReadOnly should match itself")
	}
	if !errors.Is(ErrHygieneCheckNotFound, ErrHygieneCheckNotFound) {
		t.Fatal("ErrHygieneCheckNotFound should match itself")
	}
	if errors.Is(ErrHygieneReadOnly, ErrHygieneCheckNotFound) {
		t.Fatal("sentinels must be distinct")
	}
}
