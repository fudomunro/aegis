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

// Microsoft Contacts duplicate hygiene check (issue #437). Implements
// HygieneProvider and HygieneDryRunner over Microsoft Graph /me/contacts while
// enforcing Contacts.ReadWrite on apply (detection still works with Contacts.Read).

var (
	_ HygieneProvider  = (*MicrosoftContactsConnector)(nil)
	_ HygieneDryRunner = (*MicrosoftContactsConnector)(nil)
)

// HygieneChecks declares the duplicate-contacts hygiene check on MicrosoftContactsConnector.
func (c *MicrosoftContactsConnector) HygieneChecks() []shared.HygieneCheckSpec {
	return []shared.HygieneCheckSpec{
		duplicateContactsCheckSpec(
			MicrosoftContactsServiceID,
			MicrosoftContactsServiceName,
			"Microsoft Contacts duplicate hygiene check",
			"Detect duplicate contact cards within Microsoft Contacts sharing an email address, phone number, or handle (with optional guarded name matching) and merge approved duplicates with @odata.etag conflict protection.",
		),
	}
}

// DetectHygiene reads Microsoft Graph /me/contacts and detects duplicate cards
// within Microsoft Contacts. Strictly read-only and works with Contacts.Read.
func (c *MicrosoftContactsConnector) DetectHygiene(ctx context.Context, checkID string, rules map[string]any) ([]shared.CleanupOpportunity, error) {
	if strings.TrimSpace(checkID) != DuplicateContactsCheckID {
		return nil, ErrHygieneCheckNotFound
	}
	opts, err := parseDuplicateContactsRules(MicrosoftContactsServiceID, rules)
	if err != nil {
		return nil, err
	}
	logger := slog.With("service", MicrosoftContactsServiceID, "check_id", DuplicateContactsCheckID)
	if c.host.GetValidToken(MicrosoftContactsServiceID, logger) == "" {
		return nil, kinds.ErrUnauthorized
	}

	contacts, _, err := c.ListUserContacts(ctx)
	if err != nil {
		return nil, classifyMicrosoftContactsReadError(err)
	}
	opps := buildDuplicateContactOpportunities(
		MicrosoftContactsServiceID,
		MicrosoftContactsServiceName,
		contacts,
		opts,
		microsoftContactsWebURL,
		func(ct kinds.Contact) string {
			_, etag := placeContactRef(ct, MicrosoftContactsServiceID)
			return strings.TrimSpace(etag)
		},
		nil,
	)
	sortCleanupOpportunities(opps)
	return opps, nil
}

