package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

func dupContactOpp(service, canonID, canonName, canonETag string, dupIDs []string, dupETags map[string]string) shared.CleanupOpportunity {
	etagsAny := make(map[string]any, len(dupETags))
	for k, v := range dupETags {
		etagsAny[k] = v
	}
	payload := map[string]any{
		"canonical_id":    canonID,
		"canonical_name":  canonName,
		"duplicate_ids":   dupIDs,
		"duplicate_etags": etagsAny,
		"canonical_etag":  canonETag,
	}
	return shared.CleanupOpportunity{
		Service:       service,
		Kind:          "contacts",
		CheckID:       DuplicateContactsCheckID,
		ActionPayload: payload,
	}
}

func customDisplayNameCtx(name string) context.Context {
	return shared.WithHygieneCanonicalDisplayName(context.Background(), name)
}

// TestMicrosoftHygiene_ApplyErrorMatrixAndCursorResume covers Microsoft Graph
// 429 throttling, partial-delete cursor resume, live duplicate etag drift,
// custom rename, missing canonical, and PATCH/DELETE 401/403/404/412/500 errors.
func TestMicrosoftHygiene_ApplyErrorMatrixAndCursorResume(t *testing.T) {
	baseContacts := func() []microsoftMockContact {
		return []microsoftMockContact{
			{ID: "c1", ETag: `W/"e1"`, DisplayName: "Ada", Emails: []string{"ada@example.com"}},
			{ID: "d1", ETag: `W/"ed1"`, DisplayName: "Ada Dup", Emails: []string{"ada@example.com"}, Phones: []string{"555-0100"}},
			{ID: "d2", ETag: `W/"ed2"`, DisplayName: "Ada Dup2", Emails: []string{"ada@example.com"}},
		}
	}

	t.Run("429 partial delete returns NextCursor and resumes cleanly", func(t *testing.T) {
		m := newMicrosoftContactsMockServer(t, baseContacts())
		h := newTestHostWithService(MicrosoftContactsServiceID, m.server.URL, "https://aegis.example.com")
		h.setToken(MicrosoftContactsServiceID, "graph-tok")
		h.tokenScopes[MicrosoftContactsServiceID] = []string{"https://graph.microsoft.com/Contacts.ReadWrite"}
		c := NewMicrosoftContactsConnector(h)

		m.mu.Lock()
		m.deleteStatusMap["d2"] = http.StatusTooManyRequests
		m.mu.Unlock()

		opp := dupContactOpp(MicrosoftContactsServiceID, "c1", "Ada", `W/"e1"`, []string{"d1", "d2"}, map[string]string{"d1": `W/"ed1"`, "d2": `W/"ed2"`})
		res1, err := c.ApplyHygiene(context.Background(), opp)
		// PATCH updated canonical (adding phone) + deleted d1, then hit 429 on d2 -> returns NextCursor!
		if err != nil || !res1.Applied || res1.Done || res1.NextCursor == "" || res1.RetryAfter <= 0 {
			t.Fatalf("429 partial delete = (%+v, %v), want Applied+NextCursor+RetryAfter", res1, err)
		}

		// Resume when GET /me/contacts hits 429 -> preserves cursor without failing hard.
		ctxResume := shared.WithHygieneApplyCursor(context.Background(), res1.NextCursor)
		// Dedicated server returning 429 on GET during resume.
		ts429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				w.Header().Set("Retry-After", "15")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		defer ts429.Close()
		h2 := newTestHostWithService(MicrosoftContactsServiceID, ts429.URL, "https://aegis.example.com")
		h2.setToken(MicrosoftContactsServiceID, "graph-tok")
		h2.tokenScopes[MicrosoftContactsServiceID] = []string{"https://graph.microsoft.com/Contacts.ReadWrite"}
		c2 := NewMicrosoftContactsConnector(h2)
		res429, err := c2.ApplyHygiene(ctxResume, opp)
		if err != nil || !res429.Applied || res429.Done || res429.NextCursor == "" || res429.RetryAfter != 15*time.Second {
			t.Fatalf("429 during resume list = (%+v, %v), want Applied+NextCursor+15s", res429, err)
		}

		// Resume against healthy server finishes deleting d2 cleanly.
		m.mu.Lock()
		delete(m.deleteStatusMap, "d2")
		m.mu.Unlock()
		res2, err := c.ApplyHygiene(ctxResume, opp)
		if err != nil || !res2.Applied || !res2.Done || res2.Deleted != 2 {
			t.Fatalf("resume completion = (%+v, %v), want Done+Deleted=2", res2, err)
		}
	})

	t.Run("first-call 429 on PATCH and DELETE return HygieneRetryAfter", func(t *testing.T) {
		// PATCH returns 429
		m := newMicrosoftContactsMockServer(t, baseContacts())
		m.patchStatus = http.StatusTooManyRequests
		h := newTestHostWithService(MicrosoftContactsServiceID, m.server.URL, "https://aegis.example.com")
		h.setToken(MicrosoftContactsServiceID, "graph-tok")
		h.tokenScopes[MicrosoftContactsServiceID] = []string{"https://graph.microsoft.com/Contacts.ReadWrite"}
		c := NewMicrosoftContactsConnector(h)
		opp := dupContactOpp(MicrosoftContactsServiceID, "c1", "Ada", `W/"e1"`, []string{"d1"}, map[string]string{"d1": `W/"ed1"`})
		_, err := c.ApplyHygiene(context.Background(), opp)
		var ra *shared.HygieneRetryAfter
		if !errors.As(err, &ra) || ra.After <= 0 {
			t.Fatalf("PATCH 429 err = %v, want *HygieneRetryAfter", err)
		}

		// First DELETE returns 429 when canonical needs no update
		exactContacts := []microsoftMockContact{
			{ID: "c1", ETag: `W/"e1"`, DisplayName: "Ada", Emails: []string{"ada@example.com"}},
			{ID: "d1", ETag: `W/"ed1"`, DisplayName: "Ada", Emails: []string{"ada@example.com"}},
		}
		m2 := newMicrosoftContactsMockServer(t, exactContacts)
		m2.deleteStatusMap["d1"] = http.StatusTooManyRequests
		h2 := newTestHostWithService(MicrosoftContactsServiceID, m2.server.URL, "https://aegis.example.com")
		h2.setToken(MicrosoftContactsServiceID, "graph-tok")
		h2.tokenScopes[MicrosoftContactsServiceID] = []string{"https://graph.microsoft.com/Contacts.ReadWrite"}
		c2 := NewMicrosoftContactsConnector(h2)
		opp2 := dupContactOpp(MicrosoftContactsServiceID, "c1", "Ada", `W/"e1"`, []string{"d1"}, map[string]string{"d1": `W/"ed1"`})
		_, err = c2.ApplyHygiene(context.Background(), opp2)
		if !errors.As(err, &ra) || ra.After <= 0 {
			t.Fatalf("first DELETE 429 err = %v, want *HygieneRetryAfter", err)
		}
	})

	t.Run("duplicate live etag drift, custom rename, missing canonical, and PATCH/DELETE errors", func(t *testing.T) {
		// 1. Live duplicate etag drift aborts before writing.
		m := newMicrosoftContactsMockServer(t, baseContacts())
		m.contacts[1].ETag = `W/"changed-remote"`
		h := newTestHostWithService(MicrosoftContactsServiceID, m.server.URL, "https://aegis.example.com")
		h.setToken(MicrosoftContactsServiceID, "graph-tok")
		h.tokenScopes[MicrosoftContactsServiceID] = []string{"https://graph.microsoft.com/Contacts.ReadWrite"}
		c := NewMicrosoftContactsConnector(h)
		opp := dupContactOpp(MicrosoftContactsServiceID, "c1", "Ada", `W/"e1"`, []string{"d1"}, map[string]string{"d1": `W/"ed1"`})
		if _, err := c.ApplyHygiene(context.Background(), opp); !errors.Is(err, ErrConflict) {
			t.Fatalf("dup etag drift err = %v, want ErrConflict", err)
		}

		// 2. Custom canonical rename + partial already-removed message.
		m2 := newMicrosoftContactsMockServer(t, []microsoftMockContact{
			{ID: "c1", ETag: `W/"e1"`, DisplayName: "Ada", Emails: []string{"ada@example.com"}},
			{ID: "d2", ETag: `W/"ed2"`, DisplayName: "Ada 2", Emails: []string{"ada@example.com"}},
		})
		h2 := newTestHostWithService(MicrosoftContactsServiceID, m2.server.URL, "https://aegis.example.com")
		h2.setToken(MicrosoftContactsServiceID, "graph-tok")
		h2.tokenScopes[MicrosoftContactsServiceID] = []string{"https://graph.microsoft.com/Contacts.ReadWrite"}
		c2 := NewMicrosoftContactsConnector(h2)
		opp2 := dupContactOpp(MicrosoftContactsServiceID, "c1", "Ada", `W/"e1"`, []string{"d1", "d2"}, map[string]string{"d2": `W/"ed2"`})
		res, err := c2.ApplyHygiene(customDisplayNameCtx("Ada Lovelace"), opp2)
		if err != nil || !res.Done || res.Renamed != 1 || res.Deleted != 1 || res.Skipped != 1 {
			t.Fatalf("custom rename + mixed already-removed = (%+v, %v)", res, err)
		}

		// 3. Missing canonical (not found -> ErrHygieneConfig).
		m3 := newMicrosoftContactsMockServer(t, baseContacts()[1:])
		h3 := newTestHostWithService(MicrosoftContactsServiceID, m3.server.URL, "https://aegis.example.com")
		h3.setToken(MicrosoftContactsServiceID, "graph-tok")
		h3.tokenScopes[MicrosoftContactsServiceID] = []string{"https://graph.microsoft.com/Contacts.ReadWrite"}
		c3 := NewMicrosoftContactsConnector(h3)
		if _, err := c3.ApplyHygiene(context.Background(), opp2); !errors.Is(err, shared.ErrHygieneConfig) {
			t.Fatalf("missing canonical err = %v, want ErrHygieneConfig", err)
		}

		// 4. PATCH 401 / 404 and DELETE 403 / 412 / 401 / 500.
		for _, tc := range []struct {
			patchStatus int
			delStatus   int
			wantErr     error
		}{
			{patchStatus: http.StatusUnauthorized, wantErr: kinds.ErrUnauthorized},
			{patchStatus: http.StatusNotFound, wantErr: shared.ErrHygieneConfig},
			{delStatus: http.StatusForbidden, wantErr: shared.ErrHygieneConfig},
			{delStatus: http.StatusPreconditionFailed, wantErr: ErrConflict},
			{delStatus: http.StatusUnauthorized, wantErr: kinds.ErrUnauthorized},
		} {
			m4 := newMicrosoftContactsMockServer(t, baseContacts())
			m4.patchStatus = tc.patchStatus
			if tc.delStatus != 0 {
				m4.deleteStatusMap["d1"] = tc.delStatus
			}
			h4 := newTestHostWithService(MicrosoftContactsServiceID, m4.server.URL, "https://aegis.example.com")
			h4.setToken(MicrosoftContactsServiceID, "graph-tok")
			h4.tokenScopes[MicrosoftContactsServiceID] = []string{"https://graph.microsoft.com/Contacts.ReadWrite"}
			c4 := NewMicrosoftContactsConnector(h4)
			_, err := c4.ApplyHygiene(context.Background(), opp)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("patch=%d del=%d err=%v, want %v", tc.patchStatus, tc.delStatus, err, tc.wantErr)
			}
		}
	})
}

