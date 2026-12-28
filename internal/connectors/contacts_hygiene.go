package connectors

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

// Shared contact duplicate hygiene plumbing (issue #437). Each contact-capable
// connector (Google Contacts, CardDAV, Microsoft Contacts) declares its own
// duplicate-contacts check through HygieneProvider / HygieneDryRunner while
// sharing one rule schema, opportunity builder, payload parser, and scope
// predicates here.

const (
	// DuplicateContactsCheckID is the canonical hygiene check ID declared by
	// each apply-capable contact connector.
	DuplicateContactsCheckID = "duplicate-contacts"

	// ContactsHygieneKindID is the built-in library kind owned by contact checks.
	ContactsHygieneKindID = "contacts"

	googleContactsWebURL    = "https://contacts.google.com/"
	microsoftContactsWebURL = "https://outlook.live.com/people/"
	contactsDefaultRetry    = 30 * time.Second
)

var (
	// ErrGoogleContactsWriteForbidden is returned when Google People API rejects
	// a contact hygiene write because the connected OAuth token only carries
	// read-only scopes (such as contacts.readonly) instead of contacts.
	ErrGoogleContactsWriteForbidden = errors.New("google contacts token is read-only (requires https://www.googleapis.com/auth/contacts instead of contacts.readonly) — update the google connection scopes to https://www.googleapis.com/auth/contacts and re-authorize at /v1/auth/google/login before applying contact merges (detection and /me/contacts reads still work with contacts.readonly)")

	// ErrMicrosoftContactsWriteForbidden is returned when Microsoft Graph rejects
	// a contact hygiene write because the connected OAuth token only carries
	// Contacts.Read instead of Contacts.ReadWrite.
	ErrMicrosoftContactsWriteForbidden = errors.New("microsoft contacts token is read-only (requires the Contacts.ReadWrite scope instead of Contacts.Read) — add Contacts.ReadWrite to the microsoft connection and re-authorize at /v1/auth/microsoft-contacts/login before applying contact merges (detection and /me/contacts reads still work with Contacts.Read)")

	// ErrCardDAVWriteForbidden is returned when a CardDAV server rejects a
	// contact hygiene write because the configured credentials lack write access.
	ErrCardDAVWriteForbidden = errors.New("carddav credentials lack write permission — use an app-specific password with write access on the configured DAV account to apply contact merges (detection and /me/contacts reads remain unaffected)")
)

// duplicateContactsRuleFields returns the shared declared rule fields for
// duplicate-contacts checks across all contact-capable connectors.
func duplicateContactsRuleFields() []shared.HygieneRuleField {
	return []shared.HygieneRuleField{
		{
			Key:         "match_emails",
			Label:       "Match shared email addresses",
			Description: "Suggest merging cards within this address book that share an exact normalized email address.",
			Type:        shared.HygieneRuleTypeBool,
			Default:     true,
		},
		{
			Key:         "match_phones",
			Label:       "Match shared phone numbers",
			Description: "Suggest merging cards within this address book that share an exact normalized phone number.",
			Type:        shared.HygieneRuleTypeBool,
			Default:     true,
		},
		{
			Key:         "match_handles",
			Label:       "Match shared handles",
			Description: "Suggest merging cards within this address book that share an exact normalized handle or nickname.",
			Type:        shared.HygieneRuleTypeBool,
			Default:     true,
		},
		{
			Key:         "match_names",
			Label:       "Match contacts by display name",
			Description: "Opt in to guarded display-name matching for cards that do not share an email, phone number, or handle. Name-only matches are marked for review.",
			Type:        shared.HygieneRuleTypeBool,
			Default:     false,
		},
		{
			Key:         "require_organization_on_name",
			Label:       "Require matching organization for name matches",
			Description: "When display-name matching is enabled, require both cards to share a non-empty organization so distinct people with the same name stay separate.",
			Type:        shared.HygieneRuleTypeBool,
			Default:     true,
		},
	}
}

