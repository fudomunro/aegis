package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/admin"
	"github.com/fudomunro/aegis/internal/admin/apps"
	"github.com/fudomunro/aegis/internal/admin/scopes"
	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/metrics"
	"github.com/fudomunro/aegis/internal/core/policy"
	"github.com/fudomunro/aegis/internal/core/tokens"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

func flowTestServer() *Server {
	cfg := &Config{
		Connections: map[string]Connection{
			"spotify": {
				Name:         "Spotify",
				ClientID:     "client-id-value",
				ClientSecret: "super-secret-value",
				AuthURL:      "https://accounts.spotify.com/authorize",
				TokenURL:     "https://accounts.spotify.com/api/token",
				Scopes:       []string{"user-library-read"},
			},
			"google": {
				Name:         "Google",
				ClientID:     "yt-id",
				ClientSecret: "yt-secret",
				AuthURL:      "https://accounts.google.com/o/oauth2/v2/auth",
				TokenURL:     "https://oauth2.googleapis.com/token",
				Scopes:       []string{"youtube.readonly"},
			},
		},
		Services: []Service{
			{
				ID:          "spotify",
				Name:        "Spotify",
				Action:      "inject",
				Endpoint:    "https://api.spotify.com/v1",
				CacheTTL:    Duration{Duration: 10 * time.Minute},
				Connection:  "spotify",
				OAuthScopes: []string{"user-library-read"},
			},
			{
				ID:         "youtube-music",
				Name:       "YouTube Music",
				Action:     "inject",
				Connection: "google",
			},
			{
				ID:         "google-photos",
				Name:       "Google Photos",
				Action:     "inject",
				Connection: "google",
			},
			// Static PAT in headers (service_connections overlay) — not OAuth.
			{
				ID:     "ynab",
				Name:   "YNAB",
				Action: "inject",
				Headers: map[string]string{
					"Authorization": "Bearer ynab-pat-secret",
				},
			},
			{ID: "tidal", Name: "Tidal", Action: "block"},
		},
	}
	srv := testServerWithBase(cfg, "https://aegis.example.com")
	srv.connectors["spotify"] = connectors.NewSpotifyConnector(srv)
	srv.connectors["youtube-music"] = connectors.NewYouTubeMusicConnector(srv)
	srv.connectors["google-photos"] = connectors.NewGooglePhotosConnector(srv)
	srv.tokens.Tokens["spotify"] = &tokens.OAuthToken{
		AccessToken:  "access-token-secret",
		RefreshToken: "refresh-token-secret",
		Expiry:       time.Now().Add(time.Hour),
		Scopes:       []string{"user-library-read"},
	}
	srv.tokens.Tokens["google"] = &tokens.OAuthToken{
		AccessToken:  "yt-access-secret",
		RefreshToken: "yt-refresh-secret",
		Expiry:       time.Now().Add(-time.Hour),
		Scopes:       []string{"youtube.readonly"},
	}
	return srv
}

