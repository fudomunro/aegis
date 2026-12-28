package connectors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

// YNAB duplicate-payee hygiene check (issue #436). Implements the
// connector-declared HygieneProvider and HygieneDryRunner seams (issues #433,
// #434) over the transactions kind while keeping YNABConnector strictly
// read-only on agent library and proxy routes.

const (
	// YNABDuplicatePayeesCheckID is the canonical check ID declared by YNABConnector.
	YNABDuplicatePayeesCheckID = "duplicate-payees"

	ynabTransactionsKindID    = "transactions"
	ynabDefaultMinSimilarity  = 85
	ynabDefaultMinTransactions = 1
	ynabDefaultRetryAfter     = 30 * time.Second
)

// ErrYNABWriteForbidden is returned when YNAB rejects a hygiene write because
// the configured token is read-only or lacks write permission. Callers wrap it
// with shared.ErrHygieneConfig so sync runners park the job terminally rather
// than retrying, while agent library reads remain unaffected.
var ErrYNABWriteForbidden = errors.New("YNAB token lacks write permission — update the YNAB token to allow payee updates (read-only tokens can still run detection and read /me/transactions)")

var (
	_ HygieneProvider  = (*YNABConnector)(nil)
	_ HygieneDryRunner = (*YNABConnector)(nil)
)

// ynabHygieneRules holds validated rule settings for the duplicate-payees check.
type ynabHygieneRules struct {
	StripBankPrefixes bool
	MinSimilarity     int
	MinTransactions   int
	IgnoreIDs         map[string]bool
	IgnoreNames       map[string]bool
	IgnoreNormNames   map[string]bool
}

// HygieneChecks declares the duplicate-payees hygiene check on YNABConnector.
func (c *YNABConnector) HygieneChecks() []shared.HygieneCheckSpec {
	return []shared.HygieneCheckSpec{
		{
			ID:                     YNABDuplicatePayeesCheckID,
			Service:                YNABServiceID,
			Kind:                   ynabTransactionsKindID,
			Label:                  "YNAB duplicate-payee hygiene check",
			Description:            "Detect duplicate payees with similar names inside each YNAB plan so you can review and merge them in YNAB while leaving transfer and system payees untouched.",
			CanApply:               true,
			Effect:                 shared.SyncEffectDelete,
			SupportsCanonicalRename: true,
			DefaultEverySeconds:    0,
			Rules: []shared.HygieneRuleField{
				{
					Key:         "strip_bank_prefixes",
					Label:       "Strip bank and card prefixes",
					Description: "Ignore common payment-processor prefixes (such as SQ *, TST*, PAYPAL *) and trailing store numbers or corporate suffixes when comparing payee names.",
					Type:        shared.HygieneRuleTypeBool,
					Default:     true,
				},
				{
					Key:         "min_similarity",
					Label:       "Minimum similarity (%)",
					Description: "Name similarity threshold from 1 to 100 when clustering near-duplicate payees (100 requires an exact normalized match; 85 is conservative).",
					Type:        shared.HygieneRuleTypeInt,
					Default:     ynabDefaultMinSimilarity,
					Placeholder: "85",
				},
				{
					Key:         "min_transactions",
					Label:       "Minimum transactions per payee",
					Description: "Ignore payees with fewer than this many transactions so stray unused entries are not suggested.",
					Type:        shared.HygieneRuleTypeInt,
					Default:     ynabDefaultMinTransactions,
					Placeholder: "1",
				},
				{
					Key:         "ignore_payees",
					Label:       "Ignored payees",
					Description: "Payee names or IDs to exclude from duplicate suggestions.",
					Type:        shared.HygieneRuleTypeStringSlice,
					Default:     []string{},
					Placeholder: "Payee name or ID",
				},
			},
		},
	}
}

// DetectHygiene scans configured YNAB plans/budgets for likely duplicate payees.
// Strictly read-only against YNAB.
func (c *YNABConnector) DetectHygiene(ctx context.Context, checkID string, rules map[string]any) ([]shared.CleanupOpportunity, error) {
	if strings.TrimSpace(checkID) != YNABDuplicatePayeesCheckID {
		return nil, ErrHygieneCheckNotFound
	}
	opts, err := parseYNABHygieneRules(rules)
	if err != nil {
		return nil, err
	}
	logger := slog.With("service", YNABServiceID, "check_id", YNABDuplicatePayeesCheckID)
	if c.YnabToken(logger) == "" {
		return nil, kinds.ErrUnauthorized
	}

	plans, err := c.listYNABPlansRaw(ctx, logger, true)
	if err != nil {
		return nil, classifyYNABReadError(err, "list plans")
	}
	if len(plans) > ynabBudgetLimit {
		plans = plans[:ynabBudgetLimit]
	}
	if len(plans) == 0 {
		return []shared.CleanupOpportunity{}, nil
	}

	var opportunities []shared.CleanupOpportunity
	for _, plan := range plans {
		payees, prefix, err := c.listPlanPayeesWithPrefix(ctx, logger, plan.ID)
		if err != nil {
			return nil, classifyYNABReadError(err, fmt.Sprintf("list payees for plan %s", plan.ID))
		}
		txs, err := c.listPlanTransactionsWithPrefix(ctx, logger, plan.ID, prefix)
		if err != nil {
			return nil, classifyYNABReadError(err, fmt.Sprintf("list transactions for plan %s", plan.ID))
		}

		txCounts := make(map[string]int, len(payees))
		for _, tx := range txs {
			if tx.Deleted || tx.PayeeID == nil {
				continue
			}
			pid := strings.TrimSpace(*tx.PayeeID)
			if pid != "" {
				txCounts[pid]++
			}
		}

		candidates := make([]kinds.DedupeCandidate, 0, len(payees))
		payeeByID := make(map[string]YnabPayee, len(payees))
		for _, yp := range payees {
			if !isEligibleYNABPayee(yp, txCounts[yp.ID], opts) {
				continue
			}
			candidates = append(candidates, kinds.DedupeCandidate{
				ID:    yp.ID,
				Label: yp.Name,
			})
			payeeByID[yp.ID] = yp
		}
		if len(candidates) < 2 {
			continue
		}

		groups := kinds.GroupDedupeCandidates(candidates, kinds.DedupeOptions{
			FoldMerchant: opts.StripBankPrefixes,
			Threshold:    float64(opts.MinSimilarity) / 100.0,
		})
		for _, group := range groups {
			if len(group.Items) < 2 {
				continue
			}
			opp := buildYNABDuplicatePayeeOpportunity(plan, group, payeeByID, txCounts)
			opportunities = append(opportunities, opp)
		}
	}

	sort.Slice(opportunities, func(i, j int) bool {
		pi, _ := opportunities[i].ActionPayload["plan_id"].(string)
		pj, _ := opportunities[j].ActionPayload["plan_id"].(string)
		if pi != pj {
			return pi < pj
		}
		ci, _ := opportunities[i].ActionPayload["canonical_payee_id"].(string)
		cj, _ := opportunities[j].ActionPayload["canonical_payee_id"].(string)
		if ci != cj {
			return ci < cj
		}
		return opportunities[i].Fingerprint < opportunities[j].Fingerprint
	})
	if opportunities == nil {
		return []shared.CleanupOpportunity{}, nil
	}
	return opportunities, nil
}

