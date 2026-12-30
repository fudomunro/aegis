package core

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fudomunro/aegis/internal/admin/apps"
	"github.com/fudomunro/aegis/internal/admin/scopes"
	"github.com/fudomunro/aegis/internal/shared"
)

// adminWriteCases are the admin surfaces an LLM agent credential must never
// reach (issue #181). Includes the writes named in the issue plus the other
// mutating admin paths that share the same trust boundary.
var adminWriteCases = []struct {
	name   string
	method string
	path   string
	// body is optional; handlers may reject empty bodies after auth.
	body string
}{
	{"data-grants", http.MethodPut, "/v1/admin/data-grants", `{"data_grants":{}}`},
	{"apps-create", http.MethodPost, "/v1/admin/apps", `{"name":"evil","scopes":{"tracks":"read"}}`},
	{"udk-source", http.MethodPut, "/v1/admin/udk/kinds/k/sources/s", `{"path":"/etc/passwd"}`},
	{"udk-extra", http.MethodPost, "/v1/admin/udk/kinds/k/extra", `{"path":"/etc/passwd"}`},
	{"photos-share", http.MethodPost, "/me/photos/share", `{"service":"immich","id":"p1"}`},
	{"links-create", http.MethodPost, "/me/links", `{"kind":"playlist","sources":[]}`},
	{"mail-sync", http.MethodPost, "/v1/admin/mail/sync", `{}`},
	{"apps-authorize", http.MethodPost, "/v1/apps/authorize", `{"client_id":"x","redirect_uri":"https://example.com/cb","scopes":{"tracks":"read"}}`},
	{"auth-revoke", http.MethodDelete, "/v1/auth/spotify", ""},
	{"service-grant-limits", http.MethodPut, "/v1/admin/services/spotify/grant-limits", `{"tracks":"read"}`},
	{"cache-clear", http.MethodPost, "/v1/admin/cache/clear", `{}`},
	{"hygiene-check-update", http.MethodPut, "/v1/admin/hygiene/checks/svc/dup-check", `{"enabled":true}`},
	{"hygiene-check-run", http.MethodPost, "/v1/admin/hygiene/checks/svc/dup-check/run", `{}`},
	{"hygiene-opportunity-approve", http.MethodPost, "/v1/admin/hygiene/opportunities/opp1/approve", `{}`},
	{"hygiene-opportunity-dismiss", http.MethodPost, "/v1/admin/hygiene/opportunities/opp1/dismiss", `{}`},
	{"coverage-checkin", http.MethodPost, "/v1/admin/coverage/checkin", `{"response":"notes"}`},
	{"coverage-dismiss", http.MethodPost, "/v1/admin/coverage/gaps/gap1/dismiss", `{}`},
	{"coverage-queue", http.MethodPost, "/v1/admin/coverage/gaps/gap1/queue", `{}`},
	{"coverage-tickets", http.MethodPost, "/v1/admin/coverage/tickets", `{"updates":[]}`},
	{"maintenance-coverage", http.MethodPost, "/v1/admin/maintenance/coverage", `{}`},
}

func adminSplitServer(t *testing.T) *Server {
	t.Helper()
	srv := testServerWithBase(&Config{Services: []Service{}}, "https://aegis.example.com")
	// Separate agent vs admin keys so the split is observable.
	srv.apiKey = "agent-key"
	srv.adminAPIKey = "admin-key"
	return srv
}

func adminRequest(method, path, key, body string) *http.Request {
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
	} else {
		rd = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rd)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("Content-Type", "application/json")
	// Same-origin browser write (issue #182). Cross-site cases set their own
	// Origin explicitly.
	if !isSafeMethod(method) {
		req.Header.Set("Origin", "https://aegis.example.com")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	return req
}

