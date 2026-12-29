package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

// Microsoft entity placement operations (issue #145): create-or-update with
// @odata.etag optimistic concurrency. A record carrying a Microsoft
// contact/event id (and etag) for this service is updated with If-Match and
// reported as a PlaceConflict when the remote changed; others are created on
// the default target.

var (
	_ kinds.ContactWriteProvider        = (*MicrosoftContactsConnector)(nil)
	_ kinds.CalendarEventWriteProvider  = (*MicrosoftCalendarConnector)(nil)
	_ kinds.ContactDeltaProvider        = (*MicrosoftContactsConnector)(nil)
	_ kinds.CalendarEventDeltaProvider  = (*MicrosoftCalendarConnector)(nil)
	_ kinds.ContactDeleteProvider       = (*MicrosoftContactsConnector)(nil)
	_ kinds.CalendarEventDeleteProvider = (*MicrosoftCalendarConnector)(nil)
)

// microsoftContactWrite is the Graph create/update contact body subset.
type microsoftContactWrite struct {
	DisplayName    string `json:"displayName,omitempty"`
	GivenName      string `json:"givenName,omitempty"`
	Surname        string `json:"surname,omitempty"`
	EmailAddresses []struct {
		Address string `json:"address"`
	} `json:"emailAddresses,omitempty"`
	BusinessPhones []string `json:"businessPhones,omitempty"`
	MobilePhone    string   `json:"mobilePhone,omitempty"`
	CompanyName    string   `json:"companyName,omitempty"`
}

// microsoftEventWrite is the Graph create/update event body subset.
type microsoftEventWrite struct {
	Subject     string         `json:"subject,omitempty"`
	BodyPreview string         `json:"bodyPreview,omitempty"`
	Start       *microsoftTime `json:"start,omitempty"`
	End         *microsoftTime `json:"end,omitempty"`
	IsAllDay    bool           `json:"isAllDay,omitempty"`
	Location    *struct {
		DisplayName string `json:"displayName"`
	} `json:"location,omitempty"`
	ShowAs string `json:"showAs,omitempty"`
}

// microsoftEntityRef is the Graph id + etag response subset.
type microsoftEntityRef struct {
	ID   string `json:"id"`
	ETag string `json:"@odata.etag"`
}

// PlaceContacts implements kinds.ContactWriteProvider over Microsoft Graph.
func (c *MicrosoftContactsConnector) PlaceContacts(ctx context.Context, contacts []kinds.Contact) (kinds.PlaceEntitiesResult, error) {
	token := c.host.GetValidToken(MicrosoftContactsServiceID, slog.Default())
	if token == "" {
		return kinds.PlaceEntitiesResult{}, kinds.ErrUnauthorized
	}
	var result kinds.PlaceEntitiesResult
	for _, ct := range contacts {
		name := placeContactDisplay(ct)
		id, etag := placeContactRef(ct, MicrosoftContactsServiceID)
		body := microsoftContactFromBody(ct)

		if id != "" {
			newETag, err := microsoftPatchEntity(ctx, c.MicrosoftContactsUpstreamBase(), token, "/me/contacts/"+url.PathEscape(id), etag, body)
			if err == ErrConflict {
				result.Conflicts = append(result.Conflicts, kinds.PlaceConflict{
					Name: name, Service: MicrosoftContactsServiceID, ID: id,
					Reason:     "remote contact changed (etag mismatch); not overwritten",
					EntityName: kinds.ContactItemKey(ct),
				})
				continue
			}
			if err != nil {
				result.Skips = append(result.Skips, kinds.PlaceSkip{Name: name, Reason: err.Error()})
				continue
			}
			result.Copied++
			result.Placed = append(result.Placed, kinds.PlaceRecord{Name: name, ExternalID: id, ETag: newETag, MatchedBy: "ref", EntityName: kinds.ContactItemKey(ct)})
			continue
		}

		ref, err := microsoftPostEntity(ctx, c.MicrosoftContactsUpstreamBase(), token, "/me/contacts", body)
		if err == ErrConflict {
			result.Conflicts = append(result.Conflicts, kinds.PlaceConflict{
				Name: name, Service: MicrosoftContactsServiceID,
				Reason:     "remote contact changed; not overwritten",
				EntityName: kinds.ContactItemKey(ct),
			})
			continue
		}
		if err != nil {
			result.Skips = append(result.Skips, kinds.PlaceSkip{Name: name, Reason: err.Error()})
			continue
		}
		result.Copied++
		result.Placed = append(result.Placed, kinds.PlaceRecord{Name: name, ExternalID: ref.ID, ETag: ref.ETag, EntityName: kinds.ContactItemKey(ct)})
	}
	return result, nil
}