// ApplyHygiene executes an admin-approved YNAB payee merge opportunity upstream.
func (c *YNABConnector) ApplyHygiene(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	if chk := strings.TrimSpace(opp.CheckID); chk != "" && chk != YNABDuplicatePayeesCheckID {
		return shared.HygieneApplyResult{}, ErrHygieneCheckNotFound
	}
	plan, err := parseYNABPayeeOpportunity(opp)
	if err != nil {
		return shared.HygieneApplyResult{}, err
	}

	logger := slog.With("service", YNABServiceID, "check_id", YNABDuplicatePayeesCheckID)
	if c.YnabToken(logger) == "" {
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: no YNAB token configured", kinds.ErrUnauthorized)
	}

	cursorState := decodeYnabApplyCursor(shared.HygieneApplyCursor(ctx))
	startIdx := cursorState.NextIndex
	if startIdx < 0 {
		startIdx = 0
	}
	if startIdx > len(plan.duplicateIDs) {
		startIdx = len(plan.duplicateIDs)
	}

	livePayees, resourcePrefix, err := c.listPlanPayeesWithPrefix(ctx, logger, plan.planID)
	if err != nil {
		if cursorHasPriorProgress(cursorState, startIdx) {
			if he, ok := asYNABHTTPError(err); ok && he.statusCode == http.StatusTooManyRequests {
				retryAfter := he.retryAfter
				if retryAfter <= 0 {
					retryAfter = ynabDefaultRetryAfter
				}
				return shared.HygieneApplyResult{
					Applied:     true,
					Done:        false,
					NextCursor:  encodeYnabApplyCursor(cursorState),
					ModifiedIDs: append([]string(nil), cursorState.ModifiedIDs...),
					RetryAfter:  retryAfter,
					Message:     fmt.Sprintf("paused at YNAB rate limit after %d merged (retry after %s)", cursorState.MergedCount, retryAfter),
					Extra:       buildYnabApplyExtra(plan, cursorState, len(plan.duplicateIDs)-startIdx, false, true),
				}, nil
			}
		}
		return shared.HygieneApplyResult{}, classifyYNABReadError(err, fmt.Sprintf("verify payees for plan %s", plan.planID))
	}

	liveByID := make(map[string]YnabPayee, len(livePayees))
	for _, yp := range livePayees {
		if id := strings.TrimSpace(yp.ID); id != "" {
			liveByID[id] = yp
		}
	}

	// Enforce transfer-payee and system-payee exclusion against live YNAB state
	// before executing any upstream mutation.
	canonLive, canonExists := liveByID[plan.canonicalID]
	if canonExists {
		if canonLive.Deleted {
			if allYNABDuplicatesAlreadyGone(plan.duplicateIDs, liveByID) && plan.customRenameName == "" {
				return shared.HygieneApplyResult{
					Applied:        true,
					AlreadyApplied: true,
					Done:           true,
					Message:        fmt.Sprintf("duplicate payees for %q were already deleted or merged in YNAB", plan.canonicalName),
					Extra: map[string]any{
						"plan_id":               plan.planID,
						"canonical_payee_id":    plan.canonicalID,
						"canonical_payee_name":  plan.canonicalName,
						"merged_count":          0,
						"already_deleted_count": len(plan.duplicateIDs),
						"total_duplicates":      len(plan.duplicateIDs),
					},
				}, nil
			}
			return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical payee %q (%s) is deleted in YNAB", shared.ErrHygieneConfig, plan.canonicalName, plan.canonicalID)
		}
		if isYNABTransferPayee(canonLive) {
			return shared.HygieneApplyResult{}, fmt.Errorf("%w: cannot merge into YNAB transfer payee %q (%s)", shared.ErrHygieneConfig, canonLive.Name, canonLive.ID)
		}
		if isYNABSystemPayee(canonLive.Name) {
			return shared.HygieneApplyResult{}, fmt.Errorf("%w: cannot merge into YNAB system payee %q (%s)", shared.ErrHygieneConfig, canonLive.Name, canonLive.ID)
		}
		if strings.TrimSpace(canonLive.Name) != "" {
			plan.canonicalName = strings.TrimSpace(canonLive.Name)
		}
	} else {
		if allYNABDuplicatesAlreadyGone(plan.duplicateIDs, liveByID) && plan.customRenameName == "" {
			alreadyDeleted := cursorState.AlreadyDeleted + len(plan.duplicateIDs)
			alreadyApplied := cursorState.MergedCount == 0 && len(cursorState.ModifiedIDs) == 0
			return shared.HygieneApplyResult{
				Applied:        true,
				AlreadyApplied: alreadyApplied,
				Done:           true,
				ModifiedIDs:    append([]string(nil), cursorState.ModifiedIDs...),
				Message:        fmt.Sprintf("duplicate payees for %q were already deleted or merged in YNAB", plan.canonicalName),
				Extra: map[string]any{
					"plan_id":               plan.planID,
					"canonical_payee_id":    plan.canonicalID,
					"canonical_payee_name":  plan.canonicalName,
					"merged_count":          cursorState.MergedCount,
					"already_deleted_count": alreadyDeleted,
					"total_duplicates":      len(plan.duplicateIDs),
				},
			}, nil
		}
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical payee %q (%s) was not found in YNAB plan %s", shared.ErrHygieneConfig, plan.canonicalName, plan.canonicalID, plan.planID)
	}

	for i := startIdx; i < len(plan.duplicateIDs); i++ {
		dupID := plan.duplicateIDs[i]
		if dup, exists := liveByID[dupID]; exists {
			if dup.Deleted {
				continue
			}
			if isYNABTransferPayee(dup) {
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: cannot merge YNAB transfer payee %q (%s)", shared.ErrHygieneConfig, dup.Name, dup.ID)
			}
			if isYNABSystemPayee(dup.Name) {
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: cannot merge YNAB system payee %q (%s)", shared.ErrHygieneConfig, dup.Name, dup.ID)
			}
		} else if name := plan.duplicateNames[dupID]; name != "" {
			if isYNABSystemPayee(name) {
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: cannot delete or merge YNAB system payee %q (%s)", shared.ErrHygieneConfig, name, dupID)
			}
			if isYNABTransferPayeeName(name) {
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: cannot delete or merge YNAB transfer payee %q (%s)", shared.ErrHygieneConfig, name, dupID)
			}
		}
	}

	mergedThisRun := cursorState.MergedCount
	alreadyDeletedThisRun := cursorState.AlreadyDeleted
	modifiedIDs := append([]string(nil), cursorState.ModifiedIDs...)
	renamed := cursorState.RenameDone

	// Execute DELETE .../payees/{dup_id}?replacement_payee_id={canonical_id}
	// for each remaining duplicate payee.
	for i := startIdx; i < len(plan.duplicateIDs); i++ {
		dupID := plan.duplicateIDs[i]
		if dup, exists := liveByID[dupID]; exists && dup.Deleted {
			alreadyDeletedThisRun++
			cursorState.NextIndex = i + 1
			cursorState.AlreadyDeleted = alreadyDeletedThisRun
			cursorState.AlreadyAppliedSeen = true
			continue
		}

		status, retryAfter, derr := c.deleteYNABPayee(ctx, logger, resourcePrefix, plan.planID, dupID, plan.canonicalID)
		if derr != nil {
			remaining := len(plan.duplicateIDs) - i
			extra := buildYnabApplyExtraWithCounts(plan, mergedThisRun, alreadyDeletedThisRun, remaining, false, status == http.StatusTooManyRequests)
			switch status {
			case http.StatusNotFound:
				// Payee was already merged or deleted directly in YNAB — idempotent success.
				alreadyDeletedThisRun++
				cursorState.NextIndex = i + 1
				cursorState.AlreadyDeleted = alreadyDeletedThisRun
				cursorState.AlreadyAppliedSeen = true
				continue
			case http.StatusForbidden:
				return shared.HygieneApplyResult{
						Applied:     mergedThisRun > 0,
						Done:        true,
						ModifiedIDs: modifiedIDs,
						Message:     fmt.Sprintf("YNAB denied payee write (merged %d of %d duplicate payees)", mergedThisRun, len(plan.duplicateIDs)),
						Extra:       extra,
					}, fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrYNABWriteForbidden)
			case http.StatusUnauthorized:
				return shared.HygieneApplyResult{
						Applied:     mergedThisRun > 0,
						Done:        true,
						ModifiedIDs: modifiedIDs,
						Message:     fmt.Sprintf("YNAB rejected write authentication (merged %d of %d duplicate payees)", mergedThisRun, len(plan.duplicateIDs)),
						Extra:       extra,
					}, fmt.Errorf("%w: YNAB rejected write request (HTTP 401) — check that the YNAB token is valid and allows writes", kinds.ErrUnauthorized)
			case http.StatusTooManyRequests:
				if retryAfter <= 0 {
					retryAfter = ynabDefaultRetryAfter
				}
				cursorState.NextIndex = i
				cursorState.MergedCount = mergedThisRun
				cursorState.AlreadyDeleted = alreadyDeletedThisRun
				cursorState.ModifiedIDs = modifiedIDs
				if mergedThisRun > 0 || len(modifiedIDs) > 0 || startIdx > 0 {
					return shared.HygieneApplyResult{
						Applied:     true,
						Done:        false,
						NextCursor:  encodeYnabApplyCursor(cursorState),
						ModifiedIDs: modifiedIDs,
						RetryAfter:  retryAfter,
						Message:     fmt.Sprintf("Merged %d of %d duplicate payee(s) before YNAB rate limit (retry after %s)", mergedThisRun+alreadyDeletedThisRun, len(plan.duplicateIDs), retryAfter),
						Extra:       extra,
					}, nil
				}
				return shared.HygieneApplyResult{
						Applied:    false,
						Done:       false,
						RetryAfter: retryAfter,
						Message:    fmt.Sprintf("YNAB rate limited payee merge (HTTP 429); retry after %s", retryAfter),
						Extra:      extra,
					}, &shared.HygieneRetryAfter{
						Err:   fmt.Errorf("ynab rate limited (HTTP 429) while merging payee %s", dupID),
						After: retryAfter,
					}
			default:
				if mergedThisRun > 0 {
					return shared.HygieneApplyResult{
							Applied:     false,
							Done:        false,
							ModifiedIDs: modifiedIDs,
							Message:     fmt.Sprintf("Merged %d of %d duplicate payee(s) before YNAB error", mergedThisRun, len(plan.duplicateIDs)),
							Extra:       extra,
						}, fmt.Errorf("merged %d of %d duplicate payee(s) in YNAB before error: %w", mergedThisRun, len(plan.duplicateIDs), derr)
				}
				return shared.HygieneApplyResult{}, derr
			}
		}

		mergedThisRun++
		modifiedIDs = appendUniqueString(modifiedIDs, dupID)
		cursorState.NextIndex = i + 1
		cursorState.MergedCount = mergedThisRun
		cursorState.AlreadyDeleted = alreadyDeletedThisRun
		cursorState.ModifiedIDs = modifiedIDs
	}

	// Optional canonical display-name rename via PATCH /plans/{plan_id}/payees/{canonical_id}.
	if plan.customRenameName != "" && !cursorState.RenameDone {
		currentName := plan.canonicalName
		if canonExists && strings.TrimSpace(canonLive.Name) != "" {
			currentName = strings.TrimSpace(canonLive.Name)
		}
		if plan.customRenameName != currentName {
			status, retryAfter, perr := c.renameYNABPayee(ctx, logger, resourcePrefix, plan.planID, plan.canonicalID, plan.customRenameName)
			if perr != nil {
				extra := buildYnabApplyExtraWithCounts(plan, mergedThisRun, alreadyDeletedThisRun, 0, false, status == http.StatusTooManyRequests)
				extra["rename_pending"] = true
				switch status {
				case http.StatusForbidden:
					return shared.HygieneApplyResult{
							Applied:     mergedThisRun > 0,
							Done:        true,
							ModifiedIDs: modifiedIDs,
							Message:     fmt.Sprintf("YNAB denied canonical payee rename (merged %d duplicate payees)", mergedThisRun),
							Extra:       extra,
						}, fmt.Errorf("%w: %w", shared.ErrHygieneConfig, ErrYNABWriteForbidden)
				case http.StatusUnauthorized:
					return shared.HygieneApplyResult{
							Applied:     mergedThisRun > 0,
							Done:        true,
							ModifiedIDs: modifiedIDs,
							Message:     fmt.Sprintf("YNAB rejected rename authentication (merged %d duplicate payees)", mergedThisRun),
							Extra:       extra,
						}, fmt.Errorf("%w: YNAB rejected rename request (HTTP 401) — check that the YNAB token is valid and allows writes", kinds.ErrUnauthorized)
				case http.StatusTooManyRequests:
					if retryAfter <= 0 {
						retryAfter = ynabDefaultRetryAfter
					}
					cursorState.NextIndex = len(plan.duplicateIDs)
					cursorState.MergedCount = mergedThisRun
					cursorState.AlreadyDeleted = alreadyDeletedThisRun
					cursorState.ModifiedIDs = modifiedIDs
					cursorState.RenameDone = false
					if mergedThisRun > 0 || startIdx > 0 {
						return shared.HygieneApplyResult{
							Applied:     true,
							Done:        false,
							NextCursor:  encodeYnabApplyCursor(cursorState),
							ModifiedIDs: modifiedIDs,
							RetryAfter:  retryAfter,
							Message:     fmt.Sprintf("Merged %d duplicate payee(s) before YNAB rate limit on rename (retry after %s)", mergedThisRun, retryAfter),
							Extra:       extra,
						}, nil
					}
					return shared.HygieneApplyResult{
							Applied:    false,
							Done:       false,
							RetryAfter: retryAfter,
							Message:    fmt.Sprintf("YNAB rate limited canonical payee rename (HTTP 429); retry after %s", retryAfter),
							Extra:      extra,
						}, &shared.HygieneRetryAfter{
							Err:   fmt.Errorf("ynab rate limited (HTTP 429) while renaming canonical payee %s", plan.canonicalID),
							After: retryAfter,
						}
				default:
					if mergedThisRun > 0 {
						return shared.HygieneApplyResult{
								Applied:     false,
								Done:        false,
								ModifiedIDs: modifiedIDs,
								Message:     fmt.Sprintf("Merged %d duplicate payee(s) before rename error", mergedThisRun),
								Extra:       extra,
							}, fmt.Errorf("merged %d duplicate payee(s) in YNAB before canonical rename error: %w", mergedThisRun, perr)
					}
					return shared.HygieneApplyResult{}, perr
				}
			}
			renamed = true
			cursorState.RenameDone = true
			modifiedIDs = appendUniqueString(modifiedIDs, plan.canonicalID)
			plan.canonicalName = plan.customRenameName
		}
	} else if cursorState.RenameDone {
		renamed = true
		if plan.customRenameName != "" {
			plan.canonicalName = plan.customRenameName
		}
	}

	didModify := mergedThisRun > 0 || renamed || len(modifiedIDs) > 0
	alreadyApplied := !didModify && (alreadyDeletedThisRun > 0 || cursorState.AlreadyAppliedSeen)

	var msgParts []string
	if mergedThisRun > 0 {
		msgParts = append(msgParts, fmt.Sprintf("Merged %d duplicate payee(s) into %q in YNAB", mergedThisRun, plan.canonicalName))
	}
	if alreadyDeletedThisRun > 0 {
		if mergedThisRun > 0 {
			msgParts = append(msgParts, fmt.Sprintf("%d already removed", alreadyDeletedThisRun))
		} else {
			msgParts = append(msgParts, fmt.Sprintf("All %d duplicate payee(s) were already merged or deleted in YNAB", alreadyDeletedThisRun))
		}
	}
	if renamed {
		msgParts = append(msgParts, fmt.Sprintf("renamed canonical payee to %q", plan.canonicalName))
	}
	if len(msgParts) == 0 {
		msgParts = append(msgParts, fmt.Sprintf("No remaining duplicate payees to merge into %q in YNAB", plan.canonicalName))
	}

	extra := buildYnabApplyExtraWithCounts(plan, mergedThisRun, alreadyDeletedThisRun, 0, renamed, false)
	var updatedCount, renamedCount int
	if renamed {
		updatedCount = 1
		renamedCount = 1
	}
	effect := shared.DeriveSyncEffect("", false, shared.SyncOperationCounts{
		Updated: updatedCount,
		Deleted: mergedThisRun,
		Merged:  mergedThisRun,
		Renamed: renamedCount,
	}, shared.SyncEffectDelete)
	if alreadyApplied && updatedCount == 0 && mergedThisRun == 0 {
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
		Deleted:        mergedThisRun,
		Merged:         mergedThisRun,
		Renamed:        renamedCount,
		Skipped:        alreadyDeletedThisRun,
		Extra:          extra,
	}, nil
}