// ApplyHygiene merges missing fields from duplicate Microsoft Graph contacts
// into the canonical contact via etag-guarded PATCH and deletes superseded
// duplicate contacts via DELETE with If-Match @odata.etag. Fails cleanly with
// actionable scope guidance when the connected token only has Contacts.Read.
func (c *MicrosoftContactsConnector) ApplyHygiene(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	if chk := strings.TrimSpace(opp.CheckID); chk != "" && chk != DuplicateContactsCheckID {
		return shared.HygieneApplyResult{}, ErrHygieneCheckNotFound
	}
	plan, err := parseDuplicateContactOpportunity(opp)
	if err != nil {
		return shared.HygieneApplyResult{}, err
	}

	logger := slog.With("service", MicrosoftContactsServiceID, "check_id", DuplicateContactsCheckID)
	if err := c.ensureMicrosoftContactsWriteAccess(logger); err != nil {
		return shared.HygieneApplyResult{}, err
	}

	cursorState := decodeMicrosoftContactApplyCursor(shared.HygieneApplyCursor(ctx))
	startIdx := cursorState.NextIndex
	if startIdx < 0 {
		startIdx = 0
	}
	if startIdx > len(plan.duplicateIDs) {
		startIdx = len(plan.duplicateIDs)
	}

	liveByID, err := c.listMicrosoftContactsByID(ctx)
	if err != nil {
		if cursorHasMicrosoftContactProgress(cursorState, startIdx) {
			if he, ok := asMicrosoftHTTPError(err); ok && he.statusCode == http.StatusTooManyRequests {
				retryAfter := he.retryAfter
				if retryAfter <= 0 {
					retryAfter = contactsDefaultRetry
				}
				return shared.HygieneApplyResult{
					Applied:     true,
					Done:        false,
					NextCursor:  encodeMicrosoftContactApplyCursor(cursorState),
					ModifiedIDs: append([]string(nil), cursorState.ModifiedIDs...),
					RetryAfter:  retryAfter,
					Message:     fmt.Sprintf("paused at Microsoft Graph rate limit after %d deleted (retry after %s)", cursorState.DeletedCount, retryAfter),
				}, nil
			}
		}
		return shared.HygieneApplyResult{}, classifyMicrosoftContactsReadError(err)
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
				Message:        fmt.Sprintf("duplicate Microsoft Contacts for %q were already merged or deleted", plan.canonicalName),
				Extra: map[string]any{
					"canonical_id":          plan.canonicalID,
					"deleted_count":         cursorState.DeletedCount,
					"already_deleted_count": alreadyDeletedThisRun,
					"total_duplicates":      len(plan.duplicateIDs),
				},
			}, nil
		}
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical Microsoft Contact %q (%s) was not found", shared.ErrHygieneConfig, plan.canonicalName, plan.canonicalID)
	}

	liveCanonETag := microsoftContactETag(liveCanon)
	merged := resolveMergedContactForApply(liveCanon, liveDups, plan, customName)
	updatedCanonical := cursorState.CanonicalUpdated
	needsCanonicalUpdate := !updatedCanonical && kinds.ContactFieldsDiffer(liveCanon, merged)

	if len(remainingDupIDs) == 0 && !needsCanonicalUpdate {
		alreadyApplied := cursorState.DeletedCount == 0 && len(cursorState.ModifiedIDs) == 0
		return shared.HygieneApplyResult{
			Applied:        true,
			AlreadyApplied: alreadyApplied,
			Done:           true,
			ModifiedIDs:    append([]string(nil), cursorState.ModifiedIDs...),
			Message:        fmt.Sprintf("duplicate Microsoft Contacts for %q were already merged or deleted", kinds.ContactDisplayLabel(liveCanon)),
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
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical Microsoft Contact %q (%s) changed remotely (@odata.etag mismatch) — not overwriting concurrent edits", ErrConflict, kinds.ContactDisplayLabel(liveCanon), plan.canonicalID)
	}
	for _, dupID := range remainingDupIDs {
		if expectedETag := plan.duplicateETags[dupID]; expectedETag != "" {
			if liveETag := microsoftContactETag(liveByID[dupID]); liveETag != "" && liveETag != expectedETag {
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: duplicate Microsoft Contact %s changed remotely (@odata.etag mismatch) — not deleting concurrently edited contact", ErrConflict, dupID)
			}
		}
	}

	deletedCount := cursorState.DeletedCount
	modifiedIDs := append([]string(nil), cursorState.ModifiedIDs...)

	// Step 1: Merge missing fields into canonical Microsoft Graph contact via PATCH.
	if needsCanonicalUpdate {
		_, uerr := c.UpdateMicrosoftContact(ctx, plan.canonicalID, liveCanonETag, merged)
		if uerr != nil {
			switch {
			case errors.Is(uerr, ErrConflict):
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical Microsoft Contact %q (%s) returned @odata.etag conflict — not overwriting concurrent remote edits", ErrConflict, kinds.ContactDisplayLabel(liveCanon), plan.canonicalID)
			case errors.Is(uerr, ErrMicrosoftContactsWriteForbidden):
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrMicrosoftContactsWriteForbidden)
			case errors.Is(uerr, kinds.ErrUnauthorized):
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: Microsoft Graph rejected contact update (HTTP 401)", kinds.ErrUnauthorized)
			}
			if he, ok := asMicrosoftHTTPError(uerr); ok && he.statusCode == http.StatusTooManyRequests {
				after := he.retryAfter
				if after <= 0 {
					after = contactsDefaultRetry
				}
				return shared.HygieneApplyResult{
					Applied:    false,
					Done:       false,
					RetryAfter: after,
					Message:    fmt.Sprintf("Microsoft Graph rate limited contact update (HTTP 429); retry after %s", after),
				}, &shared.HygieneRetryAfter{
					Err:   fmt.Errorf("microsoft graph rate limited (HTTP 429) while updating %s", plan.canonicalID),
					After: after,
				}
			}
			if he, ok := asMicrosoftHTTPError(uerr); ok && he.statusCode == http.StatusNotFound {
				if len(remainingDupIDs) == 0 && customName == "" {
					return shared.HygieneApplyResult{
						Applied:        true,
						AlreadyApplied: true,
						Done:           true,
						Message:        fmt.Sprintf("Microsoft Contact %q and its duplicates were already removed", plan.canonicalName),
					}, nil
				}
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical Microsoft Contact %s disappeared before update completed: %w", shared.ErrHygieneConfig, plan.canonicalID, uerr)
			}
			return shared.HygieneApplyResult{}, uerr
		}
		updatedCanonical = true
		modifiedIDs = appendUniqueString(modifiedIDs, plan.canonicalID)
		cursorState.CanonicalUpdated = true
		cursorState.ModifiedIDs = modifiedIDs
	}

	// Step 2: Delete superseded duplicate contacts via Graph DELETE with If-Match.
	for i := startIdx; i < len(plan.duplicateIDs); i++ {
		dupID := plan.duplicateIDs[i]
		liveDup, exists := liveByID[dupID]
		if !exists {
			cursorState.NextIndex = i + 1
			cursorState.AlreadyDeleted = alreadyDeletedThisRun
			continue
		}
		liveDupETag := microsoftContactETag(liveDup)
		derr := c.DeleteMicrosoftContact(ctx, dupID, liveDupETag)
		if derr != nil {
			if errors.Is(derr, shared.ErrHygieneAlreadyApplied) {
				alreadyDeletedThisRun++
				cursorState.NextIndex = i + 1
				cursorState.AlreadyDeleted = alreadyDeletedThisRun
				continue
			}
			switch {
			case errors.Is(derr, ErrMicrosoftContactsWriteForbidden):
				return shared.HygieneApplyResult{
						Applied:     updatedCanonical || deletedCount > 0,
						Done:        true,
						ModifiedIDs: modifiedIDs,
						Message:     fmt.Sprintf("Microsoft Graph denied contact delete after %d deleted", deletedCount),
					}, fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrMicrosoftContactsWriteForbidden)
			case errors.Is(derr, ErrConflict):
				return shared.HygieneApplyResult{
						Applied:     updatedCanonical || deletedCount > 0,
						Done:        true,
						ModifiedIDs: modifiedIDs,
						Message:     fmt.Sprintf("Microsoft Contact %s changed remotely during delete (@odata.etag conflict)", dupID),
					}, fmt.Errorf("%w: duplicate Microsoft Contact %s returned @odata.etag conflict on delete", ErrConflict, dupID)
			case errors.Is(derr, kinds.ErrUnauthorized):
				return shared.HygieneApplyResult{
						Applied:     updatedCanonical || deletedCount > 0,
						Done:        true,
						ModifiedIDs: modifiedIDs,
					}, fmt.Errorf("%w: Microsoft Graph rejected contact delete (HTTP 401)", kinds.ErrUnauthorized)
			}
			if he, ok := asMicrosoftHTTPError(derr); ok && he.statusCode == http.StatusTooManyRequests {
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
						NextCursor:  encodeMicrosoftContactApplyCursor(cursorState),
						ModifiedIDs: modifiedIDs,
						RetryAfter:  after,
						Message:     fmt.Sprintf("Merged %d of %d duplicate Microsoft Contact(s) before rate limit (retry after %s)", deletedCount+alreadyDeletedThisRun, len(plan.duplicateIDs), after),
					}, nil
				}
				return shared.HygieneApplyResult{
						Applied:    false,
						Done:       false,
						RetryAfter: after,
						Message:    fmt.Sprintf("Microsoft Graph rate limited contact delete (HTTP 429); retry after %s", after),
					}, &shared.HygieneRetryAfter{
						Err:   fmt.Errorf("microsoft graph rate limited (HTTP 429) while deleting %s", dupID),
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
		msgParts = append(msgParts, fmt.Sprintf("Updated canonical Microsoft Contact %q", canonDisplayName))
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
		msgParts = append(msgParts, fmt.Sprintf("No remaining duplicate Microsoft Contacts for %q", canonDisplayName))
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

// DryRunHygiene validates an approved Microsoft Contacts duplicate-merge plan
// against live Graph data without issuing any mutating upstream requests.
func (c *MicrosoftContactsConnector) DryRunHygiene(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	if chk := strings.TrimSpace(opp.CheckID); chk != "" && chk != DuplicateContactsCheckID {
		return shared.HygieneApplyResult{}, ErrHygieneCheckNotFound
	}
	plan, err := parseDuplicateContactOpportunity(opp)
	if err != nil {
		return shared.HygieneApplyResult{}, err
	}

	logger := slog.With("service", MicrosoftContactsServiceID, "check_id", DuplicateContactsCheckID, "dry_run", true)
	if err := c.ensureMicrosoftContactsWriteAccess(logger); err != nil {
		return shared.HygieneApplyResult{}, err
	}

	liveByID, err := c.listMicrosoftContactsByID(ctx)
	if err != nil {
		return shared.HygieneApplyResult{}, classifyMicrosoftContactsReadError(err)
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
				Message:        fmt.Sprintf("Duplicate Microsoft Contacts for %q were already merged or deleted", plan.canonicalName),
			}, nil
		}
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical Microsoft Contact %q (%s) was not found", shared.ErrHygieneConfig, plan.canonicalName, plan.canonicalID)
	}

	liveCanonETag := microsoftContactETag(liveCanon)
	if plan.canonicalETag != "" && liveCanonETag != "" && liveCanonETag != plan.canonicalETag {
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical Microsoft Contact %q (%s) changed remotely (@odata.etag mismatch)", ErrConflict, kinds.ContactDisplayLabel(liveCanon), plan.canonicalID)
	}
	for _, dupID := range activeDups {
		if expectedETag := plan.duplicateETags[dupID]; expectedETag != "" {
			if liveETag := microsoftContactETag(liveByID[dupID]); liveETag != "" && liveETag != expectedETag {
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: duplicate Microsoft Contact %s changed remotely (@odata.etag mismatch)", ErrConflict, dupID)
			}
		}
	}

	merged := resolveMergedContactForApply(liveCanon, liveDups, plan, effectiveCustomCanonicalName(ctx, plan))
	willUpdate := kinds.ContactFieldsDiffer(liveCanon, merged)
	planned := append([]string(nil), activeDups...)
	if willUpdate {
		planned = appendUniqueString(planned, plan.canonicalID)
	}

	msg := fmt.Sprintf("Validated Microsoft Contacts merge into %q: %d duplicate(s) ready to remove", kinds.ContactDisplayLabel(liveCanon), len(activeDups))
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

