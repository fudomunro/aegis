package connectors

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

type cardDAVHygieneMockServer struct {
	mu           sync.Mutex
	server       *httptest.Server
	vcards       map[string]string // path -> vCard body
	etags        map[string]string // path -> etag
	putIfMatch   string
	delIfMatch   []string
	putStatus    int
	delStatusMap map[string]int
	putCalls     int
	delCalls     []string
}

func newCardDAVHygieneMockServer(t *testing.T, vcards map[string]string, etags map[string]string) *cardDAVHygieneMockServer {
	t.Helper()
	m := &cardDAVHygieneMockServer{
		vcards:       map[string]string{},
		etags:        map[string]string{},
		delStatusMap: map[string]int{},
	}
	for k, v := range vcards {
		m.vcards[k] = v
	}
	for k, v := range etags {
		m.etags[k] = v
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		user, _, ok := r.BasicAuth()
		if !ok || user == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		path := r.URL.Path
		switch {
		case r.Method == "PROPFIND":
			m.handlePropfind(w, r, path)
		case r.Method == "REPORT":
			m.handleReport(w, path)
		case r.Method == http.MethodGet:
			m.mu.Lock()
			body, ok := m.vcards[path]
			etag := m.etags[path]
			m.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("ETag", etag)
			w.Header().Set("Content-Type", "text/vcard")
			_, _ = w.Write([]byte(body))
		case r.Method == http.MethodPut:
			m.handlePut(w, r, path)
		case r.Method == http.MethodDelete:
			m.handleDelete(w, r, path)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func (m *cardDAVHygieneMockServer) handlePropfind(w http.ResponseWriter, r *http.Request, path string) {
	w.Header().Set("Content-Type", "application/xml")
	m.mu.Lock()
	defer m.mu.Unlock()
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	sb.WriteString(`<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav">`)
	colBase := "/dav/addressbooks/alice/default"
	if strings.HasPrefix(path, colBase) {
		sb.WriteString(`<d:response><d:href>` + colBase + `/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/><c:addressbook/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
	} else {
		sb.WriteString(`<d:response><d:href>` + colBase + `/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/><c:addressbook/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
	}
	sb.WriteString(`</d:multistatus>`)
	_, _ = w.Write([]byte(sb.String()))
}

func (m *cardDAVHygieneMockServer) handleReport(w http.ResponseWriter, path string) {
	if !strings.Contains(path, "addressbook") && !strings.Contains(path, "default") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	sb.WriteString(`<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav">`)
	for href, body := range m.vcards {
		sb.WriteString(`<d:response><d:href>` + href + `</d:href><d:propstat><d:prop>`)
		sb.WriteString(`<d:getetag>` + m.etags[href] + `</d:getetag>`)
		sb.WriteString(`<c:address-data>` + xmlEscape(body) + `</c:address-data>`)
		sb.WriteString(`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
	}
	sb.WriteString(`</d:multistatus>`)
	w.Header().Set("Content-Type", "application/xml")
	_, _ = w.Write([]byte(sb.String()))
}

func (m *cardDAVHygieneMockServer) handlePut(w http.ResponseWriter, r *http.Request, path string) {
	buf := make([]byte, r.ContentLength)
	_, _ = r.Body.Read(buf)
	ifMatch := r.Header.Get("If-Match")
	m.mu.Lock()
	defer m.mu.Unlock()
	m.putCalls++
	m.putIfMatch = ifMatch
	if m.putStatus != 0 {
		w.WriteHeader(m.putStatus)
		return
	}
	curETag, exists := m.etags[path]
	if !exists {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	if ifMatch != "" && ifMatch != "*" && ifMatch != curETag {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	newETag := `"etag-put-2"`
	m.vcards[path] = string(buf)
	m.etags[path] = newETag
	w.Header().Set("ETag", newETag)
	w.WriteHeader(http.StatusNoContent)
}

func (m *cardDAVHygieneMockServer) handleDelete(w http.ResponseWriter, r *http.Request, path string) {
	ifMatch := r.Header.Get("If-Match")
	m.mu.Lock()
	defer m.mu.Unlock()
	m.delCalls = append(m.delCalls, path)
	m.delIfMatch = append(m.delIfMatch, ifMatch)
	if st := m.delStatusMap[path]; st != 0 {
		w.WriteHeader(st)
		return
	}
	if _, exists := m.vcards[path]; !exists {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if ifMatch != "" && ifMatch != "*" && ifMatch != m.etags[path] {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	delete(m.vcards, path)
	delete(m.etags, path)
	w.WriteHeader(http.StatusNoContent)
}

func (m *cardDAVHygieneMockServer) connector(t *testing.T, withCreds bool) (*CardDAVConnector, *testHost) {
	t.Helper()
	h := newTestHostWithService(CardDAVServiceID, m.server.URL+"/dav/addressbooks/alice/default/", "https://aegis.example.com")
	if withCreds {
		h.services[CardDAVServiceID].Headers = map[string]string{
			"X-DAV-Username": "alice",
			"X-DAV-Password": "app-password",
		}
	}
	return NewCardDAVConnector(h), h
}

func TestCardDAVHygiene_SpecDeclaration(t *testing.T) {
	c := NewCardDAVConnector(newTestHost("https://aegis.example.com"))
	var _ HygieneProvider = c
	var _ HygieneDryRunner = c

	specs := c.HygieneChecks()
	if err := ValidateHygieneProviderSpecs(CardDAVServiceID, specs); err != nil {
		t.Fatalf("ValidateHygieneProviderSpecs: %v", err)
	}
	if len(specs) != 1 {
		t.Fatalf("got %d specs, want 1", len(specs))
	}
	spec := specs[0]
	if spec.ID != DuplicateContactsCheckID || spec.Service != CardDAVServiceID || spec.Kind != "contacts" || !spec.CanApply || !spec.SupportsCanonicalRename {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	defaults := shared.DefaultHygieneRules(spec)
	if defaults["match_emails"] != true || defaults["match_phones"] != true || defaults["match_handles"] != true ||
		defaults["match_names"] != false || defaults["require_organization_on_name"] != true {
		t.Fatalf("unexpected rule defaults: %+v", defaults)
	}
}

func TestCardDAVHygiene_DetectSingleServiceRulesAndApplyWithIfMatch(t *testing.T) {
	ctx := context.Background()
	base := "/dav/addressbooks/alice/default/"
	mock := newCardDAVHygieneMockServer(t,
		map[string]string{
			base + "ada.vcf":      "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Ada Lovelace\r\nEMAIL:ada@example.com\r\nTEL:+15550100\r\nORG:Analytical Engines\r\nUID:uid-ada\r\nREV:20260101T000000Z\r\nEND:VCARD\r\n",
			base + "ada-dup.vcf":  "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Ada L.\r\nEMAIL:ada@example.com\r\nEMAIL:ada@work.example\r\nNICKNAME:ada\r\nUID:uid-ada-2\r\nEND:VCARD\r\n",
			base + "alex1.vcf":    "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Alex Kim\r\nEMAIL:alex1@acme.example\r\nORG:Acme\r\nUID:uid-a1\r\nEND:VCARD\r\n",
			base + "alex2.vcf":    "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Alex Kim\r\nEMAIL:alex2@acme.example\r\nORG:Acme\r\nUID:uid-a2\r\nEND:VCARD\r\n",
		},
		map[string]string{
			base + "ada.vcf":     `"e-ada-1"`,
			base + "ada-dup.vcf": `"e-ada-2"`,
			base + "alex1.vcf":   `"e-alex-1"`,
			base + "alex2.vcf":   `"e-alex-2"`,
		},
	)
	c, _ := mock.connector(t, true)

	// Single-service detection with default rules (match_names=false).
	opps, err := c.DetectHygiene(ctx, DuplicateContactsCheckID, nil)
	if err != nil || len(opps) != 1 {
		t.Fatalf("DetectHygiene = (%+v, %v), want 1 opp", opps, err)
	}
	opp := opps[0]
	if opp.ActionPayload["canonical_id"] != "ada.vcf" || opp.ActionPayload["canonical_etag"] != `"e-ada-1"` {
		t.Fatalf("unexpected payload: %+v", opp.ActionPayload)
	}
	prev, ok := opp.ActionPayload["merged_preview"].(map[string]any)
	if !ok {
		t.Fatalf("missing merged_preview: %+v", opp.ActionPayload)
	}
	handles, _ := shared.AsStringSlice(prev["handles"])
	if !slices.Equal(handles, []string{"ada"}) {
		t.Fatalf("preview handles = %v", handles)
	}

	// Opt-in guarded name matching detects Alex Kim with review confidence.
	oppsName, err := c.DetectHygiene(ctx, DuplicateContactsCheckID, map[string]any{
		"match_names":                 true,
		"require_organization_on_name": true,
	})
	if err != nil || len(oppsName) != 2 {
		t.Fatalf("DetectHygiene(match_names) = (%+v, %v), want 2", oppsName, err)
	}

	// DryRunHygiene must not issue PUT or DELETE.
	dryRes, err := c.DryRunHygiene(ctx, opp)
	if err != nil || dryRes.Applied || !dryRes.Done {
		t.Fatalf("DryRunHygiene = (%+v, %v)", dryRes, err)
	}
	mock.mu.Lock()
	if mock.putCalls != 0 || len(mock.delCalls) != 0 {
		t.Fatalf("dry run mutated CardDAV: putCalls=%d delCalls=%v", mock.putCalls, mock.delCalls)
	}
	mock.mu.Unlock()

	// ApplyHygiene PUTs canonical vCard with If-Match etag and DELETEs duplicate with If-Match etag.
	res, err := c.ApplyHygiene(ctx, opp)
	if err != nil || !res.Applied || !res.Done || res.AlreadyApplied {
		t.Fatalf("ApplyHygiene = (%+v, %v)", res, err)
	}
	mock.mu.Lock()
	if mock.putIfMatch != `"e-ada-1"` {
		t.Fatalf("PUT If-Match = %q, want \"e-ada-1\"", mock.putIfMatch)
	}
	if len(mock.delCalls) != 1 || mock.delCalls[0] != base+"ada-dup.vcf" || len(mock.delIfMatch) != 1 || mock.delIfMatch[0] != `"e-ada-2"` {
		t.Fatalf("DELETE calls = %v ifMatch = %v", mock.delCalls, mock.delIfMatch)
	}
	updatedBody := mock.vcards[base+"ada.vcf"]
	if !strings.Contains(updatedBody, "EMAIL;TYPE=INTERNET:ada@work.example") ||
		!strings.Contains(updatedBody, "TEL;TYPE=CELL:+15550100") ||
		!strings.Contains(updatedBody, "NICKNAME:ada") ||
		!strings.Contains(updatedBody, "UID:uid-ada") {
		t.Fatalf("updated canonical vCard missing merged fields or UID:\n%s", updatedBody)
	}
	mock.mu.Unlock()

	// Idempotent re-apply when duplicate vCard is already gone.
	resAgain, err := c.ApplyHygiene(ctx, opp)
	if err != nil || !resAgain.Applied || !resAgain.AlreadyApplied {
		t.Fatalf("idempotent re-apply = (%+v, %v)", resAgain, err)
	}
}

func TestCardDAVHygiene_EtagConflictIdempotent404AndForbidden(t *testing.T) {
	ctx := context.Background()
	base := "/dav/addressbooks/alice/default/"

	// 1. Upstream 412 on DELETE aborts cleanly with ErrConflict (never loses remote edits to duplicate).
	mockDelConflict := newCardDAVHygieneMockServer(t,
		map[string]string{
			base + "ada.vcf":     "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Ada Lovelace\r\nEMAIL:ada@example.com\r\nTEL:+15550100\r\nORG:Analytical Engines\r\nEND:VCARD\r\n",
			base + "ada-dup.vcf": "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Ada L.\r\nEMAIL:ada@example.com\r\nEMAIL:ada@work.example\r\nEND:VCARD\r\n",
		},
		map[string]string{
			base + "ada.vcf":     `"e1"`,
			base + "ada-dup.vcf": `"e2-newer"`,
		},
	)
	mockDelConflict.delStatusMap[base+"ada-dup.vcf"] = http.StatusPreconditionFailed
	cDelConf, _ := mockDelConflict.connector(t, true)
	oppDelConf, err := cDelConf.DetectHygiene(ctx, DuplicateContactsCheckID, nil)
	if err != nil || len(oppDelConf) != 1 {
		t.Fatalf("DetectHygiene = (%+v, %v)", oppDelConf, err)
	}
	if _, err := cDelConf.ApplyHygiene(ctx, oppDelConf[0]); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on DELETE 412, got %v", err)
	}
	// Duplicate vCard must still exist intact on server.
	mockDelConflict.mu.Lock()
	if _, stillThere := mockDelConflict.vcards[base+"ada-dup.vcf"]; !stillThere {
		t.Fatal("duplicate vCard must not be deleted on If-Match conflict")
	}
	mockDelConflict.mu.Unlock()

	// 2. Upstream 404 on DELETE is handled idempotently.
	mock404 := newCardDAVHygieneMockServer(t,
		map[string]string{
			base + "ada.vcf":     "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Ada Lovelace\r\nEMAIL:ada@example.com\r\nEND:VCARD\r\n",
			base + "ada-dup.vcf": "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Ada L.\r\nEMAIL:ada@example.com\r\nEND:VCARD\r\n",
		},
		map[string]string{
			base + "ada.vcf":     `"e1"`,
			base + "ada-dup.vcf": `"e2"`,
		},
	)
	mock404.delStatusMap[base+"ada-dup.vcf"] = http.StatusNotFound
	c404, _ := mock404.connector(t, true)
	opp404, _ := c404.DetectHygiene(ctx, DuplicateContactsCheckID, nil)
	res404, err := c404.ApplyHygiene(ctx, opp404[0])
	if err != nil || !res404.Applied || !res404.AlreadyApplied {
		t.Fatalf("idempotent 404 on DELETE = (%+v, %v), want Applied=true AlreadyApplied=true", res404, err)
	}

	// 3. Read-only DAV credentials (HTTP 403 on PUT/DELETE) fail with actionable ErrHygieneConfig + ErrCardDAVWriteForbidden.
	mockRO := newCardDAVHygieneMockServer(t,
		map[string]string{
			base + "ada.vcf":     "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Ada Lovelace\r\nEMAIL:ada@example.com\r\nTEL:+15550100\r\nORG:Analytical Engines\r\nEND:VCARD\r\n",
			base + "ada-dup.vcf": "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Ada L.\r\nEMAIL:ada@example.com\r\nEMAIL:ada@work.example\r\nEND:VCARD\r\n",
		},
		map[string]string{
			base + "ada.vcf":     `"e1"`,
			base + "ada-dup.vcf": `"e2"`,
		},
	)
	mockRO.putStatus = http.StatusForbidden
	cRO, _ := mockRO.connector(t, true)
	oppRO, err := cRO.DetectHygiene(ctx, DuplicateContactsCheckID, nil)
	if err != nil || len(oppRO) != 1 {
		t.Fatalf("DetectHygiene = (%+v, %v)", oppRO, err)
	}
	if _, err := cRO.ApplyHygiene(ctx, oppRO[0]); !errors.Is(err, shared.ErrHygieneConfig) || !errors.Is(err, ErrCardDAVWriteForbidden) {
		t.Fatalf("ApplyHygiene on 403 = %v, want ErrHygieneConfig + ErrCardDAVWriteForbidden", err)
	}

	// 4. Missing credentials fail with ErrUnauthorized.
	cNoCreds, _ := mockRO.connector(t, false)
	if _, err := cNoCreds.DetectHygiene(ctx, DuplicateContactsCheckID, nil); !errors.Is(err, kinds.ErrUnauthorized) {
		t.Fatalf("missing creds DetectHygiene err = %v, want ErrUnauthorized", err)
	}

	// 5. Direct DeleteContact etag-guarded helper: 412 conflict, 404 idempotent, 403 forbidden, success.
	mockDel := newCardDAVHygieneMockServer(t,
		map[string]string{base + "x.vcf": "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:X\r\nEND:VCARD\r\n"},
		map[string]string{base + "x.vcf": `"e1"`},
	)
	cDel, _ := mockDel.connector(t, true)
	if err := cDel.DeleteContact(ctx, "x.vcf", `"stale"`); !errors.Is(err, ErrConflict) {
		t.Fatalf("DeleteContact(stale etag) = %v, want ErrConflict", err)
	}
	if err := cDel.DeleteContact(ctx, "x.vcf", `"e1"`); err != nil {
		t.Fatalf("DeleteContact(ok) = %v", err)
	}
	if err := cDel.DeleteContact(ctx, "x.vcf", `"e1"`); !errors.Is(err, shared.ErrHygieneAlreadyApplied) {
		t.Fatalf("DeleteContact(404) = %v, want ErrHygieneAlreadyApplied", err)
	}
	mockDel.mu.Lock()
	mockDel.delStatusMap[base+"x.vcf"] = http.StatusForbidden
	mockDel.vcards[base+"x.vcf"] = "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:X\r\nEND:VCARD\r\n"
	mockDel.etags[base+"x.vcf"] = `"e2"`
	mockDel.mu.Unlock()
	if err := cDel.DeleteContact(ctx, "x.vcf", `"e2"`); !errors.Is(err, shared.ErrHygieneConfig) || !errors.Is(err, ErrCardDAVWriteForbidden) {
		t.Fatalf("DeleteContact(403) = %v, want ErrHygieneConfig+ErrCardDAVWriteForbidden", err)
	}
	// Read-error classification & davHTTPError formatting.
	if err := classifyCardDAVReadError(nil); err != nil {
		t.Fatalf("nil carddav read err = %v", err)
	}
	if err := classifyCardDAVReadError(&davHTTPError{op: "GET", statusCode: http.StatusForbidden}); !errors.Is(err, kinds.ErrUnauthorized) {
		t.Fatalf("403 carddav read err = %v", err)
	}
	if (&davHTTPError{}).Error() != "dav  returned 0" {
		t.Fatalf("empty davHTTPError = %q", (&davHTTPError{}).Error())
	}
	if (&davHTTPError{op: "PUT", statusCode: 500, detail: "err"}).Error() != "dav PUT returned 500: err" {
		t.Fatalf("detail davHTTPError = %q", (&davHTTPError{op: "PUT", statusCode: 500, detail: "err"}).Error())
	}
	if _, err := cDel.ApplyHygiene(ctx, shared.CleanupOpportunity{CheckID: "wrong"}); !errors.Is(err, ErrHygieneCheckNotFound) {
		t.Fatalf("wrong check ApplyHygiene = %v", err)
	}
	if _, err := cDel.DryRunHygiene(ctx, shared.CleanupOpportunity{CheckID: "wrong"}); !errors.Is(err, ErrHygieneCheckNotFound) {
		t.Fatalf("wrong check DryRunHygiene = %v", err)
	}
}
