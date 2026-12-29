package connectors

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

// CalDAVConnector lists a CalDAV calendar as neutral CalendarEvent values
// (issue #146). VEVENT bodies are parsed to the neutral shape and RRULE
// occurrences are expanded inside the requested window so free/busy (issue
// #128) and "my calendar" stay bounded. Auth is HTTP Basic from static
// service headers. Event content stays on the DAV server.
type CalDAVConnector struct {
	host Host
}

// NewCalDAVConnector creates a connector wired to the given Host.
func NewCalDAVConnector(host Host) *CalDAVConnector {
	return &CalDAVConnector{host: host}
}

const (
	CalDAVServiceID   = "dav-calendar"
	CalDAVServiceName = "DAV Calendar"
	calDAVWellKnown   = "caldav"
)

// CalDAVUpstreamBase returns the configured CalDAV endpoint.
func (c *CalDAVConnector) CalDAVUpstreamBase() string {
	return c.host.UpstreamBaseFor(CalDAVServiceID, "https://localhost/.well-known/caldav")
}

// ApplyCalDAVAuth copies static headers and/or Basic credentials onto req.
func (c *CalDAVConnector) ApplyCalDAVAuth(req *http.Request, logger *slog.Logger) {
	if svc := c.host.ServiceConfig(CalDAVServiceID); svc != nil {
		for k, v := range svc.Headers {
			req.Header.Set(k, v)
		}
	}
	if auth := c.auth(); auth.configured() {
		auth.apply(req)
	}
}

func (c *CalDAVConnector) auth() davAuth {
	return davCredentials(c.host.ServiceConfig(CalDAVServiceID))
}

// Capabilities returns CalDAV calendar operations.
func (c *CalDAVConnector) Capabilities() shared.ServiceCapabilities {
	return shared.ServiceCapabilities{
		Kinds: []shared.KindCapability{
			{
				Name:        "events",
				Description: "CalDAV calendar — iCalendar VEVENT entries (metadata only; content stays on the DAV server)",
				Operations: []shared.Operation{
					{
						Name:        "read_list",
						Description: "List CalDAV events as neutral CalendarEvent values (permission key: events). RRULE occurrences expand in the window.",
						Method:      "GET",
						Path:        "/me/events",
						Parameters: []shared.Parameter{
							{Name: "timeMin", In: "query", Type: "string", Description: "RFC3339 lower bound (default: 30 days ago)"},
							{Name: "timeMax", In: "query", Type: "string", Description: "RFC3339 upper bound (default: 90 days ahead)"},
						},
						Response: shared.ResponseSpec{
							Description: "Neutral events: title, description, start_at, end_at, all_day, location, status, organizer, attendees, sources[]",
							Fields:      []string{"events", "total"},
						},
					},
				},
			},
		},
	}
}

// SystemInstructions returns the agent hint when CalDAV is referenced.
func (c *CalDAVConnector) SystemInstructions(baseURL string) string {
	root := strings.TrimRight(baseURL, "/")
	return fmt.Sprintf(`When the user's request involves CalDAV, Nextcloud calendar, or iCloud Calendar, use Aegis's unified data API. Do not call the DAV server directly.

GET %s/me/events — calendar events across every connected service (title, start_at, end_at, location, sources[])
GET %s/me/freebusy — busy intervals only (scheduling-safe)

sources[] records where each event lives (service, id, etag for conflict-safe writes).`, root, root)
}

// HandleProxy is library-only for CalDAV.
func (c *CalDAVConnector) HandleProxy(w http.ResponseWriter, r *http.Request, remainingPath string) {
	_ = remainingPath
	shared.WriteJSONError(w, http.StatusNotFound,
		"CalDAV is library-only — use GET /me/events or /me/freebusy")
}