func TestHandleAdminFlow_Topology(t *testing.T) {
	srv := flowTestServer()

	req := httptest.NewRequest("GET", "/v1/admin/flow", nil)
	req.Header.Set("X-Api-Key", "test-key")
	w := httptest.NewRecorder()
	srv.AuthMiddleware(srv.admin().HandleAdminFlow)(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}

	raw := w.Body.String()
	for _, secret := range []string{
		"super-secret-value",
		"access-token-secret",
		"refresh-token-secret",
		"client-id-value",
		"yt-access-secret",
		"yt-refresh-secret",
		"gp-secret",
		"ynab-pat-secret",
	} {
		if strings.Contains(raw, secret) {
			t.Fatalf("flow response leaked secret %q", secret)
		}
	}

	var topo admin.FlowTopology
	if err := json.Unmarshal(w.Body.Bytes(), &topo); err != nil {
		t.Fatalf("parse flow: %v", err)
	}

	if topo.Runtime.AuthMode != AuthModeAPIKey {
		t.Fatalf("auth mode = %q", topo.Runtime.AuthMode)
	}
	if topo.Narrative == "" {
		t.Fatal("expected narrative")
	}

	byID := map[string]admin.FlowNode{}
	for _, n := range topo.Nodes {
		byID[n.ID] = n
	}
	for _, id := range []string{"agents", "aperture", "aegis", "tokens", "cache", "search", "svc:spotify", "svc:tidal"} {
		if _, ok := byID[id]; !ok {
			t.Fatalf("missing node %q", id)
		}
	}

	if byID["svc:spotify"].Status != admin.FlowStatusConnected {
		t.Fatalf("spotify status = %q, want connected", byID["svc:spotify"].Status)
	}
	if byID["svc:youtube-music"].Status != admin.FlowStatusExpired {
		t.Fatalf("youtube status = %q, want expired", byID["svc:youtube-music"].Status)
	}
	// Photos shares the Google connection, so it inherits the same token status.
	if byID["svc:google-photos"].Status != admin.FlowStatusExpired {
		t.Fatalf("photos status = %q, want expired", byID["svc:google-photos"].Status)
	}
	if byID["svc:tidal"].Status != admin.FlowStatusBlocked {
		t.Fatalf("tidal status = %q, want blocked", byID["svc:tidal"].Status)
	}

	if byID["aegis"].Parent != "aperture" {
		t.Fatalf("aegis parent = %q, want aperture", byID["aegis"].Parent)
	}
	if byID["tokens"].Parent != "aegis" {
		t.Fatalf("tokens parent = %q, want aegis", byID["tokens"].Parent)
	}
	if byID["cache"].Parent != "aegis" {
		t.Fatalf("cache parent = %q, want aegis", byID["cache"].Parent)
	}
	if byID["cache"].Label != "Data cache" {
		t.Fatalf("cache label = %q, want Data cache", byID["cache"].Label)
	}
	if byID["search"].Parent != "aegis" {
		t.Fatalf("search parent = %q, want aegis", byID["search"].Parent)
	}
	if byID["search"].Label != "Search index" {
		t.Fatalf("search label = %q, want Search index", byID["search"].Label)
	}
	if byID["search"].Status != "disabled" {
		// This test server runs without a search index.
		t.Fatalf("search status = %q, want disabled", byID["search"].Status)
	}

	// Token vault lists held connections as child nodes (issue #32 map cleanup).
	var tokenChildren []string
	for _, n := range topo.Nodes {
		if n.Parent == "tokens" && n.Kind == admin.FlowKindToken {
			tokenChildren = append(tokenChildren, n.ID)
		}
	}
	if len(tokenChildren) == 0 {
		t.Fatal("expected token vault children for held tokens")
	}
	foundSpotifyToken := false
	for _, id := range tokenChildren {
		if id == "tok:spotify" {
			foundSpotifyToken = true
		}
	}
	if !foundSpotifyToken {
		t.Fatalf("token children = %v, want tok:spotify", tokenChildren)
	}
	if byID["tok:spotify"].Label == "" {
		t.Fatal("expected token child label")
	}
	// YNAB holds a PAT in headers, not tokens.json — still belongs in the vault.
	if _, ok := byID["tok:ynab"]; !ok {
		t.Fatalf("token children = %v, want tok:ynab", tokenChildren)
	}
	if byID["tok:ynab"].Detail == "" || !strings.Contains(byID["tok:ynab"].Detail, "API token") {
		t.Fatalf("ynab vault detail = %q, want API token label", byID["tok:ynab"].Detail)
	}
	if byID["svc:ynab"].Status != admin.FlowStatusConnected {
		t.Fatalf("ynab status = %q, want connected", byID["svc:ynab"].Status)
	}
	if byID["svc:spotify"].ConnectionID == "" {
		t.Fatal("expected service connection_id for token-origin auth edges")
	}

	hasLibraryType := false
	hasReadablePlaylists := false
	for _, dt := range topo.Kinds {
		if dt.Kind == "library" {
			hasLibraryType = true
		}
		if dt.ID == "playlists" && dt.Kind == "library" && dt.Readable && len(dt.Providers) > 0 {
			hasReadablePlaylists = true
		}
	}
	if !hasLibraryType {
		t.Fatal("expected library kinds in topology")
	}
	if !hasReadablePlaylists {
		t.Fatal("expected readable playlists kind with providers")
	}
	for _, dt := range topo.Kinds {
		if dt.Kind != "library" {
			t.Fatalf("map kind %q kind = %q, want library only (proxy chips removed)", dt.ID, dt.Kind)
		}
	}
	if len(topo.Kinds) != len(topo.Libraries) {
		t.Fatalf("kinds = %d, libraries = %d; map chips should match synced library kinds",
			len(topo.Kinds), len(topo.Libraries))
	}

	hasPhotoNote := false
	for _, note := range byID["svc:google-photos"].Notes {
		if strings.Contains(strings.ToLower(note), "photo bytes") {
			hasPhotoNote = true
		}
	}
	if !hasPhotoNote {
		t.Fatal("expected photo-bytes note on google-photos node")
	}

	foundHook := false
	foundDenied := false
	foundLibrary := false
	for _, e := range topo.Edges {
		if e.From == "aperture" && e.To == "aegis" && e.Style == admin.FlowEdgeHook {
			foundHook = true
		}
		if e.From == "aegis" && e.To == "svc:tidal" && e.Style == admin.FlowEdgeDenied {
			foundDenied = true
		}
		if e.From == "svc:spotify" && e.To == "aegis" && e.Style == admin.FlowEdgeLibrary {
			foundLibrary = true
		}
	}
	if !foundHook {
		t.Fatal("expected aperture → aegis hook edge")
	}
	if !foundDenied {
		t.Fatal("expected aegis → tidal denied edge")
	}
	if !foundLibrary {
		t.Fatal("expected spotify → aegis library fan-in edge")
	}

	var playlists *admin.FlowLibrary
	for i := range topo.Libraries {
		if topo.Libraries[i].ID == "playlists" {
			playlists = &topo.Libraries[i]
		}
	}
	if playlists == nil {
		t.Fatal("expected playlists library entry")
	}
	if len(playlists.Providers) == 0 {
		t.Fatal("expected playlist providers")
	}
	for _, p := range playlists.Providers {
		if p == "tidal" {
			t.Fatal("blocked services must not appear as library providers")
		}
	}
}