func (c *MicrosoftContactsConnector) ensureMicrosoftContactsWriteAccess(logger *slog.Logger) error {
	scopes := tokenScopesFromHost(c.host, MicrosoftContactsServiceID, logger)
	if len(scopes) > 0 && !microsoftContactsHasWriteScope(scopes) {
		return fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrMicrosoftContactsWriteForbidden)
	}
	if c.host.GetValidToken(MicrosoftContactsServiceID, logger) == "" {
		if len(scopes) > 0 && !microsoftContactsHasWriteScope(scopes) {
			return fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrMicrosoftContactsWriteForbidden)
		}
		return fmt.Errorf("%w: no Microsoft Contacts token configured — authorize at /v1/auth/%s/login", kinds.ErrUnauthorized, MicrosoftContactsServiceID)
	}
	return nil
}

func (c *MicrosoftContactsConnector) listMicrosoftContactsByID(ctx context.Context) (map[string]kinds.Contact, error) {
	contacts, _, err := c.ListUserContacts(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]kinds.Contact, len(contacts))
	for _, ct := range contacts {
		if id := kinds.ContactServiceLocalID(ct, MicrosoftContactsServiceID); id != "" {
			byID[id] = ct
		}
	}
	return byID, nil
}

func microsoftContactETag(c kinds.Contact) string {
	_, etag := placeContactRef(c, MicrosoftContactsServiceID)
	return strings.TrimSpace(etag)
}

