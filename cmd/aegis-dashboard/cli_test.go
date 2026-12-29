package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func emptyEnv(string) string { return "" }

func TestRunCLI_SubcommandsBuildScanCanaryAndErrors(t *testing.T) {
	ctx := context.Background()

	// 1. Unknown command errors cleanly.
	var out, errOut bytes.Buffer
	if err := runCLI(ctx, []string{"bogus"}, emptyEnv, &out, &errOut); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("unknown cmd err = %v", err)
	}

	// 2. Missing -repo on build and intake fails cleanly.
	out.Reset()
	errOut.Reset()
	if err := runCLI(ctx, []string{"build"}, emptyEnv, &out, &errOut); err == nil || !strings.Contains(err.Error(), "-repo") {
		t.Fatalf("build missing repo err = %v", err)
	}
	if err := runCLI(ctx, []string{"intake"}, emptyEnv, &out, &errOut); err == nil || !strings.Contains(err.Error(), "-repo") {
		t.Fatalf("intake missing repo err = %v", err)
	}

	// 3. Empty -bundles directory on build is explicitly rejected.
	emptyDir := t.TempDir()
	out.Reset()
	errOut.Reset()
	if err := runCLI(ctx, []string{"build", "-repo", "example/repo", "-bundles", emptyDir, "-allow-scrape-failure", "-out", filepath.Join(emptyDir, "site")}, emptyEnv, &out, &errOut); err == nil || !strings.Contains(err.Error(), "no signal bundles") {
		t.Fatalf("build empty bundles err = %v", err)
	}

	// 4. Invalid -manifest path errors.
	if err := runCLI(ctx, []string{"build", "-repo", "example/repo", "-manifest", filepath.Join(emptyDir, "missing.json"), "-allow-scrape-failure"}, emptyEnv, &out, &errOut); err == nil {
		t.Fatal("expected missing manifest error")
	}

	// 5. -allow-scrape-failure + -private builds a real dashboard even when gh CLI is unavailable,
	// and applies 0600/0700 private permissions + version/commit stamps!
	manifestPath := filepath.Join(emptyDir, "services.json")
	if err := os.WriteFile(manifestPath, []byte(`[{"id":"spotify","name":"Spotify"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Create one captured signal bundle so -bundles succeeds too.
	bundleDir := filepath.Join(emptyDir, "bundles")
	if err := os.MkdirAll(bundleDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "signals-2026-06-01.json"), []byte(`{"captured_at":"2026-06-01T00:00:00Z","hostname":"test-host","version":"v1","commit":"abc123","queue":{"queued":1}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(emptyDir, "private-site")
	out.Reset()
	errOut.Reset()
	err := runCLI(ctx, []string{
		"build", "-repo", "example/repo", "-manifest", manifestPath,
		"-bundles", bundleDir, "-out", outDir, "-private", "-allow-scrape-failure",
		"-version", "v9", "-commit", "deadbeef",
	}, emptyEnv, &out, &errOut)
	if err != nil {
		t.Fatalf("build -private -allow-scrape-failure: %v (stderr=%s)", err, errOut.String())
	}
	if !strings.Contains(out.String(), "index.html") {
		t.Fatalf("build stdout = %q, want index.html path", out.String())
	}
	info, err := os.Stat(filepath.Join(outDir, "index.html"))
	if err != nil || info.Mode().Perm() != DashboardPrivateFileMode {
		t.Fatalf("private index.html mode = (%v, %v), want 0600", info, err)
	}

	// 6. scan missing -bundles errors; scan with empty -repo runs without ticketing and prints JSON.
	if err := runCLI(ctx, []string{"scan"}, emptyEnv, &out, &errOut); err == nil || !strings.Contains(err.Error(), "-bundles") {
		t.Fatalf("scan missing bundles err = %v", err)
	}
	out.Reset()
	if err := runCLI(ctx, []string{"scan", "-bundles", bundleDir}, emptyEnv, &out, &errOut); err != nil {
		t.Fatalf("scan without repo: %v", err)
	}
	if !strings.Contains(out.String(), "{") {
		t.Fatalf("scan output not JSON: %q", out.String())
	}

	// 7. canary without -repo exercises synthetic canary cleanly and prints pass JSON.
	out.Reset()
	if err := runCLI(ctx, []string{"canary"}, emptyEnv, &out, &errOut); err != nil {
		t.Fatalf("canary without repo: %v", err)
	}
	if !strings.Contains(out.String(), `"result": "pass"`) {
		t.Fatalf("canary output = %q, want result pass", out.String())
	}
}
