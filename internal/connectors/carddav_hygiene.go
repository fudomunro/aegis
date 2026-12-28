package connectors

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

// CardDAV duplicate-contacts hygiene check (issue #437). Implements
// HygieneProvider and HygieneDryRunner over the configured CardDAV address book
// using If-Match etag guards on both PUT and DELETE.

var (
	_ HygieneProvider  = (*CardDAVConnector)(nil)
	_ HygieneDryRunner = (*CardDAVConnector)(nil)
)

// HygieneChecks declares the duplicate-contacts hygiene check on CardDAVConnector.
func (c *CardDAVConnector) HygieneChecks() []shared.HygieneCheckSpec {
	return []shared.HygieneCheckSpec{
		duplicateContactsCheckSpec(
			CardDAVServiceID,
			CardDAVServiceName,
			"CardDAV duplicate hygiene check",
			"Detect duplicate vCard contact records within the configured CardDAV address book sharing an email address, phone number, or handle (with optional guarded name matching) and merge approved duplicates with If-Match etag protection.",
		),
	}
}

// DetectHygiene reads the configured CardDAV address book and detects duplicate
// vCard contact cards. Strictly read-only.
func (c *CardDAVConnector) DetectHygiene(ctx context.Context, checkID string, rules map[string]any) ([]shared.CleanupOpportunity, error) {
	if strings.TrimSpace(checkID) != DuplicateContactsCheckID {
		return nil, ErrHygieneCheckNotFound
	}
	opts, err := parseDuplicateContactsRules(CardDAVServiceID, rules)
	if err != nil {
		return nil, err
	}
	logger := slog.With("service", CardDAVServiceID, "check_id", DuplicateContactsCheckID)
	if !c.auth().configured() {
		return nil, fmt.Errorf("%w: no CardDAV credentials configured", kinds.ErrUnauthorized)
	}
	_ = logger

	contacts, _, err := c.ListUserContacts(ctx)
	if err != nil {
		return nil, classifyCardDAVReadError(err)
	}
	opps := buildDuplicateContactOpportunities(
		CardDAVServiceID,
		CardDAVServiceName,
		contacts,
		opts,
		"",
		func(ct kinds.Contact) string {
			_, etag := placeContactRef(ct, CardDAVServiceID)
			return strings.TrimSpace(etag)
		},
		func(ct kinds.Contact) string {
			for _, src := range ct.Sources {
				if src.Service == CardDAVServiceID && src.Extra != nil {
					if h, ok := src.Extra["href"].(string); ok {
						return strings.TrimSpace(h)
					}
				}
			}
			return ""
		},
	)
	sortCleanupOpportunities(opps)
	return opps, nil
}

