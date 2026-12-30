package core

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/shared"
)

// Default file names under the data directory (issue #74).
const (
	dataDirAppName          = "Aegis"
	dataDirName             = "aegis"
	defaultConfigName       = "aegis.json"
	defaultDataGrantsName   = "data_grants.json"
	defaultTokensName       = "tokens.json"
	defaultServiceConnsName = "service_connections.json"
	defaultAppsName         = "apps.json"
	defaultDataScopesName   = "data_scopes.json"
	defaultLinksName        = "entity_links.json"
	defaultOwnershipName    = "ownership.json"
	defaultCoverageName     = "coverage.json"
	defaultCopyLedgerName   = "copy_ledger.db"
	defaultMailArchiveName  = "mail-archive.db"
	defaultSearchIndexName  = "search-index.db"
	defaultAuditLogName     = "audit_log.db"
	defaultLogFileName      = "aegis.log"
	dataDirLogsSubdir       = "logs"
)

// DataPaths is the resolved local state layout for one Aegis process.
// Explicit flag overrides are kept as-is; omitted names live under Dir.
type DataPaths struct {
	// Dir is the data directory (created 0700 on startup).
	Dir string
	// Config is the bootstrap rules file (aegis.json).
	Config string
	// DataGrants is the admin data-grant overlay (data_grants.json, non-secret).
	DataGrants string
	// Tokens is the encrypted OAuth token + static-credential store (issue #184).
	Tokens string
	// ServiceConnections is the admin service-connections overlay
	// (service_connections.json). Secrets live in Tokens, not here.
	ServiceConnections string
	// Apps is the third-party application registry (issue #131).
	Apps string
	// DataScopes is the principal → dataset registry (docs/data-scopes.md).
	// Holds API keys; treat like tokens.json (never commit).
	DataScopes string
	// Links is the entity-link store (playlists).
	Links string
	// Ownership is the per-kind data-ownership confirmation store
	// (issue #165; ownership.json).
	Ownership string
	// Coverage is the local data-coverage check-in and gap-preference store
	// (issue #453; coverage.json, 0600).
	Coverage string
	// copies.Ledger is the SQLite copy-ledger path (issue #76). Empty disables it.
	CopyLedger string
	// SyncJobs is the SQLite sync-job queue path (issue #227). Empty disables
	// the sync worker. Defaults to the copy-ledger path so job completion and
	// copy stamps can commit in one transaction.
	SyncJobs string
	// mail.Archive is the SQLite+FTS mail archive path. Empty disables the local mail source.
	MailArchive string
	// search.Index is the SQLite library search-index path (issue #178).
	// Empty disables q= on /me/{kind}.
	SearchIndex string
	// LocalStores maps local import store stems ("quicken", "signal", …)
	// to their SQLite store paths (issue #393). A missing or empty entry
	// disables that store; file names come from each store's spec.
	LocalStores map[string]string
	// AuditLog is the SQLite access-audit path (issue #105). Empty disables it.
	AuditLog string
	// LogFile is the optional process log path. Empty logs to stderr only.
	LogFile string
	// LogsDir is the process log directory under Dir.
	LogsDir string
}

// StatePathOverrides holds CLI/env values before defaults are applied.
// Empty strings mean "use the data-dir default", except MailArchiveSet,
// which distinguishes an omitted -mail-archive (default under data dir)
// from an explicitly empty one (disable the mail archive).
type StatePathOverrides struct {
	Dir                string
	Config             string
	DataGrants         string
	Tokens             string
	ServiceConnections string
	Links              string
	CopyLedger         string
	CopyLedgerSet      bool
	SyncJobs           string
	SyncJobsSet        bool
	MailArchive        string
	MailArchiveSet     bool
	SearchIndex        string
	SearchIndexSet     bool
	// LocalStores holds per-store CLI overrides keyed by store stem
	// (issue #393). Set distinguishes an omitted -<stem>-store (default
	// under the data dir) from an explicitly empty one (disable).
	LocalStores map[string]LocalStoreOverride
	AuditLog           string
	AuditLogSet        bool
	LogFile            string
	LogFileSet         bool
}

// LocalStoreOverride is one local import store's CLI path override
// (issue #393). Set distinguishes an omitted -<stem>-store flag (default
// under the data dir) from an explicitly empty one (disable the store).
type LocalStoreOverride struct {
	Path string
	Set  bool
}

// defaultDataDir returns the per-OS application data location for Aegis.
// Does not consult AEGIS_DATA_DIR or -data-dir; those are resolved first.
//
//	macOS:   ~/Library/Application Support/Aegis
//	Windows: %AppData%\Aegis (falls back to home)
//	other:   $XDG_DATA_HOME/aegis or ~/.local/share/aegis
func defaultDataDir() (string, error) {
	if runtime.GOOS == "windows" {
		if app := strings.TrimSpace(os.Getenv("AppData")); app != "" {
			return filepath.Join(app, dataDirAppName), nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolving home directory: %w", err)
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", dataDirAppName), nil
	case "windows":
		return filepath.Join(home, "AppData", "Roaming", dataDirAppName), nil
	default:
		if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
			return filepath.Join(xdg, dataDirName), nil
		}
		return filepath.Join(home, ".local", "share", dataDirName), nil
	}
}

// resolveDataDir picks the data directory: flag, then AEGIS_DATA_DIR, then OS default.
func resolveDataDir(flagValue string) (string, error) {
	if v := shared.ExpandUserPath(flagValue); v != "" {
		return filepath.Clean(v), nil
	}
	if v := shared.ExpandUserPath(os.Getenv("AEGIS_DATA_DIR")); v != "" {
		return filepath.Clean(v), nil
	}
	dir, err := defaultDataDir()
	if err != nil {
		return "", err
	}
	return filepath.Clean(dir), nil
}