// DryRunHygiene validates an approved YNAB duplicate-payee merge plan against
// live YNAB payee metadata without issuing any mutating upstream requests.
func (c *YNABConnector) DryRunHygiene(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error) {
	if chk := strings.TrimSpace(opp.CheckID); chk != "" && chk != YNABDuplicatePayeesCheckID {
		return shared.HygieneApplyResult{}, ErrHygieneCheckNotFound
	}
	plan, err := parseYNABPayeeOpportunity(opp)
	if err != nil {
		return shared.HygieneApplyResult{}, err
	}

	logger := slog.With("service", YNABServiceID, "check_id", YNABDuplicatePayeesCheckID, "dry_run", true)
	if c.YnabToken(logger) == "" {
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: no YNAB token configured", kinds.ErrUnauthorized)
	}

	livePayees, _, err := c.listPlanPayeesWithPrefix(ctx, logger, plan.planID)
	if err != nil {
		return shared.HygieneApplyResult{}, classifyYNABReadError(err, fmt.Sprintf("verify payees for plan %s", plan.planID))
	}

	liveByID := make(map[string]YnabPayee, len(livePayees))
	for _, yp := range livePayees {
		if id := strings.TrimSpace(yp.ID); id != "" {
			liveByID[id] = yp
		}
	}

	canonLive, canonExists := liveByID[plan.canonicalID]
	if canonExists {
		if canonLive.Deleted {
			return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical payee %q (%s) is deleted in YNAB", shared.ErrHygieneConfig, plan.canonicalName, plan.canonicalID)
		}
		if isYNABTransferPayee(canonLive) {
			return shared.HygieneApplyResult{}, fmt.Errorf("%w: cannot merge into YNAB transfer payee %q (%s)", shared.ErrHygieneConfig, canonLive.Name, canonLive.ID)
		}
		if isYNABSystemPayee(canonLive.Name) {
			return shared.HygieneApplyResult{}, fmt.Errorf("%w: cannot merge into YNAB system payee %q (%s)", shared.ErrHygieneConfig, canonLive.Name, canonLive.ID)
		}
		if strings.TrimSpace(canonLive.Name) != "" {
			plan.canonicalName = strings.TrimSpace(canonLive.Name)
		}
	} else if !allYNABDuplicatesAlreadyGone(plan.duplicateIDs, liveByID) {
		return shared.HygieneApplyResult{}, fmt.Errorf("%w: canonical payee %q (%s) was not found in YNAB plan %s", shared.ErrHygieneConfig, plan.canonicalName, plan.canonicalID, plan.planID)
	}

	var activeDups []string
	alreadyDeleted := 0
	for _, dupID := range plan.duplicateIDs {
		if dup, exists := liveByID[dupID]; exists {
			if dup.Deleted {
				alreadyDeleted++
				continue
			}
			if isYNABTransferPayee(dup) {
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: cannot merge YNAB transfer payee %q (%s)", shared.ErrHygieneConfig, dup.Name, dup.ID)
			}
			if isYNABSystemPayee(dup.Name) {
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: cannot merge YNAB system payee %q (%s)", shared.ErrHygieneConfig, dup.Name, dup.ID)
			}
		} else if name := plan.duplicateNames[dupID]; name != "" {
			if isYNABSystemPayee(name) {
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: cannot delete or merge YNAB system payee %q (%s)", shared.ErrHygieneConfig, name, dupID)
			}
			if isYNABTransferPayeeName(name) {
				return shared.HygieneApplyResult{}, fmt.Errorf("%w: cannot delete or merge YNAB transfer payee %q (%s)", shared.ErrHygieneConfig, name, dupID)
			}
		}
		activeDups = append(activeDups, dupID)
	}

	willRename := plan.customRenameName != "" && plan.customRenameName != plan.canonicalName
	planned := append([]string(nil), activeDups...)
	if willRename {
		planned = appendUniqueString(planned, plan.canonicalID)
	}

	msg := fmt.Sprintf("Validated YNAB payee merge into %q: %d duplicate(s) ready to merge", plan.canonicalName, len(activeDups))
	if alreadyDeleted > 0 {
		msg += fmt.Sprintf(" (%d already removed)", alreadyDeleted)
	}
	if willRename {
		msg += fmt.Sprintf("; would rename canonical payee to %q", plan.customRenameName)
	}

	return shared.HygieneApplyResult{
		Applied:     false,
		Done:        true,
		ModifiedIDs: planned,
		Message:     msg,
		Extra: map[string]any{
			"plan_id":               plan.planID,
			"canonical_payee_id":    plan.canonicalID,
			"canonical_payee_name":  plan.canonicalName,
			"duplicate_count":       len(activeDups),
			"already_deleted_count": alreadyDeleted,
			"would_rename":          willRename,
		},
	}, nil
}