func TestHandleAdminFlow_MethodNotAllowed(t *testing.T) {
	srv := flowTestServer()
	req := httptest.NewRequest("POST", "/v1/admin/flow", nil)
	req.Header.Set("X-Api-Key", "test-key")
	w := httptest.NewRecorder()
	srv.AuthMiddleware(srv.admin().HandleAdminFlow)(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", w.Code)
	}
}

func TestAdminFlow_RouteRequiresAuth(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	req := httptest.NewRequest("GET", "/v1/admin/flow", nil)
	w := httptest.NewRecorder()
	dispatchAdmin(srv, w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}

	req = httptest.NewRequest("GET", "/v1/admin/flow", nil)
	req.Header.Set("X-Api-Key", "test-key")
	w = httptest.NewRecorder()
	dispatchAdmin(srv, w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("authorized status = %d, body=%s", w.Code, w.Body.String())
	}
}

func TestHandleAdminFlow_StatsBlock(t *testing.T) {
	srv := flowTestServer()
	srv.recordAccess(metrics.AccessEvent{
		Agent:   "alice@example.com",
		Surface: metrics.MetricSurfaceService,
		Target:  "spotify",
		Kind:    "tracks",
		Cache:   metrics.MetricCacheMiss,
	})
	srv.recordAccess(metrics.AccessEvent{
		Agent:   "alice@example.com",
		Surface: metrics.MetricSurfaceLibrary,
		Target:  "playlists",
		Kind:    "playlists",
		Cache:   metrics.MetricCacheHit,
	})
	srv.recordAccess(metrics.AccessEvent{
		Agent:   "bob@example.com",
		Surface: metrics.MetricSurfaceService,
		Target:  "spotify",
		Kind:    "playlists",
	})

	req := httptest.NewRequest("GET", "/v1/admin/flow?window=1h", nil)
	req.Header.Set("X-Api-Key", "test-key")
	w := httptest.NewRecorder()
	srv.AuthMiddleware(srv.admin().HandleAdminFlow)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}

	raw := w.Body.String()
	for _, secret := range []string{
		"alice@example.com", // sample may include logins — that's ok for admin
		"super-secret-value",
		"access-token-secret",
	} {
		if secret == "alice@example.com" {
			continue
		}
		if strings.Contains(raw, secret) {
			t.Fatalf("flow leaked secret %q", secret)
		}
	}
	// Login names are admin-visible samples; tokens must not appear.
	if strings.Contains(raw, "access-token-secret") {
		t.Fatal("stats must not include OAuth tokens")
	}

	var topo admin.FlowTopology
	if err := json.Unmarshal(w.Body.Bytes(), &topo); err != nil {
		t.Fatalf("parse flow: %v", err)
	}
	if topo.Stats.Window != "1h" {
		t.Fatalf("window = %q, want 1h", topo.Stats.Window)
	}
	if len(topo.Stats.Windows) != 3 {
		t.Fatalf("windows = %v", topo.Stats.Windows)
	}
	if topo.Stats.Agents.Distinct != 2 {
		t.Fatalf("agents = %d, want 2", topo.Stats.Agents.Distinct)
	}
	if topo.Stats.Services["spotify"].Hits != 2 {
		t.Fatalf("spotify hits = %d, want 2", topo.Stats.Services["spotify"].Hits)
	}
	if topo.Stats.Libraries["playlists"].Hits != 1 {
		t.Fatalf("playlists hits = %d, want 1", topo.Stats.Libraries["playlists"].Hits)
	}

	byID := map[string]admin.FlowNode{}
	for _, n := range topo.Nodes {
		byID[n.ID] = n
	}
	if byID["svc:spotify"].Hits != 2 {
		t.Fatalf("spotify node hits = %d, want 2", byID["svc:spotify"].Hits)
	}
	if byID["agents"].Agents != 2 {
		t.Fatalf("agents node agents = %d, want 2", byID["agents"].Agents)
	}

	// Data grants on the map's left side (issue #425): the agent grant holds
	// the caller identities and the kinds they could access and used.
	if len(topo.Stats.Agents.Detail) != 2 {
		t.Fatalf("agent detail = %d, want 2", len(topo.Stats.Agents.Detail))
	}
	var agentGrant *admin.FlowDataGrant
	for i := range topo.Grants {
		if topo.Grants[i].ID == "agent" {
			agentGrant = &topo.Grants[i]
		}
	}
	if agentGrant == nil {
		t.Fatalf("missing agent data grant in %v", topo.Grants)
	}
	if agentGrant.Kind != admin.FlowGrantAgent {
		t.Fatalf("agent grant kind = %q, want %q", agentGrant.Kind, admin.FlowGrantAgent)
	}
	clientByID := map[string]admin.FlowGrantClient{}
	for _, c := range agentGrant.Clients {
		clientByID[c.ID] = c
	}
	for _, id := range []string{"alice@example.com", "bob@example.com", "api-key"} {
		if _, ok := clientByID[id]; !ok {
			t.Fatalf("missing grant client %q in %v", id, agentGrant.Clients)
		}
	}
	if clientByID["alice@example.com"].Hits != 2 {
		t.Fatalf("alice grant client hits = %d, want 2", clientByID["alice@example.com"].Hits)
	}
	kindByID := map[string]admin.FlowGrantKind{}
	for _, k := range agentGrant.Kinds {
		kindByID[k.ID] = k
	}
	if kindByID["tracks"].Hits != 1 {
		t.Fatalf("tracks grant kind hits = %d, want 1", kindByID["tracks"].Hits)
	}
	// Alice's library fetch and Bob's proxy read both touched playlists.
	if kindByID["playlists"].Hits != 2 {
		t.Fatalf("playlists grant kind hits = %d, want 2", kindByID["playlists"].Hits)
	}
	if kindByID["tracks"].Level == shared.AccessNone || kindByID["tracks"].Level == "" {
		t.Fatalf("tracks grant level = %q, want a real level", kindByID["tracks"].Level)
	}

	foundGrantServiceEdge := false
	foundGrantLibraryEdge := false
	for _, e := range topo.Edges {
		if e.From == "grant:agent" && e.To == "svc:spotify" {
			foundGrantServiceEdge = true
		}
		if e.From == "grant:agent" && e.To == "lib:playlists" && e.Style == admin.FlowEdgeData {
			foundGrantLibraryEdge = true
		}
	}
	if foundGrantServiceEdge {
		t.Fatal("did not expect grant → service edge; map should focus on kinds")
	}
	if !foundGrantLibraryEdge {
		t.Fatal("expected grant → library data edge")
	}
}

