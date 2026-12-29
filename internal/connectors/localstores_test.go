package connectors

import (
	"flag"
	"strings"
	"testing"
)

// TestLocalImportStoreSpecs pins the wiring contract of the local import
// store registry (issue #393): every declared store is complete and
// constructible, and the naming rules hold, so a new store needs exactly
// one spec entry and its file — never hub edits. This is the guard the
// generic core/admin wiring relies on.
func TestLocalImportStoreSpecs(t *testing.T) {
	specs := LocalImportStoreSpecs()
	if len(specs) < 4 {
		t.Fatalf("registry lists %d stores, expected at least the four known ones", len(specs))
	}
	seenStem := map[string]bool{}
	seenID := map[string]bool{}
	for _, spec := range specs {
		if spec.Stem == "" || seenStem[spec.Stem] {
			t.Errorf("stem %q missing or duplicated", spec.Stem)
		}
		seenStem[spec.Stem] = true
		id := spec.Service.ID
		if id == "" || seenID[id] {
			t.Errorf("service id %q missing or duplicated", id)
		}
		seenID[id] = true

		if spec.Service.Name == "" || spec.Service.Action == "" || spec.Service.Description == "" {
			t.Errorf("%s: incomplete service card %+v", spec.Stem, spec.Service)
		}
		if spec.DefaultFile != spec.Stem+".db" {
			t.Errorf("%s: DefaultFile = %q, want %q", spec.Stem, spec.DefaultFile, spec.Stem+".db")
		}
		if spec.StoreFlagName() != spec.Stem+"-store" || spec.ImportFlagName() != "import-"+spec.Stem {
			t.Errorf("%s: derived flag names wrong: %q %q", spec.Stem, spec.StoreFlagName(), spec.ImportFlagName())
		}
		if spec.AdminPrefix() != "/v1/admin/"+spec.Stem {
			t.Errorf("%s: admin prefix = %q", spec.Stem, spec.AdminPrefix())
		}
		if strings.TrimSpace(spec.StoreFlagHelp) == "" || strings.TrimSpace(spec.ImportFlagHelp) == "" {
			t.Errorf("%s: flag help text missing", spec.Stem)
		}
		if spec.Open == nil || spec.NewConnector == nil || spec.Maturity == nil {
			t.Fatalf("%s: spec missing Open/NewConnector/Maturity", spec.Stem)
		}

		// Open("") must describe a disabled store, never fail.
		store, err := spec.Open("")
		if err != nil {
			t.Fatalf("%s: Open(\"\") = %v", spec.Stem, err)
		}
		if store == nil || store.Enabled() {
			t.Fatalf("%s: Open(\"\") should return a disabled store", spec.Stem)
		}
		adminCopy := store.Admin()
		// Admin copy shows the dashed CLI form; the flag name itself is bare.
		if adminCopy.FlagName != "-"+spec.StoreFlagName() {
			t.Errorf("%s: Admin().FlagName = %q, want %q", spec.Stem, adminCopy.FlagName, "-"+spec.StoreFlagName())
		}
		if adminCopy.Panel.Heading == "" || adminCopy.Panel.Title == "" || adminCopy.Panel.Intro == "" ||
			adminCopy.Panel.Placeholder == "" {
			t.Errorf("%s: incomplete panel copy %+v", spec.Stem, adminCopy.Panel)
		}
		if adminCopy.PathHint == "" || adminCopy.SamplePath == "" || adminCopy.LibraryPath == "" {
			t.Errorf("%s: incomplete admin copy (path hint / sample / library path)", spec.Stem)
		}
		if adminCopy.ArchiveDetail == nil || adminCopy.AccessorDetail == "" {
			t.Errorf("%s: ownership/permissions copy missing", spec.Stem)
		}
		if adminCopy.Import == nil || adminCopy.Counts == nil || adminCopy.Hints == nil {
			t.Errorf("%s: admin behaviors missing", spec.Stem)
		}

		// Connector construction works over the disabled store and nil.
		conn := spec.NewConnector(store)
		if conn == nil {
			t.Fatalf("%s: NewConnector returned nil", spec.Stem)
		}
		if spec.NewConnector(nil) == nil {
			t.Fatalf("%s: NewConnector(nil) returned nil", spec.Stem)
		}

		// Maturity names the same service the registry does.
		m := spec.Maturity()
		if m.Service != spec.Service.ID {
			t.Errorf("%s: maturity service = %q, want %q", spec.Stem, m.Service, spec.Service.ID)
		}
		if m.Transport != TransportArchive {
			t.Errorf("%s: transport = %q, want %q", spec.Stem, m.Transport, TransportArchive)
		}
		if m.Start.Kind == "" || m.Start.Label == "" {
			t.Errorf("%s: maturity Start declaration incomplete", spec.Stem)
		}

		// services.go registration (the hand-written lines beside the
		// registry): canonical name and at least one title alias, so
		// adding a store cannot forget them.
		if name, ok := ServiceName(spec.Service.ID); !ok || name != spec.Service.Name {
			t.Errorf("%s: ServiceName(%q) = %q, %v; want %q, true",
				spec.Stem, spec.Service.ID, name, ok, spec.Service.Name)
		}
		hasAlias := false
		for _, canonical := range ServiceTitleAliases() {
			if canonical == spec.Service.ID {
				hasAlias = true
				break
			}
		}
		if !hasAlias {
			t.Errorf("%s: service %q has no ServiceTitleAliases entry", spec.Stem, spec.Service.ID)
		}
	}

	// LocalImportStoreIDs derives from this registry — the same set of
	// service IDs, never a second hand-maintained list.
	ids := LocalImportStoreIDs()
	for id := range seenID {
		if !ids[id] {
			t.Errorf("LocalImportStoreIDs() missing %q", id)
		}
	}
	if len(ids) != len(seenID) {
		t.Errorf("LocalImportStoreIDs() has %d entries, registry declares %d", len(ids), len(seenID))
	}

	// The lookup helper sees the same registry.
	for _, spec := range specs {
		got, ok := LocalImportStoreSpecFor(spec.Stem)
		if !ok || got.Service.ID != spec.Service.ID {
			t.Errorf("LocalImportStoreSpecFor(%q) lost the spec", spec.Stem)
		}
	}
	if _, ok := LocalImportStoreSpecFor("no-such-store"); ok {
		t.Error("LocalImportStoreSpecFor must miss unknown stems")
	}
}