// ApplyHygiene updates the canonical vCard with merged fields via PutContact
// (If-Match etag) and deletes each superseded duplicate vCard via DeleteContact
// (If-Match etag). Remote etag drift aborts cleanly without losing data, and
// 404/410 are handled idempotently.
func (c *CardDAVConnector) ApplyHygiene(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	if chk := strings.TrimSpace(opp.CheckID); chk != "" && chk != DuplicateContactsCheckID {
		return shared.HygieneApplyResult{}, ErrHygieneCheckNotFound
	}
	plan, err := parseDuplicateContactOpportunity(opp)
	if err != nil {
		return shared.HygieneApplyResult{}, err
	}

	auth := c.auth()
	if !auth.configured() {
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: no CardDAV credentials configured", kinds.ErrUnauthorized)
	}

	liveByID, err := c.listCardDAVContactsByID(ctx)
	if err != nil {
		return shared.HygieneApplyResult{}, classifyCardDAVReadError(err)
	}

	liveCanon, canonExists := liveByID[plan.canonicalID]
	var liveDups []kinds.Contact
	var remainingDupIDs []string
	alreadyDeleted := 0
	for _, dupID := range plan.duplicateIDs {
		if liveDup, exists := liveByID[dupID]; exists {
			liveDups = append(liveDups, liveDup)
			remainingDupIDs = append(remainingDupIDs, dupID)
		} else {
			alreadyDeleted++
		}
	}

	customName := effectiveCustomCanonicalName(ctx, plan)
	if !canonExists {
		if len(remainingDupIDs) == 0 && customName == "" {
			return shared.HygieneApplyResult{
				Applied:        true,
				AlreadyApplied: true,
				Done:           true,
				Message:        fmt.Sprintf("duplicate CardDAV vCards for %q were already merged or deleted", plan.canonicalName),
				Extra: map[string]any{
					"canonical_id":          plan.canonicalID,
					"deleted_count":         0,
					"already_deleted_count": alreadyDeleted,
					"total_duplicates":      len(plan.duplicateIDs),
				},
			}, nil
		}
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical CardDAV vCard %q (%s) was not found", shared.ErrHygieneConfig, plan.canonicalName, plan.canonicalID)
	}

	liveCanonETag := cardDAVContactETag(liveCanon)
	merged := resolveMergedContactForApply(liveCanon, liveDups, plan, customName)
	needsCanonicalUpdate := kinds.ContactFieldsDiffer(liveCanon, merged)

	if len(remainingDupIDs) == 0 && !needsCanonicalUpdate {
		return shared.HygieneApplyResult{
			Applied:        true,
			AlreadyApplied: true,
			Done:           true,
			ModifiedIDs:    []string{},
			Message:        fmt.Sprintf("duplicate CardDAV vCards for %q were already merged or deleted", kinds.ContactDisplayLabel(liveCanon)),
			Extra: map[string]any{
				"canonical_id":          plan.canonicalID,
				"canonical_name":        kinds.ContactDisplayLabel(liveCanon),
				"deleted_count":         0,
				"already_deleted_count": alreadyDeleted,
				"updated_canonical":     false,
			},
		}, nil
	}

	if plan.canonicalETag != "" && liveCanonETag != "" && liveCanonETag != plan.canonicalETag {
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical CardDAV vCard %q (%s) changed remotely (If-Match etag mismatch) — not overwriting newer edits", ErrConflict, kinds.ContactDisplayLabel(liveCanon), plan.canonicalID)
	}
	for _, dupID := range remainingDupIDs {
		if expectedETag := plan.duplicateETags[dupID]; expectedETag != "" {
			if liveETag := cardDAVContactETag(liveByID[dupID]); liveETag != "" && liveETag != expectedETag {
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: duplicate CardDAV vCard %s changed remotely (If-Match etag mismatch) — not deleting newer edits", ErrConflict, dupID)
			}
		}
	}

	updatedCanonical := false
	deletedCount := 0
	modifiedIDs := make([]string, 0, 1+len(remainingDupIDs))

	// Step 1: Update canonical vCard with merged fields via PutContact + If-Match.
	if needsCanonicalUpdate {
		canonHref := cardDAVContactHref(liveCanon, plan.canonicalHref, plan.canonicalID)
		_, perr := c.PutContact(ctx, canonHref, liveCanonETag, merged)
		if perr != nil {
			switch {
			case errors.Is(perr, ErrConflict):
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical CardDAV vCard %q (%s) returned If-Match conflict — not overwriting newer remote edits", ErrConflict, kinds.ContactDisplayLabel(liveCanon), plan.canonicalID)
			case errors.Is(perr, ErrCardDAVWriteForbidden):
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrCardDAVWriteForbidden)
			case errors.Is(perr, kinds.ErrUnauthorized):
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: CardDAV rejected write credentials (HTTP 401)", kinds.ErrUnauthorized)
			}
			var dhe *davHTTPError
			if errors.As(perr, &dhe) && dhe.statusCode == http.StatusNotFound {
				if len(remainingDupIDs) == 0 && customName == "" {
					return shared.HygieneApplyResult{
						Applied:        true,
						AlreadyApplied: true,
						Done:           true,
						Message:        fmt.Sprintf("CardDAV vCard %q and its duplicates were already removed", plan.canonicalName),
					}, nil
				}
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical CardDAV vCard %s disappeared before update completed: %w", shared.ErrHygieneConfig, plan.canonicalID, perr)
			}
			return shared.HygieneApplyResult{}, perr
		}
		updatedCanonical = true
		modifiedIDs = appendUniqueString(modifiedIDs, plan.canonicalID)
	}

	// Step 2: Delete superseded duplicate vCards via DELETE with If-Match etag.
	for _, dupID := range plan.duplicateIDs {
		liveDup, exists := liveByID[dupID]
		if !exists {
			continue
		}
		dupHref := cardDAVContactHref(liveDup, plan.duplicateHrefs[dupID], dupID)
		dupETag := cardDAVContactETag(liveDup)
		derr := c.DeleteContact(ctx, dupHref, dupETag)
		if derr != nil {
			if errors.Is(derr, shared.ErrHygieneAlreadyApplied) {
				alreadyDeleted++
				continue
			}
			switch {
			case errors.Is(derr, ErrConflict):
				return shared.HygieneApplyResult{
						Applied:     updatedCanonical || deletedCount > 0,
						Done:        true,
						ModifiedIDs: modifiedIDs,
						Message:     fmt.Sprintf("CardDAV vCard %s changed remotely during delete (If-Match conflict)", dupID),
					}, fmt.Errorf("%w: duplicate CardDAV vCard %s returned If-Match conflict on delete", ErrConflict, dupID)
			case errors.Is(derr, ErrCardDAVWriteForbidden):
				return shared.HygieneApplyResult{
						Applied:     updatedCanonical || deletedCount > 0,
						Done:        true,
						ModifiedIDs: modifiedIDs,
						Message:     fmt.Sprintf("CardDAV denied delete after %d deleted", deletedCount),
					}, fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrCardDAVWriteForbidden)
			case errors.Is(derr, kinds.ErrUnauthorized):
				return shared.HygieneApplyResult{
						Applied:     updatedCanonical || deletedCount > 0,
						Done:        true,
						ModifiedIDs: modifiedIDs,
					}, fmt.Errorf("%w: CardDAV rejected delete credentials (HTTP 401)", kinds.ErrUnauthorized)
			}
			if updatedCanonical || deletedCount > 0 {
				return shared.HygieneApplyResult{
						Applied:     true,
						Done:        false,
						ModifiedIDs: modifiedIDs,
					}, fmt.Errorf("updated canonical vCard and deleted %d duplicate(s) before error deleting %s: %w", deletedCount, dupID, derr)
			}
			return shared.HygieneApplyResult{}, derr
		}
		deletedCount++
		modifiedIDs = appendUniqueString(modifiedIDs, dupID)
	}

	canonDisplayName := strings.TrimSpace(liveCanon.Name)
	if customName != "" {
		canonDisplayName = customName
	}
	if canonDisplayName == "" {
		canonDisplayName = plan.canonicalName
	}

	didModify := updatedCanonical || deletedCount > 0 || len(modifiedIDs) > 0
	alreadyApplied := !didModify && alreadyDeleted > 0

	var msgParts []string
	if updatedCanonical {
		msgParts = append(msgParts, fmt.Sprintf("Updated canonical CardDAV vCard %q", canonDisplayName))
	}
	if deletedCount > 0 {
		msgParts = append(msgParts, fmt.Sprintf("deleted %d duplicate vCard(s)", deletedCount))
	}
	if alreadyDeleted > 0 {
		if deletedCount > 0 {
			msgParts = append(msgParts, fmt.Sprintf("%d already removed", alreadyDeleted))
		} else {
			msgParts = append(msgParts, fmt.Sprintf("%d duplicate vCard(s) were already removed", alreadyDeleted))
		}
	}
	if len(msgParts) == 0 {
		msgParts = append(msgParts, fmt.Sprintf("No remaining duplicate CardDAV vCards for %q", canonDisplayName))
	}

	updatedCount := 0
	renamedCount := 0
	if updatedCanonical {
		updatedCount = 1
		if customName != "" && customName != strings.TrimSpace(liveCanon.Name) {
			renamedCount = 1
		}
	}
	effect := shared.DeriveSyncEffect("", false, shared.SyncOperationCounts{
		Updated: updatedCount,
		Deleted: deletedCount,
		Merged:  deletedCount,
		Renamed: renamedCount,
	}, shared.SyncEffectWriteDelete)
	if alreadyApplied && updatedCount == 0 && deletedCount == 0 {
		effect = shared.SyncEffectRead
	}

	return shared.HygieneApplyResult{
		Applied:        true,
		AlreadyApplied: alreadyApplied,
		Done:           true,
		ModifiedIDs:    modifiedIDs,
		Message:        strings.Join(msgParts, "; "),
		Effect:         effect,
		Updated:        updatedCount,
		Deleted:        deletedCount,
		Merged:         deletedCount,
		Renamed:        renamedCount,
		Skipped:        alreadyDeleted,
		Extra: map[string]any{
			"canonical_id":          plan.canonicalID,
			"canonical_name":        canonDisplayName,
			"updated_canonical":     updatedCanonical,
			"deleted_count":         deletedCount,
			"already_deleted_count": alreadyDeleted,
			"total_duplicates":      len(plan.duplicateIDs),
		},
	}, nil
}