func TestHandleAdminFlow_AgentDetailWithoutHits(t *testing.T) {
	srv := flowTestServer()
	req := httptest.NewRequest("GET", "/v1/admin/flow", nil)
	req.Header.Set("X-Api-Key", "test-key")
	w := httptest.NewRecorder()
	srv.AuthMiddleware(srv.admin().HandleAdminFlow)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var topo admin.FlowTopology
	if err := json.Unmarshal(w.Body.Bytes(), &topo); err != nil {
		t.Fatalf("parse flow: %v", err)
	}
	if len(topo.Stats.Agents.Detail) != 0 {
		t.Fatalf("expected empty agent detail with no traffic, got %v", topo.Stats.Agents.Detail)
	}
	// The issued data grants still render (issue #425) — with no usage.
	if len(topo.Grants) == 0 {
		t.Fatal("expected the agent data grant even without traffic")
	}
	if topo.Grants[0].ID != "agent" || topo.Grants[0].Hits != 0 {
		t.Fatalf("agent grant = %+v, want zero hits", topo.Grants[0])
	}
}

func TestHandleAdminFlow_DataGrantsByClient(t *testing.T) {
	srv := flowTestServer()

	appStore, err := apps.NewStore(filepath.Join(t.TempDir(), "apps.json"))
	if err != nil {
		t.Fatalf("apps.NewStore: %v", err)
	}
	for _, app := range []apps.AppCreateRequest{
		{ID: "demo", Name: "Demo app", Scopes: shared.GrantMap{"tracks": shared.AccessRead, "freebusy": shared.AccessRead}},
		{ID: "revoked", Name: "Revoked app", Scopes: shared.GrantMap{"tracks": shared.AccessRead}},
	} {
		if _, _, err := appStore.Create(app); err != nil {
			t.Fatalf("create app %s: %v", app.ID, err)
		}
	}
	disabled := true
	if _, err := appStore.Update("revoked", apps.AppUpdateRequest{Disabled: &disabled}); err != nil {
		t.Fatalf("disable app: %v", err)
	}
	scopeStore, err := scopes.NewStore(filepath.Join(t.TempDir(), "data_scopes.json"))
	if err != nil {
		t.Fatalf("scopes.NewStore: %v", err)
	}
	if _, _, err := scopeStore.Create(scopes.CreateRequest{
		ID:       "family",
		Name:     "Family",
		ReadOnly: true,
		Grants:   policy.DataGrants{"playlists": {Default: shared.AccessRead}},
	}); err != nil {
		t.Fatalf("create scope: %v", err)
	}
	srv.apps = appStore
	srv.scopes = scopeStore

	srv.recordAccess(metrics.AccessEvent{Agent: "app:demo", Surface: metrics.MetricSurfaceLibrary, Target: "tracks", Kind: "tracks"})
	srv.recordAccess(metrics.AccessEvent{Agent: "app:demo", Surface: metrics.MetricSurfaceLibrary, Target: "tracks", Kind: "tracks"})
	srv.recordAccess(metrics.AccessEvent{Agent: "scope:family", Surface: metrics.MetricSurfaceLibrary, Target: "playlists", Kind: "playlists"})
	srv.recordAccess(metrics.AccessEvent{Agent: "app:gone", Surface: metrics.MetricSurfaceLibrary, Target: "tracks", Kind: "tracks"})

	req := httptest.NewRequest("GET", "/v1/admin/flow?window=1h", nil)
	req.Header.Set("X-Api-Key", "test-key")
	w := httptest.NewRecorder()
	srv.AuthMiddleware(srv.admin().HandleAdminFlow)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var topo admin.FlowTopology
	if err := json.Unmarshal(w.Body.Bytes(), &topo); err != nil {
		t.Fatalf("parse flow: %v", err)
	}

	grantByID := map[string]admin.FlowDataGrant{}
	var order []string
	for _, g := range topo.Grants {
		grantByID[g.ID] = g
		order = append(order, g.ID)
	}
	if len(order) == 0 || order[0] != "agent" {
		t.Fatalf("grant order = %v, want agent first", order)
	}

	demo := grantByID["app:demo"]
	if demo.Kind != admin.FlowGrantApp || demo.Disabled {
		t.Fatalf("demo grant = %+v", demo)
	}
	if demo.Hits != 2 {
		t.Fatalf("demo hits = %d, want 2", demo.Hits)
	}
	demoKinds := map[string]admin.FlowGrantKind{}
	for _, k := range demo.Kinds {
		demoKinds[k.ID] = k
	}
	if k := demoKinds["tracks"]; k.Level != shared.AccessRead || k.Hits != 2 {
		t.Fatalf("demo tracks = %+v, want read with 2 hits", k)
	}
	if k := demoKinds["freebusy"]; k.Level != shared.AccessRead || k.Hits != 0 {
		t.Fatalf("demo freebusy = %+v, want read with no hits", k)
	}

	family := grantByID["scope:family"]
	if family.Kind != admin.FlowGrantInvite || !family.ReadOnly {
		t.Fatalf("family grant = %+v", family)
	}
	foundPlaylists := false
	for _, k := range family.Kinds {
		if k.ID == "playlists" {
			foundPlaylists = true
			if k.Level != shared.AccessRead || k.Hits != 1 {
				t.Fatalf("family playlists = %+v, want read with 1 hit", k)
			}
		}
	}
	if !foundPlaylists {
		t.Fatalf("family kinds = %+v, want playlists", family.Kinds)
	}

	if revoked := grantByID["app:revoked"]; !revoked.Disabled {
		t.Fatalf("revoked grant = %+v, want disabled", revoked)
	}

	// Usage without an issued grant stays visible (revoked or removed
	// credential) so "what is being accessed, and by who" loses no caller.
	orphan := grantByID["app:gone"]
	if !orphan.Disabled {
		t.Fatalf("orphan grant = %+v, want disabled", orphan)
	}
	if len(orphan.Kinds) != 0 {
		t.Fatalf("orphan kinds = %+v, want none granted", orphan.Kinds)
	}
	if orphan.Hits != 1 {
		t.Fatalf("orphan hits = %d, want 1", orphan.Hits)
	}

	foundEdge := false
	for _, e := range topo.Edges {
		if e.From == "grant:app:demo" && e.To == "lib:tracks" && e.Style == admin.FlowEdgeData {
			foundEdge = true
		}
	}
	if !foundEdge {
		t.Fatal("expected grant:app:demo → lib:tracks edge")
	}
}

