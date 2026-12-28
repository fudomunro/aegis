package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

// Google Contacts duplicate hygiene check (issue #437). Implements
// HygieneProvider and HygieneDryRunner strictly on the google service's own
// People connections list while leaving /me/contacts read-only for agents.

var (
	_ HygieneProvider  = (*GoogleContactsConnector)(nil)
	_ HygieneDryRunner = (*GoogleContactsConnector)(nil)
)

// HygieneChecks declares the duplicate-contacts hygiene check on GoogleContactsConnector.
func (c *GoogleContactsConnector) HygieneChecks() []shared.HygieneCheckSpec {
	return []shared.HygieneCheckSpec{
		duplicateContactsCheckSpec(
			GoogleContactsServiceID,
			GoogleContactsServiceName,
			"Google Contacts duplicate hygiene check",
			"Detect duplicate contact cards within Google Contacts sharing an email address, phone number, or handle (with optional guarded name matching) and merge approved duplicates with etag conflict protection.",
		),
	}
}

// DetectHygiene scans the user's Google People connections list for duplicate
// contact cards. Strictly read-only against Google and works with either
// contacts.readonly or contacts scopes.
func (c *GoogleContactsConnector) DetectHygiene(ctx context.Context, checkID string, rules map[string]any) ([]shared.CleanupOpportunity, error) {
	if strings.TrimSpace(checkID) != DuplicateContactsCheckID {
		return nil, ErrHygieneCheckNotFound
	}
	opts, err := parseDuplicateContactsRules(GoogleContactsServiceID, rules)
	if err != nil {
		return nil, err
	}
	logger := slog.With("service", GoogleContactsServiceID, "check_id", DuplicateContactsCheckID)
	if c.host.GetValidToken(GoogleContactsServiceID, logger) == "" {
		return nil, kinds.ErrUnauthorized
	}

	contacts, _, err := c.ListUserContacts(ctx)
	if err != nil {
		return nil, classifyGoogleContactsReadError(err)
	}
	opps := buildDuplicateContactOpportunities(
		GoogleContactsServiceID,
		GoogleContactsServiceName,
		contacts,
		opts,
		googleContactsWebURL,
		func(ct kinds.Contact) string {
			id, etag := placeContactRef(ct, GoogleContactsServiceID)
			_ = id
			return etag
		},
		nil,
	)
	sortCleanupOpportunities(opps)
	return opps, nil
}