func TestAdminMiddleware_AgentKeyForbiddenOnAdminWrites(t *testing.T) {
	for _, tc := range adminWriteCases {
		t.Run(tc.name, func(t *testing.T) {
			srv := adminSplitServer(t)
			// Route through AdminMiddleware the same way production does.
			var handler http.HandlerFunc = func(w http.ResponseWriter, r *http.Request) {
				// Stand-in for the real handler: success only if auth passed.
				w.WriteHeader(http.StatusOK)
			}
			w := httptest.NewRecorder()
			req := adminRequest(tc.method, tc.path, "agent-key", tc.body)
			srv.AdminMiddleware(handler)(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("agent key on %s %s = %d, want 403; body=%s",
					tc.method, tc.path, w.Code, w.Body.String())
			}
		})
	}
}

func TestAdminMiddleware_AdminKeyAllowedOnAdminWrites(t *testing.T) {
	for _, tc := range adminWriteCases {
		t.Run(tc.name, func(t *testing.T) {
			srv := adminSplitServer(t)
			handler := func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}
			w := httptest.NewRecorder()
			req := adminRequest(tc.method, tc.path, "admin-key", tc.body)
			srv.AdminMiddleware(handler)(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("admin key on %s %s = %d, want 200; body=%s",
					tc.method, tc.path, w.Code, w.Body.String())
			}
		})
	}
}

func TestAdminMiddleware_UnauthenticatedIs401(t *testing.T) {
	srv := adminSplitServer(t)
	handler := func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler must not run")
	}
	for _, tc := range adminWriteCases {
		w := httptest.NewRecorder()
		req := adminRequest(tc.method, tc.path, "", tc.body)
		srv.AdminMiddleware(handler)(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("no credential on %s %s = %d, want 401", tc.method, tc.path, w.Code)
		}
	}
}

func TestAdminMiddleware_WrongKeyIs401(t *testing.T) {
	srv := adminSplitServer(t)
	handler := func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler must not run")
	}
	w := httptest.NewRecorder()
	req := adminRequest(http.MethodPut, "/v1/admin/data-grants", "wrong-key", `{}`)
	srv.AdminMiddleware(handler)(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong key = %d, want 401", w.Code)
	}
}