func TestHandleAdminFlow_WindowParam(t *testing.T) {
	srv := flowTestServer()
	srv.recordAccess(metrics.AccessEvent{
		Agent:   "alice@example.com",
		Surface: metrics.MetricSurfaceService,
		Target:  "spotify",
		At:      time.Now().Add(-10 * time.Minute),
	})

	for _, tc := range []struct {
		query string
		want  string
		hits  int
	}{
		{"", "1h", 1},
		{"window=5m", "5m", 0},
		{"window=1h", "1h", 1},
		{"window=24h", "24h", 1},
		{"window=bogus", "1h", 1},
	} {
		req := httptest.NewRequest("GET", "/v1/admin/flow?"+tc.query, nil)
		req.Header.Set("X-Api-Key", "test-key")
		w := httptest.NewRecorder()
		srv.AuthMiddleware(srv.admin().HandleAdminFlow)(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("query %q status = %d", tc.query, w.Code)
		}
		var topo admin.FlowTopology
		if err := json.Unmarshal(w.Body.Bytes(), &topo); err != nil {
			t.Fatalf("parse %q: %v", tc.query, err)
		}
		if topo.Stats.Window != tc.want {
			t.Fatalf("query %q window = %q, want %q", tc.query, topo.Stats.Window, tc.want)
		}
		if got := topo.Stats.Services["spotify"].Hits; got != tc.hits {
			t.Fatalf("query %q spotify hits = %d, want %d", tc.query, got, tc.hits)
		}
	}
}

