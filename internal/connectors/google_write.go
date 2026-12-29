package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

// Google People / Calendar write helpers used by the contacts and events
// mirror (issue #146) and contact hygiene (issue #437). Optimistic concurrency
// uses the People etag and the Calendar event etag; callers surface conflicts
// instead of overwriting.

// googlePeopleCreate is the People API createContact body subset.
type googlePeopleCreate struct {
	ETag   string `json:"etag,omitempty"`
	Names  []struct {
		GivenName   string `json:"givenName,omitempty"`
		FamilyName  string `json:"familyName,omitempty"`
		DisplayName string `json:"displayName"`
	} `json:"names,omitempty"`
	EmailAddresses []struct {
		Value string `json:"value"`
	} `json:"emailAddresses,omitempty"`
	PhoneNumbers []struct {
		Value string `json:"value"`
	} `json:"phoneNumbers,omitempty"`
	Organizations []struct {
		Name string `json:"name"`
	} `json:"organizations,omitempty"`
	Nicknames []struct {
		Value string `json:"value"`
	} `json:"nicknames,omitempty"`
}

type googlePeopleBatchDelete struct {
	ResourceNames []string `json:"resourceNames"`
}

// googleCalendarEventWrite is the Calendar events.insert/update body subset.
type googleCalendarEventWrite struct {
	Summary     string `json:"summary,omitempty"`
	Description string `json:"description,omitempty"`
	Location    string `json:"location,omitempty"`
	Status      string `json:"status,omitempty"`
	Start       *struct {
		DateTime string `json:"dateTime,omitempty"`
		Date     string `json:"date,omitempty"`
	} `json:"start,omitempty"`
	End *struct {
		DateTime string `json:"dateTime,omitempty"`
		Date     string `json:"date,omitempty"`
	} `json:"end,omitempty"`
}

type googleCalendarEventID struct {
	ID       string `json:"id"`
	HTMLLink string `json:"htmlLink"`
	ETag     string `json:"etag"`
}

// CreateGoogleContact creates a person on Google Contacts and returns the
// resource name and etag.
func (c *GoogleContactsConnector) CreateGoogleContact(ctx context.Context, contact kinds.Contact) (resourceName, etag string, err error) {
	token := c.host.GetValidToken(GoogleContactsServiceID, slog.Default())
	if token == "" {
		return "", "", kinds.ErrUnauthorized
	}
	body := googlePeopleCreate{}
	name := strings.TrimSpace(contact.Name)
	if name != "" {
		given, family := splitContactName(name)
		body.Names = []struct {
			GivenName   string `json:"givenName,omitempty"`
			FamilyName  string `json:"familyName,omitempty"`
			DisplayName string `json:"displayName"`
		}{{
			GivenName:   given,
			FamilyName:  family,
			DisplayName: name,
		}}
	}
	for _, e := range contact.Emails {
		body.EmailAddresses = append(body.EmailAddresses, struct {
			Value string `json:"value"`
		}{Value: e})
	}
	for _, p := range contact.Phones {
		body.PhoneNumbers = append(body.PhoneNumbers, struct {
			Value string `json:"value"`
		}{Value: p})
	}
	if contact.Organization != "" {
		body.Organizations = []struct {
			Name string `json:"name"`
		}{{Name: contact.Organization}}
	}
	for _, h := range contact.Handles {
		if strings.TrimSpace(h) != "" {
			body.Nicknames = append(body.Nicknames, struct {
				Value string `json:"value"`
			}{Value: h})
		}
	}

	u := c.GoogleContactsUpstreamBase() + "/people:createContact"
	var out googlePeoplePerson
	if err := c.postJSON(ctx, token, u, body, &out); err != nil {
		return "", "", err
	}
	return out.ResourceName, out.ETag, nil
}

