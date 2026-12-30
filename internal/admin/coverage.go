package admin

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/tokens"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

const (
	// coverageCheckInStaleAfter is how long a clean check-in stays fresh
	// before Aegis gently prompts the operator again.
	coverageCheckInStaleAfter = 7 * 24 * time.Hour
	// coverageDenialWindow is the window inspected for recent agent access
	// denials when flagging grant gaps.
	coverageDenialWindow = 24 * time.Hour
)

// CoverageAssessment computes the live, declaration-driven data-coverage view
// across library kinds, configured/connected services, and persisted operator
// check-ins and preferences (issue #453). Fail-open throughout: any nil or
// disabled store drops its own evidence cleanly without failing the request.
func (h *Handlers) CoverageAssessment() shared.CoverageAssessment {
	return h.buildCoverageAssessment(time.Now().UTC())
}

func (h *Handlers) buildCoverageAssessment(now time.Time) shared.CoverageAssessment {
	now = now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if h == nil {
		return shared.CoverageAssessment{
			GeneratedAt:  now,
			NeedsCheckIn: true,
			Kinds:        []shared.KindCoverageSummary{},
			Services:     []shared.ServiceCoverageSummary{},
			Gaps:         []shared.CoverageGap{},
		}
	}

	var kindList []kinds.LibraryKind
	if h.KindCatalog != nil {
		kindList = h.KindCatalog.AllLibraryKinds()
	}

	var ownershipList []shared.OwnershipStatus
	if h.KindCatalog != nil {
		ownershipList = h.OwnershipStatuses()
	}
	ownByKind := make(map[string]shared.OwnershipStatus, len(ownershipList))
	for _, st := range ownershipList {
		ownByKind[st.Kind] = st
	}

	// Index configured services and tokens.
	var svcRows []ServiceFacts
	if h.Host != nil {
		svcRows = h.Host.ServiceRows()
	}
	var tokenStatus map[string]tokens.TokenStatus
	if h.Tokens != nil {
		tokenStatus = h.Tokens.Status()
	}

	// Index local import store counts.
	localCounts := h.localImportCounts()

	// Index mail archive counts by service id (fail-open).
	var mailByService map[string]int
	if h.Mail != nil {
		if st, err := h.Mail.Status(); err == nil {
			mailByService = st.ByService
		}
	}

	// Index recent denied agent accesses by library kind.
	deniedByKind := h.recentDeniedLibraryKinds()

	// Persisted gap preferences and user-reported support gaps.
	gapStates := map[string]shared.CoverageGapState{}
	var lastCheckIn *time.Time
	if h.Coverage != nil {
		gapStates = h.Coverage.ListGapStates()
		if ts, ok := h.Coverage.LastCheckIn(); ok {
			t := ts.UTC()
			lastCheckIn = &t
		}
	}

	maturity := connectors.MaturityByService()
	localStoreIDs := connectors.LocalImportStoreIDs()
	kindSummaries := make([]shared.KindCoverageSummary, 0, len(kindList))
	serviceSummaries := make([]shared.ServiceCoverageSummary, 0, len(svcRows))
	gaps := make([]shared.CoverageGap, 0, 32)
	activeServiceIDs := map[string]bool{}
	configuredByID := make(map[string]ServiceFacts, len(svcRows))
	configuredConns := map[string]bool{}

	// 1. Kinds: capture, freshness, grant, and ownership gaps.
	for _, k := range kindList {
		permKey := k.PermType
		if permKey == "" {
			permKey = k.ID
		}
		own := ownByKind[k.ID]
		sourceNames := make([]string, 0, len(own.UnderManagement))
		for _, src := range own.UnderManagement {
			label := src.Name
			if label == "" {
				label = src.ServiceID
			}
			if label != "" {
				sourceNames = append(sourceNames, label)
			}
		}
		readable := h.ownerGrantLevel(permKey)
		capturing := len(own.UnderManagement) > 0
		_, isUDK := h.udkSchemaForKind(k.ID)

		ks := shared.KindCoverageSummary{
			ID:               k.ID,
			Label:            k.Label,
			Builtin:          kinds.BuiltinKindByID(k.ID) != nil,
			UserDefined:      isUDK,
			Confirmed:        own.Confirmed,
			ConfirmedAt:      own.ConfirmedAt,
			Note:             own.Note,
			AgentAccess:      readable,
			SourceCount:      len(own.UnderManagement),
			Capturing:        capturing,
			Sources:          sourceNames,
			UnusedRouteCount: len(own.UnusedRoutes),
		}

		// Empty / uncaptured kind.
		if !capturing {
			action := defaultKindCaptureAction(k, own.UnusedRoutes)
			gaps = append(gaps, shared.CoverageGap{
				ID:         shared.CoverageGapID(shared.CoverageGapCapture, "", k.ID, "", "empty"),
				Signature:  "capture|" + shared.NormalizeCoverageToken(k.ID) + "|empty",
				Category:   shared.CoverageGapCapture,
				Priority:   shared.CoveragePriorityP3,
				Source:     shared.CoverageSourceLiveState,
				Title:      "No sources capturing " + k.Label,
				Summary:    k.EmptyMsg,
				Kind:       k.ID,
				KindLabel:  k.Label,
				Status:     shared.CoverageStatusOpen,
				Action:     action,
				DetectedAt: now,
			})
		}

		// Stale or missing copy freshness.
		if own.Freshness != nil && own.Freshness.Stale+own.Freshness.Missing > 0 {
			gaps = append(gaps, shared.CoverageGap{
				ID:        shared.CoverageGapID(shared.CoverageGapCapture, "", k.ID, "", "freshness"),
				Signature: "capture|" + shared.NormalizeCoverageToken(k.ID) + "|freshness",
				Category:  shared.CoverageGapCapture,
				Priority:  shared.CoveragePriorityP2,
				Source:    shared.CoverageSourceLiveState,
				Title:     fmt.Sprintf("Stale or missing copies for %s", k.Label),
				Summary:   fmt.Sprintf("%d stale, %d missing across %d tracked copies", own.Freshness.Stale, own.Freshness.Missing, own.Freshness.Total),
				Kind:      k.ID,
				KindLabel: k.Label,
				Status:    shared.CoverageStatusOpen,
				Action: &shared.OwnershipAction{
					Kind:   "sync",
					Target: k.ID,
					Label:  "Check " + k.Label + " freshness",
				},
				DetectedAt: now,
			})
		}

		// Captured data that agents cannot read, or recent agent denials.
		grantGapEmitted := false
		if capturing && !h.kindReadable(permKey) {
			gaps = append(gaps, shared.CoverageGap{
				ID:        shared.CoverageGapID(shared.CoverageGapGrant, "", k.ID, "", "disabled"),
				Signature: "grant|" + shared.NormalizeCoverageToken(k.ID) + "|disabled",
				Category:  shared.CoverageGapGrant,
				Priority:  shared.CoveragePriorityP3,
				Source:    shared.CoverageSourceLiveState,
				Title:     fmt.Sprintf("Agent access to %s is off", k.Label),
				Summary:   fmt.Sprintf("%d source(s) under management, but the agent data grant is off", len(own.UnderManagement)),
				Kind:      k.ID,
				KindLabel: k.Label,
				Status:    shared.CoverageStatusOpen,
				Action: &shared.OwnershipAction{
					Kind:   "grants",
					Target: permKey,
					Label:  "Enable " + k.Label + " data grant",
				},
				DetectedAt: now,
			})
			grantGapEmitted = true
		}
		if !grantGapEmitted && deniedByKind[k.ID] > 0 {
			gaps = append(gaps, shared.CoverageGap{
				ID:        shared.CoverageGapID(shared.CoverageGapGrant, "", k.ID, "", "denied"),
				Signature: "grant|" + shared.NormalizeCoverageToken(k.ID) + "|denied",
				Category:  shared.CoverageGapGrant,
				Priority:  shared.CoveragePriorityP2,
				Source:    shared.CoverageSourceLiveState,
				Title:     fmt.Sprintf("Agents were denied access to %s", k.Label),
				Summary:   fmt.Sprintf("%d denied access attempt(s) in the last 24h", deniedByKind[k.ID]),
				Kind:      k.ID,
				KindLabel: k.Label,
				Status:    shared.CoverageStatusOpen,
				Action: &shared.OwnershipAction{
					Kind:   "grants",
					Target: permKey,
					Label:  "Review " + k.Label + " data grant",
				},
				DetectedAt: now,
			})
		}

		// Unconfirmed ownership.
		if !own.Confirmed {
			summary := fmt.Sprintf("%d source(s) active — confirm whether Aegis captures all your %s", len(own.UnderManagement), k.Label)
			if !capturing {
				summary = fmt.Sprintf("No sources active and completeness for %s is not confirmed", k.Label)
			}
			gaps = append(gaps, shared.CoverageGap{
				ID:        shared.CoverageGapID(shared.CoverageGapOwnership, "", k.ID, "", "unconfirmed"),
				Signature: "ownership|" + shared.NormalizeCoverageToken(k.ID) + "|unconfirmed",
				Category:  shared.CoverageGapOwnership,
				Priority:  shared.CoveragePriorityP3,
				Source:    shared.CoverageSourceLiveState,
				Title:     fmt.Sprintf("%s completeness not confirmed", capitalizeFirst(k.Label)),
				Summary:   summary,
				Kind:      k.ID,
				KindLabel: k.Label,
				Status:    shared.CoverageStatusOpen,
				Action: &shared.OwnershipAction{
					Kind:   "confirm",
					Target: k.ID,
					Label:  "Review " + k.Label + " completeness",
				},
				DetectedAt: now,
			})
		}

		kindSummaries = append(kindSummaries, ks)
	}

	// 2. Configured services: auth, scope, empty-store, mail-archive, and
	// connected-service maturity gaps (unsupported kinds and missing fields).
	for _, svc := range svcRows {
		configuredByID[svc.ID] = svc
		blocked := strings.EqualFold(svc.Action, "block")
		if !blocked && svc.Connection != "" {
			connID := h.Host.ConnectionIDForService(svc.ID)
			if connID == "" {
				connID = svc.Connection
			}
			configuredConns[connID] = true
		}
		svcName := h.coverageServiceName(svc.ID, svc.Name)
		m, hasMat := maturity[svc.ID]
		isLocal := localStoreIDs[svc.ID]

		connID := svc.ID
		if h.Host != nil {
			if cid := h.Host.ConnectionIDForService(svc.ID); cid != "" {
				connID = cid
			}
		} else if svc.Connection != "" {
			connID = svc.Connection
		}

		var tokSt tokens.TokenStatus
		hasTok := false
		if tokenStatus != nil {
			tokSt, hasTok = tokenStatus[connID]
		}

		status := flowServiceStatus(svc, tokSt)
		connected := status == FlowStatusConnected
		active := false
		if !blocked {
			switch status {
			case FlowStatusConnected:
				active = true
			case FlowStatusConfigured:
				active = svc.Endpoint != "" || isLocal
			}
		}
		if active {
			activeServiceIDs[svc.ID] = true
		}

		kindsProvided := h.providedKindIDsForService(svc.ID)
		var unsupportedKinds []string
		var missingFields []string
		gapCountForSvc := 0

		if !blocked {
			// Auth / expired / missing scopes.
			if status == FlowStatusNeedsAuth {
				gaps = append(gaps, shared.CoverageGap{
					ID:          shared.CoverageGapID(shared.CoverageGapSetup, svc.ID, "", "", "auth"),
					Signature:   "setup|" + shared.NormalizeCoverageToken(svc.ID) + "|needs-auth",
					Category:    shared.CoverageGapSetup,
					Priority:    shared.CoveragePriorityP2,
					Source:      shared.CoverageSourceLiveState,
					Title:       svcName + " needs authentication",
					Summary:     "Configured in Aegis, but no OAuth token is stored for this connection",
					Service:     svc.ID,
					ServiceName: svcName,
					Status:      shared.CoverageStatusOpen,
					Action: &shared.OwnershipAction{
						Kind:   shared.OwnershipActionConnect,
						Target: svc.ID,
						Label:  "Connect " + svcName,
					},
					DetectedAt: now,
				})
				gapCountForSvc++
			} else if status == FlowStatusExpired {
				gaps = append(gaps, shared.CoverageGap{
					ID:          shared.CoverageGapID(shared.CoverageGapSetup, svc.ID, "", "", "expired"),
					Signature:   "setup|" + shared.NormalizeCoverageToken(svc.ID) + "|expired",
					Category:    shared.CoverageGapSetup,
					Priority:    shared.CoveragePriorityP2,
					Source:      shared.CoverageSourceLiveState,
					Title:       svcName + " token expired",
					Summary:     "Re-authorize so Aegis can keep capturing your data",
					Service:     svc.ID,
					ServiceName: svcName,
					Status:      shared.CoverageStatusOpen,
					Action: &shared.OwnershipAction{
						Kind:   shared.OwnershipActionConnect,
						Target: svc.ID,
						Label:  "Re-authorize " + svcName,
					},
					DetectedAt: now,
				})
				gapCountForSvc++
			} else if hasTok && !tokSt.Expired && h.Host != nil {
				if missingScopes := h.Host.MissingOAuthScopes(svc.ID); len(missingScopes) > 0 {
					gaps = append(gaps, shared.CoverageGap{
						ID:          shared.CoverageGapID(shared.CoverageGapSetup, svc.ID, "", "", "scopes"),
						Signature:   "setup|" + shared.NormalizeCoverageToken(svc.ID) + "|missing-scopes",
						Category:    shared.CoverageGapSetup,
						Priority:    shared.CoveragePriorityP2,
						Source:      shared.CoverageSourceLiveState,
						Title:       svcName + " is missing OAuth scopes",
						Summary:     "Missing required scopes: " + strings.Join(missingScopes, ", "),
						Service:     svc.ID,
						ServiceName: svcName,
						Status:      shared.CoverageStatusOpen,
						Action: &shared.OwnershipAction{
							Kind:   shared.OwnershipActionConnect,
							Target: svc.ID,
							Label:  "Grant missing scopes for " + svcName,
						},
						DetectedAt: now,
					})
					gapCountForSvc++
				}
			}

			// Empty local import store.
			if isLocal {
				lc := localCounts[svc.ID]
				if lc.enabled && lc.total == 0 {
					action := declaredStartAction(m, svc.ID, "Import "+svcName)
					gaps = append(gaps, shared.CoverageGap{
						ID:          shared.CoverageGapID(shared.CoverageGapCapture, svc.ID, "", "", "empty-store"),
						Signature:   "capture|" + shared.NormalizeCoverageToken(svc.ID) + "|empty-store",
						Category:    shared.CoverageGapCapture,
						Priority:    shared.CoveragePriorityP3,
						Source:      shared.CoverageSourceLiveState,
						Title:       svcName + " import store is empty",
						Summary:     "Configured and ready, with zero rows imported so far",
						Service:     svc.ID,
						ServiceName: svcName,
						Status:      shared.CoverageStatusOpen,
						Action:      &action,
						DetectedAt:  now,
					})
					gapCountForSvc++
				}
			}

			// Active mail ingest source with 0 archived messages (registry-driven,
			// zero provider or kind literals).
			if active && mailByService != nil && !isLocal {
				if _, isMailIngest := h.MailIngests[svc.ID]; isMailIngest && mailByService[svc.ID] == 0 {
					mailKind := primarySupportedKind(m)
					gaps = append(gaps, shared.CoverageGap{
						ID:          shared.CoverageGapID(shared.CoverageGapCapture, svc.ID, mailKind, "", "archive-empty"),
						Signature:   "capture|" + shared.NormalizeCoverageToken(svc.ID) + "|archive-empty",
						Category:    shared.CoverageGapCapture,
						Priority:    shared.CoveragePriorityP3,
						Source:      shared.CoverageSourceLiveState,
						Title:       svcName + " has no messages in the local archive",
						Summary:     "Connected as a mail source, but zero messages have been archived yet",
						Service:     svc.ID,
						ServiceName: svcName,
						Kind:        mailKind,
						Status:      shared.CoverageStatusOpen,
						Action: &shared.OwnershipAction{
							Kind:   "sync",
							Target: svc.ID,
							Label:  "Sync " + svcName + " into archive",
						},
						DetectedAt: now,
					})
					gapCountForSvc++
				}
			}

			// Connected-service maturity gaps (only for active/connected services).
			if active && hasMat {
				for _, dt := range m.Kinds {
					if !dt.Supported && !dt.SkipCoverage {
						unsupportedKinds = append(unsupportedKinds, dt.Name)
						workItem := connectorKindWorkItem(svc.ID, svcName, m.Transport, dt, shared.CoverageWorkStatusProposed)
						gaps = append(gaps, shared.CoverageGap{
							ID:          shared.CoverageGapID(shared.CoverageGapConnector, svc.ID, dt.Name, "", ""),
							Signature:   workItem.Signature,
							Category:    shared.CoverageGapConnector,
							Priority:    shared.CoveragePriorityP2,
							Source:      shared.CoverageSourceMaturityCatalog,
							Title:       workItem.Title,
							Summary:     connectorGapSummary(svcName, dt),
							Service:     svc.ID,
							ServiceName: svcName,
							Kind:        workItem.Kind,
							KindLabel:   dt.Name,
							Status:      shared.CoverageStatusOpen,
							WorkItem:    &workItem,
							DetectedAt:  now,
						})
						gapCountForSvc++
						continue
					}
					if dt.Supported && len(dt.Fields) > 0 {
						targetKind := dt.LibraryKind
						if targetKind == "" {
							targetKind = dt.Name
						}
						for _, f := range dt.Fields {
							if f.Supported {
								continue
							}
							missingFields = append(missingFields, dt.Name+"."+f.Name)
							workItem := connectorFieldWorkItem(svc.ID, svcName, m.Transport, targetKind, f.Name, shared.CoverageWorkStatusProposed)
							gaps = append(gaps, shared.CoverageGap{
								ID:          shared.CoverageGapID(shared.CoverageGapConnector, svc.ID, targetKind, f.Name, ""),
								Signature:   workItem.Signature,
								Category:    shared.CoverageGapConnector,
								Priority:    shared.CoveragePriorityP2,
								Source:      shared.CoverageSourceMaturityCatalog,
								Title:       workItem.Title,
								Summary:     fmt.Sprintf("%s does not currently populate %s.%s on neutral models", svcName, targetKind, f.Name),
								Service:     svc.ID,
								ServiceName: svcName,
								Kind:        targetKind,
								KindLabel:   targetKind,
								Field:       f.Name,
								Status:      shared.CoverageStatusOpen,
								WorkItem:    &workItem,
								DetectedAt:  now,
							})
							gapCountForSvc++
						}
					}
				}
			}
		}

		transport := ""
		connFamily := svc.Connection
		if hasMat {
			transport = string(m.Transport)
			if connFamily == "" {
				connFamily = m.Connection
			}
		}
		serviceSummaries = append(serviceSummaries, shared.ServiceCoverageSummary{
			ID:               svc.ID,
			Name:             svcName,
			Status:           status,
			Connected:        connected,
			Active:           active,
			Kinds:            kindsProvided,
			UnsupportedKinds: unsupportedKinds,
			MissingFields:    missingFields,
			GapCount:         gapCountForSvc,
			Transport:        transport,
			Connection:       connFamily,
		})
	}

	// 3. Active shared OAuth connections with unconfigured sibling services
	// (setup_gap). Derived strictly from ConnectionMaturityCatalog().Connection
	// and live non-expired tokens — zero provider literals.
	activeOAuthConns := map[string]bool{}
	for connID, st := range tokenStatus {
		if st.HasToken && !st.Expired {
			activeOAuthConns[connID] = true
		}
	}
	// Also include configured connections that have valid tokens.
	for connID := range configuredConns {
		if st, ok := tokenStatus[connID]; ok && st.HasToken && !st.Expired {
			activeOAuthConns[connID] = true
		}
	}
	connIDs := make([]string, 0, len(activeOAuthConns))
	for connID := range activeOAuthConns {
		connIDs = append(connIDs, connID)
	}
	sort.Strings(connIDs)
	for _, connID := range connIDs {
		connName := connID
		if h.Host != nil {
			if name := h.Host.ConnectionName(connID); name != "" {
				connName = name
			}
		}
		for _, m := range connectors.MaturityForConnection(connID) {
			if _, alreadyConfigured := configuredByID[m.Service]; alreadyConfigured {
				continue
			}
			svcName := h.coverageServiceName(m.Service, "")
			action := declaredStartAction(m, m.Service, "Connect "+svcName)
			gaps = append(gaps, shared.CoverageGap{
				ID:          shared.CoverageGapID(shared.CoverageGapSetup, m.Service, "", "", "unconfigured"),
				Signature:   "setup|" + shared.NormalizeCoverageToken(m.Service) + "|unconfigured",
				Category:    shared.CoverageGapSetup,
				Priority:    shared.CoveragePriorityP2,
				Source:      shared.CoverageSourceLiveState,
				Title:       svcName + " is not configured",
				Summary:     fmt.Sprintf("Your %s connection is active, but %s is not configured in Aegis yet", connName, svcName),
				Service:     m.Service,
				ServiceName: svcName,
				Status:      shared.CoverageStatusOpen,
				Action:      &action,
				DetectedAt:  now,
			})
		}
	}

	// 4. Persisted user-reported support gaps from coverage check-ins.
	seenGapIDs := make(map[string]bool, len(gaps))
	for i := range gaps {
		seenGapIDs[gaps[i].ID] = true
	}
	for id, st := range gapStates {
		if seenGapIDs[id] {
			continue
		}
		if st.Source != shared.CoverageSourceUserCheckIn || st.Title == "" {
			continue
		}
		workKind := st.WorkKind
		if workKind == "" {
			workKind = shared.CoverageWorkNewConnector
		}
		sig := shared.CoverageSignature(workKind, st.Service, supportTargetToken(st.Kind, st.KindLabel, id))
		workStatus := shared.CoverageWorkStatusProposed
		if st.Status == shared.CoverageStatusQueued {
			workStatus = shared.CoverageWorkStatusQueued
		} else if st.Status == shared.CoverageStatusTicketed {
			workStatus = shared.CoverageWorkStatusTicketed
		}
		wi := shared.CoverageWorkItem{
			Signature:     sig,
			Title:         shared.ScrubCoverageText(st.Title),
			WorkKind:      workKind,
			Service:       st.Service,
			ServiceName:   shared.ScrubCoverageText(st.ServiceName),
			Kind:          st.Kind,
			KindLabel:     shared.ScrubCoverageText(st.KindLabel),
			Field:         st.Field,
			ProposedScope: shared.ScrubCoverageText(st.ProposedScope),
			Acceptance:    coverageAcceptanceCriteria(workKind, st.ServiceName, st.KindLabel, st.Field),
			Status:        workStatus,
			TicketNumber:  st.TicketNumber,
			TicketURL:     st.TicketURL,
		}
		gaps = append(gaps, shared.CoverageGap{
			ID:           id,
			Signature:    sig,
			Category:     shared.CoverageGapSupport,
			Priority:     shared.CoveragePriorityP1,
			Source:       shared.CoverageSourceUserCheckIn,
			Title:        wi.Title,
			Summary:      shared.ScrubCoverageText(st.Summary),
			Service:      st.Service,
			ServiceName:  wi.ServiceName,
			Kind:         st.Kind,
			KindLabel:    wi.KindLabel,
			Field:        st.Field,
			Status:       shared.CoverageStatusOpen,
			WorkItem:     &wi,
			DetectedAt:   st.UpdatedAt,
			TicketNumber: st.TicketNumber,
			TicketURL:    st.TicketURL,
		})
	}

	// 5. Merge persisted gap preferences (dismissed / wanted / queued / ticketed).
	bySig := map[string]shared.CoverageGapState{}
	for id, st := range gapStates {
		if st.Title != "" || st.Source == shared.CoverageSourceUserCheckIn {
			bySig[shared.CoverageSignature(st.WorkKind, st.Service, supportTargetToken(st.Kind, st.KindLabel, id))] = st
		}
	}
	for i := range gaps {
		st, ok := gapStates[gaps[i].ID]
		if !ok && gaps[i].Signature != "" {
			st, ok = bySig[gaps[i].Signature]
		}
		if !ok {
			continue
		}
		if st.Status != "" && shared.IsValidCoverageGapStatus(st.Status) {
			gaps[i].Status = st.Status
		}
		if st.TicketNumber > 0 {
			gaps[i].TicketNumber = st.TicketNumber
		}
		if st.TicketURL != "" {
			gaps[i].TicketURL = st.TicketURL
		}
		if gaps[i].WorkItem != nil {
			if gaps[i].Status == shared.CoverageStatusQueued {
				gaps[i].WorkItem.Status = shared.CoverageWorkStatusQueued
			} else if gaps[i].Status == shared.CoverageStatusTicketed {
				gaps[i].WorkItem.Status = shared.CoverageWorkStatusTicketed
			}
			if gaps[i].TicketNumber > 0 {
				gaps[i].WorkItem.TicketNumber = gaps[i].TicketNumber
			}
			if gaps[i].TicketURL != "" {
				gaps[i].WorkItem.TicketURL = gaps[i].TicketURL
			}
		}
	}

	sortCoverageGaps(gaps)
	sort.Slice(kindSummaries, func(i, j int) bool {
		if kindSummaries[i].Builtin != kindSummaries[j].Builtin {
			return kindSummaries[i].Builtin
		}
		return strings.ToLower(kindSummaries[i].Label) < strings.ToLower(kindSummaries[j].Label)
	})
	sort.Slice(serviceSummaries, func(i, j int) bool {
		return strings.ToLower(serviceSummaries[i].Name) < strings.ToLower(serviceSummaries[j].Name)
	})

	// Tally per-kind and per-service active gap counts and overall summary.
	kindGapCounts := map[string]int{}
	svcGapCounts := map[string]int{}
	var sum shared.CoverageSummary
	sum.KindsTotal = len(kindSummaries)
	for _, ks := range kindSummaries {
		if ks.Capturing {
			sum.KindsCapturing++
		}
		if ks.Confirmed {
			sum.KindsConfirmed++
		}
	}
	for _, ss := range serviceSummaries {
		if ss.Connected {
			sum.ServicesConnected++
		}
		ss.GapCount = 0
		serviceSummaries[indexServiceSummary(serviceSummaries, ss.ID)].GapCount = 0
	}
	svcSummaryIdx := make(map[string]int, len(serviceSummaries))
	for i, ss := range serviceSummaries {
		svcSummaryIdx[ss.ID] = i
	}

	for _, g := range gaps {
		if g.Status == shared.CoverageStatusDismissed {
			sum.DismissedGaps++
			continue
		}
		if g.Kind != "" {
			kindGapCounts[g.Kind]++
		}
		if g.Service != "" {
			svcGapCounts[g.Service]++
		}
		if shared.IsOperatorActionableCategory(g.Category) {
			sum.OperatorActionableGaps++
		} else if shared.IsCodeWorkCategory(g.Category) {
			sum.CodeWorkGaps++
		}
		switch g.Category {
		case shared.CoverageGapSetup:
			sum.SetupGaps++
		case shared.CoverageGapCapture:
			sum.CaptureGaps++
		case shared.CoverageGapGrant:
			sum.GrantGaps++
		case shared.CoverageGapOwnership:
			sum.OwnershipGaps++
		case shared.CoverageGapConnector:
			sum.ConnectorGaps++
		case shared.CoverageGapSupport:
			sum.SupportGaps++
		}
		if g.WorkItem != nil {
			switch g.Status {
			case shared.CoverageStatusQueued:
				sum.QueuedWorkItems++
			case shared.CoverageStatusTicketed:
				sum.TicketedWorkItems++
			}
		}
	}
	for i := range kindSummaries {
		kindSummaries[i].GapCount = kindGapCounts[kindSummaries[i].ID]
	}
	for svcID, n := range svcGapCounts {
		if idx, ok := svcSummaryIdx[svcID]; ok {
			serviceSummaries[idx].GapCount = n
		}
	}

	needsCheckIn := coverageNeedsCheckIn(now, lastCheckIn, sum)
	return shared.CoverageAssessment{
		GeneratedAt:   now,
		Summary:       sum,
		LastCheckInAt: lastCheckIn,
		NeedsCheckIn:  needsCheckIn,
		Kinds:         kindSummaries,
		Services:      serviceSummaries,
		Gaps:          gaps,
	}
}

