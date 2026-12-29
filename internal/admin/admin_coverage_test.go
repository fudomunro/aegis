package admin

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fudomunro/aegis/internal/admin/apps"
	"github.com/fudomunro/aegis/internal/admin/scopes"
	"github.com/fudomunro/aegis/internal/core/udk"
	"github.com/fudomunro/aegis/internal/shared"
)

type csrfFailAdminHost struct {
	fakeAdminHost
	failCSRF  bool
	failIssue bool
}

func (h *csrfFailAdminHost) RequireFormCSRF(w http.ResponseWriter, _ *http.Request, _ url.Values) bool {
	if h.failCSRF {
		shared.WriteJSONError(w, http.StatusForbidden, "invalid csrf token")
		return false
	}
	return true
}

func (h *csrfFailAdminHost) IssueCSRFToken() (string, error) {
	if h.failIssue {
		return "", os.ErrPermission
	}
	return "csrf-tok", nil
}

func TestHandleAdminApps_ErrorAndMethodGuards(t *testing.T) {
	host := &fakeAdminHost{}

	// Nil Apps store -> 503.
	nilH := &Handlers{Host: host}
	w := httptest.NewRecorder()
	nilH.HandleAdminApps(w, httptest.NewRequest(http.MethodGet, "/v1/admin/apps", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil apps = %d, want 503", w.Code)
	}

	appStore, err := apps.NewStore(filepath.Join(t.TempDir(), "apps.json"))
	if err != nil {
		t.Fatal(err)
	}
	h := &Handlers{Host: host, Apps: appStore}

	// Method not allowed on collection.
	w = httptest.NewRecorder()
	h.HandleAdminApps(w, httptest.NewRequest(http.MethodDelete, "/v1/admin/apps", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE /v1/admin/apps = %d, want 405", w.Code)
	}

	// Invalid JSON on POST collection.
	w = httptest.NewRecorder()
	h.HandleAdminApps(w, httptest.NewRequest(http.MethodPost, "/v1/admin/apps", strings.NewReader("{bad")))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad JSON create = %d, want 400", w.Code)
	}

	// Invalid app id on POST collection -> 400.
	w = httptest.NewRecorder()
	h.HandleAdminApps(w, httptest.NewRequest(http.MethodPost, "/v1/admin/apps", strings.NewReader(`{"id":"bad id"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad id create = %d, want 400", w.Code)
	}

	// Malformed nested path -> 404.
	w = httptest.NewRecorder()
	h.HandleAdminApps(w, httptest.NewRequest(http.MethodGet, "/v1/admin/apps/a/b", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("nested path = %d, want 404", w.Code)
	}

	// Create valid app so GET/PATCH/DELETE/rotate paths run.
	w = httptest.NewRecorder()
	h.HandleAdminApps(w, httptest.NewRequest(http.MethodPost, "/v1/admin/apps", strings.NewReader(`{"id":"eco","name":"Eco","scopes":{"events":"read"}}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("create app = %d body=%s", w.Code, w.Body.String())
	}

	// Method not allowed on /rotate.
	w = httptest.NewRecorder()
	h.HandleAdminApps(w, httptest.NewRequest(http.MethodGet, "/v1/admin/apps/eco/rotate", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET rotate = %d, want 405", w.Code)
	}

	// Rotate unknown app -> 400.
	w = httptest.NewRecorder()
	h.HandleAdminApps(w, httptest.NewRequest(http.MethodPost, "/v1/admin/apps/missing/rotate", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("rotate missing = %d, want 400", w.Code)
	}

	// GET unknown app -> 404.
	w = httptest.NewRecorder()
	h.HandleAdminApps(w, httptest.NewRequest(http.MethodGet, "/v1/admin/apps/missing", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET missing = %d, want 404", w.Code)
	}

	// PATCH bad JSON & PATCH unknown app -> 400; non-GET/PATCH/DELETE -> 405.
	w = httptest.NewRecorder()
	h.HandleAdminApps(w, httptest.NewRequest(http.MethodPatch, "/v1/admin/apps/eco", strings.NewReader("{bad")))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("PATCH bad JSON = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminApps(w, httptest.NewRequest(http.MethodPatch, "/v1/admin/apps/missing", strings.NewReader(`{"name":"x"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("PATCH missing = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminApps(w, httptest.NewRequest(http.MethodDelete, "/v1/admin/apps/missing", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("DELETE missing = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminApps(w, httptest.NewRequest(http.MethodPost, "/v1/admin/apps/eco", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /v1/admin/apps/eco = %d, want 405", w.Code)
	}
}

func TestHandleAdminDataScopes_ErrorAndMethodGuards(t *testing.T) {
	host := &fakeAdminHost{}

	// Nil Scopes store -> 503.
	nilH := &Handlers{Host: host}
	w := httptest.NewRecorder()
	nilH.HandleAdminDataScopes(w, httptest.NewRequest(http.MethodGet, "/v1/admin/data-scopes", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil scopes = %d, want 503", w.Code)
	}

	scopeStore, err := scopes.NewStore(filepath.Join(t.TempDir(), "data_scopes.json"))
	if err != nil {
		t.Fatal(err)
	}
	h := &Handlers{Host: host, Scopes: scopeStore}

	// Method not allowed on collection + bad JSON + invalid ID + nested path.
	w = httptest.NewRecorder()
	h.HandleAdminDataScopes(w, httptest.NewRequest(http.MethodDelete, "/v1/admin/data-scopes", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE collection = %d, want 405", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminDataScopes(w, httptest.NewRequest(http.MethodPost, "/v1/admin/data-scopes", strings.NewReader("{bad")))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad JSON = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminDataScopes(w, httptest.NewRequest(http.MethodPost, "/v1/admin/data-scopes", strings.NewReader(`{"id":"bad id"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad id = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminDataScopes(w, httptest.NewRequest(http.MethodGet, "/v1/admin/data-scopes/a/b", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("nested path = %d, want 404", w.Code)
	}

	// Create valid scope, then exercise rotate/GET/PATCH guards.
	w = httptest.NewRecorder()
	h.HandleAdminDataScopes(w, httptest.NewRequest(http.MethodPost, "/v1/admin/data-scopes", strings.NewReader(`{"id":"guest","name":"Guest","dataset":"guest","read_only":true}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("create scope = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	h.HandleAdminDataScopes(w, httptest.NewRequest(http.MethodGet, "/v1/admin/data-scopes/guest/rotate", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET rotate = %d, want 405", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminDataScopes(w, httptest.NewRequest(http.MethodPost, "/v1/admin/data-scopes/missing/rotate", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("rotate missing = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminDataScopes(w, httptest.NewRequest(http.MethodGet, "/v1/admin/data-scopes/missing", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET missing = %d, want 404", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminDataScopes(w, httptest.NewRequest(http.MethodPatch, "/v1/admin/data-scopes/guest", strings.NewReader("{bad")))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("PATCH bad JSON = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminDataScopes(w, httptest.NewRequest(http.MethodPatch, "/v1/admin/data-scopes/missing", strings.NewReader(`{"name":"x"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("PATCH missing = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAdminDataScopes(w, httptest.NewRequest(http.MethodDelete, "/v1/admin/data-scopes/guest", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE scope = %d, want 405", w.Code)
	}
}

func TestHandleAppAuthorize_ErrorAndGrantPaths(t *testing.T) {
	appStore, err := apps.NewStore(filepath.Join(t.TempDir(), "apps.json"))
	if err != nil {
		t.Fatal(err)
	}

	// Invalid method -> 405.
	h := &Handlers{Host: &fakeAdminHost{}, Apps: appStore}
	w := httptest.NewRecorder()
	h.HandleAppAuthorize(w, httptest.NewRequest(http.MethodPut, "/v1/apps/authorize", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT authorize = %d, want 405", w.Code)
	}

	// GET with invalid query -> 400; unsafe redirect_uri -> 400; CSRF issue error -> 500.
	w = httptest.NewRecorder()
	h.HandleAppAuthorize(w, httptest.NewRequest(http.MethodGet, "/v1/apps/authorize?client_id=&redirect_uri=/cb", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("GET invalid query = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	h.HandleAppAuthorize(w, httptest.NewRequest(http.MethodGet, "/v1/apps/authorize?client_id=eco&scopes=events:read&redirect_uri=https://evil.example.com/cb", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("GET unsafe redirect = %d, want 400", w.Code)
	}
	failIssueH := &Handlers{Host: &csrfFailAdminHost{failIssue: true}, Apps: appStore}
	w = httptest.NewRecorder()
	failIssueH.HandleAppAuthorize(w, httptest.NewRequest(http.MethodGet, "/v1/apps/authorize?client_id=eco&scopes=events:read&redirect_uri=/cb", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("GET csrf error = %d, want 500", w.Code)
	}

	// POST when Apps == nil -> 503.
	nilAppsH := &Handlers{Host: &fakeAdminHost{}}
	w = httptest.NewRecorder()
	nilAppsH.HandleAppAuthorize(w, httptest.NewRequest(http.MethodPost, "/v1/apps/authorize", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST nil apps = %d, want 503", w.Code)
	}

	// POST bad JSON -> 400; unsafe redirect -> 400.
	w = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/apps/authorize", strings.NewReader("{bad"))
	req.Header.Set("Content-Type", "application/json")
	h.HandleAppAuthorize(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("POST bad JSON = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/apps/authorize", strings.NewReader(`{"client_id":"eco","scopes":"events:read","redirect_uri":"https://evil.example.com/cb"}`))
	req.Header.Set("Content-Type", "application/json")
	h.HandleAppAuthorize(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("POST unsafe redirect = %d, want 400", w.Code)
	}

	// POST valid JSON grants app & issues one-time code.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/apps/authorize", strings.NewReader(`{"client_id":"cal-app","name":"Cal","scopes":"events:read","redirect_uri":"/cb","state":"s1"}`))
	req.Header.Set("Content-Type", "application/json")
	h.HandleAppAuthorize(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"code"`) {
		t.Fatalf("POST valid JSON grant = %d body=%s", w.Code, w.Body.String())
	}

	// POST form rejected when CSRF check fails -> 403.
	csrfFailH := &Handlers{Host: &csrfFailAdminHost{failCSRF: true}, Apps: appStore}
	w = httptest.NewRecorder()
	form := url.Values{"client_id": {"cal-app"}, "scopes": {"events:read"}, "redirect_uri": {"/cb"}}
	req = httptest.NewRequest(http.MethodPost, "/v1/apps/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	csrfFailH.HandleAppAuthorize(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("POST CSRF fail = %d, want 403", w.Code)
	}
}

func TestHandleUDKBrowseAndExtra_ErrorAndFilteringPaths(t *testing.T) {
	dir := t.TempDir()
	// Seed one subdir, one .json, one .txt (ignored), one hidden file (ignored).
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte(`hi`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".hidden.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	emptyDir := filepath.Join(dir, "empty")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	h := &Handlers{Host: &fakeAdminHost{}}

	// Relative path rejected -> 400; missing path -> 400.
	w := httptest.NewRecorder()
	h.handleUDKBrowse(w, httptest.NewRequest(http.MethodGet, "/v1/admin/udk/browse?path=relative/dir", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("relative browse = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	h.handleUDKBrowse(w, httptest.NewRequest(http.MethodGet, "/v1/admin/udk/browse?path="+url.QueryEscape(filepath.Join(dir, "missing")), nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing browse = %d, want 400", w.Code)
	}
	// File path resolves to parent dir and filters hidden + non-json files.
	w = httptest.NewRecorder()
	h.handleUDKBrowse(w, httptest.NewRequest(http.MethodGet, "/v1/admin/udk/browse?path="+url.QueryEscape(filepath.Join(dir, "data.json")), nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"data.json"`) || strings.Contains(w.Body.String(), `"notes.txt"`) || strings.Contains(w.Body.String(), `".hidden.json"`) {
		t.Fatalf("file-path browse = %d body=%s", w.Code, w.Body.String())
	}
	// Empty dir includes helpful hint.
	w = httptest.NewRecorder()
	h.handleUDKBrowse(w, httptest.NewRequest(http.MethodGet, "/v1/admin/udk/browse?path="+url.QueryEscape(emptyDir), nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "No folders or .json files here") {
		t.Fatalf("empty dir browse = %d body=%s", w.Code, w.Body.String())
	}

	// applyUDKExtra: nil UDKs -> 400.
	w = httptest.NewRecorder()
	h.applyUDKExtra(w, "reading-list", udkExtraRequest{})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("nil UDKs applyUDKExtra = %d, want 400", w.Code)
	}

	// Load a real UDK pack and exercise applyUDKExtra error + create + clear.
	packDir := filepath.Join(t.TempDir(), "packs")
	writeUDK := filepath.Join(packDir, "books.json")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(writeUDK, []byte(`{
		"id": "my-books",
		"label": "My Books",
		"fields": {"title": {"type": "string", "required": true}},
		"identity": {"fields": ["title"]}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, _ := udk.LoadUserDefinedKinds(packDir, filepath.Join(t.TempDir(), "user_kinds.json"), nil)
	hUDK := &Handlers{Host: &fakeAdminHost{}, UDKs: reg}

	// Unknown kind -> 404.
	w = httptest.NewRecorder()
	hUDK.applyUDKExtra(w, "does-not-exist", udkExtraRequest{})
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown kind applyUDKExtra = %d, want 404", w.Code)
	}
	// Relative path -> 400.
	w = httptest.NewRecorder()
	hUDK.applyUDKExtra(w, "my-books", udkExtraRequest{Extra: &udk.ExtraFile{ID: "e1", Path: "relative.json"}})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("relative extra path = %d, want 400", w.Code)
	}
	// Valid absolute path -> 200; clear -> 200.
	w = httptest.NewRecorder()
	hUDK.applyUDKExtra(w, "my-books", udkExtraRequest{Extra: &udk.ExtraFile{ID: "e1", Path: filepath.Join(dir, "data.json")}})
	if w.Code != http.StatusOK {
		t.Fatalf("valid extra file = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	hUDK.applyUDKExtra(w, "my-books", udkExtraRequest{Extra: &udk.ExtraFile{ID: "e1", Path: filepath.Join(dir, "data.json")}, Clear: true})
	if w.Code != http.StatusOK {
		t.Fatalf("clear extra file = %d body=%s", w.Code, w.Body.String())
	}

	// Exercise handleUDKKindRoutes -> sources & extra method/validation guards.
	w = httptest.NewRecorder()
	hUDK.handleUDKKindRoutes(w, httptest.NewRequest(http.MethodGet, "/v1/admin/udk/kinds/onlyone", nil), "onlyone")
	if w.Code != http.StatusNotFound {
		t.Fatalf("short kind route = %d, want 404", w.Code)
	}
	w = httptest.NewRecorder()
	hUDK.handleUDKKindRoutes(w, httptest.NewRequest(http.MethodGet, "/v1/admin/udk/kinds/my-books/unknown", nil), "my-books/unknown")
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown subroute = %d, want 404", w.Code)
	}
	// Missing source id -> 400; bad JSON -> 400; unsupported method -> 405; unknown source -> 404.
	w = httptest.NewRecorder()
	hUDK.handleUDKKindRoutes(w, httptest.NewRequest(http.MethodPut, "/v1/admin/udk/kinds/my-books/sources", nil), "my-books/sources")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing source id = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	hUDK.handleUDKKindRoutes(w, httptest.NewRequest(http.MethodPut, "/v1/admin/udk/kinds/my-books/sources/s1", strings.NewReader("{bad")), "my-books/sources/s1")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad source JSON = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	hUDK.handleUDKKindRoutes(w, httptest.NewRequest(http.MethodPatch, "/v1/admin/udk/kinds/my-books/sources/s1", nil), "my-books/sources/s1")
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PATCH source = %d, want 405", w.Code)
	}
	w = httptest.NewRecorder()
	hUDK.handleUDKKindRoutes(w, httptest.NewRequest(http.MethodPut, "/v1/admin/udk/kinds/my-books/sources/missing-src", strings.NewReader(`{"paths":["/tmp/x.json"]}`)), "my-books/sources/missing-src")
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown source = %d, want 404", w.Code)
	}
	// Extra route: bad JSON -> 400, PATCH -> 405, PUT with id -> 200, DELETE with id -> 200.
	w = httptest.NewRecorder()
	hUDK.handleUDKKindRoutes(w, httptest.NewRequest(http.MethodPost, "/v1/admin/udk/kinds/my-books/extra", strings.NewReader("{bad")), "my-books/extra")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad extra JSON = %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	hUDK.handleUDKKindRoutes(w, httptest.NewRequest(http.MethodPatch, "/v1/admin/udk/kinds/my-books/extra/e1", nil), "my-books/extra/e1")
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PATCH extra = %d, want 405", w.Code)
	}
	w = httptest.NewRecorder()
	hUDK.handleUDKKindRoutes(w, httptest.NewRequest(http.MethodPut, "/v1/admin/udk/kinds/my-books/extra/e2", strings.NewReader(`{"extra":{"path":`+`"`+filepath.Join(dir, "data.json")+`"`+`}}`)), "my-books/extra/e2")
	if w.Code != http.StatusOK {
		t.Fatalf("PUT extra = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	hUDK.handleUDKKindRoutes(w, httptest.NewRequest(http.MethodDelete, "/v1/admin/udk/kinds/my-books/extra/e2", nil), "my-books/extra/e2")
	if w.Code != http.StatusOK {
		t.Fatalf("DELETE extra = %d body=%s", w.Code, w.Body.String())
	}
}