// ApplyHygiene merges an approved duplicate-contacts opportunity into the
// canonical Google Contact using etag-guarded PATCH and deletes superseded
// duplicate resources via People API DELETE.
func (c *GoogleContactsConnector) ApplyHygiene(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	if chk := strings.TrimSpace(opp.CheckID); chk != "" && chk != DuplicateContactsCheckID {
		return shared.HygieneApplyResult{}, ErrHygieneCheckNotFound
	}
	plan, err := parseDuplicateContactOpportunity(opp)
	if err != nil {
		return shared.HygieneApplyResult{}, err
	}

	logger := slog.With("service", GoogleContactsServiceID, "check_id", DuplicateContactsCheckID)
	if err := c.ensureGoogleContactsWriteAccess(logger); err != nil {
		return shared.HygieneApplyResult{}, err
	}

	cursorState := decodeGoogleContactApplyCursor(shared.HygieneApplyCursor(ctx))
	startIdx := cursorState.NextIndex
	if startIdx < 0 {
		startIdx = 0
	}
	if startIdx > len(plan.duplicateIDs) {
		startIdx = len(plan.duplicateIDs)
	}

	liveByID, err := c.listGoogleContactsByResourceName(ctx)
	if err != nil {
		if cursorHasGoogleContactProgress(cursorState, startIdx) {
			if he, ok := asGoogleHTTPError(err); ok && he.statusCode == http.StatusTooManyRequests {
				retryAfter := he.retryAfter
				if retryAfter <= 0 {
					retryAfter = contactsDefaultRetry
				}
				return shared.HygieneApplyResult{
					Applied:     true,
					Done:        false,
					NextCursor:  encodeGoogleContactApplyCursor(cursorState),
					ModifiedIDs: append([]string(nil), cursorState.ModifiedIDs...),
					RetryAfter:  retryAfter,
					Message:     fmt.Sprintf("paused at Google People rate limit after %d deleted (retry after %s)", cursorState.DeletedCount, retryAfter),
				}, nil
			}
		}
		return shared.HygieneApplyResult{}, classifyGoogleContactsReadError(err)
	}

	liveCanon, canonExists := liveByID[plan.canonicalID]
	var liveDups []kinds.Contact
	var remainingDupIDs []string
	alreadyDeletedThisRun := cursorState.AlreadyDeleted

	for _, dupID := range plan.duplicateIDs {
		if liveDup, exists := liveByID[dupID]; exists {
			liveDups = append(liveDups, liveDup)
			remainingDupIDs = append(remainingDupIDs, dupID)
		} else {
			alreadyDeletedThisRun++
		}
	}

	customName := effectiveCustomCanonicalName(ctx, plan)
	if !canonExists {
		if len(remainingDupIDs) == 0 && customName == "" {
			alreadyApplied := cursorState.DeletedCount == 0 && !cursorState.CanonicalUpdated && len(cursorState.ModifiedIDs) == 0
			return shared.HygieneApplyResult{
				Applied:        true,
				AlreadyApplied: alreadyApplied,
				Done:           true,
				ModifiedIDs:    append([]string(nil), cursorState.ModifiedIDs...),
				Message:        fmt.Sprintf("duplicate Google Contacts for %q were already merged or deleted", plan.canonicalName),
				Extra: map[string]any{
					"canonical_id":          plan.canonicalID,
					"deleted_count":         cursorState.DeletedCount,
					"already_deleted_count": alreadyDeletedThisRun,
					"total_duplicates":      len(plan.duplicateIDs),
				},
			}, nil
		}
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical Google Contact %q (%s) was not found", shared.ErrHygieneConfig, plan.canonicalName, plan.canonicalID)
	}

	liveCanonETag := googleContactETag(liveCanon)
	merged := resolveMergedContactForApply(liveCanon, liveDups, plan, customName)
	updatedCanonical := cursorState.CanonicalUpdated
	needsCanonicalUpdate := !updatedCanonical && kinds.ContactFieldsDiffer(liveCanon, merged)

	// If every duplicate is already gone and canonical already holds all merged
	// fields, this opportunity was already applied upstream — return idempotently
	// without tripping an etag mismatch caused by the prior apply itself.
	if len(remainingDupIDs) == 0 && !needsCanonicalUpdate {
		alreadyApplied := cursorState.DeletedCount == 0 && len(cursorState.ModifiedIDs) == 0
		return shared.HygieneApplyResult{
			Applied:        true,
			AlreadyApplied: alreadyApplied,
			Done:           true,
			ModifiedIDs:    append([]string(nil), cursorState.ModifiedIDs...),
			Message:        fmt.Sprintf("duplicate Google Contacts for %q were already merged or deleted", kinds.ContactDisplayLabel(liveCanon)),
			Extra: map[string]any{
				"canonical_id":          plan.canonicalID,
				"canonical_name":        kinds.ContactDisplayLabel(liveCanon),
				"deleted_count":         cursorState.DeletedCount,
				"already_deleted_count": alreadyDeletedThisRun,
				"updated_canonical":     false,
			},
		}, nil
	}

	if !cursorState.CanonicalUpdated && plan.canonicalETag != "" && liveCanonETag != "" && liveCanonETag != plan.canonicalETag {
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical Google Contact %q (%s) changed remotely (etag mismatch) — not overwriting concurrent edits", ErrConflict, kinds.ContactDisplayLabel(liveCanon), plan.canonicalID)
	}
	for _, dupID := range remainingDupIDs {
		if expectedETag := plan.duplicateETags[dupID]; expectedETag != "" {
			if liveETag := googleContactETag(liveByID[dupID]); liveETag != "" && liveETag != expectedETag {
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: duplicate Google Contact %s changed remotely (etag mismatch) — not deleting concurrently edited contact", ErrConflict, dupID)
			}
		}
	}

	deletedCount := cursorState.DeletedCount
	modifiedIDs := append([]string(nil), cursorState.ModifiedIDs...)

	// Step 1: Merge missing fields into canonical Google Contact via etag-guarded PATCH.
	if needsCanonicalUpdate {
		_, uerr := c.UpdateGoogleContact(ctx, plan.canonicalID, liveCanonETag, merged)
		if uerr != nil {
			switch {
			case errors.Is(uerr, ErrConflict):
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical Google Contact %q (%s) returned etag conflict — not overwriting concurrent remote edits", ErrConflict, kinds.ContactDisplayLabel(liveCanon), plan.canonicalID)
			case errors.Is(uerr, ErrGoogleContactsWriteForbidden):
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrGoogleContactsWriteForbidden)
			case errors.Is(uerr, kinds.ErrUnauthorized):
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: Google rejected contact update (HTTP 401)", kinds.ErrUnauthorized)
			}
			if he, ok := asGoogleHTTPError(uerr); ok && he.statusCode == http.StatusTooManyRequests {
				after := he.retryAfter
				if after <= 0 {
					after = contactsDefaultRetry
				}
				return shared.HygieneApplyResult{
					Applied:    false,
					Done:       false,
					RetryAfter: after,
					Message:    fmt.Sprintf("Google People rate limited contact update (HTTP 429); retry after %s", after),
				}, &shared.HygieneRetryAfter{
					Err:   fmt.Errorf("google people rate limited (HTTP 429) while updating %s", plan.canonicalID),
					After: after,
				}
			}
			if he, ok := asGoogleHTTPError(uerr); ok && he.statusCode == http.StatusNotFound {
				if len(remainingDupIDs) == 0 && customName == "" {
					return shared.HygieneApplyResult{
						Applied:        true,
						AlreadyApplied: true,
						Done:           true,
						Message:        fmt.Sprintf("Google Contact %q and its duplicates were already removed", plan.canonicalName),
					}, nil
				}
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical Google Contact %s disappeared before update completed: %w", shared.ErrHygieneConfig, plan.canonicalID, uerr)
			}
			return shared.HygieneApplyResult{}, uerr
		}
		updatedCanonical = true
		modifiedIDs = appendUniqueString(modifiedIDs, plan.canonicalID)
		cursorState.CanonicalUpdated = true
		cursorState.ModifiedIDs = modifiedIDs
	}

	// Step 2: Delete superseded duplicate contacts via People API DELETE.
	for i := startIdx; i < len(plan.duplicateIDs); i++ {
		dupID := plan.duplicateIDs[i]
		if _, exists := liveByID[dupID]; !exists {
			cursorState.NextIndex = i + 1
			cursorState.AlreadyDeleted = alreadyDeletedThisRun
			continue
		}
		derr := c.DeleteGoogleContact(ctx, dupID)
		if derr != nil {
			if errors.Is(derr, shared.ErrHygieneAlreadyApplied) {
				alreadyDeletedThisRun++
				cursorState.NextIndex = i + 1
				cursorState.AlreadyDeleted = alreadyDeletedThisRun
				continue
			}
			switch {
			case errors.Is(derr, ErrGoogleContactsWriteForbidden):
				return shared.HygieneApplyResult{
						Applied:     updatedCanonical || deletedCount > 0,
						Done:        true,
						ModifiedIDs: modifiedIDs,
						Message:     fmt.Sprintf("Google denied contact delete after %d deleted", deletedCount),
					}, fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrGoogleContactsWriteForbidden)
			case errors.Is(derr, ErrConflict):
				return shared.HygieneApplyResult{
						Applied:     updatedCanonical || deletedCount > 0,
						Done:        true,
						ModifiedIDs: modifiedIDs,
						Message:     fmt.Sprintf("Google Contact %s changed remotely during delete (etag conflict)", dupID),
					}, fmt.Errorf("%w: duplicate Google Contact %s returned conflict on delete", ErrConflict, dupID)
			case errors.Is(derr, kinds.ErrUnauthorized):
				return shared.HygieneApplyResult{
						Applied:     updatedCanonical || deletedCount > 0,
						Done:        true,
						ModifiedIDs: modifiedIDs,
					}, fmt.Errorf("%w: Google rejected contact delete (HTTP 401)", kinds.ErrUnauthorized)
			}
			if he, ok := asGoogleHTTPError(derr); ok && he.statusCode == http.StatusTooManyRequests {
				after := he.retryAfter
				if after <= 0 {
					after = contactsDefaultRetry
				}
				cursorState.NextIndex = i
				cursorState.CanonicalUpdated = updatedCanonical
				cursorState.DeletedCount = deletedCount
				cursorState.AlreadyDeleted = alreadyDeletedThisRun
				cursorState.ModifiedIDs = modifiedIDs
				if updatedCanonical || deletedCount > 0 || startIdx > 0 {
					return shared.HygieneApplyResult{
						Applied:     true,
						Done:        false,
						NextCursor:  encodeGoogleContactApplyCursor(cursorState),
						ModifiedIDs: modifiedIDs,
						RetryAfter:  after,
						Message:     fmt.Sprintf("Merged %d of %d duplicate Google Contact(s) before rate limit (retry after %s)", deletedCount+alreadyDeletedThisRun, len(plan.duplicateIDs), after),
					}, nil
				}
				return shared.HygieneApplyResult{
						Applied:    false,
						Done:       false,
						RetryAfter: after,
						Message:    fmt.Sprintf("Google People rate limited contact delete (HTTP 429); retry after %s", after),
					}, &shared.HygieneRetryAfter{
						Err:   fmt.Errorf("google people rate limited (HTTP 429) while deleting %s", dupID),
						After: after,
					}
			}
			if updatedCanonical || deletedCount > 0 {
				return shared.HygieneApplyResult{
						Applied:     true,
						Done:        false,
						ModifiedIDs: modifiedIDs,
					}, fmt.Errorf("updated canonical contact and deleted %d duplicate(s) before error deleting %s: %w", deletedCount, dupID, derr)
			}
			return shared.HygieneApplyResult{}, derr
		}
		deletedCount++
		modifiedIDs = appendUniqueString(modifiedIDs, dupID)
		cursorState.NextIndex = i + 1
		cursorState.CanonicalUpdated = updatedCanonical
		cursorState.DeletedCount = deletedCount
		cursorState.AlreadyDeleted = alreadyDeletedThisRun
		cursorState.ModifiedIDs = modifiedIDs
	}

	canonDisplayName := strings.TrimSpace(liveCanon.Name)
	if customName != "" {
		canonDisplayName = customName
	}
	if canonDisplayName == "" {
		canonDisplayName = plan.canonicalName
	}

	didModify := updatedCanonical || deletedCount > 0 || len(modifiedIDs) > 0
	alreadyApplied := !didModify && alreadyDeletedThisRun > 0

	var msgParts []string
	if updatedCanonical {
		msgParts = append(msgParts, fmt.Sprintf("Updated canonical Google Contact %q", canonDisplayName))
	}
	if deletedCount > 0 {
		msgParts = append(msgParts, fmt.Sprintf("deleted %d duplicate card(s)", deletedCount))
	}
	if alreadyDeletedThisRun > 0 {
		if deletedCount > 0 {
			msgParts = append(msgParts, fmt.Sprintf("%d already removed", alreadyDeletedThisRun))
		} else {
			msgParts = append(msgParts, fmt.Sprintf("%d duplicate card(s) were already removed", alreadyDeletedThisRun))
		}
	}
	if len(msgParts) == 0 {
		msgParts = append(msgParts, fmt.Sprintf("No remaining duplicate Google Contacts for %q", canonDisplayName))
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
		Skipped:        alreadyDeletedThisRun,
		Extra: map[string]any{
			"canonical_id":          plan.canonicalID,
			"canonical_name":        canonDisplayName,
			"updated_canonical":     updatedCanonical,
			"deleted_count":         deletedCount,
			"already_deleted_count": alreadyDeletedThisRun,
			"total_duplicates":      len(plan.duplicateIDs),
		},
	}, nil
}