func TestAdminFlow_HTMLIncludesMap(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	req := httptest.NewRequest("GET", "/v1/admin", nil)
	w := httptest.NewRecorder()
	srv.admin().HandleAdmin(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, `id="tab-home" href="/"`) {
		t.Fatal("expected Aegis home link")
	}
	if !strings.Contains(body, "/v1/admin/flow") {
		t.Fatal("expected flow API reference")
	}
	if !strings.Contains(body, "map-svg-wrap") {
		t.Fatal("expected map svg container")
	}
	if !strings.Contains(body, "data-flow-window") {
		t.Fatal("expected access-stats window picker")
	}
	if !strings.Contains(body, "FLOW_ICONS") {
		t.Fatal("expected map icon set")
	}
	if !strings.Contains(body, "map-recent") {
		t.Fatal("expected recent access panel")
	}
	if !strings.Contains(body, "edgeStrokeWidth") {
		t.Fatal("expected hit-scaled edge width")
	}
	if !strings.Contains(body, "flowGatewayPath") {
		t.Fatal("expected simplified gateway bi-arrow")
	}
	if !strings.Contains(body, "marker-start") {
		t.Fatal("expected bidirectional gateway markers")
	}
	if !strings.Contains(body, "typeItems") {
		t.Fatal("expected kind row access arrows")
	}
	if !strings.Contains(body, "connection_id") {
		t.Fatal("expected service connection_id for token-origin auth arrows")
	}
	if !strings.Contains(body, "grantItems") {
		t.Fatal("expected data grant card layout")
	}
	if !strings.Contains(body, "isAgentAccessEdge") {
		t.Fatal("expected grant access arrow helper")
	}
	if !strings.Contains(body, "grantLevelFill") {
		t.Fatal("expected level-colored grant kind chips")
	}
	if !strings.Contains(body, "truncateMapLabel") {
		t.Fatal("expected label truncation")
	}
}