// UpdateMicrosoftContact updates one Microsoft Graph contact via PATCH with
// optional If-Match @odata.etag optimistic concurrency. Returns the updated
// @odata.etag.
func (c *MicrosoftContactsConnector) UpdateMicrosoftContact(ctx context.Context, id, etag string, ct kinds.Contact) (string, error) {
	logger := slog.With("service", MicrosoftContactsServiceID)
	token := c.host.GetValidToken(MicrosoftContactsServiceID, logger)
	if token == "" {
		return "", kinds.ErrUnauthorized
	}
	id = strings.Trim(strings.TrimSpace(id), "/")
	if id == "" {
		return "", fmt.Errorf("microsoft contact update requires an id")
	}
	u := microsoftGraphURL(c.MicrosoftContactsUpstreamBase(), "/me/contacts/"+url.PathEscape(id))
	data, hdr, status, err := microsoftGraphDo(ctx, token, http.MethodPatch, u, etag, microsoftContactFromBody(ct), 1<<20)
	if err != nil {
		return "", err
	}
	switch {
	case status == http.StatusOK || status == http.StatusNoContent:
		var ref microsoftEntityRef
		if len(strings.TrimSpace(string(data))) > 0 {
			if uerr := json.Unmarshal(data, &ref); uerr == nil && ref.ETag != "" {
				return ref.ETag, nil
			}
		}
		return strings.TrimSpace(hdr.Get("ETag")), nil
	case status == http.StatusUnauthorized:
		return "", kinds.ErrUnauthorized
	case status == http.StatusForbidden:
		return "", fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrMicrosoftContactsWriteForbidden)
	case status == http.StatusNotFound:
		return "", &microsoftHTTPError{op: "update contact", statusCode: status, detail: truncateBytes(data, 200)}
	case status == http.StatusConflict || status == http.StatusPreconditionFailed:
		return "", ErrConflict
	case status == http.StatusBadRequest && isMicrosoftETagConflictBody(data):
		return "", ErrConflict
	default:
		return "", &microsoftHTTPError{
			op:         "update contact",
			statusCode: status,
			retryAfter: parseMicrosoftRetryAfter(hdr),
			detail:     truncateBytes(data, 200),
		}
	}
}

// DeleteMicrosoftContact deletes one Microsoft Graph contact via DELETE with
// optional If-Match @odata.etag optimistic concurrency. Upstream 404/410 is
// returned wrapped with shared.ErrHygieneAlreadyApplied.
func (c *MicrosoftContactsConnector) DeleteMicrosoftContact(ctx context.Context, id, etag string) error {
	logger := slog.With("service", MicrosoftContactsServiceID)
	token := c.host.GetValidToken(MicrosoftContactsServiceID, logger)
	if token == "" {
		return kinds.ErrUnauthorized
	}
	id = strings.Trim(strings.TrimSpace(id), "/")
	if id == "" {
		return fmt.Errorf("microsoft contact delete requires an id")
	}
	u := microsoftGraphURL(c.MicrosoftContactsUpstreamBase(), "/me/contacts/"+url.PathEscape(id))
	data, hdr, status, err := microsoftGraphDo(ctx, token, http.MethodDelete, u, etag, nil, 1<<20)
	if err != nil {
		return err
	}
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusUnauthorized:
		return kinds.ErrUnauthorized
	case status == http.StatusForbidden:
		return fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrMicrosoftContactsWriteForbidden)
	case status == http.StatusNotFound || status == http.StatusGone:
		return fmt.Errorf("%w: %s", shared.ErrHygieneAlreadyApplied, id)
	case status == http.StatusConflict || status == http.StatusPreconditionFailed:
		return ErrConflict
	default:
		return &microsoftHTTPError{
			op:         "delete contact",
			statusCode: status,
			retryAfter: parseMicrosoftRetryAfter(hdr),
			detail:     truncateBytes(data, 200),
		}
	}
}