// DryRunHygiene validates an approved Google Contacts duplicate-merge plan
// against live People data without issuing any mutating upstream requests.
func (c *GoogleContactsConnector) DryRunHygiene(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	if chk := strings.TrimSpace(opp.CheckID); chk != "" && chk != DuplicateContactsCheckID {
		return shared.HygieneApplyResult{}, ErrHygieneCheckNotFound
	}
	plan, err := parseDuplicateContactOpportunity(opp)
	if err != nil {
		return shared.HygieneApplyResult{}, err
	}

	logger := slog.With("service", GoogleContactsServiceID, "check_id", DuplicateContactsCheckID, "dry_run", true)
	if err := c.ensureGoogleContactsWriteAccess(logger); err != nil {
		return shared.HygieneApplyResult{}, err
	}

	liveByID, err := c.listGoogleContactsByResourceName(ctx)
	if err != nil {
		return shared.HygieneApplyResult{}, classifyGoogleContactsReadError(err)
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
				Message:        fmt.Sprintf("Duplicate Google Contacts for %q were already merged or deleted", plan.canonicalName),
			}, nil
		}
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical Google Contact %q (%s) was not found", shared.ErrHygieneConfig, plan.canonicalName, plan.canonicalID)
	}

	liveCanonETag := googleContactETag(liveCanon)
	if plan.canonicalETag != "" && liveCanonETag != "" && liveCanonETag != plan.canonicalETag {
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical Google Contact %q (%s) changed remotely (etag mismatch)", ErrConflict, kinds.ContactDisplayLabel(liveCanon), plan.canonicalID)
	}
	for _, dupID := range activeDups {
		if expectedETag := plan.duplicateETags[dupID]; expectedETag != "" {
			if liveETag := googleContactETag(liveByID[dupID]); liveETag != "" && liveETag != expectedETag {
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: duplicate Google Contact %s changed remotely (etag mismatch)", ErrConflict, dupID)
			}
		}
	}

	merged := resolveMergedContactForApply(liveCanon, liveDups, plan, effectiveCustomCanonicalName(ctx, plan))
	willUpdate := kinds.ContactFieldsDiffer(liveCanon, merged)
	planned := append([]string(nil), activeDups...)
	if willUpdate {
		planned = appendUniqueString(planned, plan.canonicalID)
	}

	msg := fmt.Sprintf("Validated Google Contacts merge into %q: %d duplicate(s) ready to remove", kinds.ContactDisplayLabel(liveCanon), len(activeDups))
	if willUpdate {
		msg += fmt.Sprintf("; surviving card will be updated to %s", formatMergedPreviewSummary(merged))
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

func (c *GoogleContactsConnector) ensureGoogleContactsWriteAccess(logger *slog.Logger) error {
	scopes := tokenScopesFromHost(c.host, GoogleContactsServiceID, logger)
	if len(scopes) > 0 && !googleContactsHasWriteScope(scopes) {
		return fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrGoogleContactsWriteForbidden)
	}
	if c.host.GetValidToken(GoogleContactsServiceID, logger) == "" {
		if len(scopes) > 0 && !googleContactsHasWriteScope(scopes) {
			return fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrGoogleContactsWriteForbidden)
		}
		return fmt.Errorf("%w: no Google Contacts token configured — authorize at /v1/auth/%s/login", kinds.ErrUnauthorized, GoogleContactsServiceID)
	}
	return nil
}

