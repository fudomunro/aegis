package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
)

func TestDashboardFuncs_AllTemplateHelpers(t *testing.T) {
	f := dashboardFuncs
	call1 := func(name string, arg any) string {
		t.Helper()
		switch fn := f[name].(type) {
		case func(time.Time) string:
			return fn(arg.(time.Time))
		case func(*float64) string:
			return fn(arg.(*float64))
		case func(string) string:
			return fn(arg.(string))
		case func(connectors.Transport) string:
			return fn(arg.(connectors.Transport))
		case func(*connectors.MaturityGrade) string:
			return fn(arg.(*connectors.MaturityGrade))
		case func(connectors.KindMaturity) string:
			return fn(arg.(connectors.KindMaturity))
		default:
			t.Fatalf("unexpected func type for %s: %T", name, f[name])
			return ""
		}
	}

	now := time.Date(2026, 6, 1, 10, 30, 0, 0, time.UTC)
	if call1("fmtTime", time.Time{}) != "—" || !strings.Contains(call1("fmtTime", now), "2026-06-01") {
		t.Fatal("fmtTime broken")
	}
	v95, v75, v40 := 95.0, 75.0, 40.0
	if call1("fmtPct", (*float64)(nil)) != "—" || call1("fmtPct", &v95) != "95%" {
		t.Fatal("fmtPct broken")
	}
	if call1("scoreBadge", (*float64)(nil)) != "plain" || call1("scoreBadge", &v95) != "good" ||
		call1("scoreBadge", &v75) != "warn" || call1("scoreBadge", &v40) != "bad" {
		t.Fatal("scoreBadge broken")
	}
	if call1("confBadge", "high") != "good" || call1("confBadge", "medium") != "info" ||
		call1("confBadge", "low") != "warn" || call1("confBadge", "none") != "plain" {
		t.Fatal("confBadge broken")
	}
	if call1("confLabel", "") != "none" || call1("confLabel", "high") != "high" {
		t.Fatal("confLabel broken")
	}
	if call1("maturityBadge", "complete") != "good" || call1("maturityBadge", "substantial") != "info" ||
		call1("maturityBadge", "partial") != "warn" || call1("maturityBadge", "thin") != "bad" {
		t.Fatal("maturityBadge broken")
	}
	if call1("maturityLabel", "") != "—" || call1("maturityLabel", "complete") != "complete" {
		t.Fatal("maturityLabel broken")
	}
	if call1("transportBadge", connectors.TransportProtocol) != "info" ||
		call1("transportBadge", connectors.TransportReverseEngineered) != "warn" ||
		call1("transportBadge", connectors.TransportArchive) != "plain" {
		t.Fatal("transportBadge broken")
	}
	if call1("transportLabel", connectors.TransportProtocol) != "protocol" ||
		call1("transportLabel", connectors.TransportReverseEngineered) != "reverse-engineered" ||
		call1("transportLabel", connectors.TransportArchive) != "export/archive" ||
		call1("transportLabel", connectors.Transport("")) != "—" ||
		call1("transportLabel", connectors.Transport("custom")) != "custom" {
		t.Fatal("transportLabel broken")
	}
	fieldLow := 45.0
	grade := &connectors.MaturityGrade{Supported: 2, Offered: 4, CoveragePct: 80, FieldPct: &fieldLow}
	if call1("maturityCoverage", (*connectors.MaturityGrade)(nil)) != "—" || call1("maturityCoverage", grade) != "2/4" {
		t.Fatal("maturityCoverage broken")
	}
	// maturityPct picks the lower of type coverage and field coverage.
	if call1("maturityPct", (*connectors.MaturityGrade)(nil)) != "—" || call1("maturityPct", grade) != "45%" {
		t.Fatalf("maturityPct lower-of-field = %q, want 45%%", call1("maturityPct", grade))
	}
	if call1("maturityPct", &connectors.MaturityGrade{CoveragePct: 80}) != "80%" {
		t.Fatal("maturityPct type-only broken")
	}
	km := connectors.KindMaturity{Fields: []connectors.FieldCoverage{{Name: "a", Supported: true}, {Name: "b", Supported: false}}}
	if call1("maturityFieldCount", connectors.KindMaturity{}) != "—" || call1("maturityFieldCount", km) != "1/2" {
		t.Fatal("maturityFieldCount broken")
	}
	if call1("stateBadge", "open") != "warn" || call1("stateBadge", "closed") != "plain" {
		t.Fatal("stateBadge broken")
	}
	if call1("stateLabel", "open") != "open" || call1("stateLabel", "other") != "closed" {
		t.Fatal("stateLabel broken")
	}
	if call1("kindLabel", "other") != "reported" {
		t.Fatal("kindLabel broken")
	}

	sumDeg := f["sumDegraded"].(func([]Freshness) int)
	if got := sumDeg([]Freshness{{Stale: 2, Missing: 3}, {Stale: 1, Missing: 0}}); got != 6 {
		t.Fatalf("sumDegraded = %d, want 6", got)
	}
	firstN := f["firstN"].(func([]DashboardFix, int) []DashboardFix)
	fixes := []DashboardFix{{Number: 1}, {Number: 2}, {Number: 3}}
	if len(firstN(fixes, 2)) != 2 || len(firstN(fixes, 5)) != 3 {
		t.Fatal("firstN broken")
	}
	recSum := f["recordSummary"].(func([]DashboardFix) string)
	if recSum(nil) != "—" {
		t.Fatal("recordSummary empty broken")
	}
	if got := recSum([]DashboardFix{{State: "fixed"}, {State: "open"}, {State: "closed"}}); got != "1 fixed · 1 open · 1 closed" {
		t.Fatalf("recordSummary = %q", got)
	}

	// servicePageFile("") falls back to "service-<hash>"; WriteMaintenanceDashboard empty dir errors.
	if got := servicePageFile(""); !strings.HasPrefix(got, "service-") {
		t.Fatalf("servicePageFile(\"\") = %q, want service-<hash>", got)
	}
	if _, err := WriteMaintenanceDashboard("", DashboardData{}, DashboardPublishedFileMode, DashboardPublishedDirMode); err == nil {
		t.Fatal("expected empty dashboard dir error")
	}
	// File collision where directory should be created fails cleanly.
	badParent := filepath.Join(t.TempDir(), "file-not-dir")
	if err := os.WriteFile(badParent, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteMaintenanceDashboard(badParent, DashboardData{}, DashboardPublishedFileMode, DashboardPublishedDirMode); err == nil {
		t.Fatal("expected error when output dir is a file")
	}
}

func TestCanary_EdgeBranches(t *testing.T) {
	// 1. setMode error marks scenario "fail" with "scenario setup failed" + error detail.
	setupFailChecks := runCanaryExercise(func(mode string) error { return errors.New("bad mode " + mode) },
		func(context.Context) (int, int, error) { return 0, 0, nil })
	if len(setupFailChecks) == 0 || setupFailChecks[0].Status != "fail" || setupFailChecks[0].Actual != "scenario setup failed" {
		t.Fatalf("setupFailChecks[0] = %+v", setupFailChecks[0])
	}

	// 2. fetch returning total>0, listed==0 and fetchErr populates check.Detail branches.
	detailChecks := runCanaryExercise(func(string) error { return nil },
		func(ctx context.Context) (int, int, error) {
			return 3, 0, errors.New("upstream 500")
		})
	foundDetail := false
	for _, c := range detailChecks {
		if strings.Contains(c.Detail, "upstream 500") {
			foundDetail = true
		}
	}
	if !foundDetail {
		t.Fatalf("expected fetchErr Detail populated, got %+v", detailChecks)
	}

	// 3. canaryTickets handles empty Detail and truncates long excerpts > scanTitleErrorCap.
	longDetail := strings.Repeat("z", scanTitleErrorCap+40)
	tickets := canaryTickets([]CanaryCheck{
		{Scenario: "s1", Status: "fail", Expected: "ok", Actual: "bad"},
		{Scenario: "s2", Status: "fail", Expected: "ok", Actual: "bad", Detail: longDetail},
	}, time.Now().UTC())
	if len(tickets) != 2 || !strings.HasSuffix(tickets[1].Title, "…") {
		t.Fatalf("canaryTickets = %+v", tickets)
	}

	// 4. canaryReport all-passing checks sets Result="pass" with zero tickets.
	passChecks := runSyntheticCanary()
	rep := canaryReport(context.Background(), passChecks, nil)
	if rep.Result != "pass" || len(rep.Tickets) != 0 {
		t.Fatalf("all-pass report = %+v, want pass with 0 tickets", rep)
	}
}