// DeleteContacts implements kinds.ContactDeleteProvider over Microsoft Graph
// with If-Match etag optimistic concurrency (issue #369).
func (c *MicrosoftContactsConnector) DeleteContacts(ctx context.Context, refs []kinds.DeleteEntityRef) (kinds.DeleteEntitiesResult, error) {
	return runEntityDeletes(MicrosoftContactsServiceID, refs,
		"remote contact changed (etag mismatch); not deleted",
		func(ref kinds.DeleteEntityRef) (bool, error) {
			err := c.DeleteMicrosoftContact(ctx, ref.ID, ref.ETag)
			return false, err
		})
}

// PlaceEvents implements kinds.CalendarEventWriteProvider over Microsoft
// Graph. Events are placed on the Microsoft calendar the event already
// carries for this service, else the user's default calendar — a foreign
// service's calendar id is never trusted here.
func (c *MicrosoftCalendarConnector) PlaceEvents(ctx context.Context, events []kinds.CalendarEvent) (kinds.PlaceEntitiesResult, error) {
	token := c.host.GetValidToken(MicrosoftCalendarServiceID, slog.Default())
	if token == "" {
		return kinds.PlaceEntitiesResult{}, kinds.ErrUnauthorized
	}
	var result kinds.PlaceEntitiesResult
	for _, ev := range events {
		name := ev.Title
		id, etag := placeEventRef(ev, MicrosoftCalendarServiceID)
		body := microsoftEventFromBody(ev)

		if id != "" {
			newETag, err := microsoftPatchEntity(ctx, c.MicrosoftCalendarUpstreamBase(), token, "/me/events/"+url.PathEscape(id), etag, body)
			if err == ErrConflict {
				result.Conflicts = append(result.Conflicts, kinds.PlaceConflict{
					Name: name, Service: MicrosoftCalendarServiceID, ID: id,
					Reason:     "remote event changed (etag mismatch); not overwritten",
					EntityName: kinds.EventItemKey(ev),
				})
				continue
			}
			if err != nil {
				result.Skips = append(result.Skips, kinds.PlaceSkip{Name: name, Reason: err.Error()})
				continue
			}
			result.Copied++
			result.Placed = append(result.Placed, kinds.PlaceRecord{Name: name, ExternalID: id, ETag: newETag, MatchedBy: "ref", EntityName: kinds.EventItemKey(ev)})
			continue
		}

		path := "/me/events"
		if calID := placeEventCalendar(ev, MicrosoftCalendarServiceID); calID != "" {
			path = "/me/calendars/" + url.PathEscape(calID) + "/events"
		}
		ref, err := microsoftPostEntity(ctx, c.MicrosoftCalendarUpstreamBase(), token, path, body)
		if err == ErrConflict {
			result.Conflicts = append(result.Conflicts, kinds.PlaceConflict{
				Name: name, Service: MicrosoftCalendarServiceID,
				Reason:     "remote event changed; not overwritten",
				EntityName: kinds.EventItemKey(ev),
			})
			continue
		}
		if err != nil {
			result.Skips = append(result.Skips, kinds.PlaceSkip{Name: name, Reason: err.Error()})
			continue
		}
		result.Copied++
		result.Placed = append(result.Placed, kinds.PlaceRecord{Name: name, ExternalID: ref.ID, ETag: ref.ETag, EntityName: kinds.EventItemKey(ev)})
	}
	return result, nil
}

// DeleteMicrosoftEvent deletes one Microsoft Graph calendar event via DELETE
// with optional If-Match etag optimistic concurrency (issue #369). 404/410
// returns alreadyGone=true; 409/412 returns ErrConflict.
func (c *MicrosoftCalendarConnector) DeleteMicrosoftEvent(ctx context.Context, id, etag string) (bool, error) {
	logger := slog.With("service", MicrosoftCalendarServiceID)
	token := c.host.GetValidToken(MicrosoftCalendarServiceID, logger)
	if token == "" {
		return false, kinds.ErrUnauthorized
	}
	id = strings.Trim(strings.TrimSpace(id), "/")
	if id == "" {
		return false, fmt.Errorf("microsoft event delete requires an id")
	}
	u := microsoftGraphURL(c.MicrosoftCalendarUpstreamBase(), "/me/events/"+url.PathEscape(id))
	data, hdr, status, err := microsoftGraphDo(ctx, token, http.MethodDelete, u, etag, nil, 1<<20)
	if err != nil {
		return false, err
	}
	switch {
	case status >= 200 && status < 300:
		return false, nil
	case status == http.StatusUnauthorized:
		return false, kinds.ErrUnauthorized
	case status == http.StatusNotFound || status == http.StatusGone:
		return true, nil
	case status == http.StatusConflict || status == http.StatusPreconditionFailed:
		return false, ErrConflict
	default:
		return false, &microsoftHTTPError{
			op:         "delete event",
			statusCode: status,
			retryAfter: parseMicrosoftRetryAfter(hdr),
			detail:     truncateBytes(data, 200),
		}
	}
}