// duplicateContactsCheckSpec constructs the shared HygieneCheckSpec for one
// contact-capable connector.
func duplicateContactsCheckSpec(serviceID, serviceName, label, description string) shared.HygieneCheckSpec {
	return shared.HygieneCheckSpec{
		ID:                     DuplicateContactsCheckID,
		Service:                serviceID,
		Kind:                   ContactsHygieneKindID,
		Label:                  label,
		Description:            description,
		CanApply:               true,
		Effect:                 shared.SyncEffectWriteDelete,
		SupportsCanonicalRename: true,
		DefaultEverySeconds:    0,
		Rules:                  duplicateContactsRuleFields(),
	}
}

// parseDuplicateContactsRules validates connector hygiene rule settings into
// shared within-service contact dedupe options.
func parseDuplicateContactsRules(serviceID string, rules map[string]any) (kinds.ContactDuplicateOptions, error) {
	opts := kinds.DefaultContactDedupeOptions()
	opts.ServiceID = strings.TrimSpace(serviceID)
	if rules == nil {
		return opts, nil
	}
	for k, v := range rules {
		switch k {
		case "match_emails":
			b, ok := v.(bool)
			if !ok {
				return opts, fmt.Errorf("%w: rule %q expects bool", shared.ErrHygieneConfig, k)
			}
			opts.MatchEmails = b
		case "match_phones":
			b, ok := v.(bool)
			if !ok {
				return opts, fmt.Errorf("%w: rule %q expects bool", shared.ErrHygieneConfig, k)
			}
			opts.MatchPhones = b
		case "match_handles":
			b, ok := v.(bool)
			if !ok {
				return opts, fmt.Errorf("%w: rule %q expects bool", shared.ErrHygieneConfig, k)
			}
			opts.MatchHandles = b
		case "match_names":
			b, ok := v.(bool)
			if !ok {
				return opts, fmt.Errorf("%w: rule %q expects bool", shared.ErrHygieneConfig, k)
			}
			opts.MatchNames = b
		case "require_organization_on_name":
			b, ok := v.(bool)
			if !ok {
				return opts, fmt.Errorf("%w: rule %q expects bool", shared.ErrHygieneConfig, k)
			}
			opts.RequireOrganizationOnName = b
		default:
			return opts, fmt.Errorf("%w: unknown contact hygiene rule %q", shared.ErrHygieneConfig, k)
		}
	}
	return opts, nil
}

// buildDuplicateContactOpportunities runs shared within-service duplicate
// detection over contacts and turns each group into a CleanupOpportunity.
func buildDuplicateContactOpportunities(
	serviceID, serviceName string,
	contacts []kinds.Contact,
	opts kinds.ContactDuplicateOptions,
	upstreamURL string,
	etagOf func(kinds.Contact) string,
	hrefOf func(kinds.Contact) string,
) []shared.CleanupOpportunity {
	opts.ServiceID = serviceID
	groups := kinds.FindDuplicateContacts(contacts, opts)
	if len(groups) == 0 {
		return []shared.CleanupOpportunity{}
	}
	if etagOf == nil {
		etagOf = func(c kinds.Contact) string {
			_, etag := placeContactRef(c, serviceID)
			return etag
		}
	}
	if hrefOf == nil {
		hrefOf = func(c kinds.Contact) string {
			for _, src := range c.Sources {
				if src.Service == serviceID && src.Extra != nil {
					if h, ok := src.Extra["href"].(string); ok {
						return strings.TrimSpace(h)
					}
				}
			}
			return ""
		}
	}

	out := make([]shared.CleanupOpportunity, 0, len(groups))
	for _, group := range groups {
		if len(group.Duplicates) == 0 {
			continue
		}
		out = append(out, buildOneDuplicateContactOpportunity(serviceID, serviceName, upstreamURL, group, etagOf, hrefOf))
	}
	return out
}