func coverageNeedsCheckIn(now time.Time, last *time.Time, sum shared.CoverageSummary) bool {
	if last == nil {
		return true
	}
	if now.Sub(*last) >= coverageCheckInStaleAfter {
		return sum.OwnershipGaps > 0 || sum.CodeWorkGaps > 0 || sum.CaptureGaps > 0
	}
	return false
}

func (h *Handlers) ownerGrantLevel(permKey string) string {
	if h.Host == nil {
		return shared.AccessNone
	}
	level := shared.NormalizeAccess(h.Host.OwnerGrants().Level(permKey))
	if level == "" {
		return shared.AccessNone
	}
	return level
}

func (h *Handlers) kindReadable(permKey string) bool {
	if h.Host == nil {
		return false
	}
	return h.Host.OwnerGrants().AllowsRead(permKey)
}

func (h *Handlers) udkSchemaForKind(id string) (kinds.UserDefinedKindSchema, bool) {
	if h.KindCatalog == nil {
		return kinds.UserDefinedKindSchema{}, false
	}
	return h.KindCatalog.UDKSchemaForKind(id)
}

func (h *Handlers) providedKindIDsForService(serviceID string) []string {
	conn, ok := h.Connectors[serviceID]
	if !ok || conn == nil || h.KindCatalog == nil {
		return nil
	}
	var out []string
	for _, k := range h.KindCatalog.AllLibraryKinds() {
		if h.FlowProvidesKind(conn, k.ID) {
			out = append(out, k.ID)
		}
	}
	sort.Strings(out)
	return out
}