// UpdateGoogleContact updates a person via etag-guarded PATCH. When etag is
// non-empty it is sent in both the If-Match header and request body for
// optimistic concurrency; a 409/412 returns ErrConflict.
func (c *GoogleContactsConnector) UpdateGoogleContact(ctx context.Context, resourceName, etag string, contact kinds.Contact) (newETag string, err error) {
	logger := slog.With("service", GoogleContactsServiceID)
	token := c.host.GetValidToken(GoogleContactsServiceID, logger)
	if token == "" {
		return "", kinds.ErrUnauthorized
	}
	resourceName = NormalizeGooglePeopleResourceName(resourceName)
	if resourceName == "" {
		return "", fmt.Errorf("google contact update requires a resource name")
	}

	patchFields := []string{"names", "emailAddresses", "phoneNumbers", "organizations"}
	payload := googlePeopleCreate{
		ETag: strings.TrimSpace(etag),
	}
	name := strings.TrimSpace(contact.Name)
	if name != "" {
		given, family := splitContactName(name)
		payload.Names = []struct {
			GivenName   string `json:"givenName,omitempty"`
			FamilyName  string `json:"familyName,omitempty"`
			DisplayName string `json:"displayName"`
		}{{
			GivenName:   given,
			FamilyName:  family,
			DisplayName: name,
		}}
	}
	for _, e := range contact.Emails {
		payload.EmailAddresses = append(payload.EmailAddresses, struct {
			Value string `json:"value"`
		}{Value: e})
	}
	for _, p := range contact.Phones {
		payload.PhoneNumbers = append(payload.PhoneNumbers, struct {
			Value string `json:"value"`
		}{Value: p})
	}
	if contact.Organization != "" {
		payload.Organizations = []struct {
			Name string `json:"name"`
		}{{Name: contact.Organization}}
	}
	if len(contact.Handles) > 0 {
		patchFields = append(patchFields, "nicknames")
		for _, h := range contact.Handles {
			if strings.TrimSpace(h) != "" {
				payload.Nicknames = append(payload.Nicknames, struct {
					Value string `json:"value"`
				}{Value: h})
			}
		}
	}

	u := c.GoogleContactsUpstreamBase() + "/" + escapeGoogleResourceName(resourceName) + ":updateContact?updatePersonFields=" + url.QueryEscape(strings.Join(patchFields, ","))
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, u, strings.NewReader(mustJSON(payload)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(etag) != "" {
		req.Header.Set("If-Match", etag)
	}
	resp, err := shared.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := readAllLimit(resp.Body, 1<<20)
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return "", kinds.ErrUnauthorized
	case resp.StatusCode == http.StatusForbidden:
		return "", fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrGoogleContactsWriteForbidden)
	case resp.StatusCode == http.StatusNotFound:
		return "", &googleHTTPError{op: "update contact", statusCode: resp.StatusCode, detail: truncateBytes(body, 200)}
	case resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusPreconditionFailed:
		return "", ErrConflict
	case resp.StatusCode == http.StatusBadRequest && isGoogleETagConflictBody(body):
		return "", ErrConflict
	case resp.StatusCode >= 400:
		return "", &googleHTTPError{
			op:         "update contact",
			statusCode: resp.StatusCode,
			retryAfter: parseGoogleRetryAfter(resp.Header),
			detail:     truncateBytes(body, 200),
		}
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return resp.Header.Get("ETag"), nil
	}
	var out googlePeoplePerson
	if err := json.Unmarshal(body, &out); err != nil {
		return resp.Header.Get("ETag"), nil
	}
	if out.ETag != "" {
		return out.ETag, nil
	}
	return resp.Header.Get("ETag"), nil
}

// DeleteGoogleContact deletes one Google People contact resource via DELETE.
// Upstream 404 is returned wrapped with shared.ErrHygieneAlreadyApplied so
// callers can treat already-deleted contacts idempotently.
func (c *GoogleContactsConnector) DeleteGoogleContact(ctx context.Context, resourceName string) error {
	_, err := c.deleteGoogleContactIfMatch(ctx, resourceName, "")
	return err
}