// DryRunHygiene validates an approved CardDAV duplicate-merge plan against
// live address-book vCards without issuing any mutating upstream requests.
func (c *CardDAVConnector) DryRunHygiene(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	if chk := strings.TrimSpace(opp.CheckID); chk != "" && chk != DuplicateContactsCheckID {
		return shared.HygieneApplyResult{}, ErrHygieneCheckNotFound
	}
	plan, err := parseDuplicateContactOpportunity(opp)
	if err != nil {
		return shared.HygieneApplyResult{}, err
	}
	if !c.auth().configured() {
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: no CardDAV credentials configured", kinds.ErrUnauthorized)
	}

	liveByID, err := c.listCardDAVContactsByID(ctx)
	if err != nil {
		return shared.HygieneApplyResult{}, classifyCardDAVReadError(err)
	}

	liveCanon, canonExists := liveByID[plan.canonicalID]
	var liveDups []kinds.Contact
	var activeDups []string
	alreadyDeleted := 0
	for _, dupID := range plan.duplicateIDs {
		if liveDup, exists := liveByID[dupID]; exists {
			liveDups = append(liveDups, liveDup)
			activeDups = append(activeDups, dupID)
		} else {
			alreadyDeleted++
		}
	}

	if !canonExists {
		if len(activeDups) == 0 && effectiveCustomCanonicalName(ctx, plan) == "" {
			return shared.HygieneApplyResult{
				Applied:        false,
				AlreadyApplied: true,
				Done:           true,
				Message:        fmt.Sprintf("Duplicate CardDAV vCards for %q were already merged or deleted", plan.canonicalName),
			}, nil
		}
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical CardDAV vCard %q (%s) was not found", shared.ErrHygieneConfig, plan.canonicalName, plan.canonicalID)
	}

	liveCanonETag := cardDAVContactETag(liveCanon)
	if plan.canonicalETag != "" && liveCanonETag != "" && liveCanonETag != plan.canonicalETag {
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical CardDAV vCard %q (%s) changed remotely (If-Match etag mismatch)", ErrConflict, kinds.ContactDisplayLabel(liveCanon), plan.canonicalID)
	}
	for _, dupID := range activeDups {
		if expectedETag := plan.duplicateETags[dupID]; expectedETag != "" {
			if liveETag := cardDAVContactETag(liveByID[dupID]); liveETag != "" && liveETag != expectedETag {
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: duplicate CardDAV vCard %s changed remotely (If-Match etag mismatch)", ErrConflict, dupID)
			}
		}
	}

	merged := resolveMergedContactForApply(liveCanon, liveDups, plan, effectiveCustomCanonicalName(ctx, plan))
	willUpdate := kinds.ContactFieldsDiffer(liveCanon, merged)
	planned := append([]string(nil), activeDups...)
	if willUpdate {
		planned = appendUniqueString(planned, plan.canonicalID)
	}

	msg := fmt.Sprintf("Validated CardDAV vCard merge into %q: %d duplicate(s) ready to remove", kinds.ContactDisplayLabel(liveCanon), len(activeDups))
	if willUpdate {
		msg += fmt.Sprintf("; surviving vCard will be updated to %s", formatMergedPreviewSummary(merged))
	}
	if alreadyDeleted > 0 {
		msg += fmt.Sprintf(" (%d already removed)", alreadyDeleted)
	}

	return shared.HygieneApplyResult{
		Applied:     false,
		Done:        true,
		ModifiedIDs: planned,
		Message:     msg,
		Extra: map[string]any{
			"canonical_id":          plan.canonicalID,
			"canonical_name":        kinds.ContactDisplayLabel(merged),
			"would_update":          willUpdate,
			"duplicate_count":       len(activeDups),
			"already_deleted_count": alreadyDeleted,
		},
	}, nil
}