// DeleteEvents implements kinds.CalendarEventDeleteProvider over Microsoft
// Graph with If-Match etag optimistic concurrency (issue #369).
func (c *MicrosoftCalendarConnector) DeleteEvents(ctx context.Context, refs []kinds.DeleteEntityRef) (kinds.DeleteEntitiesResult, error) {
	return runEntityDeletes(MicrosoftCalendarServiceID, refs,
		"remote event changed (etag mismatch); not deleted",
		func(ref kinds.DeleteEntityRef) (bool, error) {
			return c.DeleteMicrosoftEvent(ctx, ref.ID, ref.ETag)
		})
}

// microsoftWriteEntity runs one Graph write and decodes the id + etag
// response, mapping the failure statuses the write surface reports.
func microsoftWriteEntity(ctx context.Context, base, token, method, path, etag string, body any) (microsoftEntityRef, error) {
	data, status, err := microsoftGraphRequestIfMatch(ctx, token, method, microsoftGraphURL(base, path), etag, body)
	if err != nil {
		return microsoftEntityRef{}, err
	}
	switch {
	case status == http.StatusUnauthorized:
		return microsoftEntityRef{}, kinds.ErrUnauthorized
	case status == http.StatusConflict || status == http.StatusPreconditionFailed:
		return microsoftEntityRef{}, ErrConflict
	case status >= 400:
		return microsoftEntityRef{}, graphWriteError(status, data)
	}
	var ref microsoftEntityRef
	if err := json.Unmarshal(data, &ref); err != nil {
		return microsoftEntityRef{}, err
	}
	return ref, nil
}

// postEntity creates one Graph record and returns its id + etag.
func microsoftPostEntity(ctx context.Context, base, token, path string, body any) (microsoftEntityRef, error) {
	return microsoftWriteEntity(ctx, base, token, http.MethodPost, path, "", body)
}

// patchEntity updates one Graph record with If-Match and returns the new etag.
func microsoftPatchEntity(ctx context.Context, base, token, path, etag string, body any) (string, error) {
	ref, err := microsoftWriteEntity(ctx, base, token, http.MethodPatch, path, etag, body)
	return ref.ETag, err
}

// microsoftContactFromBody maps a neutral contact onto the Graph write body.
func microsoftContactFromBody(ct kinds.Contact) microsoftContactWrite {
	body := microsoftContactWrite{
		DisplayName: ct.Name,
		CompanyName: ct.Organization,
	}
	if given, family := splitContactName(ct.Name); given != "" || family != "" {
		body.GivenName = given
		body.Surname = family
	}
	for _, e := range ct.Emails {
		body.EmailAddresses = append(body.EmailAddresses, struct {
			Address string `json:"address"`
		}{Address: e})
	}
	if len(ct.Phones) > 0 {
		body.MobilePhone = ct.Phones[0]
		body.BusinessPhones = append(body.BusinessPhones, ct.Phones[1:]...)
	}
	return body
}

// microsoftEventFromBody maps a neutral event onto the Graph write body.
func microsoftEventFromBody(ev kinds.CalendarEvent) microsoftEventWrite {
	isCancelled, showAs := graphStatusToMicrosoft(ev.Status)
	if isCancelled {
		// Graph has no writable cancelled flag on a plain create/update;
		// placing a cancelled block is a skip, not a busy block.
		showAs = ""
	}
	body := microsoftEventWrite{
		Subject:     ev.Title,
		BodyPreview: ev.Description,
		IsAllDay:    ev.AllDay,
		ShowAs:      showAs,
	}
	if ev.StartAt != "" {
		t := rfc3339ToMicrosoftTime(ev.StartAt)
		body.Start = &t
	}
	if ev.EndAt != "" {
		t := rfc3339ToMicrosoftTime(ev.EndAt)
		body.End = &t
	}
	if ev.Location != "" {
		body.Location = &struct {
			DisplayName string `json:"displayName"`
		}{DisplayName: ev.Location}
	}
	return body
}

func isMicrosoftETagConflictBody(data []byte) bool {
	lower := strings.ToLower(string(data))
	return strings.Contains(lower, "errorirresolvableconflict") || strings.Contains(lower, "precondition")
}
