package connectors

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

func TestLocalStores_RecentActivity(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 15, 18, 0, 0, 0, time.UTC)
	since := now.Add(-24 * time.Hour)
	until := now
	recent := now.Add(-2 * time.Hour).Format(time.RFC3339)
	old := now.Add(-72 * time.Hour).Format(time.RFC3339)

	sig, err := OpenSignalStore(filepath.Join(dir, "signal.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer sig.Close()
	for _, m := range []kinds.Message{
		{EntityID: "m1", Subject: "See you at 6", SentAt: recent, Direction: "outbound"},
		{EntityID: "m2", Subject: "Got it", SentAt: recent, Direction: "inbound"},
		{EntityID: "m3", Subject: "Old", SentAt: old, Direction: "inbound"},
	} {
		if err := sig.UpsertMessage("chat.jsonl", m); err != nil {
			t.Fatal(err)
		}
	}
	sigRes := sig.RecentActivity(since, until)
	if len(sigRes) != 1 || sigRes[0].TotalCount != 2 || sigRes[0].AuthoredCount != 1 || sigRes[0].ReceivedCount != 1 {
		t.Fatalf("signal activity = %+v", sigRes)
	}

	tl, err := OpenTimelineStore(filepath.Join(dir, "timeline.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer tl.Close()
	for i, v := range []kinds.PlaceVisit{
		{EntityID: "v1", StartAt: recent, Kind: kinds.PlaceKindVisit, Place: kinds.Place{Name: "Coffee Shop", Locality: "Portland", Country: "US"}},
		{EntityID: "v2", StartAt: old, Kind: kinds.PlaceKindVisit, Place: kinds.Place{Locality: "Seattle"}},
	} {
		if err := tl.Upsert("timeline.json", v); err != nil {
			t.Fatalf("timeline upsert %d: %v", i, err)
		}
	}
	tlRes := tl.RecentActivity(since, until)
	if len(tlRes) != 1 || tlRes[0].TotalCount != 1 || tlRes[0].ActivityClass != shared.ActivityClassPassive {
		t.Fatalf("timeline activity = %+v", tlRes)
	}

	q, err := OpenQuickenStore(filepath.Join(dir, "quicken.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	for _, tx := range []kinds.Transaction{
		{EntityID: "t1", PostedAt: "2026-06-15", Amount: "-9.50", Merchant: "Bakery"},
		{EntityID: "t2", PostedAt: "2026-06-10", Amount: "-4.00", Merchant: "Old Cafe"},
	} {
		if err := q.Upsert("export.qfx", tx); err != nil {
			t.Fatal(err)
		}
	}
	qRes := q.RecentActivity(since, until)
	if len(qRes) != 1 || qRes[0].TotalCount != 1 || qRes[0].ReceivedCount != 1 {
		t.Fatalf("quicken activity = %+v", qRes)
	}

	// Nil/disabled stores return nil safely.
	var nilSig *SignalStore
	if nilSig.RecentActivity(since, until) != nil {
		t.Fatal("nil signal store should return nil")
	}
	var nilTL *TimelineStore
	if nilTL.RecentActivity(since, until) != nil {
		t.Fatal("nil timeline store should return nil")
	}
	var nilQ *QuickenStore
	if nilQ.RecentActivity(since, until) != nil {
		t.Fatal("nil quicken store should return nil")
	}
}