func classifyMicrosoftContactsReadError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, kinds.ErrUnauthorized) {
		return fmt.Errorf("%w: Microsoft Contacts rejected read request — check authorization at /v1/auth/%s/login", kinds.ErrUnauthorized, MicrosoftContactsServiceID)
	}
	if errors.Is(err, ErrMicrosoftContactsWriteForbidden) || errors.Is(err, shared.ErrHygieneConfig) {
		return err
	}
	if he, ok := asMicrosoftHTTPError(err); ok {
		if he.statusCode == http.StatusUnauthorized || he.statusCode == http.StatusForbidden {
			return fmt.Errorf("%w: Microsoft Graph denied contact read (HTTP %d) — verify Contacts.Read permission on the microsoft connection", kinds.ErrUnauthorized, he.statusCode)
		}
		if he.statusCode == http.StatusTooManyRequests {
			after := he.retryAfter
			if after <= 0 {
				after = contactsDefaultRetry
			}
			return &shared.HygieneRetryAfter{
				Err:   fmt.Errorf("microsoft graph rate limited (HTTP 429) during contact read"),
				After: after,
			}
		}
	}
	return err
}

type microsoftContactApplyCursor struct {
	NextIndex        int      `json:"next_index"`
	CanonicalUpdated bool     `json:"canonical_updated"`
	DeletedCount     int      `json:"deleted_count"`
	AlreadyDeleted   int      `json:"already_deleted_count"`
	ModifiedIDs      []string `json:"modified_ids,omitempty"`
}

func decodeMicrosoftContactApplyCursor(raw string) microsoftContactApplyCursor {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return microsoftContactApplyCursor{}
	}
	var st microsoftContactApplyCursor
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return microsoftContactApplyCursor{}
	}
	return st
}

func encodeMicrosoftContactApplyCursor(st microsoftContactApplyCursor) string {
	b, err := json.Marshal(st)
	if err != nil {
		return ""
	}
	return string(b)
}

func cursorHasMicrosoftContactProgress(st microsoftContactApplyCursor, startIdx int) bool {
	return startIdx > 0 || st.CanonicalUpdated || st.DeletedCount > 0 || st.AlreadyDeleted > 0 || len(st.ModifiedIDs) > 0
}