func (h *Handlers) coverageServiceName(id, configuredName string) string {
	if strings.TrimSpace(configuredName) != "" {
		return strings.TrimSpace(configuredName)
	}
	if name, ok := connectors.ServiceName(id); ok {
		return name
	}
	return id
}

type localStoreCount struct {
	enabled bool
	total   int
}

func (h *Handlers) localImportCounts() map[string]localStoreCount {
	out := map[string]localStoreCount{}
	if h.LocalStores == nil {
		return out
	}
	for _, spec := range connectors.LocalImportStoreSpecs() {
		st := h.LocalStores[spec.Stem]
		if st == nil || !st.Enabled() {
			continue
		}
		cnt := localStoreCount{enabled: true}
		adm := ImportStoreAdmin{Spec: spec, Store: st}
		if fn := adm.Admin().Counts; fn != nil {
			for _, n := range fn() {
				cnt.total += n
			}
		}
		out[spec.Service.ID] = cnt
	}
	return out
}

func (h *Handlers) recentDeniedLibraryKinds() map[string]int {
	if h.Metrics == nil {
		return map[string]int{}
	}
	return h.Metrics.DeniedLibraryCounts(coverageDenialWindow)
}

func defaultKindCaptureAction(k kinds.LibraryKind, unused []shared.OwnershipRoute) *shared.OwnershipAction {
	for _, r := range unused {
		if strings.TrimSpace(r.Action.Label) != "" {
			a := r.Action
			if a.Target == "" {
				a.Target = r.ServiceID
			}
			return &a
		}
	}
	return &shared.OwnershipAction{
		Kind:   "review",
		Target: k.ID,
		Label:  "Review sources for " + k.Label,
	}
}

