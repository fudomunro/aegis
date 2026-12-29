// Command aegis-dashboard is the sync-maintenance tool (issue #239, issue
// #335, issue #344): it analyzes the progress of the project and runs the
// loop's outside-the-application phases. It is not part of the application
// code — data collection is file- and CLI-shaped, so the service owes the
// tool nothing beyond artifacts it already produces (signal captures, the
// ticket contract, the connector metadata catalog).
//
// Four subcommands; bare flags mean build, so existing invocations keep
// working:
//
//	build  — generate the static dashboard from the repo's GitHub-issue
//	         maintenance record (the pages.yml entry point):
//
//	go run ./cmd/aegis-dashboard build -repo owner/name -out site/maintenance \
//	  -manifest site/maintenance/services.json
//
//	scan   — run the maintenance scanner over captured signal bundles
//	         (POST /v1/admin/maintenance/signals used to do this in-app),
//	         ticketing recurrent failures as GitHub issues:
//
//	go run ./cmd/aegis-dashboard scan -repo owner/name \
//	  -bundles "$DATA/maintenance"
//
//	canary — the scheduled synthetic exercise (issue #243): drive the
//	         connector against the mock connector and file a sync-failure
//	         ticket when the behavior regresses:
//
//	go run ./cmd/aegis-dashboard canary -repo owner/name
//
//	intake — pick up ready tickets as fix-cycle work orders (issue #243):
//
//	go run ./cmd/aegis-dashboard intake -repo owner/name
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

func main() {
	if err := runCLI(context.Background(), os.Args[1:], os.Getenv, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "aegis-dashboard: "+err.Error())
		os.Exit(1)
	}
}

func runCLI(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "scan" {
		return runScanCLI(ctx, args[1:], getenv, stdout, stderr)
	}
	if len(args) > 0 && args[0] == "canary" {
		return runCanaryCLI(ctx, args[1:], getenv, stdout, stderr)
	}
	if len(args) > 0 && args[0] == "intake" {
		return runIntakeCLI(ctx, args[1:], getenv, stdout, stderr)
	}
	if len(args) > 0 && args[0] == "build" {
		args = args[1:]
	} else if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("unknown command %s (want build, scan, canary, or intake)", args[0])
	}
	return runBuildCLI(ctx, args, getenv, stdout, stderr)
}

func runBuildCLI(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", getenv("GITHUB_REPOSITORY"), "GitHub repo (owner/name) to scrape for the maintenance record")
	out := fs.String("out", "site/maintenance", "output directory for the static dashboard")
	manifest := fs.String("manifest", "", "optional services manifest (JSON) naming the pages to show")
	bundles := fs.String("bundles", "", "optional directory of captured signal bundles (signals-*.json) to build capture history from")
	version := fs.String("version", "dev", "build version stamp for record-only builds (captures carry their own stamps)")
	commit := fs.String("commit", "none", "build commit stamp for record-only builds (captures carry their own stamps)")
	private := fs.Bool("private", false, "write the private posture (0600/0700) for instance builds under a data directory")
	allowScrapeFailure := fs.Bool("allow-scrape-failure", false, "build without the maintenance record on a scrape error (notes the gap instead of failing)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *repo == "" {
		return fmt.Errorf("the -repo flag (or GITHUB_REPOSITORY) is required")
	}
	var metas []DashboardServiceMeta
	if *manifest != "" {
		var err error
		if metas, err = LoadDashboardServiceMetas(*manifest); err != nil {
			return err
		}
	}
	var series []SignalBundle
	if *bundles != "" {
		var err error
		if series, err = loadSignalBundles(*bundles); err != nil {
			return fmt.Errorf("load signal bundles: %w", err)
		}
		// An explicit -bundles with nothing behind it is a wrong path; a
		// record-only build must drop the flag instead.
		if len(series) == 0 {
			return fmt.Errorf("no signal bundles in %s", *bundles)
		}
	}

	// A scrape failure fails the build by default: the release publishes
	// evidence, and an empty record must not overwrite a good previous
	// dashboard. -allow-scrape-failure degrades to a noted gap instead.
	records, scrapeErr := newGHClient(*repo).ListIssues(ctx)
	if scrapeErr != nil {
		if !*allowScrapeFailure {
			return fmt.Errorf("scrape maintenance record: %w", scrapeErr)
		}
		fmt.Fprintln(stderr, "aegis-dashboard: maintenance record unavailable: "+scrapeErr.Error())
	}

	data := BuildMaintenanceDashboard(series, metas, records, maturityByService(), time.Now().UTC())
	// Captures carry their own build stamps; the flags stamp record-only
	// builds and fill any capture that lacks one.
	if data.Version == "" {
		data.Version = *version
	}
	if data.Commit == "" {
		data.Commit = *commit
	}
	if scrapeErr != nil {
		data.FixHistoryError = scrapeErr.Error()
	}

	fileMode, dirMode := os.FileMode(DashboardPublishedFileMode), os.FileMode(DashboardPublishedDirMode)
	if *private {
		fileMode, dirMode = DashboardPrivateFileMode, DashboardPrivateDirMode
	}
	index, err := WriteMaintenanceDashboard(*out, data, fileMode, dirMode)
	if err != nil {
		return fmt.Errorf("build dashboard: %w", err)
	}
	fmt.Fprintln(stdout, index)
	return nil
}

// runScanCLI runs the maintenance scanner over captured bundles and prints the
// scan report as JSON. Ticketing needs a repo (the gh CLI); without one the
// pass scans only, marking ticketable clusters "disabled".
func runScanCLI(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", getenv("GITHUB_REPOSITORY"), "GitHub repo (owner/name) to open tickets in; empty scans without ticketing")
	bundles := fs.String("bundles", "", "directory of captured signal bundles (signals-*.json) to scan")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *bundles == "" {
		return fmt.Errorf("the -bundles flag is required")
	}
	var tracker ticketTracker
	if *repo != "" {
		tracker = newGHClient(*repo)
	}
	report, err := scanBundles(ctx, *bundles, tracker)
	if err != nil {
		return fmt.Errorf("scan: %w", err)
	}
	out, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("encode report: %w", err)
	}
	fmt.Fprintln(stdout, string(out))
	return nil
}