// resolveUnderDataDir returns explicit when set, otherwise name under dataDir.
func resolveUnderDataDir(explicit, dataDir, name string) string {
	if v := strings.TrimSpace(explicit); v != "" {
		return shared.ExpandUserPath(v)
	}
	return filepath.Join(dataDir, name)
}

// ResolveStatePaths turns CLI overrides into the concrete on-disk layout.
func ResolveStatePaths(ov StatePathOverrides) (DataPaths, error) {
	dir, err := resolveDataDir(ov.Dir)
	if err != nil {
		return DataPaths{}, err
	}
	paths := DataPaths{
		Dir:                dir,
		Config:             resolveUnderDataDir(ov.Config, dir, defaultConfigName),
		DataGrants:         resolveUnderDataDir(ov.DataGrants, dir, defaultDataGrantsName),
		Tokens:             resolveUnderDataDir(ov.Tokens, dir, defaultTokensName),
		ServiceConnections: resolveUnderDataDir(ov.ServiceConnections, dir, defaultServiceConnsName),
		Apps:               filepath.Join(dir, defaultAppsName),
		DataScopes:         filepath.Join(dir, defaultDataScopesName),
		Links:              resolveUnderDataDir(ov.Links, dir, defaultLinksName),
		Ownership:          filepath.Join(dir, defaultOwnershipName),
		Coverage:           filepath.Join(dir, defaultCoverageName),
		LogsDir:            filepath.Join(dir, dataDirLogsSubdir),
	}
	// Copy ledger: omitted → default under data dir; explicitly empty → disabled.
	switch {
	case !ov.CopyLedgerSet:
		paths.CopyLedger = filepath.Join(dir, defaultCopyLedgerName)
	case strings.TrimSpace(ov.CopyLedger) == "":
		paths.CopyLedger = ""
	default:
		paths.CopyLedger = shared.ExpandUserPath(ov.CopyLedger)
	}
	// Sync jobs: omitted → the copy-ledger file (co-located, so a job's
	// completion and its copy stamp can commit in one transaction); explicitly
	// empty → the sync queue is disabled (issue #227).
	switch {
	case !ov.SyncJobsSet:
		paths.SyncJobs = paths.CopyLedger
	case strings.TrimSpace(ov.SyncJobs) == "":
		paths.SyncJobs = ""
	default:
		paths.SyncJobs = shared.ExpandUserPath(ov.SyncJobs)
	}
	// Mail archive: omitted → default under data dir; explicitly empty → disabled.
	switch {
	case !ov.MailArchiveSet:
		paths.MailArchive = filepath.Join(dir, defaultMailArchiveName)
	case strings.TrimSpace(ov.MailArchive) == "":
		paths.MailArchive = ""
	default:
		paths.MailArchive = shared.ExpandUserPath(ov.MailArchive)
	}
	// Search index: omitted → default under data dir; explicitly empty →
	// q= search disabled (issue #178).
	switch {
	case !ov.SearchIndexSet:
		paths.SearchIndex = filepath.Join(dir, defaultSearchIndexName)
	case strings.TrimSpace(ov.SearchIndex) == "":
		paths.SearchIndex = ""
	default:
		paths.SearchIndex = shared.ExpandUserPath(ov.SearchIndex)
	}
	// Local import stores (issue #393): omitted → default file under the
	// data dir; explicitly empty → that store is disabled. Names and flags
	// come from connectors.LocalImportStoreSpecs().
	paths.LocalStores = map[string]string{}
	for _, spec := range connectors.LocalImportStoreSpecs() {
		ov := ov.LocalStores[spec.Stem]
		switch {
		case !ov.Set:
			paths.LocalStores[spec.Stem] = filepath.Join(dir, spec.DefaultFile)
		case strings.TrimSpace(ov.Path) == "":
			paths.LocalStores[spec.Stem] = ""
		default:
			paths.LocalStores[spec.Stem] = shared.ExpandUserPath(ov.Path)
		}
	}
	// Audit log: omitted → default under data dir; explicitly empty → disabled.
	switch {
	case !ov.AuditLogSet:
		paths.AuditLog = filepath.Join(dir, defaultAuditLogName)
	case strings.TrimSpace(ov.AuditLog) == "":
		paths.AuditLog = ""
	default:
		paths.AuditLog = shared.ExpandUserPath(ov.AuditLog)
	}
	// Log file: omitted → logs/aegis.log under data dir; explicitly empty → stderr only.
	switch {
	case !ov.LogFileSet:
		paths.LogFile = filepath.Join(paths.LogsDir, defaultLogFileName)
	case strings.TrimSpace(ov.LogFile) == "":
		paths.LogFile = ""
	default:
		paths.LogFile = shared.ExpandUserPath(ov.LogFile)
	}
	return paths, nil
}

// EnsureDataDir creates the data directory tree with 0700 (secrets live here).
// Existing directories are tightened to 0700 when possible; a failed chmod is
// logged but does not abort (network volumes, managed home dirs).
func EnsureDataDir(dir string) error {
	if dir == "" {
		return fmt.Errorf("data dir is empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating data dir %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "aegis: could not set data dir mode 0700 on %s: %v\n", dir, err)
	}
	logsDir := filepath.Join(dir, dataDirLogsSubdir)
	if err := os.MkdirAll(logsDir, 0o700); err != nil {
		return fmt.Errorf("creating data subdir %s: %w", logsDir, err)
	}
	_ = os.Chmod(logsDir, 0o700)
	return nil
}

// EnsureDataPaths creates the data directory tree for the resolved layout.
func EnsureDataPaths(paths DataPaths) error {
	return EnsureDataDir(paths.Dir)
}