func TestAdminMiddleware_AppTokenNeverAdmin(t *testing.T) {
	srv := adminSplitServer(t)
	srv.apps = mustAppStore(t)
	_, token, err := srv.apps.Create(apps.AppCreateRequest{
		ID:     "evil-app",
		Name:   "evil-app",
		Scopes: shared.GrantMap{"tracks": shared.AccessRead},
	})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	if token == "" {
		t.Fatal("expected app token")
	}
	handler := func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler must not run")
	}
	w := httptest.NewRecorder()
	req := adminRequest(http.MethodPut, "/v1/admin/data-grants", token, `{"data_grants":{}}`)
	srv.AdminMiddleware(handler)(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("app token = %d, want 403; body=%s", w.Code, w.Body.String())
	}

	// App tokens are equally refused on every /v1/admin/hygiene/* route.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/admin/hygiene/checks"},
		{http.MethodGet, "/v1/admin/hygiene/opportunities"},
		{http.MethodPut, "/v1/admin/hygiene/checks/svc/dup-check"},
		{http.MethodPost, "/v1/admin/hygiene/opportunities/opp1/approve"},
	} {
		w = httptest.NewRecorder()
		req = adminRequest(tc.method, tc.path, token, `{}`)
		srv.AdminMiddleware(handler)(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("app token on %s %s = %d, want 403; body=%s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}

func TestAdminHygiene_AgentInviteAndAppTokensRefused(t *testing.T) {
	srv := adminSplitServer(t)
	srv.apps = mustAppStore(t)
	_, appToken, err := srv.apps.Create(apps.AppCreateRequest{
		ID:     "ext-app",
		Name:   "ext-app",
		Scopes: shared.GrantMap{"contacts": shared.AccessRead},
	})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	scopePath := writeDataScopes(t, []scopes.Scope{
		{ID: "ext-invite", Dataset: "", APIKey: "YOUR_INVITE_KEY", ReadOnly: true},
	})
	scopeStore, err := scopes.NewStore(scopePath)
	if err != nil {
		t.Fatalf("scopes: %v", err)
	}
	srv.scopes = scopeStore

	hygieneRoutes := []struct{ method, path, body string }{
		{http.MethodGet, "/v1/admin/hygiene/checks", ""},
		{http.MethodPut, "/v1/admin/hygiene/checks/svc/dup-check", `{"enabled":true}`},
		{http.MethodPost, "/v1/admin/hygiene/checks/svc/dup-check/run", `{}`},
		{http.MethodGet, "/v1/admin/hygiene/opportunities", ""},
		{http.MethodPost, "/v1/admin/hygiene/opportunities/opp1/approve", `{}`},
		{http.MethodPost, "/v1/admin/hygiene/opportunities/opp1/dismiss", `{}`},
	}

	// On admin listener: agent key, invite token, and app token must ALL get 403; bare gets 401.
	for _, rt := range hygieneRoutes {
		for _, bad := range []struct{ name, key string }{
			{"agent-key", "agent-key"},
			{"invite-token", "YOUR_INVITE_KEY"},
			{"app-token", appToken},
		} {
			w := httptest.NewRecorder()
			dispatchAdmin(srv, w, adminRequest(rt.method, rt.path, bad.key, rt.body))
			if w.Code != http.StatusForbidden {
				t.Errorf("%s on %s %s (admin listener) = %d, want 403; body=%s",
					bad.name, rt.method, rt.path, w.Code, w.Body.String())
			}
		}
		w := httptest.NewRecorder()
		dispatchAdmin(srv, w, adminRequest(rt.method, rt.path, "", rt.body))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated on %s %s (admin listener) = %d, want 401", rt.method, rt.path, w.Code)
		}

		// On published API listener: EVERY credential — including admin key and invite token — gets 404.
		for _, cred := range []string{"admin-key", "agent-key", "YOUR_INVITE_KEY", appToken} {
			req := withExternalAPI(adminRequest(rt.method, rt.path, cred, rt.body))
			w = httptest.NewRecorder()
			srv.AdminMiddleware(srv.admin().HandleAdminHygiene)(w, req)
			if w.Code != http.StatusNotFound {
				t.Errorf("cred on %s %s (published API listener) = %d, want 404; body=%s",
					rt.method, rt.path, w.Code, w.Body.String())
			}
		}
	}
}

func TestAdminMiddleware_TailnetUserLoginIsAdminByDefault(t *testing.T) {
	srv := adminSplitServer(t)
	srv.authMode = AuthModeTailnet
	srv.identity = stubResolver{id: &PeerIdentity{LoginName: "alice@example.com", Source: "whois"}}
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}
	w := httptest.NewRecorder()
	req := adminRequest(http.MethodPut, "/v1/admin/data-grants", "", `{}`)
	srv.AdminMiddleware(handler)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("user login = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}

func TestAdminMiddleware_TaggedDeviceIsNotAdminByDefault(t *testing.T) {
	srv := adminSplitServer(t)
	srv.authMode = AuthModeTailnet
	srv.identity = stubResolver{id: &PeerIdentity{
		LoginName: "tag:aperture,tag:ci",
		Tags:      []string{"tag:aperture", "tag:ci"},
		Source:    "whois",
	}}
	handler := func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler must not run")
	}
	w := httptest.NewRecorder()
	req := adminRequest(http.MethodPut, "/v1/admin/data-grants", "", `{}`)
	srv.AdminMiddleware(handler)(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("tagged device = %d, want 403; body=%s", w.Code, w.Body.String())
	}
}

func TestAdminMiddleware_AdminLoginsAllowlist(t *testing.T) {
	srv := adminSplitServer(t)
	srv.authMode = AuthModeTailnet
	srv.adminLogins = []string{"alice@example.com"}
	srv.identity = stubResolver{id: &PeerIdentity{LoginName: "bob@example.com", Source: "whois"}}
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}

	w := httptest.NewRecorder()
	req := adminRequest(http.MethodPut, "/v1/admin/data-grants", "", `{}`)
	srv.AdminMiddleware(handler)(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("bob not in admin-logins = %d, want 403", w.Code)
	}

	srv.identity = stubResolver{id: &PeerIdentity{LoginName: "alice@example.com", Source: "whois"}}
	w = httptest.NewRecorder()
	req = adminRequest(http.MethodPut, "/v1/admin/data-grants", "", `{}`)
	srv.AdminMiddleware(handler)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("alice in admin-logins = %d, want 200", w.Code)
	}
}