// ListCalendarEvents fetches the default window via CalDAV REPORT.
func (c *CalDAVConnector) ListCalendarEvents(ctx context.Context) ([]kinds.CalendarEvent, bool, error) {
	now := time.Now()
	start, end := CalendarWindow(now)
	return c.ListEventsWithWindow(ctx, start, end)
}

// ListEventsWithWindow expands VEVENTs intersecting [start, end).
func (c *CalDAVConnector) ListEventsWithWindow(ctx context.Context, start, end time.Time) ([]kinds.CalendarEvent, bool, error) {
	logger := slog.With("service", CalDAVServiceID)
	auth := c.auth()
	if !auth.configured() {
		return nil, false, kinds.ErrUnauthorized
	}
	if end.IsZero() {
		_, end = CalendarWindow(time.Now())
	}
	if start.IsZero() {
		start, _ = CalendarWindow(time.Now())
	}

	collection, err := c.resolveCollection(ctx, auth)
	if err != nil {
		return nil, false, err
	}

	report := calDAVQueryReport(start, end)
	ms, err := davReport(ctx, collection, report, auth)
	if err != nil {
		logger.Warn("caldav calendar-query failed, falling back to PROPFIND", "error", err)
		return c.listViaPropfind(ctx, collection, auth, start, end)
	}

	calendarName := ""
	var events []kinds.CalendarEvent
	for _, r := range ms.Responses {
		prop, ok := propstatOK(r.Propstat)
		if !ok {
			continue
		}
		body := prop.CalendarData
		if strings.TrimSpace(body) == "" {
			continue
		}
		href := davAbsolute(collection, r.Href)
		etag := strings.TrimSpace(prop.GetETag)
		events = append(events, c.mapVCalendar(body, href, etag, calendarName, start, end)...)
	}
	return events, false, nil
}

func (c *CalDAVConnector) mapVCalendar(body, href, etag, calendarName string, start, end time.Time) []kinds.CalendarEvent {
	parsed := ParseICalendar(body)
	if len(parsed) == 0 {
		return nil
	}
	id := davHrefName(href)
	var out []kinds.CalendarEvent
	for _, ev := range parsed {
		ev.ETag = etag
		ev.Href = href
		if ev.UID == "" {
			ev.UID = id
		}
		for _, occ := range ExpandICalEvent(ev, start, end) {
			out = append(out, MapICalEvent(CalDAVServiceID, CalDAVServiceName, "", calendarName, occ))
		}
	}
	return out
}

func (c *CalDAVConnector) listViaPropfind(ctx context.Context, collection string, auth davAuth, start, end time.Time) ([]kinds.CalendarEvent, bool, error) {
	body := `<?xml version="1.0" encoding="UTF-8"?>
<d:propfind xmlns:d="DAV:"><d:prop><d:getetag/><d:getcontenttype/><d:resourcetype/><d:displayname/></d:prop></d:propfind>`
	resp, err := davRequest(ctx, "PROPFIND", collection, auth, map[string]string{"Depth": davDepthOne}, body)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, false, kinds.ErrUnauthorized
	}
	if resp.StatusCode >= 400 {
		return nil, false, fmt.Errorf("caldav PROPFIND returned %d", resp.StatusCode)
	}
	data, err := readAllLimit(resp.Body, 4<<20)
	if err != nil {
		return nil, false, err
	}
	ms, err := parseMultistatus(data)
	if err != nil {
		return nil, false, err
	}

	var events []kinds.CalendarEvent
	truncated := false
	n := 0
	for _, r := range ms.Responses {
		prop, ok := propstatOK(r.Propstat)
		if !ok {
			continue
		}
		if prop.ResourceType.Collection || prop.ResourceType.DavCollection || prop.ResourceType.Addressbook || prop.ResourceType.CardBook || prop.ResourceType.Calendar || prop.ResourceType.CalBook {
			continue
		}
		href := davAbsolute(collection, r.Href)
		raw, etag, err := davGetETag(ctx, href, auth)
		if err != nil {
			continue
		}
		n++
		if n > shared.LibraryPageCap*5 {
			truncated = true
			break
		}
		events = append(events, c.mapVCalendar(string(raw), href, etag, "", start, end)...)
	}
	return events, truncated, nil
}