// deleteGoogleContactIfMatch deletes one Google People contact resource with
// optional If-Match etag optimistic concurrency (issue #369). Returns
// alreadyGone=true on 404/410 and ErrConflict on 409/412.
func (c *GoogleContactsConnector) deleteGoogleContactIfMatch(ctx context.Context, resourceName, etag string) (bool, error) {
	logger := slog.With("service", GoogleContactsServiceID)
	token := c.host.GetValidToken(GoogleContactsServiceID, logger)
	if token == "" {
		return false, kinds.ErrUnauthorized
	}
	resourceName = NormalizeGooglePeopleResourceName(resourceName)
	if resourceName == "" {
		return false, fmt.Errorf("google contact delete requires a resource name")
	}

	u := c.GoogleContactsUpstreamBase() + "/" + escapeGoogleResourceName(resourceName)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if strings.TrimSpace(etag) != "" {
		req.Header.Set("If-Match", strings.TrimSpace(etag))
	}
	resp, err := shared.HTTPClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	body, _ := readAllLimit(resp.Body, 1<<20)
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return false, nil
	case resp.StatusCode == http.StatusUnauthorized:
		return false, kinds.ErrUnauthorized
	case resp.StatusCode == http.StatusForbidden:
		return false, fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrGoogleContactsWriteForbidden)
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return true, fmt.Errorf("%w: %s", shared.ErrHygieneAlreadyApplied, resourceName)
	case resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusPreconditionFailed:
		return false, ErrConflict
	case resp.StatusCode == http.StatusBadRequest && isGoogleETagConflictBody(body):
		return false, ErrConflict
	default:
		return false, &googleHTTPError{
			op:         "delete contact",
			statusCode: resp.StatusCode,
			retryAfter: parseGoogleRetryAfter(resp.Header),
			detail:     truncateBytes(body, 200),
		}
	}
}

// DeleteContacts implements kinds.ContactDeleteProvider over Google People
// with If-Match etag optimistic concurrency (issue #369).
func (c *GoogleContactsConnector) DeleteContacts(ctx context.Context, refs []kinds.DeleteEntityRef) (kinds.DeleteEntitiesResult, error) {
	return runEntityDeletes(GoogleContactsServiceID, refs,
		"remote contact changed (etag mismatch); not deleted",
		func(ref kinds.DeleteEntityRef) (bool, error) {
			return c.deleteGoogleContactIfMatch(ctx, ref.ID, ref.ETag)
		})
}

// BatchDeleteGoogleContacts deletes multiple Google People contact resources in
// one POST /people:batchDelete request. Upstream 404 is returned wrapped with
// shared.ErrHygieneAlreadyApplied.
func (c *GoogleContactsConnector) BatchDeleteGoogleContacts(ctx context.Context, resourceNames []string) error {
	logger := slog.With("service", GoogleContactsServiceID)
	token := c.host.GetValidToken(GoogleContactsServiceID, logger)
	if token == "" {
		return kinds.ErrUnauthorized
	}
	cleaned := make([]string, 0, len(resourceNames))
	for _, rn := range resourceNames {
		if norm := NormalizeGooglePeopleResourceName(rn); norm != "" {
			cleaned = append(cleaned, norm)
		}
	}
	if len(cleaned) == 0 {
		return fmt.Errorf("google contact batchDelete requires at least one resource name")
	}

	u := c.GoogleContactsUpstreamBase() + "/people:batchDelete"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(mustJSON(googlePeopleBatchDelete{
		ResourceNames: cleaned,
	})))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := shared.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := readAllLimit(resp.Body, 1<<20)
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusUnauthorized:
		return kinds.ErrUnauthorized
	case resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrGoogleContactsWriteForbidden)
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%w: google batchDelete not found", shared.ErrHygieneAlreadyApplied)
	case resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusPreconditionFailed:
		return ErrConflict
	default:
		return &googleHTTPError{
			op:         "batchDelete contacts",
			statusCode: resp.StatusCode,
			retryAfter: parseGoogleRetryAfter(resp.Header),
			detail:     truncateBytes(body, 200),
		}
	}
}

func escapeGoogleResourceName(resourceName string) string {
	// Resource names have the form "people/<id>"; escape the ID segment while
	// preserving the slash separator.
	rest := strings.TrimPrefix(resourceName, "people/")
	if rest == resourceName {
		return strings.TrimLeft(resourceName, "/")
	}
	return "people/" + url.PathEscape(rest)
}