// placesDocumentsConnector is a stub implementing exactly the provider
// interfaces of the two kinds a hardcoded kind switch once dropped (issue #254).
type placesDocumentsConnector struct {
	stubConnector
}

func (placesDocumentsConnector) ListUserPlaceVisits(context.Context) ([]kinds.PlaceVisit, bool, error) {
	return nil, false, nil
}

func (placesDocumentsConnector) ListUserDocuments(context.Context) ([]kinds.Document, bool, error) {
	return nil, false, nil
}

func (placesDocumentsConnector) FetchDocumentText(context.Context, string) (string, bool, error) {
	return "", false, nil
}

// TestFlowProvidesKind_CoversEveryProviderKind pins registry-driven
// dispatch. The pre-#254 hardcoded switch in flowProvidesKind silently
// dropped places and documents from the flow map's per-service kind list.
func TestFlowProvidesKind_CoversEveryProviderKind(t *testing.T) {
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	conn := placesDocumentsConnector{}
	for _, kind := range []string{"places", "documents"} {
		if !srv.admin().FlowProvidesKind(conn, kind) {
			t.Errorf("flowProvidesKind(conn, %q) = false, want true", kind)
		}
	}
	if srv.admin().FlowProvidesKind(conn, "tracks") {
		t.Error(`flowProvidesKind(conn, "tracks") = true, want false`)
	}
}

// TestFlowProvidesKind_AgreesWithHasProviders keeps the per-connector
// check and the any-connector check in step: a kind one connector provides
// must report providers for a server holding it.
func TestFlowProvidesKind_AgreesWithHasProviders(t *testing.T) {
	conn := placesDocumentsConnector{}
	srv := testServerWithBase(&Config{}, "https://aegis.example.com")
	srv.connectors["stub"] = conn
	for _, k := range srv.library().BuiltinKinds() {
		if k.Provides(conn) && !k.HasProviders(srv) {
			t.Errorf("kind %q: Provides(conn)=true but HasProviders(srv)=false", k.Def().ID)
		}
	}
}