// --- Helpers: rules, detection, canonical selection, HTTP writes ---

func parseYNABHygieneRules(rules map[string]any) (ynabHygieneRules, error) {
	out := ynabHygieneRules{
		StripBankPrefixes: true,
		MinSimilarity:     ynabDefaultMinSimilarity,
		MinTransactions:   ynabDefaultMinTransactions,
	}
	if rules == nil {
		return out, nil
	}
	for k, v := range rules {
		switch k {
		case "strip_bank_prefixes":
			b, ok := v.(bool)
			if !ok {
				return out, fmt.Errorf("%w: rule %q expects bool", shared.ErrHygieneConfig, k)
			}
			out.StripBankPrefixes = b
		case "min_similarity":
			n, ok := asYNABInt(v)
			if !ok {
				return out, fmt.Errorf("%w: rule %q expects int", shared.ErrHygieneConfig, k)
			}
			if n == 0 {
				out.MinSimilarity = ynabDefaultMinSimilarity
			} else if n < 0 || n > 100 {
				return out, fmt.Errorf("%w: rule %q must be between 1 and 100", shared.ErrHygieneConfig, k)
			} else {
				out.MinSimilarity = n
			}
		case "min_transactions":
			n, ok := asYNABInt(v)
			if !ok {
				return out, fmt.Errorf("%w: rule %q expects int", shared.ErrHygieneConfig, k)
			}
			if n < 0 {
				return out, fmt.Errorf("%w: rule %q must be zero or positive", shared.ErrHygieneConfig, k)
			}
			out.MinTransactions = n
		case "ignore_payees":
			if v == nil {
				continue
			}
			raw, ok := shared.AsStringSlice(v)
			if !ok {
				return out, fmt.Errorf("%w: rule %q expects string[]", shared.ErrHygieneConfig, k)
			}
			out.IgnoreIDs = make(map[string]bool, len(raw))
			out.IgnoreNames = make(map[string]bool, len(raw))
			out.IgnoreNormNames = make(map[string]bool, len(raw))
			for _, item := range raw {
				trimmed := strings.TrimSpace(item)
				if trimmed == "" {
					continue
				}
				out.IgnoreIDs[trimmed] = true
				out.IgnoreNames[strings.ToLower(trimmed)] = true
				if norm := kinds.NormalizeDedupeLabel(trimmed); norm != "" {
					out.IgnoreNormNames[norm] = true
				}
			}
		default:
			return out, fmt.Errorf("%w: unknown YNAB hygiene rule %q", shared.ErrHygieneConfig, k)
		}
	}
	return out, nil
}

func asYNABInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int32:
		return int(n), true
	case int64:
		return int(n), true
	case float64:
		if n != float64(int(n)) {
			return 0, false
		}
		return int(n), true
	case json.Number:
		iv, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return int(iv), true
	default:
		return 0, false
	}
}

func (r ynabHygieneRules) isIgnoredPayee(yp YnabPayee) bool {
	if len(r.IgnoreIDs) == 0 && len(r.IgnoreNames) == 0 {
		return false
	}
	id := strings.TrimSpace(yp.ID)
	if id != "" && r.IgnoreIDs[id] {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(yp.Name))
	if lower != "" && r.IgnoreNames[lower] {
		return true
	}
	if norm := kinds.NormalizeDedupeLabel(yp.Name); norm != "" && r.IgnoreNormNames[norm] {
		return true
	}
	return false
}

func isYNABTransferPayee(p YnabPayee) bool {
	if p.TransferAccountID != nil && strings.TrimSpace(*p.TransferAccountID) != "" {
		return true
	}
	return isYNABTransferPayeeName(p.Name)
}

func isYNABTransferPayeeName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return strings.HasPrefix(lower, "transfer : ") || strings.HasPrefix(lower, "transfer: ")
}

func isYNABSystemPayee(name string) bool {
	trimmed := strings.TrimSpace(name)
	return strings.EqualFold(trimmed, "Starting Balance") ||
		strings.EqualFold(trimmed, "Manual Balance Adjustment")
}

func isEligibleYNABPayee(yp YnabPayee, txCount int, opts ynabHygieneRules) bool {
	if yp.Deleted {
		return false
	}
	if strings.TrimSpace(yp.ID) == "" || strings.TrimSpace(yp.Name) == "" {
		return false
	}
	if isYNABTransferPayee(yp) {
		return false
	}
	if isYNABSystemPayee(yp.Name) {
		return false
	}
	if opts.isIgnoredPayee(yp) {
		return false
	}
	return txCount >= opts.MinTransactions
}