func buildOneDuplicateContactOpportunity(
	serviceID, serviceName, upstreamURL string,
	group kinds.ContactDuplicateGroup,
	etagOf func(kinds.Contact) string,
	hrefOf func(kinds.Contact) string,
) shared.CleanupOpportunity {
	canonical := group.Canonical
	duplicates := group.Duplicates
	merged := group.Merged

	canonicalID := kinds.ContactServiceLocalID(canonical, serviceID)
	canonicalLabel := kinds.ContactDisplayLabel(canonical)
	mergedName := strings.TrimSpace(merged.Name)
	if mergedName == "" {
		mergedName = canonicalLabel
	}

	allIDs := make([]string, 0, 1+len(duplicates))
	allIDs = append(allIDs, canonicalID)
	dupIDs := make([]string, 0, len(duplicates))
	dupETags := make(map[string]string)
	dupHrefs := make(map[string]string)

	canonETag := strings.TrimSpace(etagOf(canonical))
	canonHref := strings.TrimSpace(hrefOf(canonical))

	items := make([]shared.HygieneItemRef, 0, 1+len(duplicates))
	items = append(items, shared.HygieneItemRef{
		ID:     canonicalID,
		Label:  canonicalLabel,
		Detail: fmt.Sprintf("proposed canonical · %s", formatContactFieldsSummary(canonical)),
		URL:    upstreamURL,
		Extra:  contactItemExtra(shared.HygieneCanonicalRoleValue, canonical),
	})

	cardBreakdown := make([]string, 0, 1+len(duplicates))
	cardBreakdown = append(cardBreakdown, fmt.Sprintf("%q (%s)", canonicalLabel, formatContactFieldsSummary(canonical)))

	for _, d := range duplicates {
		dID := kinds.ContactServiceLocalID(d, serviceID)
		dLabel := kinds.ContactDisplayLabel(d)
		allIDs = append(allIDs, dID)
		dupIDs = append(dupIDs, dID)
		cardBreakdown = append(cardBreakdown, fmt.Sprintf("%q (%s)", dLabel, formatContactFieldsSummary(d)))

		if et := strings.TrimSpace(etagOf(d)); et != "" && dID != "" {
			dupETags[dID] = et
		}
		if hr := strings.TrimSpace(hrefOf(d)); hr != "" && dID != "" {
			dupHrefs[dID] = hr
		}

		items = append(items, shared.HygieneItemRef{
			ID:     dID,
			Label:  dLabel,
			Detail: fmt.Sprintf("duplicate to merge · %s", formatContactFieldsSummary(d)),
			URL:    upstreamURL,
			Extra:  contactItemExtra("duplicate", d),
		})
	}

	fingerprint := kinds.HygieneOpportunityFingerprint(serviceID, DuplicateContactsCheckID, allIDs)

	firstDupLabel := kinds.ContactDisplayLabel(duplicates[0])
	summary := fmt.Sprintf("Merge duplicate contact %q into %q in %s", firstDupLabel, canonicalLabel, serviceName)
	actionLabel := fmt.Sprintf("Merge %q into %q and remove duplicate in %s", firstDupLabel, canonicalLabel, serviceName)
	if len(duplicates) > 1 {
		summary = fmt.Sprintf("Merge %d duplicate contacts into %q in %s", len(duplicates), canonicalLabel, serviceName)
		actionLabel = fmt.Sprintf("Merge %d duplicate cards into %q and remove superseded duplicates in %s", len(duplicates), canonicalLabel, serviceName)
	}

	reason := fmt.Sprintf("Found %d duplicate cards in %s (%s; confidence: %s): %s. Merged contact preview: %s.",
		len(group.Contacts), serviceName, strings.Join(group.Reasons, ", "), group.Confidence,
		strings.Join(cardBreakdown, " and "), formatMergedPreviewSummary(merged))

	payload := map[string]any{
		"canonical_id":          canonicalID,
		"canonical_contact_id":  canonicalID,
		"canonical_name":        mergedName,
		"duplicate_ids":         dupIDs,
		"duplicate_contact_ids": dupIDs,
		"duplicate_count":       len(dupIDs),
		"match_reasons":         append([]string(nil), group.Reasons...),
		"match_basis":           strings.Join(group.Reasons, ", "),
		"confidence":            group.Confidence,
		"merged_preview":        contactPreviewMap(merged),
	}
	if canonETag != "" {
		payload["canonical_etag"] = canonETag
	}
	if len(dupETags) > 0 {
		payload["duplicate_etags"] = dupETags
	}
	if canonHref != "" && canonHref != canonicalID {
		payload["canonical_href"] = canonHref
	}
	if len(dupHrefs) > 0 {
		payload["duplicate_hrefs"] = dupHrefs
	}

	return shared.CleanupOpportunity{
		Service:       serviceID,
		Kind:          ContactsHygieneKindID,
		CheckID:       DuplicateContactsCheckID,
		Fingerprint:   fingerprint,
		Summary:       summary,
		Reason:        reason,
		Items:         items,
		ActionLabel:   actionLabel,
		ActionPayload: payload,
		Status:        shared.HygieneStatusPending,
	}
}