func declaredStartAction(m connectors.ConnectionMaturity, fallbackTarget, fallbackLabel string) shared.OwnershipAction {
	a := m.Start
	if strings.TrimSpace(a.Kind) == "" {
		a.Kind = shared.OwnershipActionConnect
	}
	if strings.TrimSpace(a.Target) == "" {
		a.Target = fallbackTarget
	}
	if strings.TrimSpace(a.Label) == "" {
		a.Label = fallbackLabel
	}
	return a
}

func primarySupportedKind(m connectors.ConnectionMaturity) string {
	for _, dt := range m.Kinds {
		if dt.Supported {
			if dt.LibraryKind != "" {
				return dt.LibraryKind
			}
			return dt.Name
		}
	}
	return ""
}

func connectorKindWorkItem(serviceID, serviceName string, transport connectors.Transport, dt connectors.KindMaturity, status string) shared.CoverageWorkItem {
	workKind := dt.WorkKind
	if !shared.IsValidCoverageWorkKind(workKind) {
		workKind = shared.CoverageWorkConnectorKind
	}
	targetKind := dt.LibraryKind
	if targetKind == "" {
		targetKind = dt.Name
	}
	title := fmt.Sprintf("Add %s support to %s connector", dt.Name, serviceName)
	if workKind == shared.CoverageWorkLocalImport {
		title = fmt.Sprintf("Add %s import support for %s", dt.Name, serviceName)
	}
	return shared.CoverageWorkItem{
		Signature:     shared.CoverageSignature(workKind, serviceID, dt.Name),
		Title:         shared.ScrubCoverageText(title),
		WorkKind:      workKind,
		Service:       serviceID,
		ServiceName:   serviceName,
		Kind:          targetKind,
		KindLabel:     dt.Name,
		Transport:     string(transport),
		ProposedScope: shared.ScrubCoverageText(strings.TrimSpace(dt.Description + ". " + dt.WorkHint)),
		Acceptance:    coverageAcceptanceCriteria(workKind, serviceName, dt.Name, ""),
		Status:        status,
	}
}

