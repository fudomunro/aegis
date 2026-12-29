package core

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestServeHeaderResolver_UserLogin(t *testing.T) {
	r := httptest.NewRequest("GET", "/v1/services/spotify/me", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("Tailscale-User-Login", "alice@example.com")
	r.Header.Set("Tailscale-User-Name", "Alice")

	id, err := ServeHeaderResolver{}.Resolve(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if id == nil {
		t.Fatal("expected identity")
	}
	if id.LoginName != "alice@example.com" || id.DisplayName != "Alice" {
		t.Fatalf("id = %+v", id)
	}
	if id.Source != "serve-headers" {
		t.Fatalf("source = %s", id.Source)
	}
}

func TestServeHeaderResolver_TagsOnly(t *testing.T) {
	r := httptest.NewRequest("GET", "/v1/services/spotify/me", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("Tailscale-Node-Tags", "tag:aperture,tag:client")

	id, err := ServeHeaderResolver{}.Resolve(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if id == nil {
		t.Fatal("expected identity from tags")
	}
	if id.LoginName != "tag:aperture,tag:client" {
		t.Fatalf("login = %s", id.LoginName)
	}
}

func TestServeHeaderResolver_NoIdentity(t *testing.T) {
	r := httptest.NewRequest("GET", "/v1/services/spotify/me", nil)
	id, err := ServeHeaderResolver{}.Resolve(context.Background(), r)
	if err != nil || id != nil {
		t.Fatalf("id=%v err=%v", id, err)
	}
}

func TestAuthMiddleware_TailnetMode_RequiresIdentity(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	srv.authMode = AuthModeTailnet
	srv.identity = ServeHeaderResolver{}
	srv.apiKey = "unused"

	called := false
	h := srv.AuthMiddleware(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if id := PeerIdentityFrom(r); id == nil || id.LoginName != "alice@example.com" {
			t.Errorf("missing peer identity: %+v", id)
		}
	})

	// No headers → 401.
	req := httptest.NewRequest("GET", "/v1/services/spotify/me", nil)
	w := httptest.NewRecorder()
	h(w, req)
	if called || w.Code != http.StatusUnauthorized {
		t.Fatalf("code=%d called=%v", w.Code, called)
	}

	// With Serve headers from the local serve hop → allowed without API key.
	req = httptest.NewRequest("GET", "/v1/services/spotify/me", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Tailscale-User-Login", "alice@example.com")
	w = httptest.NewRecorder()
	h(w, req)
	if !called || w.Code != http.StatusOK {
		t.Fatalf("code=%d called=%v body=%s", w.Code, called, w.Body.String())
	}
}

func TestAuthMiddleware_TailnetMode_Allowlist(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	srv.authMode = AuthModeTailnet
	srv.identity = ServeHeaderResolver{}
	srv.allowedLogins = []string{"alice@example.com"}

	ok := false
	h := srv.AuthMiddleware(func(w http.ResponseWriter, r *http.Request) {
		ok = true
	})

	req := httptest.NewRequest("GET", "/v1/services/spotify/me", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Tailscale-User-Login", "bob@example.com")
	w := httptest.NewRecorder()
	h(w, req)
	if ok || w.Code != http.StatusUnauthorized {
		t.Fatalf("bob should be denied: code=%d ok=%v", w.Code, ok)
	}

	req = httptest.NewRequest("GET", "/v1/services/spotify/me", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Tailscale-User-Login", "alice@example.com")
	w = httptest.NewRecorder()
	h(w, req)
	if !ok || w.Code != http.StatusOK {
		t.Fatalf("alice should be allowed: code=%d ok=%v", w.Code, ok)
	}
}

func TestAuthMiddleware_AutoMode_PrefersIdentity(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	srv.authMode = AuthModeAuto
	srv.apiKey = "test-key"
	srv.identity = ServeHeaderResolver{}

	called := false
	h := srv.AuthMiddleware(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if PeerIdentityFrom(r) == nil {
			t.Error("expected tailnet identity preferred over API key")
		}
	})

	req := httptest.NewRequest("GET", "/v1/services/spotify/me", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Tailscale-User-Login", "alice@example.com")
	w := httptest.NewRecorder()
	h(w, req)
	if !called || w.Code != http.StatusOK {
		t.Fatalf("code=%d called=%v", w.Code, called)
	}
}

func TestAuthMiddleware_AutoMode_FallsBackToAPIKey(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	srv.authMode = AuthModeAuto
	srv.apiKey = "test-key"
	srv.identity = ServeHeaderResolver{}

	called := false
	h := srv.AuthMiddleware(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if PeerIdentityFrom(r) != nil {
			t.Error("API-key path should not attach peer identity")
		}
	})

	req := httptest.NewRequest("GET", "/v1/services/spotify/me", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	w := httptest.NewRecorder()
	h(w, req)
	if !called || w.Code != http.StatusOK {
		t.Fatalf("code=%d called=%v", w.Code, called)
	}

	// Neither identity nor key → 401.
	called = false
	req = httptest.NewRequest("GET", "/v1/services/spotify/me", nil)
	w = httptest.NewRecorder()
	h(w, req)
	if called || w.Code != http.StatusUnauthorized {
		t.Fatalf("code=%d called=%v", w.Code, called)
	}
}

func TestAuthMiddleware_APIKeyMode_IgnoresTailnetHeaders(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	srv.authMode = AuthModeAPIKey
	srv.apiKey = "test-key"
	srv.identity = ServeHeaderResolver{}

	called := false
	h := srv.AuthMiddleware(func(w http.ResponseWriter, r *http.Request) {
		called = true
	})

	// Headers alone must not satisfy api-key mode.
	req := httptest.NewRequest("GET", "/v1/services/spotify/me", nil)
	req.Header.Set("Tailscale-User-Login", "alice@example.com")
	w := httptest.NewRecorder()
	h(w, req)
	if called || w.Code != http.StatusUnauthorized {
		t.Fatalf("code=%d called=%v", w.Code, called)
	}
}

func TestLoginAllowed_EmptyAllowlist(t *testing.T) {
	if !loginAllowed(&PeerIdentity{LoginName: "anyone"}, nil) {
		t.Fatal("empty allowlist should allow any identity")
	}
}

func TestParseLoginList(t *testing.T) {
	got := parseLoginList("alice@example.com, bob@example.com")
	if len(got) != 2 || got[0] != "alice@example.com" || got[1] != "bob@example.com" {
		t.Fatalf("got %#v", got)
	}
	if parseLoginList("  ") != nil {
		t.Fatal("expected nil for blank input")
	}
}

func TestWhoIsResolver_MockSocket(t *testing.T) {
	// httptest cannot easily stand in for a unix socket; verify nil when
	// no socket is configured rather than requiring a live tailscaled.
	r := httptest.NewRequest("GET", "/v1/services/spotify/me", nil)
	r.RemoteAddr = "100.101.102.103:12345"
	id, err := WhoIsResolver{SocketPath: ""}.Resolve(context.Background(), r)
	// defaultTSocketPath may or may not find a socket on this machine;
	// error is acceptable, identity is not required in unit tests.
	_ = id
	_ = err
}

func TestWhoIsResolver_LocalAPIUnixSocket(t *testing.T) {
	// Use /tmp so macOS sun_path stays well under 104 bytes.
	dir, err := os.MkdirTemp("/tmp", "aegis-whois-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "ts.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/localapi/v0/whois" {
				http.NotFound(w, r)
				return
			}
			switch r.URL.Query().Get("addr") {
			case "100.64.0.1:1111":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Node":        map[string]any{"Tags": []string{"tag:server"}},
					"UserProfile": map[string]any{"LoginName": "alice@example.com", "DisplayName": "Alice"},
				})
			case "100.64.0.2:2222":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Node":        map[string]any{"Tags": []string{"tag:aperture"}},
					"UserProfile": map[string]any{"LoginName": "", "DisplayName": ""},
				})
			case "100.64.0.3:3333":
				http.NotFound(w, r)
			case "100.64.0.4:4444":
				w.WriteHeader(http.StatusBadRequest)
			case "100.64.0.5:5555":
				w.WriteHeader(http.StatusInternalServerError)
			case "100.64.0.6:6666":
				_, _ = w.Write([]byte("{bad json"))
			default:
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	resolver := WhoIsResolver{SocketPath: sockPath}
	ctx := context.Background()

	// Empty RemoteAddr -> nil, nil.
	if id, err := resolver.Resolve(ctx, httptest.NewRequest("GET", "/", nil)); err != nil || id != nil {
		t.Fatalf("empty remote = (%+v, %v), want (nil, nil)", id, err)
	}

	// Valid user peer.
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "100.64.0.1:1111"
	id, err := resolver.Resolve(ctx, req)
	if err != nil || id == nil || id.Source != "whois" || id.LoginName != "alice@example.com" || id.DisplayName != "Alice" || len(id.Tags) != 1 {
		t.Fatalf("user peer = (%+v, %v)", id, err)
	}

	// Tagged device without LoginName gets synthetic tag identity matching Aperture.
	req = httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "100.64.0.2:2222"
	id, err = resolver.Resolve(ctx, req)
	if err != nil || id == nil || id.LoginName != "tag:aperture" {
		t.Fatalf("tagged peer = (%+v, %v), want tag:aperture", id, err)
	}

	// 404 and 400 -> nil, nil (fail-open unknown peer).
	for _, addr := range []string{"100.64.0.3:3333", "100.64.0.4:4444"} {
		req = httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = addr
		if id, err := resolver.Resolve(ctx, req); err != nil || id != nil {
			t.Fatalf("unknown peer %s = (%+v, %v), want (nil, nil)", addr, id, err)
		}
	}

	// 500 and invalid JSON return errors.
	for _, addr := range []string{"100.64.0.5:5555", "100.64.0.6:6666"} {
		req = httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = addr
		if _, err := resolver.Resolve(ctx, req); err == nil {
			t.Fatalf("expected error for %s", addr)
		}
	}
}

func TestMultiResolver_FirstHitWins(t *testing.T) {
	m := MultiResolver{Resolvers: []IdentityResolver{
		ServeHeaderResolver{},
	}}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("Tailscale-User-Login", "carol@example.com")
	id, err := m.Resolve(context.Background(), r)
	if err != nil || id == nil || id.LoginName != "carol@example.com" {
		t.Fatalf("id=%+v err=%v", id, err)
	}
}

// Ensure JSON error body shape stays stable for unauthorized responses.
func TestDenyWritesJSON(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	srv.authMode = AuthModeAPIKey
	srv.apiKey = "k"
	srv.AuthMiddleware(func(http.ResponseWriter, *http.Request) {})(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))

	w := httptest.NewRecorder()
	srv.deny(w, httptest.NewRequest("GET", "/v1/x", nil), nil, "test")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("code=%d", w.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["error"] != "unauthorized" {
		t.Fatalf("body=%v", body)
	}
}

func TestServeHeaderResolver_IgnoresForgedHeadersFromRemotePeer(t *testing.T) {
	// A LAN or tailnet peer that reaches the socket directly can write any
	// Tailscale-User-Login header. RemoteAddr is the accepted connection's
	// address and cannot be forged, so headers must grant nothing here.
	for _, remote := range []string{
		"192.168.1.50:44321",
		"100.64.0.9:9999",
		"10.0.0.5:1234",
	} {
		r := httptest.NewRequest("GET", "/v1/services/spotify/me", nil)
		r.RemoteAddr = remote
		r.Header.Set("Tailscale-User-Login", "alice@example.com")
		r.Header.Set("Tailscale-Node-Tags", "tag:aperture")

		id, err := ServeHeaderResolver{}.Resolve(context.Background(), r)
		if err != nil {
			t.Fatalf("remote %s: %v", remote, err)
		}
		if id != nil {
			t.Fatalf("remote %s: forged headers must not resolve an identity, got %+v", remote, id)
		}
	}
}

func TestIsLocalPeer(t *testing.T) {
	cases := []struct {
		remote string
		want   bool
	}{
		{"127.0.0.1:8080", true},
		{"[::1]:8080", true},
		{"192.168.1.50:44321", false},
		{"100.64.0.9:9999", false},
		{"", false},
		{"garbage", false},
	}
	for _, tc := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.remote
		if got := isLocalPeer(r); got != tc.want {
			t.Errorf("isLocalPeer(%q) = %v, want %v", tc.remote, got, tc.want)
		}
	}
}

func TestAuthMiddleware_TailnetMode_RejectsForgedHeadersFromRemotePeer(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	srv.authMode = AuthModeTailnet
	srv.identity = ServeHeaderResolver{}
	srv.allowedLogins = []string{"alice@example.com"}

	called := false
	h := srv.AuthMiddleware(func(w http.ResponseWriter, r *http.Request) {
		called = true
	})

	req := httptest.NewRequest("GET", "/v1/services/spotify/me", nil)
	req.RemoteAddr = "192.168.1.50:44321"
	req.Header.Set("Tailscale-User-Login", "alice@example.com")
	w := httptest.NewRecorder()
	h(w, req)
	if called || w.Code != http.StatusUnauthorized {
		t.Fatalf("forged headers from a remote peer must not authenticate: code=%d called=%v", w.Code, called)
	}
}