func buildYNABDuplicatePayeeOpportunity(plan ynabBudget, group kinds.DedupeGroup, payeeByID map[string]YnabPayee, txCounts map[string]int) shared.CleanupOpportunity {
	canonicalCand := selectYNABCanonicalCandidate(group.Items, txCounts)
	canonical := payeeByID[canonicalCand.ID]

	duplicates := make([]kinds.DedupeCandidate, 0, len(group.Items)-1)
	for _, item := range group.Items {
		if item.ID != canonical.ID {
			duplicates = append(duplicates, item)
		}
	}
	sort.Slice(duplicates, func(i, j int) bool {
		li := strings.ToLower(strings.TrimSpace(duplicates[i].Label))
		lj := strings.ToLower(strings.TrimSpace(duplicates[j].Label))
		if li != lj {
			return li < lj
		}
		return duplicates[i].ID < duplicates[j].ID
	})

	allIDs := make([]string, 0, len(group.Items))
	allIDs = append(allIDs, canonical.ID)
	dupIDs := make([]string, 0, len(duplicates))
	dupNames := make([]string, 0, len(duplicates))
	for _, d := range duplicates {
		allIDs = append(allIDs, d.ID)
		dupIDs = append(dupIDs, d.ID)
		dupNames = append(dupNames, d.Label)
	}
	fpParts := make([]string, 0, 1+len(allIDs))
	fpParts = append(fpParts, plan.ID)
	fpParts = append(fpParts, allIDs...)
	fingerprint := kinds.HygieneFingerprintKey(YNABServiceID, YNABDuplicatePayeesCheckID, fpParts...)

	canonTx := txCounts[canonical.ID]
	totalTx := canonTx
	items := make([]shared.HygieneItemRef, 0, len(group.Items))
	items = append(items, shared.HygieneItemRef{
		ID:     canonical.ID,
		Label:  canonical.Name,
		Detail: fmt.Sprintf("proposed canonical · %s", formatYNABTxCount(canonTx)),
		URL:    ynabPayeeAppURL(plan.ID, canonical.ID),
		Extra: map[string]any{
			shared.HygieneCanonicalRoleKey: shared.HygieneCanonicalRoleValue,
			"transactions":                  canonTx,
		},
	})

	quotedDupNames := make([]string, 0, len(duplicates))
	breakdownParts := make([]string, 0, len(group.Items))
	breakdownParts = append(breakdownParts, fmt.Sprintf("%q (%s)", canonical.Name, formatYNABTxCount(canonTx)))
	for _, d := range duplicates {
		dtx := txCounts[d.ID]
		totalTx += dtx
		quotedDupNames = append(quotedDupNames, fmt.Sprintf("%q", d.Label))
		breakdownParts = append(breakdownParts, fmt.Sprintf("%q (%s)", d.Label, formatYNABTxCount(dtx)))
		items = append(items, shared.HygieneItemRef{
			ID:     d.ID,
			Label:  d.Label,
			Detail: fmt.Sprintf("duplicate to merge · %s", formatYNABTxCount(dtx)),
			URL:    ynabPayeeAppURL(plan.ID, d.ID),
			Extra: map[string]any{
				"role":         "duplicate",
				"transactions": dtx,
			},
		})
	}

	summary := fmt.Sprintf("Merge duplicate YNAB payee %q into %q", dupNames[0], canonical.Name)
	actionLabel := fmt.Sprintf("Merge %s into %q in YNAB", quotedDupNames[0], canonical.Name)
	if len(duplicates) > 1 {
		summary = fmt.Sprintf("Merge %d duplicate YNAB payees into %q", len(duplicates), canonical.Name)
		actionLabel = fmt.Sprintf("Merge %s into %q in YNAB", strings.Join(quotedDupNames, ", "), canonical.Name)
	}

	planLabel := strings.TrimSpace(plan.Name)
	if planLabel == "" {
		planLabel = plan.ID
	}
	maxDupTx := 0
	for _, d := range duplicates {
		if dtx := txCounts[d.ID]; dtx > maxDupTx {
			maxDupTx = dtx
		}
	}
	canonRationale := fmt.Sprintf("has the most transactions (%d) and cleanest name", canonTx)
	if canonTx <= maxDupTx {
		canonRationale = fmt.Sprintf("tied on transactions (%d) with cleanest/shortest display name", canonTx)
	}
	reason := fmt.Sprintf("Found %d similar payees in YNAB plan %q (%s): %s. Proposed canonical %q %s.",
		len(group.Items), planLabel, group.MatchBasis, strings.Join(breakdownParts, ", "), canonical.Name, canonRationale)

	payload := map[string]any{
		"plan_id":               plan.ID,
		"canonical_payee_id":    canonical.ID,
		"canonical_payee_name":  canonical.Name,
		"canonical_name":        canonical.Name,
		"duplicate_payee_ids":   dupIDs,
		"duplicate_payee_names": dupNames,
		"duplicate_count":       len(dupIDs),
		"total_transactions":    totalTx,
		"match_basis":           group.MatchBasis,
	}
	if planName := strings.TrimSpace(plan.Name); planName != "" {
		payload["plan_name"] = planName
	}

	return shared.CleanupOpportunity{
		Service:       YNABServiceID,
		Kind:          ynabTransactionsKindID,
		CheckID:       YNABDuplicatePayeesCheckID,
		Fingerprint:   fingerprint,
		Summary:       summary,
		Reason:        reason,
		Items:         items,
		ActionLabel:   actionLabel,
		ActionPayload: payload,
		Status:        shared.HygieneStatusPending,
	}
}

func selectYNABCanonicalCandidate(items []kinds.DedupeCandidate, txCounts map[string]int) kinds.DedupeCandidate {
	best := items[0]
	for _, cand := range items[1:] {
		if isBetterYNABCanonical(cand, best, txCounts) {
			best = cand
		}
	}
	return best
}

// isBetterYNABCanonical reports whether a is a better default canonical payee
// than b: most transactions first, breaking ties by cleanest display name,
// then shortest display name, then stable alphabetical/ID order.
func isBetterYNABCanonical(a, b kinds.DedupeCandidate, txCounts map[string]int) bool {
	txA := txCounts[a.ID]
	txB := txCounts[b.ID]
	if txA != txB {
		return txA > txB
	}

	cleanA := ynabNameCleanliness(a.Label)
	cleanB := ynabNameCleanliness(b.Label)
	if cleanA.hasNoisyAffix != cleanB.hasNoisyAffix {
		return !cleanA.hasNoisyAffix
	}
	if cleanA.hasAllCaps != cleanB.hasAllCaps {
		return !cleanA.hasAllCaps
	}
	if cleanA.hasAllLower != cleanB.hasAllLower {
		return !cleanA.hasAllLower
	}
	if cleanA.punctCount != cleanB.punctCount {
		return cleanA.punctCount < cleanB.punctCount
	}
	if cleanA.runeLen != cleanB.runeLen {
		return cleanA.runeLen < cleanB.runeLen
	}

	la := strings.ToLower(strings.TrimSpace(a.Label))
	lb := strings.ToLower(strings.TrimSpace(b.Label))
	if la != lb {
		return la < lb
	}
	return a.ID < b.ID
}