func connectorFieldWorkItem(serviceID, serviceName string, transport connectors.Transport, kind, field, status string) shared.CoverageWorkItem {
	title := fmt.Sprintf("Populate %s.%s field on %s connector", kind, field, serviceName)
	return shared.CoverageWorkItem{
		Signature:     shared.CoverageSignature(shared.CoverageWorkConnectorField, serviceID, kind+"."+field),
		Title:         shared.ScrubCoverageText(title),
		WorkKind:      shared.CoverageWorkConnectorField,
		Service:       serviceID,
		ServiceName:   serviceName,
		Kind:          kind,
		KindLabel:     kind,
		Field:         field,
		Transport:     string(transport),
		ProposedScope: shared.ScrubCoverageText(fmt.Sprintf("Map %s on %s into the neutral %s model", field, serviceName, kind)),
		Acceptance:    coverageAcceptanceCriteria(shared.CoverageWorkConnectorField, serviceName, kind, field),
		Status:        status,
	}
}

func connectorGapSummary(serviceName string, dt connectors.KindMaturity) string {
	if dt.Description != "" {
		return fmt.Sprintf("%s offers %s (%s), which Aegis does not capture yet", serviceName, dt.Name, dt.Description)
	}
	return fmt.Sprintf("%s offers %s, which Aegis does not capture yet", serviceName, dt.Name)
}

