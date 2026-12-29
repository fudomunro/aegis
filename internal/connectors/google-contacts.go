package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

// GoogleContactsConnector proxies the Google People API and implements
// ContactProvider. It lists the user's address-book contacts in Aegis's
// neutral Contact shape so photo.people[] and other cross-type links can
// share the same identity matching (email → phone → handle → name).
// https://github.com/fudomunro/aegis/issues/22
type GoogleContactsConnector struct {
	host Host
}

// NewGoogleContactsConnector creates a connector wired to the given Host (issue #15 seam).
func NewGoogleContactsConnector(host Host) *GoogleContactsConnector {
	return &GoogleContactsConnector{host: host}
}

// GoogleContactsServiceID is the connector/service ID used in config, tokens,
// sources[], and admin. Documented name is "Google Contacts".
const GoogleContactsServiceID = "google"

const GoogleContactsServiceName = "Google Contacts"

// personFields is the People API projection needed for neutral contacts and
// duplicate-hygiene matching (nicknames + update metadata).
const googleContactsPersonFields = "names,emailAddresses,phoneNumbers,organizations,nicknames,metadata"

// GoogleContactsUpstreamBase returns the configured People API base.
func (c *GoogleContactsConnector) GoogleContactsUpstreamBase() string {
	return c.host.UpstreamBaseFor(GoogleContactsServiceID, "https://people.googleapis.com/v1")
}

// Capabilities returns what Google Contacts kinds and operations are supported.
func (c *GoogleContactsConnector) Capabilities() shared.ServiceCapabilities {
	return shared.ServiceCapabilities{
		Kinds: []shared.KindCapability{
			{
				Name:        "contacts",
				Description: "Address book — list contacts (metadata only)",
				Operations: []shared.Operation{
					{
						Name:        "read_list",
						Description: "List the user's contacts as neutral Contact values (paginated). Permission key: contacts.",
						Method:      "GET",
						Path:        "/me/contacts",
						Parameters: []shared.Parameter{
							{Name: "pageSize", In: "query", Type: "integer", Description: "Max items per page (1-1000)", Default: 100},
							{Name: "pageToken", In: "query", Type: "string", Description: "Page token for pagination"},
						},
						Response: shared.ResponseSpec{
							Description: "Neutral contacts: name, emails, phones, handles, organization, sources[] (service, id, name, emails, phones)",
							Fields:      []string{"contacts", "total"},
						},
					},
					{
						Name:        "get_by_id",
						Description: "Get a single contact by People API resource name (people/…) or bare ID",
						Method:      "GET",
						Path:        "/contacts/{id}",
						Parameters: []shared.Parameter{
							{Name: "id", In: "path", Type: "string", Description: "People resource name (people/c123) or bare ID", Required: true},
						},
						Response: shared.ResponseSpec{
							Description: "Neutral contact with service-local id and identifiers",
							Fields:      []string{"name", "emails", "phones", "organization", "sources"},
						},
					},
				},
			},
		},
	}
}

// SystemInstructions returns the system message injected when Google Contacts is referenced.
func (c *GoogleContactsConnector) SystemInstructions(baseURL string) string {
	root := strings.TrimRight(baseURL, "/")
	return fmt.Sprintf(`When the user's request involves Google Contacts or their address book, use Aegis's unified data API. Do not call Google People API directly.

GET %s/me/contacts — contacts across every connected contact service (name, emails, phones, organization, sources[])

sources[] records where each contact lives for sync. Contacts use neutral identity matching (email → phone → handle → name) so people can be matched to photos, messages, and events.`, root)
}