func (c *CalDAVConnector) resolveCollection(ctx context.Context, auth davAuth) (string, error) {
	if cached, ok := c.host.CacheGet("caldav:collection"); ok && cached != "" {
		return cached, nil
	}
	col, err := davDiscover(ctx, c.CalDAVUpstreamBase(), calDAVWellKnown, auth)
	if err != nil {
		return "", err
	}
	c.host.CacheSet("caldav:collection", col, 30*time.Minute)
	return col, nil
}

// PutEvent writes one VEVENT with If-Match. ErrConflict on 412.
func (c *CalDAVConnector) PutEvent(ctx context.Context, href, etag string, ev ICalEvent) (string, error) {
	auth := c.auth()
	if !auth.configured() {
		return "", kinds.ErrUnauthorized
	}
	if strings.TrimSpace(href) == "" {
		col, err := c.resolveCollection(ctx, auth)
		if err != nil {
			return "", err
		}
		name := eventETag(ev)
		if name == "" {
			name = ev.UID
		}
		if name == "" {
			name = "event-" + fmt.Sprintf("%d", ev.Start.Unix())
		}
		href = davResourceURL(col, sanitizeHrefName(name)+".ics")
	}
	body := EncodeICalendar(ev)
	return davPutIfMatch(ctx, href, etag, "text/calendar; charset=utf-8", body, auth)
}

// DeleteEvent removes one VEVENT with optional If-Match etag guard so a newer
// remote edit aborts cleanly instead of losing data. Upstream 404/410 returns
// shared.ErrHygieneAlreadyApplied idempotently (issue #369).
func (c *CalDAVConnector) DeleteEvent(ctx context.Context, href, etag string) error {
	auth := c.auth()
	if !auth.configured() {
		return kinds.ErrUnauthorized
	}
	href = strings.TrimSpace(href)
	if href == "" {
		return fmt.Errorf("caldav event href is empty")
	}
	resolved := href
	if !strings.HasPrefix(href, "http://") && !strings.HasPrefix(href, "https://") {
		col, err := c.resolveCollection(ctx, auth)
		if err != nil {
			return err
		}
		if strings.Contains(href, "/") {
			resolved = davAbsolute(col, href)
		} else if strings.Contains(href, "%") {
			resolved = davResourceURL(col, href)
		} else {
			resolved = davResourceURL(col, sanitizeHrefName(href))
		}
	}
	return davDeleteIfMatch(ctx, resolved, etag, auth)
}

// DeleteEvents implements kinds.CalendarEventDeleteProvider over CalDAV with
// If-Match etag optimistic concurrency (issue #369).
func (c *CalDAVConnector) DeleteEvents(ctx context.Context, refs []kinds.DeleteEntityRef) (kinds.DeleteEntitiesResult, error) {
	return runEntityDeletes(CalDAVServiceID, refs,
		"remote event changed (If-Match failed); not deleted",
		func(ref kinds.DeleteEntityRef) (bool, error) {
			err := c.DeleteEvent(ctx, ref.ID, ref.ETag)
			return false, err
		})
}

// calDAVQueryReport builds a calendar-query REPORT restricted to the window.
func calDAVQueryReport(start, end time.Time) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<c:calendar-query xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:prop>
    <d:getetag/>
    <c:calendar-data/>
  </d:prop>
  <c:filter>
    <c:comp-filter name="VCALENDAR">
      <c:comp-filter name="VEVENT">
        <c:time-range start="%s" end="%s"/>
      </c:comp-filter>
    </c:comp-filter>
  </c:filter>
</c:calendar-query>`, fmtICalUTC(start), fmtICalUTC(end))
}