func contactItemExtra(role string, c kinds.Contact) map[string]any {
	extra := map[string]any{
		shared.HygieneCanonicalRoleKey: role,
	}
	if emails := kinds.NormalizeEmailList(c.Emails); len(emails) > 0 {
		extra["emails"] = emails
	}
	if phones := kinds.NormalizePhoneList(c.Phones); len(phones) > 0 {
		extra["phones"] = phones
	}
	if handles := kinds.NormalizeHandleList(c.Handles); len(handles) > 0 {
		extra["handles"] = handles
	}
	if org := strings.TrimSpace(c.Organization); org != "" {
		extra["organization"] = org
	}
	if uid := kinds.ContactUID(c); uid != "" && kinds.HasDurableContactUID(c) {
		extra["uid"] = uid
	}
	return extra
}

func formatContactFieldsSummary(c kinds.Contact) string {
	var parts []string
	if emails := kinds.NormalizeEmailList(c.Emails); len(emails) > 0 {
		parts = append(parts, strings.Join(emails, ", "))
	}
	if phones := kinds.NormalizePhoneList(c.Phones); len(phones) > 0 {
		parts = append(parts, strings.Join(phones, ", "))
	}
	if handles := kinds.NormalizeHandleList(c.Handles); len(handles) > 0 {
		parts = append(parts, "@"+strings.Join(handles, ", @"))
	}
	if org := strings.TrimSpace(c.Organization); org != "" {
		parts = append(parts, org)
	}
	if len(parts) == 0 {
		return "no extra fields"
	}
	return strings.Join(parts, " · ")
}

func formatMergedPreviewSummary(c kinds.Contact) string {
	var parts []string
	if n := strings.TrimSpace(c.Name); n != "" {
		parts = append(parts, fmt.Sprintf("name %q", n))
	}
	if emails := kinds.NormalizeEmailList(c.Emails); len(emails) > 0 {
		parts = append(parts, "emails ["+strings.Join(emails, ", ")+"]")
	}
	if phones := kinds.NormalizePhoneList(c.Phones); len(phones) > 0 {
		parts = append(parts, "phones ["+strings.Join(phones, ", ")+"]")
	}
	if handles := kinds.NormalizeHandleList(c.Handles); len(handles) > 0 {
		parts = append(parts, "handles [@"+strings.Join(handles, ", @")+"]")
	}
	if org := strings.TrimSpace(c.Organization); org != "" {
		parts = append(parts, fmt.Sprintf("organization %q", org))
	}
	if len(parts) == 0 {
		return "empty card"
	}
	return strings.Join(parts, ", ")
}