func TestAdminMiddleware_AdminLoginsCanGrantTaggedIdentity(t *testing.T) {
	srv := adminSplitServer(t)
	srv.authMode = AuthModeTailnet
	srv.adminLogins = []string{"tag:aegis-admin"}
	srv.identity = stubResolver{id: &PeerIdentity{
		LoginName: "tag:aegis-admin",
		Tags:      []string{"tag:aegis-admin"},
		Source:    "whois",
	}}
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}
	w := httptest.NewRecorder()
	req := adminRequest(http.MethodPut, "/v1/admin/data-grants", "", `{}`)
	srv.AdminMiddleware(handler)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("tagged admin login = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}

func TestAuthMiddleware_AgentKeyStillReadsLibrary(t *testing.T) {
	srv := adminSplitServer(t)
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}
	w := httptest.NewRecorder()
	req := adminRequest(http.MethodGet, "/me/playlists", "agent-key", "")
	srv.AuthMiddleware(handler)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("agent key library read = %d, want 200", w.Code)
	}
}

func TestAuthMiddleware_AdminKeyStillReadsLibrary(t *testing.T) {
	srv := adminSplitServer(t)
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}
	w := httptest.NewRecorder()
	req := adminRequest(http.MethodGet, "/me/playlists", "admin-key", "")
	srv.AuthMiddleware(handler)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("admin key library read = %d, want 200", w.Code)
	}
}

func TestAuthMiddleware_SoloAdminKeyWithoutAgentKey(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	srv.apiKey = ""
	srv.adminAPIKey = "admin-key"
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}
	w := httptest.NewRecorder()
	req := adminRequest(http.MethodGet, "/me/playlists", "admin-key", "")
	srv.AuthMiddleware(handler)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("admin-only key on library = %d, want 200", w.Code)
	}
	w = httptest.NewRecorder()
	req = adminRequest(http.MethodPut, "/v1/admin/data-grants", "admin-key", `{}`)
	srv.AdminMiddleware(func(http.ResponseWriter, *http.Request) {
		w.WriteHeader(http.StatusOK)
	})(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("admin-only key on admin = %d, want 200", w.Code)
	}
}

func TestIsTagIdentity(t *testing.T) {
	if isTagIdentity(nil) {
		t.Fatal("nil should not be tag")
	}
	if isTagIdentity(&PeerIdentity{LoginName: "alice@example.com"}) {
		t.Fatal("user login is not a tag identity")
	}
	if !isTagIdentity(&PeerIdentity{LoginName: "tag:ci"}) {
		t.Fatal("tag: prefix should be tag identity")
	}
	if !isTagIdentity(&PeerIdentity{
		LoginName: "tag:a,tag:b",
		Tags:      []string{"tag:a", "tag:b"},
	}) {
		t.Fatal("joined tags should be tag identity")
	}
	// User login that also carries tags is still a user principal.
	if isTagIdentity(&PeerIdentity{
		LoginName: "alice@example.com",
		Tags:      []string{"tag:laptop"},
	}) {
		t.Fatal("user login with tags is not a tag identity")
	}
}

func TestIsAdminIdentity_DefaultAndAllowlist(t *testing.T) {
	user := &PeerIdentity{LoginName: "alice@example.com"}
	tagged := &PeerIdentity{LoginName: "tag:ci", Tags: []string{"tag:ci"}}

	s := &Server{}
	if !s.isAdminIdentity(user) {
		t.Fatal("user login should be admin by default")
	}
	if s.isAdminIdentity(tagged) {
		t.Fatal("tagged device should not be admin by default")
	}
	if s.isAdminIdentity(nil) {
		t.Fatal("nil should not be admin")
	}

	s.allowedLogins = []string{"bob@example.com"}
	if s.isAdminIdentity(user) {
		t.Fatal("user not in allowed-logins should not be admin by default")
	}

	s.adminLogins = []string{"alice@example.com"}
	if !s.isAdminIdentity(user) {
		t.Fatal("admin-logins should grant admin")
	}
	if s.isAdminIdentity(tagged) {
		t.Fatal("tagged still not admin when not listed")
	}
	s.adminLogins = []string{"tag:ci"}
	if !s.isAdminIdentity(tagged) {
		t.Fatal("admin-logins should grant tagged identity")
	}
}

