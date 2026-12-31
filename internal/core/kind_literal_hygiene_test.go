package core

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/fudomunro/aegis/internal/kinds"
)

// Kind literals (AGENTS.md "Non-negotiable product rules"): the hub never
// names a built-in kind. Kinds declare their routes, filters, redaction,
// and stamping beside their data — per-kind branches in core are what the
// internal/kinds campaign (issue #312) removed. This scan covers exact
// string literals in non-test hub sources; comments and identifiers may
// name kinds (they document, they do not own).
//
// The per-file allowlist is the documented remainder (writes, ownership
// derivation, sync runners, fixtures, and keys that merely collide with
// kind names). It may only shrink: new hub files must not name kinds, and
// an allowlisted file loses its entry when its last kind literal moves.

var kindLiteralAllowances = []struct{ file, why string }{
	{"copy_ledger.go", "photo-share copy rows are stamped in the share write path"},
	{"entity_links_handlers.go", "cross-kind entity-link review fans out over the music kinds"},
	{"handler.go", "pre-request payload key names chat messages, not the kind"},
	{"hookhealth.go", "hook-health JSON shape key names hook events, not the kind"},
	{"import_admin.go", "local-import admin counters report per-kind import stats"},
	{"mail_archive_http.go", "admin mail ingest shares the messages grant key"},
	{"mirror.go", "mirror write adapters are kind-specific writes"},
	{"mirror_entity.go", "mirror write adapters are kind-specific writes"},
	{"ownership.go", "ownership derivation maps kind evidence rows"},
	{"pathclass.go", "the proxy path classifier maps provider paths to kind permission keys; the table is the #312 non-goal that stayed table-driven and moved here from the retired internal/types with #325 — hub proxy/permission dispatch owns it"},
	{"permissions_overview.go", "admin permissions overview renders per-kind grant rows"},
	{"photos_share.go", "photo-share write adapter"},
	{"sample_library.go", "sample fixture dataset keys"},
	{"sampledata.go", "per-kind sample fixtures"},
	{"syncfreshness_runner.go", "freshness runners name the kinds they track"},
	{"syncrunner_canary.go", "canary sync runner is the tracks kind's check"},
	{"syncrunner_mail.go", "mail sync runner is the messages kind's ingest"},
}

func kindLiteralAllowed(file string) (string, bool) {
	for _, a := range kindLiteralAllowances {
		if a.file == file {
			return a.why, true
		}
	}
	return "", false
}

func TestKindLiterals_HubNeverNamesAKind(t *testing.T) {
	kindIDs := map[string]bool{}
	for _, k := range kinds.BuiltinLibraryKinds {
		kindIDs[k.ID] = true
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var failures []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if _, ok := kindLiteralAllowed(name); ok {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if kindIDs[val] {
				failures = append(failures,
					name+": kind literal "+lit.Value+" — kinds declare their own behavior "+
						"(issue #312); extend kindLiteralAllowances only with a documented reason")
			}
			return true
		})
	}
	if len(failures) > 0 {
		t.Fatalf("core must not name a built-in kind (AGENTS.md non-negotiables):\n%s",
			strings.Join(failures, "\n"))
	}
}

// hygieneForbiddenProviderLiterals are concrete connector providers whose names
// must never appear as string literals in core or in the generic data-hygiene
// seam/store/admin files (issue #433).
var hygieneForbiddenProviderLiterals = []string{
	"ynab",
	"YNAB",
	"google-contacts",
	"Google Contacts",
	"microsoft-contacts",
	"Microsoft Contacts",
	"carddav",
	"CardDAV",
	"caldav",
	"CalDAV",
}

func TestHygieneCoreAndAdmin_ProviderAndKindFree(t *testing.T) {
	root := repoRoot(t)
	kindIDs := map[string]bool{}
	for _, k := range kinds.BuiltinLibraryKinds {
		kindIDs[k.ID] = true
	}

	// 1. Hub non-test Go files must never name any hygiene provider.
	hubDir := filepath.Join(root, "internal", "core")
	entries, err := os.ReadDir(hubDir)
	if err != nil {
		t.Fatalf("read internal/core: %v", err)
	}
	fset := token.NewFileSet()
	var failures []string

	scanFile := func(rel string, checkKinds bool) {
		f, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(rel)), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if checkKinds && kindIDs[val] {
				failures = append(failures, rel+": built-in kind literal "+lit.Value+" — keep hygiene plumbing kind-agnostic")
			}
			for _, bad := range hygieneForbiddenProviderLiterals {
				if strings.Contains(val, bad) {
					failures = append(failures, rel+": provider literal "+strconv.Quote(bad)+" in "+lit.Value+" — connectors own provider checks")
				}
			}
			return true
		})
	}

	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		scanFile("internal/core/"+name, false)
	}

	// 2. Dedicated hygiene seam, dedupe, store, admin, and sync runner files
	// stay both provider-free and built-in-kind-free.
	for _, rel := range []string{
		"internal/shared/hygiene.go",
		"internal/shared/sync.go",
		"internal/shared/tombstone.go",
		"internal/shared/coverage.go",
		"internal/connectors/hygiene.go",
		"internal/kinds/hygiene_dedupe.go",
		"internal/core/hygiene/store.go",
		"internal/admin/hygiene_admin.go",
		"internal/admin/sync_activity_admin.go",
		"internal/admin/tombstones_admin.go",
		"internal/admin/coverage_activity.go",
		"internal/syncjobs/hygiene_runner.go",
		"internal/syncjobs/operations.go",
		"internal/syncjobs/op_record.go",
		"internal/syncjobs/delete_runner.go",
		"internal/syncjobs/tombstones.go",
	} {
		scanFile(rel, true)
	}

	if len(failures) > 0 {
		t.Fatalf("hygiene plumbing must stay provider-free and kind-agnostic:\n%s",
			strings.Join(failures, "\n"))
	}
}