func asGoogleHTTPError(err error) (*googleHTTPError, bool) {
	var he *googleHTTPError
	if errors.As(err, &he) {
		return he, true
	}
	return nil, false
}

func isGoogleETagConflictBody(body []byte) bool {
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "failed_precondition") || strings.Contains(lower, "etag")
}

// CreateGoogleEvent inserts an event on the given calendar (or "primary").
// Returns the event id, htmlLink, and etag.
func (c *GoogleCalendarConnector) CreateGoogleEvent(ctx context.Context, calendarID string, ev kinds.CalendarEvent) (id, htmlLink, etag string, err error) {
	token := c.host.GetValidToken(GoogleCalendarServiceID, slog.Default())
	if token == "" {
		return "", "", "", kinds.ErrUnauthorized
	}
	if calendarID == "" {
		calendarID = "primary"
	}
	body := googleCalendarEventWrite{
		Summary:     ev.Title,
		Description: ev.Description,
		Location:    ev.Location,
		Status:      ev.Status,
	}
	if ev.AllDay {
		d := strings.TrimSuffix(ev.StartAt[:10], "")
		if len(ev.StartAt) >= 10 {
			d = ev.StartAt[:10]
		}
		endD := d
		if len(ev.EndAt) >= 10 {
			endD = ev.EndAt[:10]
		}
		body.Start = &struct {
			DateTime string `json:"dateTime,omitempty"`
			Date     string `json:"date,omitempty"`
		}{Date: d}
		body.End = &struct {
			DateTime string `json:"dateTime,omitempty"`
			Date     string `json:"date,omitempty"`
		}{Date: endD}
	} else {
		body.Start = &struct {
			DateTime string `json:"dateTime,omitempty"`
			Date     string `json:"date,omitempty"`
		}{DateTime: ev.StartAt}
		body.End = &struct {
			DateTime string `json:"dateTime,omitempty"`
			Date     string `json:"date,omitempty"`
		}{DateTime: ev.EndAt}
	}

	u := c.GoogleCalendarUpstreamBase() + "/calendars/" + url.PathEscape(calendarID) + "/events"
	var out googleCalendarEventID
	if err := c.postJSON(ctx, token, u, body, &out); err != nil {
		return "", "", "", err
	}
	return out.ID, out.HTMLLink, out.ETag, nil
}

// UpdateGoogleEvent replaces one event. When etag is non-empty it is sent as
// If-Match; 409/412 map to ErrConflict.
func (c *GoogleCalendarConnector) UpdateGoogleEvent(ctx context.Context, calendarID, eventID, etag string, ev kinds.CalendarEvent) (newETag string, err error) {
	token := c.host.GetValidToken(GoogleCalendarServiceID, slog.Default())
	if token == "" {
		return "", kinds.ErrUnauthorized
	}
	if calendarID == "" {
		calendarID = "primary"
	}
	if eventID == "" {
		return "", fmt.Errorf("google event update requires an event id")
	}
	body := googleCalendarEventWrite{
		Summary:     ev.Title,
		Description: ev.Description,
		Location:    ev.Location,
		Status:      ev.Status,
	}
	if ev.AllDay && len(ev.StartAt) >= 10 {
		endD := ev.StartAt[:10]
		if len(ev.EndAt) >= 10 {
			endD = ev.EndAt[:10]
		}
		body.Start = &struct {
			DateTime string `json:"dateTime,omitempty"`
			Date     string `json:"date,omitempty"`
		}{Date: ev.StartAt[:10]}
		body.End = &struct {
			DateTime string `json:"dateTime,omitempty"`
			Date     string `json:"date,omitempty"`
		}{Date: endD}
	} else {
		body.Start = &struct {
			DateTime string `json:"dateTime,omitempty"`
			Date     string `json:"date,omitempty"`
		}{DateTime: ev.StartAt}
		body.End = &struct {
			DateTime string `json:"dateTime,omitempty"`
			Date     string `json:"date,omitempty"`
		}{DateTime: ev.EndAt}
	}

	u := c.GoogleCalendarUpstreamBase() + "/calendars/" + url.PathEscape(calendarID) + "/events/" + url.PathEscape(eventID)
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, strings.NewReader(string(raw)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(etag) != "" {
		req.Header.Set("If-Match", etag)
	}
	resp, err := shared.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, _ := readAllLimit(resp.Body, 1<<20)
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return "", kinds.ErrUnauthorized
	case resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusPreconditionFailed:
		return "", ErrConflict
	case resp.StatusCode >= 400:
		return "", fmt.Errorf("google event update returned %d: %s", resp.StatusCode, truncateBytes(data, 200))
	}
	var out googleCalendarEventID
	if err := json.Unmarshal(data, &out); err != nil {
		return resp.Header.Get("ETag"), nil
	}
	if out.ETag != "" {
		return out.ETag, nil
	}
	return resp.Header.Get("ETag"), nil
}