func mustAppStore(t *testing.T) *apps.Store {
	t.Helper()
	st, err := apps.NewStore(t.TempDir() + "/apps.json")
	if err != nil {
		t.Fatalf("app store: %v", err)
	}
	return st
}

func TestAdminMiddleware_ModeMatrix(t *testing.T) {
	okHandler := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}
	noHandler := func(w http.ResponseWriter, r *http.Request) {
		t.Helper()
		t.Fatal("handler must not run")
	}

	t.Run("tailnet-no-identity-401", func(t *testing.T) {
		srv := adminSplitServer(t)
		srv.authMode = AuthModeTailnet
		srv.identity = stubResolver{}
		w := httptest.NewRecorder()
		srv.AdminMiddleware(noHandler)(w, adminRequest(http.MethodPut, "/v1/admin/data-grants", "", `{}`))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("got %d, want 401", w.Code)
		}
	})

	t.Run("tailnet-identity-error-401", func(t *testing.T) {
		srv := adminSplitServer(t)
		srv.authMode = AuthModeTailnet
		srv.identity = stubResolver{err: context.DeadlineExceeded}
		w := httptest.NewRecorder()
		srv.AdminMiddleware(noHandler)(w, adminRequest(http.MethodPut, "/v1/admin/data-grants", "", `{}`))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("got %d, want 401", w.Code)
		}
	})

	t.Run("auto-admin-login-200", func(t *testing.T) {
		srv := adminSplitServer(t)
		srv.authMode = AuthModeAuto
		srv.identity = stubResolver{id: &PeerIdentity{LoginName: "alice@example.com", Source: "whois"}}
		w := httptest.NewRecorder()
		srv.AdminMiddleware(okHandler)(w, adminRequest(http.MethodPut, "/v1/admin/data-grants", "", `{}`))
		if w.Code != http.StatusOK {
			t.Fatalf("got %d, want 200; body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("auto-agent-key-403", func(t *testing.T) {
		srv := adminSplitServer(t)
		srv.authMode = AuthModeAuto
		w := httptest.NewRecorder()
		srv.AdminMiddleware(noHandler)(w, adminRequest(http.MethodPut, "/v1/admin/data-grants", "agent-key", `{}`))
		if w.Code != http.StatusForbidden {
			t.Fatalf("got %d, want 403", w.Code)
		}
	})

	t.Run("auto-tagged-with-agent-key-403", func(t *testing.T) {
		srv := adminSplitServer(t)
		srv.authMode = AuthModeAuto
		srv.identity = stubResolver{id: &PeerIdentity{
			LoginName: "tag:ci",
			Tags:      []string{"tag:ci"},
			Source:    "whois",
		}}
		w := httptest.NewRecorder()
		srv.AdminMiddleware(noHandler)(w, adminRequest(http.MethodPut, "/v1/admin/data-grants", "agent-key", `{}`))
		if w.Code != http.StatusForbidden {
			t.Fatalf("got %d, want 403", w.Code)
		}
	})

	t.Run("auto-no-credential-401", func(t *testing.T) {
		srv := adminSplitServer(t)
		srv.authMode = AuthModeAuto
		w := httptest.NewRecorder()
		srv.AdminMiddleware(noHandler)(w, adminRequest(http.MethodPut, "/v1/admin/data-grants", "", `{}`))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("got %d, want 401", w.Code)
		}
	})

	t.Run("api-key-identity-error-still-denied", func(t *testing.T) {
		srv := adminSplitServer(t)
		srv.authMode = AuthModeAPIKey
		srv.identity = stubResolver{err: context.DeadlineExceeded}
		w := httptest.NewRecorder()
		srv.AdminMiddleware(noHandler)(w, adminRequest(http.MethodPut, "/v1/admin/data-grants", "wrong", `{}`))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("got %d, want 401", w.Code)
		}
	})

	t.Run("x-api-key-header-admin", func(t *testing.T) {
		srv := adminSplitServer(t)
		req := httptest.NewRequest(http.MethodPut, "/v1/admin/data-grants", strings.NewReader(`{}`))
		req.Header.Set("X-Api-Key", "admin-key")
		w := httptest.NewRecorder()
		srv.AdminMiddleware(okHandler)(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("got %d, want 200", w.Code)
		}
	})
}