func coverageAcceptanceCriteria(workKind, serviceName, target, field string) []string {
	switch workKind {
	case shared.CoverageWorkConnectorField:
		return []string{
			fmt.Sprintf("Populate %s on neutral %s items in the connector", field, target),
			"Update the connector's ConnectionMaturityCatalog field coverage declaration",
			"Add unit tests using httptest fixtures and keep coverage at or above the 85% floor",
			"Update connector docs and CHANGELOG.md without citing issue numbers in user-facing copy",
		}
	case shared.CoverageWorkLocalImport:
		return []string{
			fmt.Sprintf("Extend %s import/ingest support for %s without storing canonical media bytes in Aegis", serviceName, target),
			"Update ConnectionMaturityCatalog to mark the capability supported",
			"Add unit tests covering import/parsing and fail-open error handling",
			"Update connector docs and CHANGELOG.md without citing issue numbers in user-facing copy",
		}
	case shared.CoverageWorkNewKind:
		return []string{
			fmt.Sprintf("Define kind-centric capture support for %s with neutral model and declared routes", target),
			"Add unit tests, sample fixtures where applicable, and respect package and literal hygiene boundaries",
			"Update product docs, glossary if a new concept is introduced, and CHANGELOG.md",
		}
	case shared.CoverageWorkNewConnector:
		return []string{
			fmt.Sprintf("Add a named-service or protocol connector for %s under internal/connectors", serviceName),
			"Declare capabilities, ConnectionMaturityCatalog row, and ownership Start action beside the connector",
			"Add httptest unit tests, keep OAuth/secrets inside Aegis, and preserve the 85% coverage floor",
			"Add connector doc under docs/connect/ and update CHANGELOG.md",
		}
	default:
		return []string{
			fmt.Sprintf("Implement %s support on %s connector using the existing neutral model", target, serviceName),
			"Update ConnectionMaturityCatalog so the capability reads as supported",
			"Add mock httptest unit tests, preserve fail-open behavior, and maintain >=85% coverage",
			"Update connector docs and CHANGELOG.md without citing issue numbers in user-facing copy",
		}
	}
}