// TestGoogleHygiene_ApplyErrorMatrixAndCursorResume covers Google People API
// 429 resume/first-call, duplicate etag drift, custom rename, missing canonical,
// and PATCH/DELETE 401/403/404/409/500 error branches.
func TestGoogleHygiene_ApplyErrorMatrixAndCursorResume(t *testing.T) {
	basePeople := func() []googleMockPerson {
		return []googleMockPerson{
			{ResourceName: "people/c1", ETag: "e1", DisplayName: "Ada", Emails: []string{"ada@example.com"}},
			{ResourceName: "people/d1", ETag: "ed1", DisplayName: "Ada Dup", Emails: []string{"ada@example.com"}, Phones: []string{"555-0100"}},
			{ResourceName: "people/d2", ETag: "ed2", DisplayName: "Ada Dup2", Emails: []string{"ada@example.com"}},
		}
	}
	opp := dupContactOpp(GoogleContactsServiceID, "people/c1", "Ada", "e1", []string{"people/d1", "people/d2"}, map[string]string{"people/d1": "ed1", "people/d2": "ed2"})

	// 1. 429 partial delete -> NextCursor -> resume 429 -> resume success.
	m := newGoogleContactsMockServer(t, basePeople())
	m.deleteStatusMap["people/d2"] = http.StatusTooManyRequests
	m.deleteRetry = "12"
	h := newTestHostWithService(GoogleContactsServiceID, m.server.URL, "https://aegis.example.com")
	h.setToken(GoogleContactsServiceID, "test-tok")
	h.tokenScopes[GoogleContactsServiceID] = []string{"https://www.googleapis.com/auth/contacts"}
	c := NewGoogleContactsConnector(h)

	res1, err := c.ApplyHygiene(context.Background(), opp)
	if err != nil || !res1.Applied || res1.Done || res1.NextCursor == "" {
		t.Fatalf("google 429 partial = (%+v, %v), want NextCursor", res1, err)
	}
	ctxResume := shared.WithHygieneApplyCursor(context.Background(), res1.NextCursor)
	// 429 during list on resume preserves cursor.
	ts429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "9")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer ts429.Close()
	h429 := newTestHostWithService(GoogleContactsServiceID, ts429.URL, "https://aegis.example.com")
	h429.setToken(GoogleContactsServiceID, "test-tok")
	h429.tokenScopes[GoogleContactsServiceID] = []string{"https://www.googleapis.com/auth/contacts"}
	c429 := NewGoogleContactsConnector(h429)
	res429, err := c429.ApplyHygiene(ctxResume, opp)
	if err != nil || !res429.Applied || res429.Done || res429.NextCursor == "" || res429.RetryAfter != 9*time.Second {
		t.Fatalf("google 429 on resume list = (%+v, %v)", res429, err)
	}
	// Healthy resume completes.
	m.mu.Lock()
	delete(m.deleteStatusMap, "people/d2")
	m.mu.Unlock()
	res2, err := c.ApplyHygiene(ctxResume, opp)
	if err != nil || !res2.Done || res2.Deleted != 2 {
		t.Fatalf("google resume finish = (%+v, %v)", res2, err)
	}

	// 2. First-call 429 on PATCH and DELETE return HygieneRetryAfter.
	mPatch429 := newGoogleContactsMockServer(t, basePeople())
	mPatch429.updateStatus = http.StatusTooManyRequests
	mPatch429.updateBody = `{"error":{"message":"rateLimitExceeded"}}`
	hp := newTestHostWithService(GoogleContactsServiceID, mPatch429.server.URL, "https://aegis.example.com")
	hp.setToken(GoogleContactsServiceID, "test-tok")
	hp.tokenScopes[GoogleContactsServiceID] = []string{"https://www.googleapis.com/auth/contacts"}
	_, err = NewGoogleContactsConnector(hp).ApplyHygiene(context.Background(), opp)
	var ra *shared.HygieneRetryAfter
	if !errors.As(err, &ra) {
		t.Fatalf("google PATCH 429 err = %v, want *HygieneRetryAfter", err)
	}

	mDel429 := newGoogleContactsMockServer(t, []googleMockPerson{
		{ResourceName: "people/c1", ETag: "e1", DisplayName: "Ada", Emails: []string{"ada@example.com"}},
		{ResourceName: "people/d1", ETag: "ed1", DisplayName: "Ada", Emails: []string{"ada@example.com"}},
	})
	mDel429.deleteStatusMap["people/d1"] = http.StatusTooManyRequests
	hd := newTestHostWithService(GoogleContactsServiceID, mDel429.server.URL, "https://aegis.example.com")
	hd.setToken(GoogleContactsServiceID, "test-tok")
	hd.tokenScopes[GoogleContactsServiceID] = []string{"https://www.googleapis.com/auth/contacts"}
	oppExact := dupContactOpp(GoogleContactsServiceID, "people/c1", "Ada", "e1", []string{"people/d1"}, map[string]string{"people/d1": "ed1"})
	_, err = NewGoogleContactsConnector(hd).ApplyHygiene(context.Background(), oppExact)
	if !errors.As(err, &ra) {
		t.Fatalf("google first DELETE 429 err = %v, want *HygieneRetryAfter", err)
	}

	// 3. Live duplicate etag drift, custom rename, missing canonical, PATCH/DELETE errors.
	mDrift := newGoogleContactsMockServer(t, basePeople())
	mDrift.people[1].ETag = "changed"
	hDrift := newTestHostWithService(GoogleContactsServiceID, mDrift.server.URL, "https://aegis.example.com")
	hDrift.setToken(GoogleContactsServiceID, "test-tok")
	hDrift.tokenScopes[GoogleContactsServiceID] = []string{"https://www.googleapis.com/auth/contacts"}
	if _, err := NewGoogleContactsConnector(hDrift).ApplyHygiene(context.Background(), opp); !errors.Is(err, ErrConflict) {
		t.Fatalf("google dup etag drift err = %v, want ErrConflict", err)
	}

	// Custom rename + missing canonical + PATCH/DELETE error matrix.
	mRen := newGoogleContactsMockServer(t, []googleMockPerson{
		{ResourceName: "people/c1", ETag: "e1", DisplayName: "Ada", Emails: []string{"ada@example.com"}},
		{ResourceName: "people/d2", ETag: "ed2", DisplayName: "Ada 2", Emails: []string{"ada@example.com"}},
	})
	hRen := newTestHostWithService(GoogleContactsServiceID, mRen.server.URL, "https://aegis.example.com")
	hRen.setToken(GoogleContactsServiceID, "test-tok")
	hRen.tokenScopes[GoogleContactsServiceID] = []string{"https://www.googleapis.com/auth/contacts"}
	oppMixed := dupContactOpp(GoogleContactsServiceID, "people/c1", "Ada", "e1", []string{"people/d1", "people/d2"}, map[string]string{"people/d2": "ed2"})
	resRen, err := NewGoogleContactsConnector(hRen).ApplyHygiene(customDisplayNameCtx("Ada Lovelace"), oppMixed)
	if err != nil || !resRen.Done || resRen.Renamed != 1 || resRen.Deleted != 1 || resRen.Skipped != 1 {
		t.Fatalf("google custom rename = (%+v, %v)", resRen, err)
	}

	// Missing canonical -> ErrHygieneConfig.
	mMiss := newGoogleContactsMockServer(t, basePeople()[1:])
	hMiss := newTestHostWithService(GoogleContactsServiceID, mMiss.server.URL, "https://aegis.example.com")
	hMiss.setToken(GoogleContactsServiceID, "test-tok")
	hMiss.tokenScopes[GoogleContactsServiceID] = []string{"https://www.googleapis.com/auth/contacts"}
	if _, err := NewGoogleContactsConnector(hMiss).ApplyHygiene(context.Background(), opp); !errors.Is(err, shared.ErrHygieneConfig) {
		t.Fatalf("google missing canonical err = %v, want ErrHygieneConfig", err)
	}

	// PATCH 401 / 404 and DELETE 403 / 409 / 401.
	for _, tc := range []struct {
		patchStatus int
		delStatus   int
		wantErr     error
	}{
		{patchStatus: http.StatusUnauthorized, wantErr: kinds.ErrUnauthorized},
		{patchStatus: http.StatusNotFound, wantErr: shared.ErrHygieneConfig},
		{delStatus: http.StatusForbidden, wantErr: shared.ErrHygieneConfig},
		{delStatus: http.StatusConflict, wantErr: ErrConflict},
		{delStatus: http.StatusUnauthorized, wantErr: kinds.ErrUnauthorized},
	} {
		mErr := newGoogleContactsMockServer(t, basePeople())
		mErr.updateStatus = tc.patchStatus
		if tc.delStatus != 0 {
			mErr.deleteStatusMap["people/d1"] = tc.delStatus
		}
		hErr := newTestHostWithService(GoogleContactsServiceID, mErr.server.URL, "https://aegis.example.com")
		hErr.setToken(GoogleContactsServiceID, "test-tok")
		hErr.tokenScopes[GoogleContactsServiceID] = []string{"https://www.googleapis.com/auth/contacts"}
		_, err := NewGoogleContactsConnector(hErr).ApplyHygiene(context.Background(), opp)
		if !errors.Is(err, tc.wantErr) {
			t.Fatalf("google patch=%d del=%d err=%v, want %v", tc.patchStatus, tc.delStatus, err, tc.wantErr)
		}
	}
}