func contactPreviewMap(c kinds.Contact) map[string]any {
	m := map[string]any{
		"name":         strings.TrimSpace(c.Name),
		"emails":       nonNilStrings(kinds.NormalizeEmailList(c.Emails)),
		"phones":       nonNilStrings(kinds.NormalizePhoneList(c.Phones)),
		"handles":      nonNilStrings(kinds.NormalizeHandleList(c.Handles)),
		"organization": strings.TrimSpace(c.Organization),
	}
	if uid := kinds.ContactUID(c); uid != "" && kinds.HasDurableContactUID(c) {
		m["uid"] = uid
	}
	return m
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

type duplicateContactOpportunityPlan struct {
	canonicalID       string
	canonicalName     string
	canonicalETag     string
	canonicalHref     string
	customDisplayName string
	duplicateIDs      []string
	duplicateETags    map[string]string
	duplicateHrefs    map[string]string
	hasPreview        bool
	preview          kinds.Contact
}

func parseDuplicateContactOpportunity(opp shared.CleanupOpportunity) (duplicateContactOpportunityPlan, error) {
	payload := opp.ActionPayload
	if payload == nil {
		return duplicateContactOpportunityPlan{}, fmt.Errorf("%w: cleanup opportunity is missing action_payload", shared.ErrHygieneConfig)
	}
	canonicalID := payloadString(payload, "canonical_id", "canonical_contact_id")
	if canonicalID == "" {
		return duplicateContactOpportunityPlan{}, fmt.Errorf("%w: duplicate-contacts payload requires canonical_id and duplicate_ids", shared.ErrHygieneConfig)
	}
	rawDupIDs, ok := payloadStringSlice(payload, "duplicate_ids", "duplicate_contact_ids")
	if !ok {
		return duplicateContactOpportunityPlan{}, fmt.Errorf("%w: duplicate-contacts payload requires duplicate_ids", shared.ErrHygieneConfig)
	}

	seen := make(map[string]bool, len(rawDupIDs))
	dupIDs := make([]string, 0, len(rawDupIDs))
	for _, raw := range rawDupIDs {
		id := strings.TrimSpace(raw)
		if id == "" || id == canonicalID || seen[id] {
			continue
		}
		seen[id] = true
		dupIDs = append(dupIDs, id)
	}
	if len(dupIDs) == 0 {
		return duplicateContactOpportunityPlan{}, fmt.Errorf("%w: duplicate-contacts payload has no duplicate_ids", shared.ErrHygieneConfig)
	}

	plan := duplicateContactOpportunityPlan{
		canonicalID:       canonicalID,
		canonicalName:     payloadString(payload, "canonical_name"),
		canonicalETag:     payloadString(payload, "canonical_etag"),
		canonicalHref:     payloadString(payload, "canonical_href"),
		customDisplayName: strings.TrimSpace(payloadString(payload, shared.HygieneCanonicalDisplayNameKey)),
		duplicateIDs:      dupIDs,
		duplicateETags:    payloadStringMap(payload, "duplicate_etags"),
		duplicateHrefs:    payloadStringMap(payload, "duplicate_hrefs"),
	}
	if rawPrev, ok := payload["merged_preview"].(map[string]any); ok && len(rawPrev) > 0 {
		plan.hasPreview = true
		plan.preview = contactFromPreviewMap(rawPrev)
	}
	if plan.canonicalName == "" {
		for _, it := range opp.Items {
			if strings.TrimSpace(it.ID) == canonicalID {
				plan.canonicalName = strings.TrimSpace(it.Label)
				break
			}
		}
	}
	return plan, nil
}

func contactFromPreviewMap(m map[string]any) kinds.Contact {
	c := kinds.Contact{
		Name:         payloadString(m, "name"),
		Organization: payloadString(m, "organization"),
	}
	if emails, ok := payloadStringSlice(m, "emails"); ok {
		c.Emails = kinds.NormalizeEmailList(emails)
	}
	if phones, ok := payloadStringSlice(m, "phones"); ok {
		c.Phones = kinds.NormalizePhoneList(phones)
	}
	if handles, ok := payloadStringSlice(m, "handles"); ok {
		c.Handles = kinds.NormalizeHandleList(handles)
	}
	if uid := payloadString(m, "uid"); uid != "" {
		c.Extra = map[string]any{"uid": uid, "explicit_uid": true}
	}
	return c
}

func resolveMergedContactForApply(liveCanon kinds.Contact, liveDups []kinds.Contact, plan duplicateContactOpportunityPlan, customDisplayName string) kinds.Contact {
	merged := kinds.MergeContactPreview(liveCanon, liveDups)
	if plan.hasPreview {
		merged = kinds.MergeContactPreview(merged, []kinds.Contact{plan.preview})
	}
	if strings.TrimSpace(customDisplayName) != "" {
		merged.Name = strings.TrimSpace(customDisplayName)
	} else if strings.TrimSpace(liveCanon.Name) == "" && strings.TrimSpace(plan.canonicalName) != "" && strings.TrimSpace(merged.Name) == "" {
		merged.Name = strings.TrimSpace(plan.canonicalName)
	}
	// Preserve canonical's live source ref and extra metadata (etag, href, uid).
	merged.Sources = liveCanon.Sources
	if liveCanon.Extra != nil {
		if merged.Extra == nil {
			merged.Extra = map[string]any{}
		}
		for k, v := range liveCanon.Extra {
			if _, exists := merged.Extra[k]; !exists {
				merged.Extra[k] = v
			}
		}
	}
	return merged
}

func effectiveCustomCanonicalName(ctx context.Context, plan duplicateContactOpportunityPlan) string {
	if name := strings.TrimSpace(shared.HygieneCanonicalDisplayName(ctx)); name != "" {
		return name
	}
	return strings.TrimSpace(plan.customDisplayName)
}

func googleContactsHasWriteScope(scopes []string) bool {
	for _, s := range scopes {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "contacts", "https://www.googleapis.com/auth/contacts":
			return true
		}
	}
	return false
}