func supportTargetToken(kind, label, fallbackID string) string {
	if t := shared.NormalizeCoverageToken(kind); t != "" {
		return t
	}
	if t := shared.NormalizeCoverageToken(label); t != "" {
		return t
	}
	parts := strings.Split(fallbackID, ":")
	if len(parts) >= 2 {
		return parts[len(parts)-1]
	}
	return fallbackID
}

func capitalizeFirst(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	r := []rune(s)
	return strings.ToUpper(string(r[0])) + string(r[1:])
}

func sortCoverageGaps(gaps []shared.CoverageGap) {
	statusRank := func(s string) int {
		switch s {
		case shared.CoverageStatusOpen, shared.CoverageStatusWanted, shared.CoverageStatusQueued:
			return 0
		case shared.CoverageStatusTicketed:
			return 1
		case shared.CoverageStatusResolved:
			return 2
		default:
			return 3
		}
	}
	prioRank := func(p string) int {
		switch p {
		case shared.CoveragePriorityP1:
			return 0
		case shared.CoveragePriorityP2:
			return 1
		default:
			return 2
		}
	}
	catRank := func(c string) int {
		switch c {
		case shared.CoverageGapSetup:
			return 0
		case shared.CoverageGapConnector, shared.CoverageGapSupport:
			return 1
		case shared.CoverageGapCapture:
			return 2
		case shared.CoverageGapGrant:
			return 3
		case shared.CoverageGapOwnership:
			return 4
		default:
			return 5
		}
	}
	sort.SliceStable(gaps, func(i, j int) bool {
		si, sj := statusRank(gaps[i].Status), statusRank(gaps[j].Status)
		if si != sj {
			return si < sj
		}
		pi, pj := prioRank(gaps[i].Priority), prioRank(gaps[j].Priority)
		if pi != pj {
			return pi < pj
		}
		ci, cj := catRank(gaps[i].Category), catRank(gaps[j].Category)
		if ci != cj {
			return ci < cj
		}
		return gaps[i].ID < gaps[j].ID
	})
}

func indexServiceSummary(list []shared.ServiceCoverageSummary, id string) int {
	for i := range list {
		if list[i].ID == id {
			return i
		}
	}
	return 0
}