func (c *GoogleContactsConnector) listGoogleContactsByResourceName(ctx context.Context) (map[string]kinds.Contact, error) {
	contacts, _, err := c.ListUserContacts(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]kinds.Contact, len(contacts))
	for _, ct := range contacts {
		if id := kinds.ContactServiceLocalID(ct, GoogleContactsServiceID); id != "" {
			byID[id] = ct
			// Also index bare ID ("c123") alongside "people/c123" for convenience.
			if bare, ok := strings.CutPrefix(id, "people/"); ok && bare != "" {
				byID[bare] = ct
			}
		}
	}
	return byID, nil
}

func googleContactETag(c kinds.Contact) string {
	_, etag := placeContactRef(c, GoogleContactsServiceID)
	return strings.TrimSpace(etag)
}

func classifyGoogleContactsReadError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, kinds.ErrUnauthorized) {
		return fmt.Errorf("%w: Google Contacts rejected read request — check authorization at /v1/auth/%s/login", kinds.ErrUnauthorized, GoogleContactsServiceID)
	}
	if errors.Is(err, ErrGoogleContactsWriteForbidden) || errors.Is(err, shared.ErrHygieneConfig) {
		return err
	}
	if he, ok := asGoogleHTTPError(err); ok {
		if he.statusCode == http.StatusUnauthorized || he.statusCode == http.StatusForbidden {
			return fmt.Errorf("%w: Google Contacts denied read (HTTP %d) — check connection scopes", kinds.ErrUnauthorized, he.statusCode)
		}
		if he.statusCode == http.StatusTooManyRequests {
			after := he.retryAfter
			if after <= 0 {
				after = contactsDefaultRetry
			}
			return &shared.HygieneRetryAfter{
				Err:   fmt.Errorf("google people rate limited (HTTP 429) during contact read"),
				After: after,
			}
		}
	}
	return err
}

type googleContactApplyCursor struct {
	NextIndex        int      `json:"next_index"`
	CanonicalUpdated bool     `json:"canonical_updated"`
	DeletedCount     int      `json:"deleted_count"`
	AlreadyDeleted   int      `json:"already_deleted_count"`
	ModifiedIDs      []string `json:"modified_ids,omitempty"`
}

func decodeGoogleContactApplyCursor(raw string) googleContactApplyCursor {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return googleContactApplyCursor{}
	}
	var st googleContactApplyCursor
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return googleContactApplyCursor{}
	}
	return st
}

func encodeGoogleContactApplyCursor(st googleContactApplyCursor) string {
	b, err := json.Marshal(st)
	if err != nil {
		return ""
	}
	return string(b)
}

func cursorHasGoogleContactProgress(st googleContactApplyCursor, startIdx int) bool {
	return startIdx > 0 || st.CanonicalUpdated || st.DeletedCount > 0 || st.AlreadyDeleted > 0 || len(st.ModifiedIDs) > 0
}