type ynabNameCleanlinessScore struct {
	hasNoisyAffix bool
	hasAllCaps    bool
	hasAllLower   bool
	punctCount    int
	runeLen       int
}

func ynabNameCleanliness(raw string) ynabNameCleanlinessScore {
	trimmed := strings.TrimSpace(raw)
	folded := kinds.FoldMerchantName(trimmed)
	norm := kinds.NormalizeDedupeLabel(trimmed)
	hasNoisyAffix := folded != norm || norm != strings.ToLower(strings.Join(strings.Fields(trimmed), " "))

	hasLetters := false
	allCaps := true
	allLower := true
	punct := 0
	runeLen := 0
	for _, r := range trimmed {
		runeLen++
		switch {
		case unicode.IsLetter(r):
			hasLetters = true
			if unicode.IsLower(r) {
				allCaps = false
			}
			if unicode.IsUpper(r) {
				allLower = false
			}
		case unicode.IsDigit(r) || unicode.IsSpace(r) || r == '\'' || r == '\u2019':
			// apostrophes and spaces are normal in clean display names.
		default:
			punct++
		}
	}
	if !hasLetters {
		allCaps = false
		allLower = false
	}
	return ynabNameCleanlinessScore{
		hasNoisyAffix: hasNoisyAffix,
		hasAllCaps:    allCaps,
		hasAllLower:   allLower,
		punctCount:    punct,
		runeLen:       runeLen,
	}
}

func formatYNABTxCount(n int) string {
	if n == 1 {
		return "1 transaction"
	}
	return fmt.Sprintf("%d transactions", n)
}

func ynabPayeeAppURL(planID, payeeID string) string {
	planID = strings.TrimSpace(planID)
	payeeID = strings.TrimSpace(payeeID)
	if planID == "" {
		return "https://app.ynab.com/"
	}
	if payeeID == "" {
		return fmt.Sprintf("https://app.ynab.com/%s/payees", url.PathEscape(planID))
	}
	return fmt.Sprintf("https://app.ynab.com/%s/payees/%s", url.PathEscape(planID), url.PathEscape(payeeID))
}

type ynabPayeeOpportunityPlan struct {
	planID           string
	canonicalID      string
	canonicalName    string
	customRenameName string
	duplicateIDs     []string
	duplicateNames   map[string]string
}

func parseYNABPayeeOpportunity(opp shared.CleanupOpportunity) (ynabPayeeOpportunityPlan, error) {
	payload := opp.ActionPayload
	if payload == nil {
		return ynabPayeeOpportunityPlan{}, fmt.Errorf("%w: cleanup opportunity is missing action_payload", shared.ErrHygieneConfig)
	}
	planID, _ := payload["plan_id"].(string)
	planID = strings.TrimSpace(planID)
	canonicalID, _ := payload["canonical_payee_id"].(string)
	canonicalID = strings.TrimSpace(canonicalID)
	canonicalName, _ := payload["canonical_payee_name"].(string)
	canonicalName = strings.TrimSpace(canonicalName)

	rawDupIDs, ok := shared.AsStringSlice(payload["duplicate_payee_ids"])
	if !ok || planID == "" || canonicalID == "" {
		return ynabPayeeOpportunityPlan{}, fmt.Errorf("%w: YNAB duplicate-payees payload requires plan_id, canonical_payee_id, and duplicate_payee_ids", shared.ErrHygieneConfig)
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
		return ynabPayeeOpportunityPlan{}, fmt.Errorf("%w: YNAB duplicate-payees payload has no duplicate_payee_ids", shared.ErrHygieneConfig)
	}

	dupNames := make(map[string]string)
	if rawMap, ok := payload["duplicate_payee_names"].(map[string]any); ok {
		for k, v := range rawMap {
			if s, ok := v.(string); ok && strings.TrimSpace(k) != "" && strings.TrimSpace(s) != "" {
				dupNames[strings.TrimSpace(k)] = strings.TrimSpace(s)
			}
		}
	} else if rawDupNames, ok := shared.AsStringSlice(payload["duplicate_payee_names"]); ok && len(rawDupNames) == len(dupIDs) {
		for i, id := range dupIDs {
			if n := strings.TrimSpace(rawDupNames[i]); n != "" {
				dupNames[id] = n
			}
		}
	}
	for _, item := range opp.Items {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		if id == canonicalID && canonicalName == "" {
			canonicalName = strings.TrimSpace(item.Label)
		} else if seen[id] && strings.TrimSpace(item.Label) != "" {
			dupNames[id] = strings.TrimSpace(item.Label)
		}
	}

	customRenameName := extractYNABCanonicalRename(opp)

	if canonicalName != "" {
		if isYNABSystemPayee(canonicalName) {
			return ynabPayeeOpportunityPlan{}, fmt.Errorf("%w: YNAB system payee %q cannot be merged", shared.ErrHygieneConfig, canonicalName)
		}
		if isYNABTransferPayeeName(canonicalName) {
			return ynabPayeeOpportunityPlan{}, fmt.Errorf("%w: YNAB transfer payee %q cannot be merged", shared.ErrHygieneConfig, canonicalName)
		}
	}
	for _, id := range dupIDs {
		if name := dupNames[id]; name != "" {
			if isYNABSystemPayee(name) {
				return ynabPayeeOpportunityPlan{}, fmt.Errorf("%w: YNAB system payee %q cannot be deleted or merged", shared.ErrHygieneConfig, name)
			}
			if isYNABTransferPayeeName(name) {
				return ynabPayeeOpportunityPlan{}, fmt.Errorf("%w: YNAB transfer payee %q cannot be deleted or merged", shared.ErrHygieneConfig, name)
			}
		}
	}
	if customRenameName != "" {
		if isYNABSystemPayee(customRenameName) {
			return ynabPayeeOpportunityPlan{}, fmt.Errorf("%w: cannot rename payee to YNAB system payee %q", shared.ErrHygieneConfig, customRenameName)
		}
		if isYNABTransferPayeeName(customRenameName) {
			return ynabPayeeOpportunityPlan{}, fmt.Errorf("%w: cannot rename payee to YNAB transfer payee %q", shared.ErrHygieneConfig, customRenameName)
		}
	}

	return ynabPayeeOpportunityPlan{
		planID:           planID,
		canonicalID:      canonicalID,
		canonicalName:    canonicalName,
		customRenameName: customRenameName,
		duplicateIDs:     dupIDs,
		duplicateNames:   dupNames,
	}, nil
}

func extractYNABCanonicalRename(opp shared.CleanupOpportunity) string {
	if opp.ActionPayload != nil {
		for _, key := range []string{
			shared.HygieneCanonicalDisplayNameKey,
			"new_canonical_payee_name",
			"rename_canonical_to",
		} {
			if raw, ok := opp.ActionPayload[key].(string); ok {
				if s := strings.TrimSpace(raw); s != "" {
					return s
				}
			}
		}
	}
	return ""
}