// HandleProxy processes a Google People API request through the connector.
func (c *GoogleContactsConnector) HandleProxy(w http.ResponseWriter, r *http.Request, remainingPath string) {
	logger := slog.With("service", GoogleContactsServiceID, "method", r.Method, "path", remainingPath)

	token := c.host.GetValidToken(GoogleContactsServiceID, logger)
	if token == "" {
		shared.WriteJSONError(w, http.StatusUnauthorized,
			"no valid Google Contacts token — authorize at /v1/auth/"+GoogleContactsServiceID+"/login")
		return
	}

	// Agent-facing neutral library paths.
	if remainingPath == "/me/contacts" || remainingPath == "/me/contacts/" ||
		remainingPath == "/contacts" || remainingPath == "/contacts/" {
		if r.Method != http.MethodGet {
			shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		c.HandleListContacts(w, r)
		return
	}

	if id, ok := ContactIDFromProxyPath(remainingPath); ok {
		if r.Method != http.MethodGet {
			shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		c.HandleGetContact(w, r, token, id)
		return
	}

	// Generic authenticated pass-through for other People Library paths.
	StreamProxy(w, r, c.GoogleContactsUpstreamBase(), remainingPath, token, "Google Contacts", logger)
}

// ContactIDFromProxyPath extracts a contact id from /contacts/{id} or
// /me/contacts/{id}. The id may be a full resource name ("people/c123") or a
// bare ID ("c123"); the slash form is preserved as path segments.
func ContactIDFromProxyPath(remainingPath string) (string, bool) {
	p := remainingPath
	for _, prefix := range []string{"/me/contacts/", "/contacts/"} {
		if strings.HasPrefix(p, prefix) {
			id := strings.Trim(strings.TrimPrefix(p, prefix), "/")
			return id, id != ""
		}
	}
	return "", false
}

func (c *GoogleContactsConnector) HandleListContacts(w http.ResponseWriter, r *http.Request) {
	contacts, truncated, err := c.ListUserContacts(r.Context())
	if err != nil {
		if err == kinds.ErrUnauthorized {
			shared.WriteJSONError(w, http.StatusUnauthorized,
				"no valid Google Contacts token — authorize at /v1/auth/"+GoogleContactsServiceID+"/login")
			return
		}
		slog.Warn("google contacts list failed", "error", err)
		shared.WriteJSONError(w, http.StatusBadGateway, "failed to fetch contacts from Google Contacts")
		return
	}
	if contacts == nil {
		contacts = []kinds.Contact{}
	}
	result := kinds.ContactList{
		Contacts: contacts,
		LibraryListMeta: kinds.LibraryListMeta{
			Total:     len(contacts),
			Synced:    true,
			Truncated: truncated,
			ByService: map[string]kinds.LibraryServiceStatus{
				GoogleContactsServiceID: {
					Status:    kinds.LibraryStatusOK,
					Count:     len(contacts),
					Truncated: truncated,
				},
			},
		},
	}
	data, err := json.Marshal(result)
	if err != nil {
		shared.WriteJSONError(w, http.StatusInternalServerError, "failed to build contacts list")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (c *GoogleContactsConnector) HandleGetContact(w http.ResponseWriter, r *http.Request, token, id string) {
	resourceName := NormalizeGooglePeopleResourceName(id)
	logger := slog.With("service", GoogleContactsServiceID, "method", r.Method, "path", "/"+resourceName)
	// resourceName is already "people/{id}" — People API path is /v1/people/{id}.
	upstreamURL := c.GoogleContactsUpstreamBase() + "/" + resourceName +
		"?personFields=" + googleContactsPersonFields
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upstreamURL, nil)
	if err != nil {
		logger.Error("failed to build contact request", "error", err)
		shared.WriteJSONError(w, http.StatusInternalServerError, "failed to build request")
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := shared.HTTPClient.Do(req)
	if err != nil {
		logger.Error("contact request failed", "error", err)
		shared.WriteJSONError(w, http.StatusBadGateway, "Google Contacts request failed")
		return
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		shared.WriteJSONError(w, http.StatusBadGateway, "failed to read Google Contacts response")
		return
	}
	if resp.StatusCode != http.StatusOK {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		w.Write(data)
		return
	}
	var person googlePeoplePerson
	if err := json.Unmarshal(data, &person); err != nil {
		shared.WriteJSONError(w, http.StatusBadGateway, "failed to parse Google Contacts response")
		return
	}
	contact := MapGooglePerson(person)
	out, err := json.Marshal(contact)
	if err != nil {
		shared.WriteJSONError(w, http.StatusInternalServerError, "failed to encode contact")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(out)
}

// NormalizeGooglePeopleResourceName accepts "people/c123" or "c123" and
// returns the path segment form used by the People API.
func NormalizeGooglePeopleResourceName(id string) string {
	id = strings.TrimSpace(id)
	id = strings.TrimPrefix(id, "/")
	if id == "" {
		return ""
	}
	if strings.HasPrefix(id, "people/") {
		return id
	}
	return "people/" + id
}

// ListUserContacts implements ContactProvider. Fetches People API connections
// and maps them into neutral Contact values for the unified library and for
// photo.people[] cross-type matching.
func (c *GoogleContactsConnector) ListUserContacts(ctx context.Context) ([]kinds.Contact, bool, error) {
	logger := slog.With("service", GoogleContactsServiceID)
	token := c.host.GetValidToken(GoogleContactsServiceID, logger)
	if token == "" {
		return nil, false, kinds.ErrUnauthorized
	}

	upstreamBase := c.GoogleContactsUpstreamBase()
	var all []kinds.Contact
	pageToken := ""
	truncated := false
	for page := 0; page < shared.LibraryPageCap; page++ {
		u := upstreamBase + "/people/me/connections?pageSize=100&personFields=" + googleContactsPersonFields
		if pageToken != "" {
			u += "&pageToken=" + pageToken
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, false, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := shared.HTTPClient.Do(req)
		if err != nil {
			return nil, false, err
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if err != nil {
			return nil, false, err
		}
		if resp.StatusCode != http.StatusOK {
			if resp.StatusCode == http.StatusUnauthorized {
				return nil, false, kinds.ErrUnauthorized
			}
			return nil, false, &googleHTTPError{
				statusCode: resp.StatusCode,
				retryAfter: parseGoogleRetryAfter(resp.Header),
				detail:     truncateBytes(data, 200),
				op:         "list connections",
			}
		}
		var raw googlePeopleConnectionsList
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, false, err
		}
		for _, person := range raw.Connections {
			mapped := MapGooglePerson(person)
			if kinds.PrimaryContactKey(mapped) != "" || len(mapped.Sources) > 0 {
				all = append(all, mapped)
			}
		}
		pageToken = raw.NextPageToken
		if pageToken == "" {
			break
		}
		if page == shared.LibraryPageCap-1 && pageToken != "" {
			truncated = true
		}
	}
	return all, truncated, nil
}

// googleHTTPError captures structured upstream HTTP status and rate-limit hints
// from Google People API responses.
type googleHTTPError struct {
	op         string
	statusCode int
	retryAfter time.Duration
	detail     string
}

func (e *googleHTTPError) Error() string {
	if e == nil {
		return "google people error"
	}
	op := e.op
	if op == "" {
		op = "request"
	}
	if e.detail != "" {
		return fmt.Sprintf("google people %s returned %d: %s", op, e.statusCode, e.detail)
	}
	return fmt.Sprintf("google people %s returned %d", op, e.statusCode)
}

// RetryAfterDuration returns the upstream Retry-After backoff suggested by
// Google People (429/rate limit responses), or 0 when none was supplied.
func (e *googleHTTPError) RetryAfterDuration() time.Duration {
	if e == nil {
		return 0
	}
	return e.retryAfter
}

func parseGoogleRetryAfter(h http.Header) time.Duration {
	if secs, ok := parseRetryAfterSeconds(h); ok {
		return time.Duration(secs) * time.Second
	}
	return 0
}

// googlePeoplePerson is the subset of a People API person we use.
type googlePeoplePerson struct {
	ResourceName string `json:"resourceName"`
	ETag         string `json:"etag"`
	Names        []struct {
		DisplayName string `json:"displayName"`
		GivenName   string `json:"givenName"`
		FamilyName  string `json:"familyName"`
	} `json:"names"`
	EmailAddresses []struct {
		Value string `json:"value"`
	} `json:"emailAddresses"`
	PhoneNumbers []struct {
		Value string `json:"value"`
	} `json:"phoneNumbers"`
	Organizations []struct {
		Name  string `json:"name"`
		Title string `json:"title"`
	} `json:"organizations"`
	Nicknames []struct {
		Value string `json:"value"`
	} `json:"nicknames"`
	Metadata struct {
		Sources []struct {
			Type       string `json:"type"`
			UpdateTime string `json:"updateTime"`
		} `json:"sources"`
	} `json:"metadata"`
}

type googlePeopleConnectionsList struct {
	Connections   []googlePeoplePerson `json:"connections"`
	NextPageToken string               `json:"nextPageToken"`
	TotalItems    int                  `json:"totalItems"`
}

func MapGooglePerson(person googlePeoplePerson) kinds.Contact {
	name := ""
	if len(person.Names) > 0 {
		name = person.Names[0].DisplayName
		if name == "" {
			name = strings.TrimSpace(person.Names[0].GivenName + " " + person.Names[0].FamilyName)
		}
	}
	var emails, phones, handles []string
	for _, e := range person.EmailAddresses {
		emails = append(emails, e.Value)
	}
	for _, p := range person.PhoneNumbers {
		phones = append(phones, p.Value)
	}
	for _, n := range person.Nicknames {
		if strings.TrimSpace(n.Value) != "" {
			handles = append(handles, n.Value)
		}
	}
	contact := kinds.NewContact(
		GoogleContactsServiceID,
		GoogleContactsServiceName,
		person.ResourceName,
		name,
		emails,
		phones,
	)
	if len(handles) > 0 {
		contact.Handles = kinds.NormalizeHandleList(handles)
	}
	if len(person.Organizations) > 0 && person.Organizations[0].Name != "" {
		contact.Organization = person.Organizations[0].Name
	}
	// Keep the People resource name on every source so photo.people[] and
	// other cross-type links can resolve back to this Google contact. The
	// etag and updateTime ride along as freshness watermarks and canonical
	// tie-breakers.
	if len(contact.Sources) > 0 && (person.ResourceName != "" || person.ETag != "" || len(person.Metadata.Sources) > 0) {
		if contact.Sources[0].Extra == nil {
			contact.Sources[0].Extra = map[string]any{}
		}
		if person.ResourceName != "" {
			contact.Sources[0].Extra["resource_name"] = person.ResourceName
		}
		if person.ETag != "" {
			contact.Sources[0].Extra["etag"] = person.ETag
		}
		if upd := latestGooglePersonUpdateTime(person); upd != "" {
			contact.Sources[0].Extra["updated_at"] = upd
		}
	}
	return contact
}

func latestGooglePersonUpdateTime(person googlePeoplePerson) string {
	latest := ""
	for _, src := range person.Metadata.Sources {
		u := strings.TrimSpace(src.UpdateTime)
		if u == "" {
			continue
		}
		if latest == "" || u > latest {
			latest = u
		}
	}
	return latest
}