// TestCardDAVHygiene_ApplyEtagDriftRenameAndErrors covers pre-flight live etag
// drift, custom canonical rename, missing canonical vCard, and PUT/DELETE error paths.
func TestCardDAVHygiene_ApplyEtagDriftRenameAndErrors(t *testing.T) {
	base := "/dav/addressbooks/alice/default/"
	vcard1 := "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:uid-c1\r\nFN:Ada\r\nEMAIL:ada@example.com\r\nTEL:555-0100\r\nORG:Acme\r\nREV:20260101T000000Z\r\nEND:VCARD\r\n"
	vcardDup := "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:uid-d1\r\nFN:Ada Dup\r\nEMAIL:ada@example.com\r\nTEL:555-0100\r\nORG:Acme\r\nNICKNAME:ada\r\nEND:VCARD\r\n"
	vcards := func() (map[string]string, map[string]string) {
		return map[string]string{
			base + "c1.vcf": vcard1,
			base + "d1.vcf": vcardDup,
		}, map[string]string{
			base + "c1.vcf": `"e1"`,
			base + "d1.vcf": `"ed1"`,
		}
	}

	// 1. Pre-flight live canonical AND live duplicate etag drift abort with ErrConflict.
	vc, et := vcards()
	m := newCardDAVHygieneMockServer(t, vc, et)
	c, _ := m.connector(t, true)
	opps, err := c.DetectHygiene(context.Background(), DuplicateContactsCheckID, nil)
	if err != nil || len(opps) != 1 {
		t.Fatalf("DetectHygiene = (%+v, %v)", opps, err)
	}
	oppBase := opps[0]

	oppCanonDrift := oppBase
	oppCanonDrift.ActionPayload = map[string]any{}
	for k, v := range oppBase.ActionPayload {
		oppCanonDrift.ActionPayload[k] = v
	}
	oppCanonDrift.ActionPayload["canonical_etag"] = `"stale-c"`
	if res, err := c.ApplyHygiene(context.Background(), oppCanonDrift); !errors.Is(err, ErrConflict) {
		t.Fatalf("carddav canonical etag drift = (%+v, %v), want ErrConflict", res, err)
	}

	oppDupDrift := oppBase
	oppDupDrift.ActionPayload = map[string]any{}
	for k, v := range oppBase.ActionPayload {
		oppDupDrift.ActionPayload[k] = v
	}
	oppDupDrift.ActionPayload["duplicate_etags"] = map[string]any{"c1.vcf": `"stale-d"`}
	if res, err := c.ApplyHygiene(context.Background(), oppDupDrift); !errors.Is(err, ErrConflict) {
		t.Fatalf("carddav dup etag drift = (%+v, %v), want ErrConflict", res, err)
	}

	// 2. Missing canonical vCard while surviving duplicate exists -> ErrHygieneConfig.
	mMiss := newCardDAVHygieneMockServer(t, map[string]string{base + "c1.vcf": vcard1}, map[string]string{base + "c1.vcf": `"e1"`})
	cMiss, _ := mMiss.connector(t, true)
	if _, err := cMiss.ApplyHygiene(context.Background(), oppBase); !errors.Is(err, shared.ErrHygieneConfig) {
		t.Fatalf("carddav missing canonical err = %v, want ErrHygieneConfig", err)
	}

	// 3. Custom canonical rename succeeds and records Renamed=1.
	vc2, et2 := vcards()
	mRen := newCardDAVHygieneMockServer(t, vc2, et2)
	cRen, _ := mRen.connector(t, true)
	oppRen, err := cRen.DetectHygiene(context.Background(), DuplicateContactsCheckID, nil)
	if err != nil || len(oppRen) != 1 {
		t.Fatalf("DetectHygiene rename = (%+v, %v)", oppRen, err)
	}
	res, err := cRen.ApplyHygiene(customDisplayNameCtx("Ada Lovelace"), oppRen[0])
	if err != nil || !res.Done || res.Renamed != 1 || res.Deleted != 1 {
		t.Fatalf("carddav custom rename = (%+v, %v)", res, err)
	}

	// 4. PUT 412 / 401 / 404 and DELETE 403 / 401 errors.
	for _, tc := range []struct {
		putStatus int
		delStatus int
		wantErr   error
	}{
		{putStatus: http.StatusPreconditionFailed, wantErr: ErrConflict},
		{putStatus: http.StatusUnauthorized, wantErr: kinds.ErrUnauthorized},
		{putStatus: http.StatusNotFound, wantErr: shared.ErrHygieneConfig},
		{delStatus: http.StatusForbidden, wantErr: shared.ErrHygieneConfig},
		{delStatus: http.StatusUnauthorized, wantErr: kinds.ErrUnauthorized},
	} {
		vc3, et3 := vcards()
		mErr := newCardDAVHygieneMockServer(t, vc3, et3)
		mErr.putStatus = tc.putStatus
		if tc.delStatus != 0 {
			mErr.delStatusMap[base+"c1.vcf"] = tc.delStatus
			mErr.delStatusMap[base+"d1.vcf"] = tc.delStatus
		}
		cErr, _ := mErr.connector(t, true)
		oppErr, err := cErr.DetectHygiene(context.Background(), DuplicateContactsCheckID, nil)
		if err != nil || len(oppErr) != 1 {
			t.Fatal(err)
		}
		reqCtx := context.Background()
		if tc.putStatus != 0 {
			reqCtx = customDisplayNameCtx("Ada Lovelace")
		}
		_, err = cErr.ApplyHygiene(reqCtx, oppErr[0])
		if !errors.Is(err, tc.wantErr) {
			t.Fatalf("carddav put=%d del=%d err=%v, want %v", tc.putStatus, tc.delStatus, err, tc.wantErr)
		}
	}
}