func (c *CardDAVConnector) listCardDAVContactsByID(ctx context.Context) (map[string]kinds.Contact, error) {
	contacts, _, err := c.ListUserContacts(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]kinds.Contact, len(contacts))
	for _, ct := range contacts {
		if id := kinds.ContactServiceLocalID(ct, CardDAVServiceID); id != "" {
			byID[id] = ct
		}
	}
	return byID, nil
}

func cardDAVContactETag(c kinds.Contact) string {
	_, etag := placeContactRef(c, CardDAVServiceID)
	return strings.TrimSpace(etag)
}

func cardDAVContactHref(c kinds.Contact, plannedHref, fallbackID string) string {
	for _, src := range c.Sources {
		if src.Service == CardDAVServiceID && src.Extra != nil {
			if h, ok := src.Extra["href"].(string); ok && strings.TrimSpace(h) != "" {
				return strings.TrimSpace(h)
			}
		}
	}
	if strings.TrimSpace(plannedHref) != "" {
		return strings.TrimSpace(plannedHref)
	}
	return strings.TrimSpace(fallbackID)
}

func classifyCardDAVReadError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, kinds.ErrUnauthorized) {
		return fmt.Errorf("%w: CardDAV rejected read credentials — verify X-DAV-Username and X-DAV-Password", kinds.ErrUnauthorized)
	}
	if errors.Is(err, ErrCardDAVWriteForbidden) || errors.Is(err, shared.ErrHygieneConfig) {
		return err
	}
	var dhe *davHTTPError
	if errors.As(err, &dhe) && (dhe.statusCode == http.StatusUnauthorized || dhe.statusCode == http.StatusForbidden) {
		return fmt.Errorf("%w: CardDAV denied read (HTTP %d) — check DAV account permissions", kinds.ErrUnauthorized, dhe.statusCode)
	}
	return err
}