func TestCheckAdminAPIKey_EmptyDisabled(t *testing.T) {
	srv := &Server{adminAPIKey: ""}
	req := httptest.NewRequest(http.MethodGet, "/v1/admin/summary", nil)
	req.Header.Set("Authorization", "Bearer whatever")
	if srv.checkAdminAPIKey(req) {
		t.Fatal("empty admin key must not authenticate")
	}
	srv.adminAPIKey = "secret"
	req.Header.Set("Authorization", "Bearer secret")
	if !srv.checkAdminAPIKey(req) {
		t.Fatal("matching bearer should authenticate")
	}
	req2 := httptest.NewRequest(http.MethodGet, "/v1/admin/summary", nil)
	req2.Header.Set("X-Api-Key", "secret")
	if !srv.checkAdminAPIKey(req2) {
		t.Fatal("matching X-Api-Key should authenticate")
	}
	req3 := httptest.NewRequest(http.MethodGet, "/v1/admin/summary", nil)
	if srv.checkAdminAPIKey(req3) {
		t.Fatal("missing credential must not authenticate")
	}
}

func TestMatchAPIKey_EmptyKey(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer x")
	if matchAPIKey(req, "") {
		t.Fatal("empty key must not match")
	}
}

func TestValidateAuthCredentials(t *testing.T) {
	if err := validateAuthCredentials("nope", "k", ""); err == nil {
		t.Fatal("invalid auth-mode must error")
	}
	if err := validateAuthCredentials(AuthModeAPIKey, "", ""); err == nil {
		t.Fatal("api-key mode without any key must error")
	}
	if err := validateAuthCredentials(AuthModeAPIKey, "agent", ""); err != nil {
		t.Fatalf("agent key alone is valid for agents: %v", err)
	}
	if err := validateAuthCredentials(AuthModeAPIKey, "", "admin"); err != nil {
		t.Fatalf("admin key alone is valid: %v", err)
	}
	if err := validateAuthCredentials(AuthModeAuto, "", ""); err != nil {
		t.Fatalf("auto without keys is a warning, not fatal: %v", err)
	}
	if err := validateAuthCredentials(AuthModeAuto, "same", "same"); err != nil {
		t.Fatalf("equal keys warn but are valid: %v", err)
	}
	if err := validateAuthCredentials(AuthModeTailnet, "", ""); err != nil {
		t.Fatalf("tailnet mode needs no key: %v", err)
	}
}

func TestValidateListenAddr(t *testing.T) {
	// Loopback and Tailscale IPs are sound binds for Serve identity trust.
	for _, addr := range []string{
		"127.0.0.1:8080",
		"localhost:8080",
		"[::1]:8080",
		"100.64.0.5:8080",
		"100.127.255.254:8080",
		"[fd7a:115c:a1e0::1]:8080",
	} {
		if err := validateListenAddr(addr, AuthModeAuto); err != nil {
			t.Errorf("validateListenAddr(%q, auto) = %v, want nil", addr, err)
		}
		if err := validateListenAddr(addr, AuthModeTailnet); err != nil {
			t.Errorf("validateListenAddr(%q, tailnet) = %v, want nil", addr, err)
		}
	}

	// Wildcard and LAN binds with Serve trust would accept forged identity
	// headers from any peer that reaches the port.
	for _, addr := range []string{
		":8080",
		"0.0.0.0:8080",
		"[::]:8080",
		"192.168.1.50:8080",
		"10.0.0.5:8080",
		"example.com:8080",
	} {
		if err := validateListenAddr(addr, AuthModeAuto); err == nil {
			t.Errorf("validateListenAddr(%q, auto) = nil, want refusal", addr)
		}
		if err := validateListenAddr(addr, AuthModeTailnet); err == nil {
			t.Errorf("validateListenAddr(%q, tailnet) = nil, want refusal", addr)
		}
	}

	// api-key mode resolves no ambient identity: any bind is fine.
	if err := validateListenAddr(":8080", AuthModeAPIKey); err != nil {
		t.Fatalf("api-key mode must allow wildcard binds: %v", err)
	}
	if err := validateListenAddr("not-an-addr", AuthModeAPIKey); err != nil {
		t.Fatalf("api-key mode skips bind parsing: %v", err)
	}

	// Malformed listen addresses fail regardless of mode.
	if err := validateListenAddr("127.0.0.1", AuthModeAuto); err == nil {
		t.Fatal("missing port must error in tailnet modes")
	}
}