type ynabApplyCursorState struct {
	NextIndex          int      `json:"next_index"`
	MergedCount        int      `json:"merged_count"`
	AlreadyDeleted     int      `json:"already_deleted_count"`
	ModifiedIDs        []string `json:"modified_ids,omitempty"`
	RenameDone         bool     `json:"rename_done,omitempty"`
	AlreadyAppliedSeen bool     `json:"already_applied_seen,omitempty"`
}

func decodeYnabApplyCursor(raw string) ynabApplyCursorState {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ynabApplyCursorState{}
	}
	var st ynabApplyCursorState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return ynabApplyCursorState{}
	}
	return st
}

func encodeYnabApplyCursor(st ynabApplyCursorState) string {
	b, err := json.Marshal(st)
	if err != nil {
		return ""
	}
	return string(b)
}

func cursorHasPriorProgress(st ynabApplyCursorState, startIdx int) bool {
	return startIdx > 0 || st.MergedCount > 0 || st.AlreadyDeleted > 0 || len(st.ModifiedIDs) > 0
}

func buildYnabApplyExtra(plan ynabPayeeOpportunityPlan, st ynabApplyCursorState, remaining int, renamed, rateLimited bool) map[string]any {
	return buildYnabApplyExtraWithCounts(plan, st.MergedCount, st.AlreadyDeleted, remaining, renamed, rateLimited)
}

func buildYnabApplyExtraWithCounts(plan ynabPayeeOpportunityPlan, merged, alreadyDeleted, remaining int, renamed, rateLimited bool) map[string]any {
	extra := map[string]any{
		"plan_id":               plan.planID,
		"canonical_payee_id":    plan.canonicalID,
		"canonical_payee_name":  plan.canonicalName,
		"merged_count":          merged,
		"already_deleted_count": alreadyDeleted,
		"total_duplicates":      len(plan.duplicateIDs),
	}
	if remaining > 0 {
		extra["remaining_count"] = remaining
	}
	if renamed {
		extra["renamed_canonical"] = true
	}
	if rateLimited {
		extra["rate_limited"] = true
	}
	return extra
}

func allYNABDuplicatesAlreadyGone(dupIDs []string, liveByID map[string]YnabPayee) bool {
	if len(dupIDs) == 0 {
		return true
	}
	for _, id := range dupIDs {
		if dup, exists := liveByID[id]; exists && !dup.Deleted {
			return false
		}
	}
	return true
}

func appendUniqueString(list []string, s string) []string {
	if s == "" || slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}

func asYNABHTTPError(err error) (*ynabHTTPError, bool) {
	var he *ynabHTTPError
	if errors.As(err, &he) {
		return he, true
	}
	return nil, false
}

func classifyYNABReadError(err error, op string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, kinds.ErrUnauthorized) {
		return fmt.Errorf("%w: YNAB rejected %s — check your YNAB token", kinds.ErrUnauthorized, op)
	}
	if isYNABUnauthorizedOrForbiddenRead(err) {
		he, _ := asYNABHTTPError(err)
		code := http.StatusUnauthorized
		if he != nil {
			code = he.statusCode
		}
		return fmt.Errorf("%w: YNAB denied %s (HTTP %d) — check token permissions", kinds.ErrUnauthorized, op, code)
	}
	if he, ok := asYNABHTTPError(err); ok && he.statusCode == http.StatusTooManyRequests {
		after := he.retryAfter
		if after <= 0 {
			after = ynabDefaultRetryAfter
		}
		return &shared.HygieneRetryAfter{
			Err:   fmt.Errorf("ynab rate limited (HTTP 429) during %s", op),
			After: after,
		}
	}
	return err
}

// deleteYNABPayee calls DELETE /{prefix}/{planID}/payees/{dupID}?replacement_payee_id={canonicalID}.
func (c *YNABConnector) deleteYNABPayee(ctx context.Context, logger *slog.Logger, prefix, planID, dupID, canonicalID string) (int, time.Duration, error) {
	token := c.YnabToken(logger)
	if token == "" {
		return http.StatusUnauthorized, 0, kinds.ErrUnauthorized
	}
	query := url.Values{"replacement_payee_id": {canonicalID}}
	path := "/" + prefix + "/" + url.PathEscape(planID) + "/payees/" + url.PathEscape(dupID)
	u := strings.TrimRight(c.YnabUpstreamBase(), "/") + path + "?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := shared.HTTPClient.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, 0, nil
	}
	return resp.StatusCode, parseYNABRetryAfter(resp.Header, time.Now()), &ynabHTTPError{
		path:       path,
		statusCode: resp.StatusCode,
		retryAfter: parseYNABRetryAfter(resp.Header, time.Now()),
		detail:     ynabErrorDetail(body),
	}
}

// renameYNABPayee calls PATCH /{prefix}/{planID}/payees/{canonicalID} with
// {"payee":{"name":...}} (falling back from /plans/ to /budgets/ on 405).
func (c *YNABConnector) renameYNABPayee(ctx context.Context, logger *slog.Logger, prefix, planID, canonicalID, newName string) (int, time.Duration, error) {
	token := c.YnabToken(logger)
	if token == "" {
		return http.StatusUnauthorized, 0, kinds.ErrUnauthorized
	}
	payload, err := json.Marshal(map[string]any{
		"payee": map[string]string{"name": newName},
	})
	if err != nil {
		return 0, 0, err
	}
	prefixes := []string{prefix}
	if prefix == "plans" {
		prefixes = append(prefixes, "budgets")
	}
	var lastStatus int
	var lastRetry time.Duration
	var lastErr error
	for i, pfx := range prefixes {
		path := "/" + pfx + "/" + url.PathEscape(planID) + "/payees/" + url.PathEscape(canonicalID)
		u := strings.TrimRight(c.YnabUpstreamBase(), "/") + path
		req, err := http.NewRequestWithContext(ctx, http.MethodPatch, u, bytes.NewReader(payload))
		if err != nil {
			return 0, 0, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")

		resp, err := shared.HTTPClient.Do(req)
		if err != nil {
			return 0, 0, err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp.StatusCode, 0, nil
		}
		retry := parseYNABRetryAfter(resp.Header, time.Now())
		lastStatus = resp.StatusCode
		lastRetry = retry
		lastErr = &ynabHTTPError{
			path:       path,
			statusCode: resp.StatusCode,
			retryAfter: retry,
			detail:     ynabErrorDetail(body),
		}
		if i == 0 && resp.StatusCode == http.StatusMethodNotAllowed {
			continue
		}
		return lastStatus, lastRetry, lastErr
	}
	return lastStatus, lastRetry, lastErr
}

func parseYNABRetryAfter(h http.Header, now time.Time) time.Duration {
	if h == nil {
		return 0
	}
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}