// DeleteGoogleEvent removes one event on Google Calendar with optional
// If-Match etag optimistic concurrency (issue #369). 404/410 returns
// alreadyGone=true idempotently; 409/412 returns ErrConflict.
func (c *GoogleCalendarConnector) DeleteGoogleEvent(ctx context.Context, calendarID, eventID, etag string) (bool, error) {
	token := c.host.GetValidToken(GoogleCalendarServiceID, slog.Default())
	if token == "" {
		return false, kinds.ErrUnauthorized
	}
	if calendarID == "" {
		calendarID = "primary"
	}
	eventID = strings.TrimSpace(eventID)
	if eventID == "" {
		return false, fmt.Errorf("google event delete requires an event id")
	}
	u := c.GoogleCalendarUpstreamBase() + "/calendars/" + url.PathEscape(calendarID) + "/events/" + url.PathEscape(eventID)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if strings.TrimSpace(etag) != "" {
		req.Header.Set("If-Match", strings.TrimSpace(etag))
	}
	resp, err := shared.HTTPClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	data, _ := readAllLimit(resp.Body, 1<<20)
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return false, nil
	case resp.StatusCode == http.StatusUnauthorized:
		return false, kinds.ErrUnauthorized
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return true, nil
	case resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusPreconditionFailed:
		return false, ErrConflict
	case resp.StatusCode >= 400:
		return false, fmt.Errorf("google event delete returned %d: %s", resp.StatusCode, truncateBytes(data, 200))
	}
	return false, nil
}

// DeleteEvents implements kinds.CalendarEventDeleteProvider over Google
// Calendar with If-Match etag optimistic concurrency (issue #369).
func (c *GoogleCalendarConnector) DeleteEvents(ctx context.Context, refs []kinds.DeleteEntityRef) (kinds.DeleteEntitiesResult, error) {
	return runEntityDeletes(GoogleCalendarServiceID, refs,
		"remote event changed (etag mismatch); not deleted",
		func(ref kinds.DeleteEntityRef) (bool, error) {
			return c.DeleteGoogleEvent(ctx, ref.CalendarID, ref.ID, ref.ETag)
		})
}

func (c *GoogleContactsConnector) postJSON(ctx context.Context, token, u string, body, out any) error {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(string(raw)))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := shared.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := readAllLimit(resp.Body, 1<<20)
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return kinds.ErrUnauthorized
	case resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusPreconditionFailed:
		return ErrConflict
	case resp.StatusCode >= 400:
		return fmt.Errorf("google contacts POST %s returned %d: %s", u, resp.StatusCode, truncateBytes(data, 200))
	}
	return json.Unmarshal(data, out)
}

func (c *GoogleCalendarConnector) postJSON(ctx context.Context, token, u string, body, out any) error {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(string(raw)))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := shared.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := readAllLimit(resp.Body, 1<<20)
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return kinds.ErrUnauthorized
	case resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusPreconditionFailed:
		return ErrConflict
	case resp.StatusCode >= 400:
		return fmt.Errorf("google calendar POST %s returned %d: %s", u, resp.StatusCode, truncateBytes(data, 200))
	}
	return json.Unmarshal(data, out)
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// googlePeoplePerson.ETag is used for optimistic concurrency on update.
// Declared here so the write helpers can share the read-side struct without
// exporting it.
var _ = googlePeoplePerson{}