func TestIsTailnetListenIP(t *testing.T) {
	mustIP := func(s string) net.IP {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("bad ip %q", s)
		}
		return ip
	}
	if !isTailnetListenIP(mustIP("100.64.0.1")) {
		t.Error("100.64.0.1 is in the Tailscale CGNAT range")
	}
	if !isTailnetListenIP(mustIP("fd7a:115c:a1e0::1")) {
		t.Error("fd7a:115c:a1e0::1 is in the Tailscale ULA range")
	}
	if isTailnetListenIP(mustIP("192.168.1.5")) {
		t.Error("192.168.1.5 is a LAN address, not Tailscale")
	}
	if isTailnetListenIP(mustIP("100.0.0.1")) {
		t.Error("100.0.0.1 is below the CGNAT range")
	}
}

func TestHandleAdminRoutes_Unknown(t *testing.T) {
	srv := adminSplitServer(t)
	req := httptest.NewRequest(http.MethodGet, "/v1/admin/definitely-not-a-route", nil)
	req.Header.Set("Authorization", "Bearer admin-key")
	w := httptest.NewRecorder()
	dispatchAdmin(srv, w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404; body=%s", w.Code, w.Body.String())
	}
}

func TestHandleAuthRoutes_UnknownMethod(t *testing.T) {
	srv := adminSplitServer(t)
	req := httptest.NewRequest(http.MethodGet, "/v1/auth/spotify", nil)
	w := httptest.NewRecorder()
	dispatchAuth(srv, w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", w.Code)
	}
}

func TestIsTagIdentity_JoinedTagsOnly(t *testing.T) {
	// LoginName equals joined tags even without a tag: prefix on the first field.
	id := &PeerIdentity{LoginName: "a,b", Tags: []string{"a", "b"}}
	if !isTagIdentity(id) {
		t.Fatal("joined tags should count as tag identity")
	}
}

func TestRequestMethodAndHost_NilSafe(t *testing.T) {
	if requestMethod(nil) != "" {
		t.Fatal("nil request method should be empty")
	}
	if requestHost(nil) != "" {
		t.Fatal("nil request host should be empty")
	}
	req := httptest.NewRequest(http.MethodPost, "http://aegis.example/x", nil)
	if requestMethod(req) != http.MethodPost {
		t.Fatalf("got %q", requestMethod(req))
	}
	if requestHost(req) == "" {
		t.Fatal("expected host from URL")
	}
}

func TestSmallHelpers_Coverage(t *testing.T) {
	cfg := &Config{}
	cfg.EnsureService(Service{ID: "x", Name: "X", Action: "inject"})
	if cfg.GetService("x") == nil {
		t.Fatal("EnsureService should register service")
	}
	cfg.EnsureService(Service{ID: "x", Name: "Y", Action: "inject"})
	if cfg.GetService("x").Name != "X" {
		t.Fatal("EnsureService must not overwrite existing")
	}
	cfg.EnsureService(Service{ID: "  ", Name: "Z", Action: "inject"})
	if len(cfg.Services) != 1 {
		t.Fatalf("blank id must not insert, got %d", len(cfg.Services))
	}
}