// TestLocalImportStoreFlagNamesRegister guards the flag-registration
// contract the hub relies on when it registers one -<stem>-store and
// -import-<stem> pair per declared store. Names must be bare Go flag
// names: flag.String panics on a leading "-", and the hub looks up
// "explicitly set" in the map flag.Visit builds from the registered
// names. The dashed CLI form is operator copy only (Admin().FlagName).
func TestLocalImportStoreFlagNamesRegister(t *testing.T) {
	for _, spec := range LocalImportStoreSpecs() {
		for _, name := range []string{spec.StoreFlagName(), spec.ImportFlagName()} {
			if strings.HasPrefix(name, "-") {
				t.Errorf("%s: flag name %q must not begin with '-' (flag.String panics on it)", spec.Stem, name)
				continue
			}
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			// A name the flag package rejects panics here — that panic is
			// exactly the regression this test exists to catch.
			fs.String(name, "", "test")
			if err := fs.Parse([]string{"-" + name, "value"}); err != nil {
				t.Errorf("%s: parse -%s: %v", spec.Stem, name, err)
				continue
			}
			visited := map[string]bool{}
			fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
			if !visited[name] {
				t.Errorf("%s: flag.Visit did not report %q; the hub's explicitly-set lookup would miss", spec.Stem, name)
			}
		}
	}
}

func TestImportOperationReports(t *testing.T) {
	q := QuickenImportResult{Scanned: 10, Stored: 8, Skipped: 2, Errors: 1, Done: true}
	qRep := q.OperationReports()
	if len(qRep) != 1 || qRep[0].Kind != "transactions" || qRep[0].Examined != 10 || qRep[0].Stored != 8 || qRep[0].Skipped != 2 || qRep[0].Failed != 1 || !qRep[0].Partial {
		t.Fatalf("Quicken OperationReports = %+v", qRep)
	}

	tl := TimelineImportResult{Scanned: 5, Stored: 5, Done: true}
	tlRep := tl.OperationReports()
	if len(tlRep) != 1 || tlRep[0].Kind != "places" || tlRep[0].Stored != 5 || tlRep[0].Partial {
		t.Fatalf("Timeline OperationReports = %+v", tlRep)
	}

	li := LinkedInImportResult{Scanned: 4, Stored: 3, Skipped: 1, Done: true}
	liRep := li.OperationReports()
	if len(liRep) != 1 || liRep[0].Kind != "contacts" || liRep[0].Stored != 3 {
		t.Fatalf("LinkedIn OperationReports = %+v", liRep)
	}

	// Signal with both contacts and messages emits two reports.
	sigBoth := SignalImportResult{
		ContactsScanned: 3, ContactsStored: 2, ContactsSkipped: 1,
		MessagesScanned: 7, MessagesStored: 6, MessagesSkipped: 1,
		Done: true,
	}
	sigBothRep := sigBoth.OperationReports()
	if len(sigBothRep) != 2 || sigBothRep[0].Kind != "contacts" || sigBothRep[1].Kind != "messages" {
		t.Fatalf("Signal both OperationReports = %+v", sigBothRep)
	}

	// Signal messages-only emits one messages report.
	sigMsg := SignalImportResult{MessagesScanned: 2, MessagesStored: 2, Done: true}
	sigMsgRep := sigMsg.OperationReports()
	if len(sigMsgRep) != 1 || sigMsgRep[0].Kind != "messages" {
		t.Fatalf("Signal messages-only OperationReports = %+v", sigMsgRep)
	}

	// Signal empty run still emits one report so the import is visible.
	sigEmpty := SignalImportResult{Done: true}
	sigEmptyRep := sigEmpty.OperationReports()
	if len(sigEmptyRep) != 1 || sigEmptyRep[0].Kind != "contacts" || sigEmptyRep[0].Examined != 0 {
		t.Fatalf("Signal empty OperationReports = %+v", sigEmptyRep)
	}
}