func microsoftContactsHasWriteScope(scopes []string) bool {
	for _, s := range scopes {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "contacts.readwrite",
			"contacts.readwrite.shared",
			"https://graph.microsoft.com/contacts.readwrite",
			"https://graph.microsoft.com/contacts.readwrite.shared":
			return true
		}
	}
	return false
}

func tokenScopesFromHost(host Host, serviceID string, logger *slog.Logger) []string {
	if host == nil {
		return nil
	}
	if logger == nil {
		logger = slog.Default()
	}
	tsh, ok := host.(TokenScopeHost)
	if !ok || tsh == nil {
		return nil
	}
	return tsh.TokenScopes(serviceID, logger)
}

// Small helpers to keep payload decoding resilient across typed and JSON-decoded maps.
func payloadString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if raw, ok := m[k]; ok {
			if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func payloadStringSlice(m map[string]any, keys ...string) ([]string, bool) {
	for _, k := range keys {
		if raw, ok := m[k]; ok && raw != nil {
			if slice, ok := shared.AsStringSlice(raw); ok {
				return slice, true
			}
		}
	}
	return nil, false
}

func payloadStringMap(m map[string]any, key string) map[string]string {
	rawMap, ok := m[key].(map[string]any)
	if !ok || len(rawMap) == 0 {
		return nil
	}
	out := make(map[string]string, len(rawMap))
	for k, v := range rawMap {
		if ks := strings.TrimSpace(k); ks != "" {
			if vs, ok := v.(string); ok && strings.TrimSpace(vs) != "" {
				out[ks] = strings.TrimSpace(vs)
			}
		}
	}
	return out
}

func parseRetryAfterSeconds(h interface{ Get(string) string }) (int64, bool) {
	if h == nil {
		return 0, false
	}
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil && secs > 0 {
		return secs, true
	}
	return 0, false
}

func sortCleanupOpportunities(opps []shared.CleanupOpportunity) {
	sort.Slice(opps, func(i, j int) bool {
		return opps[i].Fingerprint < opps[j].Fingerprint
	})
}