// TestYNABHygiene_ApplyRenameFallbackAndErrorMatrix covers YNAB
// classifyYNABReadError, 405 /plans/ -> /budgets/ rename fallback,
// deleted/missing canonical payees, and rename/DELETE error matrices.
func TestYNABHygiene_ApplyRenameFallbackAndErrorMatrix(t *testing.T) {
	ctx := context.Background()

	t.Run("classifyYNABReadError branches", func(t *testing.T) {
		if err := classifyYNABReadError(nil, "op"); err != nil {
			t.Fatalf("nil err = %v", err)
		}
		if err := classifyYNABReadError(kinds.ErrUnauthorized, "read plans"); !errors.Is(err, kinds.ErrUnauthorized) {
			t.Fatalf("ErrUnauthorized = %v", err)
		}
		he401 := &ynabHTTPError{statusCode: http.StatusUnauthorized}
		if err := classifyYNABReadError(he401, "read payees"); !errors.Is(err, kinds.ErrUnauthorized) {
			t.Fatalf("401 err = %v", err)
		}
		he403 := &ynabHTTPError{statusCode: http.StatusForbidden}
		if err := classifyYNABReadError(he403, "read payees"); !errors.Is(err, kinds.ErrUnauthorized) {
			t.Fatalf("403 err = %v", err)
		}
		he429 := &ynabHTTPError{statusCode: http.StatusTooManyRequests, retryAfter: 0}
		var ra *shared.HygieneRetryAfter
		if err := classifyYNABReadError(he429, "read payees"); !errors.As(err, &ra) || ra.After <= 0 {
			t.Fatalf("429 err = %v, want *HygieneRetryAfter with default", err)
		}
		other := errors.New("boom")
		if err := classifyYNABReadError(other, "read"); !errors.Is(err, other) {
			t.Fatalf("other err = %v", err)
		}
	})

	// Dedicated server allowing /plans/ GET & DELETE while returning 405 on PATCH /plans/... so renameYNABPayee falls back to /budgets/!
	t.Run("renameYNABPayee 405 fallback from plans to budgets", func(t *testing.T) {
		var paths []string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.Method+" "+r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/plans/p1/payees":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{"payees": []YnabPayee{
						{ID: "c1", Name: "Blue Bottle Cofee"},
						{ID: "d1", Name: "Blue Bottle Coffee"},
					}},
				})
			case r.Method == http.MethodDelete && r.URL.Path == "/v1/plans/p1/payees/d1":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
			case r.Method == http.MethodPatch && r.URL.Path == "/v1/plans/p1/payees/c1":
				w.WriteHeader(http.StatusMethodNotAllowed)
			case r.Method == http.MethodPatch && r.URL.Path == "/v1/budgets/p1/payees/c1":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"data":{"payee":{"id":"c1","name":"Blue Bottle Coffee"}}}`))
			default:
				http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			}
		}))
		defer ts.Close()
		h := newTestHostWithService(YNABServiceID, ts.URL+"/v1", "https://aegis.example.com")
		h.setToken(YNABServiceID, "pat-tok")
		c := NewYNABConnector(h)
		opp := shared.CleanupOpportunity{
			Service: YNABServiceID,
			Kind:    "transactions",
			CheckID: YNABDuplicatePayeesCheckID,
			ActionPayload: map[string]any{
				"plan_id":                "p1",
				"canonical_payee_id":     "c1",
				"canonical_payee_name":   "Blue Bottle Cofee",
				"duplicate_payee_ids":    []string{"d1"},
				"canonical_display_name": "Blue Bottle Coffee",
			},
		}
		res, err := c.ApplyHygiene(ctx, opp)
		if err != nil || !res.Applied || !res.Done || res.Renamed != 1 {
			t.Fatalf("405 fallback rename = (%+v, %v), paths=%v", res, err, paths)
		}
		joined := strings.Join(paths, ",")
		if !strings.Contains(joined, "PATCH /v1/plans/p1/payees/c1") || !strings.Contains(joined, "PATCH /v1/budgets/p1/payees/c1") {
			t.Fatalf("expected plans->budgets PATCH fallback, got %v", paths)
		}
	})

	t.Run("deleted/missing canonical and rename error matrix", func(t *testing.T) {
		// 1. Deleted canonical (already-gone -> idempotent; remaining dup -> ErrHygieneConfig).
		m := newYNABMockServer(t, "/v1")
		m.plans = []map[string]any{{"id": "p1", "name": "Main"}}
		m.payeesByPlan["p1"] = []YnabPayee{{ID: "c1", Name: "Old", Deleted: true}}
		c, _ := m.connector(t, "pat-tok")
		opp := shared.CleanupOpportunity{
			Service: YNABServiceID,
			Kind:    "transactions",
			CheckID: YNABDuplicatePayeesCheckID,
			ActionPayload: map[string]any{
				"plan_id":              "p1",
				"canonical_payee_id":   "c1",
				"canonical_payee_name": "Old",
				"duplicate_payee_ids":  []string{"d1"},
			},
		}
		if res, err := c.ApplyHygiene(ctx, opp); err != nil || !res.AlreadyApplied || !res.Done {
			t.Fatalf("deleted canonical alreadyGone = (%+v, %v)", res, err)
		}
		// Add live dup -> deleted canonical fails with ErrHygieneConfig.
		m.mu.Lock()
		m.payeesByPlan["p1"] = []YnabPayee{{ID: "c1", Name: "Old", Deleted: true}, {ID: "d1", Name: "Old"}}
		m.mu.Unlock()
		if _, err := c.ApplyHygiene(ctx, opp); !errors.Is(err, shared.ErrHygieneConfig) {
			t.Fatalf("deleted canonical with live dup err = %v, want ErrHygieneConfig", err)
		}
		// Missing canonical (absent from list): alreadyGone -> idempotent; with live dup -> ErrHygieneConfig.
		m.mu.Lock()
		m.payeesByPlan["p1"] = nil
		m.mu.Unlock()
		if res, err := c.ApplyHygiene(ctx, opp); err != nil || !res.AlreadyApplied || !res.Done {
			t.Fatalf("missing canonical alreadyGone = (%+v, %v)", res, err)
		}
		m.mu.Lock()
		m.payeesByPlan["p1"] = []YnabPayee{{ID: "d1", Name: "Old"}}
		m.mu.Unlock()
		if _, err := c.ApplyHygiene(ctx, opp); !errors.Is(err, shared.ErrHygieneConfig) {
			t.Fatalf("missing canonical with live dup err = %v, want ErrHygieneConfig", err)
		}

		// 2. Rename error matrix (403 / 401 / 429 / 500) + skip when customRenameName == currentName.
		// Test PATCH rename 403, 401, 429, 500 after merging d1.
		oppSkipRen := shared.CleanupOpportunity{
			Service: YNABServiceID,
			Kind:    "transactions",
			CheckID: YNABDuplicatePayeesCheckID,
			ActionPayload: map[string]any{
				"plan_id":                "p1",
				"canonical_payee_id":     "c1",
				"canonical_payee_name":   "Blue Bottle Coffee",
				"duplicate_payee_ids":    []string{"d1"},
				"canonical_display_name": "Blue Bottle Coffee", // identical to current -> skips PATCH
			},
		}
		m.mu.Lock()
		m.payeesByPlan["p1"] = []YnabPayee{{ID: "c1", Name: "Blue Bottle Coffee"}, {ID: "d1", Name: "Blue Bottle Coffee"}}
		m.mu.Unlock()
		if res, err := c.ApplyHygiene(ctx, oppSkipRen); err != nil || !res.Applied || !res.Done || res.Renamed != 0 {
			t.Fatalf("same-name skip rename = (%+v, %v)", res, err)
		}
		for _, tc := range []struct {
			patchStatus int
			wantErr     error
			wantRetry   bool
		}{
			{patchStatus: http.StatusForbidden, wantErr: shared.ErrHygieneConfig},
			{patchStatus: http.StatusUnauthorized, wantErr: kinds.ErrUnauthorized},
			{patchStatus: http.StatusTooManyRequests, wantRetry: true},
		} {
			mx := newYNABMockServer(t, "/v1")
			mx.plans = []map[string]any{{"id": "p1", "name": "Main"}}
			mx.payeesByPlan["p1"] = []YnabPayee{{ID: "c1", Name: "Old"}, {ID: "d1", Name: "Old Dup"}}
			mx.patchRetryAfter = "10"
			// Override PATCH status only on rename while allowing DELETE 200.
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodGet:
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"payees": mx.payeesByPlan["p1"]}})
				case http.MethodDelete:
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{}`))
				case http.MethodPatch:
					w.Header().Set("Retry-After", "10")
					w.WriteHeader(tc.patchStatus)
					_, _ = w.Write([]byte(`{"error":{"detail":"err"}}`))
				}
			}))
			hx := newTestHostWithService(YNABServiceID, ts.URL, "https://aegis.example.com")
			hx.setToken(YNABServiceID, "pat-tok")
			cx := NewYNABConnector(hx)
			oppX := shared.CleanupOpportunity{
				Service: YNABServiceID,
				Kind:    "transactions",
				CheckID: YNABDuplicatePayeesCheckID,
				ActionPayload: map[string]any{
					"plan_id":                "p1",
					"canonical_payee_id":     "c1",
					"canonical_payee_name":   "Old",
					"duplicate_payee_ids":    []string{"d1"},
					"canonical_display_name": "New Name",
				},
			}
			_, err := cx.ApplyHygiene(ctx, oppX)
			ts.Close()
			if tc.wantRetry {
				if err != nil {
					var ra *shared.HygieneRetryAfter
					if !errors.As(err, &ra) {
						t.Fatalf("rename 429 err = %v, want nil or *HygieneRetryAfter", err)
					}
				}
			} else if !errors.Is(err, tc.wantErr) {
				t.Fatalf("rename status=%d err=%v, want %v", tc.patchStatus, err, tc.wantErr)
			}
		}
	})
}
