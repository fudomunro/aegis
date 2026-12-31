package admin

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/shared"
)

// CoverageParser extracts structured coverage opportunities from an operator's
// free-text check-in response. The default implementation is deterministic and
// local (declaredRegistryParser); an instance may inject a custom parser (for
// example an opt-in tailnet LLM/Aperture adapter) without coupling the hub to
// any external model.
type CoverageParser interface {
	Name() string
	Parse(ctx context.Context, response string, data CoverageParseContext) (CoverageParseOutput, error)
}

// CoverageParseContext carries declaration-driven kind, service, and domain
// context into a CoverageParser. Built from registries — never hardcoded
// provider names or built-in kind IDs.
type CoverageParseContext struct {
	Kinds    []CoverageKindDecl
	Services []CoverageServiceDecl
	Domains  []CoverageDomainDecl
}

// CoverageKindDecl describes one registered library kind for check-in parsing.
type CoverageKindDecl struct {
	ID           string
	Label        string
	Aliases      []string
	Capturing    bool
	UnusedRoutes []shared.OwnershipRoute
}

// CoverageServiceDecl describes one catalog or configured service for parsing.
type CoverageServiceDecl struct {
	ID               string
	Name             string
	Aliases          []string
	Connected        bool
	Configured       bool
	Active           bool
	Action           shared.OwnershipAction
	SupportedKinds   []string
	UnsupportedKinds []connectors.KindMaturity
}

// CoverageDomainDecl is one provider-neutral personal-data domain that Aegis
// may not yet have a built-in kind for.
type CoverageDomainDecl struct {
	ID       string
	Label    string
	Aliases  []string
	WorkKind string
	Scope    string
}

// CoverageParseOutput is the structured result of parsing a free-text check-in.
type CoverageParseOutput struct {
	AffirmativeComplete bool
	CaptureNow          []shared.CoverageGap
	CodeOpportunities   []shared.CoverageGap
	UnmatchedMentions   []string
}

type declaredRegistryParser struct{}

func (declaredRegistryParser) Name() string {
	return shared.CoverageParserDeclaredRegistry
}

// defaultCoverageDomains returns provider-neutral personal-data domains that
// frequently surface in "what data is missing?" check-ins. None collide with
// built-in library kind IDs.
func defaultCoverageDomains() []CoverageDomainDecl {
	return []CoverageDomainDecl{
		{
			ID:       "notes",
			Label:    "notes",
			Aliases:  []string{"note", "notes", "notebook", "vault", "memos"},
			WorkKind: shared.CoverageWorkLocalImport,
			Scope:    "Add a local import or connector source for personal notes",
		},
		{
			ID:       "tasks",
			Label:    "tasks",
			Aliases:  []string{"task", "tasks", "todo", "todos", "to-do", "to-dos", "reminders", "checklist"},
			WorkKind: shared.CoverageWorkNewKind,
			Scope:    "Add tasks and reminders capture support",
		},
		{
			ID:       "bookmarks",
			Label:    "bookmarks",
			Aliases:  []string{"bookmark", "bookmarks", "reading list", "read later", "saved links"},
			WorkKind: shared.CoverageWorkNewKind,
			Scope:    "Add bookmarks and reading-list capture support",
		},
		{
			ID:       "reading-highlights",
			Label:    "reading highlights",
			Aliases:  []string{"highlight", "highlights", "ebooks", "ebook", "books", "annotations", "clippings"},
			WorkKind: shared.CoverageWorkLocalImport,
			Scope:    "Add books and reading-highlights import support",
		},
		{
			ID:       "podcasts",
			Label:    "podcasts",
			Aliases:  []string{"podcast", "podcasts", "episodes"},
			WorkKind: shared.CoverageWorkNewKind,
			Scope:    "Add podcast subscriptions and saved episodes support",
		},
		{
			ID:       "health",
			Label:    "health data",
			Aliases:  []string{"health", "fitness", "workouts", "workout", "sleep", "steps", "biometrics"},
			WorkKind: shared.CoverageWorkLocalImport,
			Scope:    "Add health and fitness data import support",
		},
		{
			ID:       "files",
			Label:    "files",
			Aliases:  []string{"files", "file storage", "cloud drive", "cloud storage"},
			WorkKind: shared.CoverageWorkNewConnector,
			Scope:    "Add cloud or local file storage connector support",
		},
		{
			ID:       "code",
			Label:    "code repositories",
			Aliases:  []string{"repos", "repositories", "repository", "commits", "pull requests"},
			WorkKind: shared.CoverageWorkNewConnector,
			Scope:    "Add code repository and source-hosting capture support",
		},
		{
			ID:       "investments",
			Label:    "investments",
			Aliases:  []string{"investments", "investment", "brokerage", "portfolio", "holdings"},
			WorkKind: shared.CoverageWorkNewKind,
			Scope:    "Add investment and holdings capture support",
		},
	}
}

var (
	checkInClauseSplitRe = regexp.MustCompile(`(?i)(?:\.(?:\s+|$)|[\n;!?,]+|\band\b|\balso\b|\bplus\b)`)
	affirmativeOnlyRe   = regexp.MustCompile(`(?i)^(?:yes|yep|yeah|yup|all good|looks good|complete|confirmed|all captured|everything is captured|everything captured|i'm good|im good|all set|that's everything|thats everything)(?:\b[\s\w]*)$`)
	negationOrMissingRe  = regexp.MustCompile(`(?i)\b(?:no|nope|nah|not|missing|miss|except|but|without|need|want|lack|lacks|lacking|absent)\b`)
)

func (declaredRegistryParser) Parse(_ context.Context, response string, data CoverageParseContext) (CoverageParseOutput, error) {
	trimmed := strings.TrimSpace(response)
	if trimmed == "" {
		return CoverageParseOutput{}, nil
	}
	// Scrub personal identifiers (emails, tokens, local paths) BEFORE splitting
	// into clauses so dots inside emails or paths never fabricate bogus clauses.
	scrubbedResponse := shared.ScrubCoverageText(trimmed)
	lower := strings.ToLower(scrubbedResponse)

	// Plain affirmation without negation or specifics.
	if affirmativeOnlyRe.MatchString(lower) && !negationOrMissingRe.MatchString(lower) {
		return CoverageParseOutput{AffirmativeComplete: true}, nil
	}

	// Build service & kind lookup tables from declarations.
	services := append([]CoverageServiceDecl(nil), data.Services...)
	// Sort services longest-name-first so multi-word service names match cleanly.
	sort.SliceStable(services, func(i, j int) bool {
		return len(services[i].Name) > len(services[j].Name)
	})

	kindsDecl := append([]CoverageKindDecl(nil), data.Kinds...)
	sort.SliceStable(kindsDecl, func(i, j int) bool {
		return len(kindsDecl[i].Label) > len(kindsDecl[j].Label)
	})

	domains := append([]CoverageDomainDecl(nil), data.Domains...)
	sort.SliceStable(domains, func(i, j int) bool {
		return len(domains[i].Label) > len(domains[j].Label)
	})

	var out CoverageParseOutput
	seenCapture := map[string]bool{}
	seenCode := map[string]bool{}
	seenUnmatched := map[string]bool{}

	addCapture := func(g shared.CoverageGap) {
		if g.ID == "" || seenCapture[g.ID] {
			return
		}
		seenCapture[g.ID] = true
		out.CaptureNow = append(out.CaptureNow, g)
	}
	addCode := func(g shared.CoverageGap) {
		if g.ID == "" || seenCode[g.ID] {
			return
		}
		seenCode[g.ID] = true
		out.CodeOpportunities = append(out.CodeOpportunities, g)
	}

	clauses := splitCheckInClauses(scrubbedResponse)
	for _, clause := range clauses {
		clause = strings.TrimSpace(clause)
		if clause == "" || isContactOrPreambleClause(clause) {
			continue
		}
		cLower := strings.ToLower(clause)

		matchedSvc := findServiceMention(cLower, services)
		matchedKind := findKindMention(cLower, kindsDecl)
		matchedDomain := findDomainMention(cLower, domains)

		// 1. Known Aegis service mentioned in this clause.
		if matchedSvc != nil {
			if matchedSvc.Active || matchedSvc.Connected {
				// Check whether the user asked for a capability this connected
				// service declares as unsupported in its maturity catalog.
				if gap := matchUnsupportedServiceKind(cLower, *matchedSvc, data.Kinds); gap != nil {
					addCode(*gap)
					continue
				}
				// Connected service already captures this data — confirm or sync.
				act := matchedSvc.Action
				if act.Label == "" {
					act = shared.OwnershipAction{
						Kind:   "review",
						Target: matchedSvc.ID,
						Label:  "Review " + matchedSvc.Name,
					}
				}
				addCapture(shared.CoverageGap{
					ID:          shared.CoverageGapID(shared.CoverageGapCapture, matchedSvc.ID, "", "", "mentioned"),
					Signature:   "capture|" + shared.NormalizeCoverageToken(matchedSvc.ID) + "|mentioned",
					Category:    shared.CoverageGapCapture,
					Priority:    shared.CoveragePriorityP1,
					Source:      shared.CoverageSourceUserCheckIn,
					Title:       matchedSvc.Name + " is already connected",
					Summary:     "Connected in Aegis — verify sync or confirm completeness",
					Service:     matchedSvc.ID,
					ServiceName: matchedSvc.Name,
					Status:      shared.CoverageStatusOpen,
					Action:      &act,
				})
				continue
			}

			// Known catalog service NOT connected/imported yet → operator setup CTA!
			act := matchedSvc.Action
			if act.Kind == "" {
				act.Kind = shared.OwnershipActionConnect
			}
			if act.Target == "" {
				act.Target = matchedSvc.ID
			}
			if act.Label == "" {
				act.Label = "Connect " + matchedSvc.Name
			}
			addCapture(shared.CoverageGap{
				ID:          shared.CoverageGapID(shared.CoverageGapSetup, matchedSvc.ID, "", "", "checkin"),
				Signature:   "setup|" + shared.NormalizeCoverageToken(matchedSvc.ID) + "|checkin",
				Category:    shared.CoverageGapSetup,
				Priority:    shared.CoveragePriorityP1,
				Source:      shared.CoverageSourceUserCheckIn,
				Title:       matchedSvc.Name + " can be connected now",
				Summary:     "Aegis already supports " + matchedSvc.Name + " — no code changes needed",
				Service:     matchedSvc.ID,
				ServiceName: matchedSvc.Name,
				Status:      shared.CoverageStatusOpen,
				Action:      &act,
			})
			continue
		}

		// 2. Check if an external/unknown source name is paired with a built-in
		// kind or unrepresented domain (e.g. "WhatsApp chats", "Apple Notes",
		// "Todoist tasks"). Extract the distinct source name first so we don't
		// mistakenly treat "WhatsApp chats" as a generic "connect Gmail" prompt.
		extractedSource := extractResidualSourceName(clause, matchedKind, matchedDomain)

		// 3. Unrepresented personal-data domain (notes, tasks, bookmarks, health, …).
		if matchedDomain != nil {
			// Check if any active/connected service already declares an
			// unsupported kind matching this domain (e.g. podcasts on a
			// connected music service, todos on a connected calendar service).
			if gap := matchDomainOnConnectedService(cLower, *matchedDomain, services); gap != nil {
				addCode(*gap)
				continue
			}
			sourceLabel := extractedSource
			title := fmt.Sprintf("Add %s capture support", matchedDomain.Label)
			workKind := matchedDomain.WorkKind
			scope := matchedDomain.Scope
			svcID := ""
			svcName := ""
			target := matchedDomain.ID
			if sourceLabel != "" {
				svcName = sourceLabel
				svcID = shared.NormalizeCoverageToken(sourceLabel)
				target = matchedDomain.ID
				combinedPhrase := sourceLabel + " " + matchedDomain.Label
				hasAdjacentLabel := containsWordPhrase(cLower, strings.ToLower(combinedPhrase))
				if workKind == shared.CoverageWorkLocalImport {
					if hasAdjacentLabel || strings.Contains(strings.ToLower(sourceLabel), matchedDomain.ID) {
						label := sourceLabel
						if hasAdjacentLabel && !strings.Contains(strings.ToLower(sourceLabel), matchedDomain.ID) {
							label = combinedPhrase
						}
						title = fmt.Sprintf("Add %s import support", label)
					} else {
						title = fmt.Sprintf("Add %s import support (%s)", sourceLabel, matchedDomain.Label)
					}
				} else {
					if hasAdjacentLabel {
						title = fmt.Sprintf("Add %s connector", combinedPhrase)
					} else {
						title = fmt.Sprintf("Add %s support for %s", sourceLabel, matchedDomain.Label)
					}
					workKind = shared.CoverageWorkNewConnector
					scope = fmt.Sprintf("Add capture support for %s (%s)", sourceLabel, matchedDomain.Label)
				}
			}
			wi := shared.CoverageWorkItem{
				Signature:     shared.CoverageSignature(workKind, firstNonEmpty(svcID, "general"), target),
				Title:         shared.ScrubCoverageText(title),
				WorkKind:      workKind,
				Service:       svcID,
				ServiceName:   svcName,
				Kind:          matchedDomain.ID,
				KindLabel:     matchedDomain.Label,
				ProposedScope: shared.ScrubCoverageText(scope),
				Acceptance:    coverageAcceptanceCriteria(workKind, svcName, matchedDomain.Label, ""),
				Status:        shared.CoverageWorkStatusProposed,
			}
			addCode(shared.CoverageGap{
				ID:          shared.CoverageGapID(shared.CoverageGapSupport, svcID, matchedDomain.ID, "", ""),
				Signature:   wi.Signature,
				Category:    shared.CoverageGapSupport,
				Priority:    shared.CoveragePriorityP1,
				Source:      shared.CoverageSourceUserCheckIn,
				Title:       wi.Title,
				Summary:     "Reported missing in coverage check-in — Aegis does not capture this yet",
				Service:     svcID,
				ServiceName: svcName,
				Kind:        matchedDomain.ID,
				KindLabel:   matchedDomain.Label,
				Status:      shared.CoverageStatusOpen,
				WorkItem:    &wi,
			})
			continue
		}

		// 4. Built-in kind mentioned WITHOUT a known Aegis service.
		if matchedKind != nil {
			if extractedSource != "" {
				// User named a specific source not in Aegis's catalog (e.g.
				// "WhatsApp chats") → code/import coverage opportunity!
				svcID := shared.NormalizeCoverageToken(extractedSource)
				title := fmt.Sprintf("Add %s %s import support", extractedSource, matchedKind.Label)
				wi := shared.CoverageWorkItem{
					Signature:     shared.CoverageSignature(shared.CoverageWorkLocalImport, svcID, matchedKind.ID),
					Title:         shared.ScrubCoverageText(title),
					WorkKind:      shared.CoverageWorkLocalImport,
					Service:       svcID,
					ServiceName:   extractedSource,
					Kind:          matchedKind.ID,
					KindLabel:     matchedKind.Label,
					ProposedScope: shared.ScrubCoverageText(fmt.Sprintf("Capture %s from %s into the unified %s dataset", matchedKind.Label, extractedSource, matchedKind.ID)),
					Acceptance:    coverageAcceptanceCriteria(shared.CoverageWorkLocalImport, extractedSource, matchedKind.Label, ""),
					Status:        shared.CoverageWorkStatusProposed,
				}
				addCode(shared.CoverageGap{
					ID:          shared.CoverageGapID(shared.CoverageGapSupport, svcID, matchedKind.ID, "", ""),
					Signature:   wi.Signature,
					Category:    shared.CoverageGapSupport,
					Priority:    shared.CoveragePriorityP1,
					Source:      shared.CoverageSourceUserCheckIn,
					Title:       wi.Title,
					Summary:     fmt.Sprintf("Reported missing in coverage check-in — %s is not yet a source for %s", extractedSource, matchedKind.Label),
					Service:     svcID,
					ServiceName: extractedSource,
					Kind:        matchedKind.ID,
					KindLabel:   matchedKind.Label,
					Status:      shared.CoverageStatusOpen,
					WorkItem:    &wi,
				})
				continue
			}

			// Bare kind name (e.g. "my calendar") without a specific app →
			// Aegis already supports this kind! Offer its declared unused route.
			act := defaultKindCaptureActionForDecl(*matchedKind)
			addCapture(shared.CoverageGap{
				ID:         shared.CoverageGapID(shared.CoverageGapCapture, "", matchedKind.ID, "", "checkin"),
				Signature:  "capture|" + shared.NormalizeCoverageToken(matchedKind.ID) + "|checkin",
				Category:   shared.CoverageGapCapture,
				Priority:   shared.CoveragePriorityP1,
				Source:     shared.CoverageSourceUserCheckIn,
				Title:      fmt.Sprintf("Capture %s in Aegis", matchedKind.Label),
				Summary:    "Aegis already supports " + matchedKind.Label + " — connect or import a source now",
				Kind:       matchedKind.ID,
				KindLabel:  matchedKind.Label,
				Status:     shared.CoverageStatusOpen,
				Action:     act,
			})
			continue
		}

		// 5. Unmatched clause — never silently dropped! Surface both in
		// UnmatchedMentions and as a candidate support_gap work item.
		residual := cleanUnmatchedClause(clause)
		if residual == "" {
			continue
		}
		normResidual := shared.NormalizeCoverageToken(residual)
		if normResidual == "" || seenUnmatched[normResidual] {
			continue
		}
		seenUnmatched[normResidual] = true
		out.UnmatchedMentions = append(out.UnmatchedMentions, residual)

		svcID := normResidual
		title := fmt.Sprintf("Add capture support for %s", residual)
		wi := shared.CoverageWorkItem{
			Signature:     shared.CoverageSignature(shared.CoverageWorkNewConnector, svcID, "support"),
			Title:         shared.ScrubCoverageText(title),
			WorkKind:      shared.CoverageWorkNewConnector,
			Service:       svcID,
			ServiceName:   residual,
			ProposedScope: shared.ScrubCoverageText(fmt.Sprintf("Evaluate connector or local import support for %s", residual)),
			Acceptance:    coverageAcceptanceCriteria(shared.CoverageWorkNewConnector, residual, "data capture", ""),
			Status:        shared.CoverageWorkStatusProposed,
		}
		addCode(shared.CoverageGap{
			ID:          shared.CoverageGapID(shared.CoverageGapSupport, svcID, "", "", ""),
			Signature:   wi.Signature,
			Category:    shared.CoverageGapSupport,
			Priority:    shared.CoveragePriorityP1,
			Source:      shared.CoverageSourceUserCheckIn,
			Title:       wi.Title,
			Summary:     "Reported missing in coverage check-in — candidate new source",
			Service:     svcID,
			ServiceName: residual,
			Status:      shared.CoverageStatusOpen,
			WorkItem:    &wi,
		})
	}

	// If the user said "No, everything is captured" or only had nothing to extract
	// after a clean affirmative response, recognize completeness.
	if len(out.CaptureNow) == 0 && len(out.CodeOpportunities) == 0 && len(out.UnmatchedMentions) == 0 {
		if strings.Contains(lower, "everything is captured") || strings.Contains(lower, "all my data is captured") || strings.Contains(lower, "captured all") {
			out.AffirmativeComplete = true
		}
	}
	return out, nil
}

// buildCoverageParseContext assembles declaration-driven inputs for the parser
// strictly from Aegis registries (never hardcoded providers or kind IDs).
func (h *Handlers) buildCoverageParseContext(assessment shared.CoverageAssessment) CoverageParseContext {
	var ctx CoverageParseContext
	kindCapturing := map[string]bool{}
	unusedByKind := map[string][]shared.OwnershipRoute{}
	for _, own := range assessment.Kinds {
		kindCapturing[own.Kind] = len(own.UnderManagement) > 0
		unusedByKind[own.Kind] = own.UnusedRoutes
	}
	if h.KindCatalog != nil {
		for _, k := range h.KindCatalog.AllLibraryKinds() {
			aliases := append([]string(nil), k.DiscoveryAliases...)
			if k.Label != "" {
				aliases = append(aliases, k.Label)
			}
			if k.ID != "" {
				aliases = append(aliases, k.ID)
			}
			ctx.Kinds = append(ctx.Kinds, CoverageKindDecl{
				ID:           k.ID,
				Label:        k.Label,
				Aliases:      aliases,
				Capturing:    kindCapturing[k.ID],
				UnusedRoutes: unusedByKind[k.ID],
			})
		}
	}

	// Build service declarations from configured services + maturity catalog +
	// local import stores + mail ingest sources + declared service aliases.
	svcMap := map[string]*CoverageServiceDecl{}
	ensureSvc := func(id, name string) *CoverageServiceDecl {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil
		}
		if existing, ok := svcMap[id]; ok {
			if name != "" && existing.Name == "" {
				existing.Name = name
			}
			return existing
		}
		if name == "" {
			if n, ok := connectors.ServiceName(id); ok {
				name = n
			} else {
				name = id
			}
		}
		d := &CoverageServiceDecl{
			ID:     id,
			Name:   name,
			Action: shared.OwnershipAction{Kind: shared.OwnershipActionConnect, Target: id, Label: "Connect " + name},
		}
		svcMap[id] = d
		return d
	}

	// 1. Maturity catalog (every known connector + local store + protocol mail).
	for _, m := range connectors.ConnectionMaturityCatalog() {
		d := ensureSvc(m.Service, "")
		if d == nil {
			continue
		}
		d.Action = declaredStartAction(m, m.Service, "Connect "+d.Name)
		for _, dt := range m.Kinds {
			if dt.Supported {
				d.SupportedKinds = append(d.SupportedKinds, dt.Name)
			} else if !dt.SkipCoverage {
				d.UnsupportedKinds = append(d.UnsupportedKinds, dt)
			}
		}
	}

	// 2. Local import store specs.
	for _, spec := range connectors.LocalImportStoreSpecs() {
		d := ensureSvc(spec.Service.ID, spec.Service.Name)
		if d == nil {
			continue
		}
		if m, ok := connectors.ServiceMaturity(spec.Service.ID); ok {
			d.Action = declaredStartAction(m, spec.Service.ID, "Import "+d.Name)
		} else {
			d.Action = shared.OwnershipAction{
				Kind:   shared.OwnershipActionImport,
				Target: spec.Service.ID,
				Label:  "Import " + d.Name,
			}
		}
	}

	// 3. Mail ingest sources (Takeout + live sources).
	for _, ms := range connectors.MailSources() {
		d := ensureSvc(ms.ServiceID, "")
		if d != nil && ms.Start != nil && strings.TrimSpace(ms.Start.Label) != "" {
			d.Action = *ms.Start
			if d.Action.Target == "" {
				d.Action.Target = ms.ServiceID
			}
		}
	}

	// 4. Declared service title aliases.
	for alias, svcID := range connectors.ServiceTitleAliases() {
		if d := ensureSvc(svcID, ""); d != nil {
			d.Aliases = append(d.Aliases, alias)
		}
	}

	// 5. Configured services & live assessment service statuses.
	svcStatusByID := map[string]shared.ServiceCoverageSummary{}
	for _, ss := range assessment.Services {
		svcStatusByID[ss.ID] = ss
	}
	if h.Host != nil {
		for _, svc := range h.Host.ServiceRows() {
			if strings.EqualFold(svc.Action, "block") {
				continue
			}
			d := ensureSvc(svc.ID, svc.Name)
			if d == nil {
				continue
			}
			if len(svc.Aliases) > 0 {
				d.Aliases = append(d.Aliases, svc.Aliases...)
			}
			if ss, ok := svcStatusByID[svc.ID]; ok {
				d.Configured = true
				d.Connected = ss.Connected
				d.Active = ss.Active
			} else {
				d.Configured = true
				d.Connected = true
				d.Active = true
			}
		}
	}
	// Mark active/connected mail sources (e.g. imported Takeout rows).
	if h.Mail != nil {
		if st, err := h.Mail.Status(); err == nil {
			for svcID, n := range st.ByService {
				if n > 0 {
					if d := ensureSvc(svcID, ""); d != nil {
						d.Active = true
						d.Connected = true
					}
				}
			}
		}
	}
	// Mark imported local stores active.
	for svcID, cnt := range h.localImportCounts() {
		if cnt.total > 0 {
			if d := ensureSvc(svcID, ""); d != nil {
				d.Active = true
				d.Connected = true
			}
		}
	}

	// Populate default display-name alias on every service declaration.
	for _, d := range svcMap {
		if d.Name != "" {
			d.Aliases = append(d.Aliases, d.Name)
		}
		if d.ID != "" {
			d.Aliases = append(d.Aliases, d.ID)
		}
		// Deduplicate aliases.
		d.Aliases = dedupStringsFold(d.Aliases)
		ctx.Services = append(ctx.Services, *d)
	}
	sort.Slice(ctx.Services, func(i, j int) bool { return ctx.Services[i].ID < ctx.Services[j].ID })
	ctx.Domains = defaultCoverageDomains()
	return ctx
}

func findServiceMention(clauseLower string, services []CoverageServiceDecl) *CoverageServiceDecl {
	var best *CoverageServiceDecl
	bestLen := 0
	for i := range services {
		s := &services[i]
		names := append([]string{s.Name}, s.Aliases...)
		for _, name := range names {
			n := strings.ToLower(strings.TrimSpace(name))
			if len(n) < 3 {
				continue
			}
			if containsWordPhrase(clauseLower, n) && len(n) > bestLen {
				best = s
				bestLen = len(n)
			}
		}
	}
	return best
}

func findKindMention(clauseLower string, kindsDecl []CoverageKindDecl) *CoverageKindDecl {
	var best *CoverageKindDecl
	bestLen := 0
	for i := range kindsDecl {
		k := &kindsDecl[i]
		names := append([]string{k.Label, k.ID}, k.Aliases...)
		for _, a := range names {
			n := strings.ToLower(strings.TrimSpace(a))
			if len(n) < 2 {
				continue
			}
			if containsWordPhrase(clauseLower, n) && len(n) > bestLen {
				best = k
				bestLen = len(n)
			}
		}
	}
	return best
}

func findDomainMention(clauseLower string, domains []CoverageDomainDecl) *CoverageDomainDecl {
	var best *CoverageDomainDecl
	bestLen := 0
	for i := range domains {
		d := &domains[i]
		names := append([]string{d.Label, d.ID}, d.Aliases...)
		for _, a := range names {
			n := strings.ToLower(strings.TrimSpace(a))
			if len(n) < 3 {
				continue
			}
			if containsWordPhrase(clauseLower, n) && len(n) > bestLen {
				best = d
				bestLen = len(n)
			}
		}
	}
	return best
}

func matchUnsupportedServiceKind(clauseLower string, svc CoverageServiceDecl, kindsDecl []CoverageKindDecl) *shared.CoverageGap {
	// Check unsupported maturity rows (e.g. "albums", "people", "issues",
	// "shows", "audiobooks", "drafts", "groups", "todos", "accounts").
	for _, dt := range svc.UnsupportedKinds {
		if len(dt.Name) < 3 {
			continue
		}
		nameLower := strings.ToLower(dt.Name)
		descLower := strings.ToLower(dt.Description)
		matched := containsWordPhrase(clauseLower, nameLower) ||
			(descLower != "" && domainKeywordOverlap(clauseLower, descLower))
		// Also handle domain aliases that point to this unsupported kind
		// (e.g. "podcasts" matching Description "Podcasts and episodes" or
		// "tasks" matching "VTODO tasks").
		if !matched {
			matched = domainAliasMatchesDescription(clauseLower, descLower)
		}
		if !matched {
			continue
		}
		svcName := svc.Name
		if svcName == "" {
			svcName = svc.ID
		}
		wi := connectorKindWorkItem(svc.ID, svcName, "", dt, shared.CoverageWorkStatusProposed)
		if wi.Transport == "" {
			if m, ok := connectors.ServiceMaturity(svc.ID); ok {
				wi.Transport = string(m.Transport)
			}
		}
		return &shared.CoverageGap{
			ID:          shared.CoverageGapID(shared.CoverageGapConnector, svc.ID, dt.Name, "", "checkin"),
			Signature:   wi.Signature,
			Category:    shared.CoverageGapConnector,
			Priority:    shared.CoveragePriorityP1,
			Source:      shared.CoverageSourceUserCheckIn,
			Title:       wi.Title,
			Summary:     connectorGapSummary(svcName, dt) + " (requested in coverage check-in)",
			Service:     svc.ID,
			ServiceName: svcName,
			Kind:        wi.Kind,
			KindLabel:   dt.Name,
			Status:      shared.CoverageStatusOpen,
			WorkItem:    &wi,
		}
	}
	// Also check missing fields when the user explicitly names a field (e.g. "handles").
	_ = kindsDecl
	return nil
}

func matchDomainOnConnectedService(clauseLower string, dom CoverageDomainDecl, services []CoverageServiceDecl) *shared.CoverageGap {
	// Only match when the clause itself names a connected service OR has no
	// distinct external source name and exactly one connected service exposes
	// an unsupported kind for this domain (e.g. "podcasts" on a connected music
	// service, "tasks" on a connected CalDAV service).
	for _, svc := range services {
		if !svc.Active && !svc.Connected {
			continue
		}
		if findServiceMention(clauseLower, []CoverageServiceDecl{svc}) == nil {
			continue
		}
		if gap := matchUnsupportedServiceKind(clauseLower+" "+strings.Join(dom.Aliases, " "), svc, nil); gap != nil {
			return gap
		}
	}
	return nil
}

func domainAliasMatchesDescription(clauseLower, descLower string) bool {
	clauseLower = strings.ToLower(clauseLower)
	descLower = strings.ToLower(descLower)
	if descLower == "" {
		return false
	}
	// Match each multi-word or meaningful token in descLower against clauseLower.
	for _, tok := range strings.FieldsFunc(descLower, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len(tok) < 4 || isStopWord(tok) {
			continue
		}
		if containsWordPhrase(clauseLower, tok) {
			return true
		}
	}
	return false
}

func domainKeywordOverlap(clauseLower, descLower string) bool {
	clauseLower = strings.ToLower(clauseLower)
	descLower = strings.ToLower(descLower)
	if clauseLower == "" || descLower == "" {
		return false
	}
	for _, tok := range strings.FieldsFunc(clauseLower, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len(tok) < 4 || isStopWord(tok) {
			continue
		}
		if containsWordPhrase(descLower, tok) {
			return true
		}
	}
	return false
}

func defaultKindCaptureActionForDecl(k CoverageKindDecl) *shared.OwnershipAction {
	return defaultKindCaptureAction(k.Label, k.ID, k.UnusedRoutes)
}

func extractResidualSourceName(clause string, matchedKind *CoverageKindDecl, matchedDomain *CoverageDomainDecl) string {
	stripped := clause
	if matchedKind != nil {
		for _, a := range append([]string{matchedKind.Label, matchedKind.ID}, matchedKind.Aliases...) {
			stripped = removeWordPhraseFold(stripped, a)
		}
	}
	if matchedDomain != nil {
		for _, a := range append([]string{matchedDomain.Label, matchedDomain.ID}, matchedDomain.Aliases...) {
			stripped = removeWordPhraseFold(stripped, a)
		}
	}
	return cleanResidualTokens(stripped)
}

func cleanUnmatchedClause(clause string) string {
	return cleanResidualTokens(clause)
}

func cleanResidualTokens(raw string) string {
	// Preserve original casing of non-boilerplate tokens while stripping filler words.
	scrubbed := shared.ScrubCoverageText(raw)
	scrubbed = strings.NewReplacer(",", " ", ".", " ", ";", " ", ":", " ", "!", " ", "?", " ").Replace(scrubbed)
	words := strings.Fields(scrubbed)
	out := make([]string, 0, len(words))
	for _, w := range words {
		low := strings.ToLower(strings.Trim(w, "\"'()[]{}"))
		if low == "" || isStopWord(low) {
			continue
		}
		out = append(out, strings.Trim(w, "\"'()[]{}"))
	}
	if len(out) == 0 {
		return ""
	}
	if len(out) > 5 {
		out = out[:5]
	}
	return shared.ScrubCoverageText(strings.Join(out, " "))
}

func removeWordPhraseFold(text, phrase string) string {
	phrase = strings.TrimSpace(phrase)
	if len(phrase) < 2 {
		return text
	}
	pat := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(phrase) + `\b`)
	return pat.ReplaceAllString(text, " ")
}

func splitCheckInClauses(text string) []string {
	raw := checkInClauseSplitRe.Split(text, -1)
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		s = strings.TrimSpace(s)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func containsWordPhrase(haystackLower, phraseLower string) bool {
	if haystackLower == "" || phraseLower == "" {
		return false
	}
	idx := 0
	for {
		pos := strings.Index(haystackLower[idx:], phraseLower)
		if pos < 0 {
			return false
		}
		start := idx + pos
		end := start + len(phraseLower)
		leftOK := start == 0 || !isWordChar(rune(haystackLower[start-1]))
		rightOK := end == len(haystackLower) || !isWordChar(rune(haystackLower[end]))
		if leftOK && rightOK {
			return true
		}
		idx = start + 1
	}
}

func isWordChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

var stopWords = map[string]bool{
	"a": true, "an": true, "the": true, "my": true, "our": true, "mine": true, "your": true,
	"i": true, "we": true, "you": true, "me": true, "us": true,
	"is": true, "are": true, "was": true, "were": true, "be": true, "been": true,
	"have": true, "has": true, "had": true, "do": true, "does": true, "did": true,
	"not": true, "no": true, "yes": true, "nope": true, "nah": true,
	"and": true, "or": true, "but": true, "so": true, "if": true, "then": true,
	"in": true, "on": true, "at": true, "to": true, "for": true, "from": true, "of": true, "with": true, "without": true,
	"missing": true, "miss": true, "need": true, "needs": true, "want": true, "wants": true,
	"add": true, "added": true, "include": true, "included": true, "still": true, "also": true,
	"some": true, "all": true, "any": true, "every": true, "everything": true, "nothing": true,
	"data": true, "stuff": true, "things": true, "thing": true, "yet": true, "please": true,
	"captured": true, "capture": true, "capturing": true, "captures": true,
	"dont": true, "don't": true, "doesn't": true, "doesn’t": true, "you're": true, "youre": true,
	"that": true, "this": true, "those": true, "these": true, "it": true, "its": true, "it's": true,
	"aegis": true, "get": true, "got": true, "see": true, "put": true, "into": true,
}

func isStopWord(w string) bool {
	return stopWords[w]
}

func isContactOrPreambleClause(clause string) bool {
	low := strings.ToLower(strings.TrimSpace(clause))
	if low == "" {
		return true
	}
	if strings.Contains(low, "user@example.com") || strings.Contains(low, "contact me") || strings.Contains(low, "email me") || strings.Contains(low, "reach me") {
		return true
	}
	return false
}

func dedupStringsFold(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		k := strings.ToLower(strings.TrimSpace(s))
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, strings.TrimSpace(s))
	}
	return out
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}

func defaultCoverageDomainOptions() []shared.CoverageOption {
	domains := defaultCoverageDomains()
	out := make([]shared.CoverageOption, 0, len(domains))
	for _, d := range domains {
		out = append(out, shared.CoverageOption{
			ID:          d.ID,
			Label:       d.Label,
			Description: d.Scope,
		})
	}
	return out
}

type structuredMissingResolution struct {
	Matched    shared.CoverageMatchedItem
	CaptureNow []shared.CoverageGap
	CodeOpps   []shared.CoverageGap
}

// resolveStructuredMissingItem deterministically matches one structured user
// missing-data entry against declared library kinds, connectors, and domains.
// No external LLM is required.
func resolveStructuredMissingItem(item shared.CoverageMissingItem, data CoverageParseContext) structuredMissingResolution {
	item.DataKind = strings.TrimSpace(item.DataKind)
	item.DataLabel = strings.TrimSpace(item.DataLabel)
	item.SourceName = strings.TrimSpace(item.SourceName)
	item.AccessMethod = shared.NormalizeCoverageAccessMethod(item.AccessMethod)
	item.LocationHint = strings.TrimSpace(item.LocationHint)

	// Resolve declared kind or domain label from registries.
	var matchedKind *CoverageKindDecl
	var matchedDomain *CoverageDomainDecl
	var kindLabel string
	for i := range data.Kinds {
		if data.Kinds[i].ID != "" && strings.EqualFold(data.Kinds[i].ID, item.DataKind) {
			matchedKind = &data.Kinds[i]
			kindLabel = matchedKind.Label
			break
		}
	}
	if matchedKind == nil && item.DataKind != "" && !strings.EqualFold(item.DataKind, "other") {
		for i := range data.Domains {
			if strings.EqualFold(data.Domains[i].ID, item.DataKind) {
				matchedDomain = &data.Domains[i]
				kindLabel = matchedDomain.Label
				break
			}
		}
	}
	if kindLabel == "" {
		if item.DataLabel != "" {
			kindLabel = item.DataLabel
		} else if item.SourceName == "" {
			kindLabel = "personal data"
		}
	}

	// Match source name against known Aegis connectors/local import stores/mail sources.
	matchedSvc := findExactOrMentionedService(item.SourceName, data.Services)
	accessLabel := shared.CoverageAccessMethodLabel(item.AccessMethod)
	scrubbedSource := shared.ScrubCoverageText(item.SourceName)
	scrubbedKindLabel := shared.ScrubCoverageText(kindLabel)
	scrubbedHint := shared.ScrubCoverageText(item.LocationHint)

	if matchedSvc != nil {
		// Check whether the connected service declares the requested kind unsupported.
		if gap := matchExplicitKindOnService(item.DataKind, item.DataLabel, matchedKind, *matchedSvc, data.Kinds); gap != nil {
			gap.AccessMethod = item.AccessMethod
			gap.LocationHint = scrubbedHint
			if scrubbedHint != "" && gap.WorkItem != nil {
				gap.Summary = shared.ScrubCoverageText(gap.Summary + " (" + scrubbedHint + ")")
				gap.WorkItem.ProposedScope = shared.ScrubCoverageText(gap.WorkItem.ProposedScope + " Access details: " + scrubbedHint)
			}
			return structuredMissingResolution{
				Matched: shared.CoverageMatchedItem{
					Item:        item,
					Disposition: shared.CoverageDispositionNeedsSupport,
					Summary:     gap.Summary,
					GapIDs:      []string{gap.ID},
					ServiceID:   matchedSvc.ID,
					ServiceName: matchedSvc.Name,
				},
				CodeOpps: []shared.CoverageGap{*gap},
			}
		}

		// If the user asked for a specific data kind on a known service that does
		// not declare support for that kind (e.g. podcasts on a music service),
		// record it as a structured support gap rather than claiming it is captured.
		if kindLabel != "" && len(matchedSvc.SupportedKinds) > 0 && !serviceSupportsRequestedKind(*matchedSvc, item.DataKind, kindLabel) {
			workKind := workKindForMissingItem(item.AccessMethod, matchedDomain, matchedKind)
			transport := transportForAccessMethod(item.AccessMethod)
			title := shared.ScrubCoverageText(fmt.Sprintf("Add %s support for %s", matchedSvc.Name, kindLabel))
			summary := shared.ScrubCoverageText(fmt.Sprintf("%s does not yet capture %s — %s", matchedSvc.Name, kindLabel, accessLabel))
			scopeText := shared.ScrubCoverageText(fmt.Sprintf("Capture %s from %s (%s).", kindLabel, matchedSvc.Name, strings.ToLower(accessLabel)))
			if scrubbedHint != "" {
				summary = shared.ScrubCoverageText(summary + " (" + scrubbedHint + ")")
				scopeText = shared.ScrubCoverageText(scopeText + " Details: " + scrubbedHint)
			}
			wi := shared.CoverageWorkItem{
				Signature:     shared.CoverageSignature(workKind, matchedSvc.ID, firstNonEmpty(item.DataKind, kindLabel)),
				Title:         title,
				WorkKind:      workKind,
				Service:       matchedSvc.ID,
				ServiceName:   matchedSvc.Name,
				Kind:          firstNonEmpty(item.DataKind, ""),
				KindLabel:     kindLabel,
				Transport:     transport,
				ProposedScope: scopeText,
				Acceptance:    coverageAcceptanceCriteria(workKind, matchedSvc.Name, kindLabel, ""),
				Status:        shared.CoverageWorkStatusProposed,
			}
			gapID := shared.CoverageGapID(shared.CoverageGapSupport, matchedSvc.ID, firstNonEmpty(item.DataKind, kindLabel), "", "")
			codeGap := shared.CoverageGap{
				ID:           gapID,
				Signature:    wi.Signature,
				Category:     shared.CoverageGapSupport,
				Priority:     shared.CoveragePriorityP1,
				Source:       shared.CoverageSourceUserCheckIn,
				Title:        title,
				Summary:      summary,
				Service:      matchedSvc.ID,
				ServiceName:  matchedSvc.Name,
				Kind:         wi.Kind,
				KindLabel:    kindLabel,
				Status:       shared.CoverageStatusOpen,
				AccessMethod: item.AccessMethod,
				LocationHint: scrubbedHint,
				WorkItem:     &wi,
			}
			return structuredMissingResolution{
				Matched: shared.CoverageMatchedItem{
					Item:        item,
					Disposition: shared.CoverageDispositionNeedsSupport,
					Summary:     summary,
					GapIDs:      []string{codeGap.ID},
					ServiceID:   matchedSvc.ID,
					ServiceName: matchedSvc.Name,
				},
				CodeOpps: []shared.CoverageGap{codeGap},
			}
		}

		act := matchedSvc.Action
		if act.Kind == "" {
			act = shared.OwnershipAction{
				Kind:   shared.OwnershipActionConnect,
				Target: matchedSvc.ID,
				Label:  "Connect " + matchedSvc.Name,
			}
		}
		var capGap shared.CoverageGap
		var summary string
		if matchedSvc.Active || matchedSvc.Connected {
			summary = fmt.Sprintf("Aegis already connects to or imports %s — check its sync or import status", matchedSvc.Name)
			capGap = shared.CoverageGap{
				ID:          shared.CoverageGapID(shared.CoverageGapCapture, matchedSvc.ID, "", "", "mentioned"),
				Signature:   "capture|" + shared.NormalizeCoverageToken(matchedSvc.ID) + "|mentioned",
				Category:    shared.CoverageGapCapture,
				Priority:    shared.CoveragePriorityP1,
				Source:      shared.CoverageSourceUserCheckIn,
				Title:       matchedSvc.Name + " is already in Aegis",
				Summary:     summary,
				Service:     matchedSvc.ID,
				ServiceName: matchedSvc.Name,
				Kind:        firstNonEmpty(item.DataKind, ""),
				KindLabel:   scrubbedKindLabel,
				Status:      shared.CoverageStatusOpen,
				Action:      &act,
			}
		} else {
			summary = fmt.Sprintf("Aegis already supports %s — you can set it up right now", matchedSvc.Name)
			capGap = shared.CoverageGap{
				ID:          shared.CoverageGapID(shared.CoverageGapSetup, matchedSvc.ID, "", "", "checkin"),
				Signature:   "setup|" + shared.NormalizeCoverageToken(matchedSvc.ID) + "|checkin",
				Category:    shared.CoverageGapSetup,
				Priority:    shared.CoveragePriorityP1,
				Source:      shared.CoverageSourceUserCheckIn,
				Title:       matchedSvc.Name + " can be connected now",
				Summary:     summary,
				Service:     matchedSvc.ID,
				ServiceName: matchedSvc.Name,
				Kind:        firstNonEmpty(item.DataKind, ""),
				KindLabel:   scrubbedKindLabel,
				Status:      shared.CoverageStatusOpen,
				Action:      &act,
			}
		}
		return structuredMissingResolution{
			Matched: shared.CoverageMatchedItem{
				Item:        item,
				Disposition: shared.CoverageDispositionCaptureNow,
				Summary:     summary,
				GapIDs:      []string{capGap.ID},
				ServiceID:   matchedSvc.ID,
				ServiceName: matchedSvc.Name,
				Action:      &act,
			},
			CaptureNow: []shared.CoverageGap{capGap},
		}
	}

	// No known Aegis service matched SourceName. Check if an existing library kind
	// or connected service already covers part of this request.
	var res structuredMissingResolution
	if matchedDomain != nil {
		if gap := matchDomainOnConnectedService(strings.ToLower(item.SourceName+" "+matchedDomain.Label), *matchedDomain, data.Services); gap != nil {
			gap.AccessMethod = item.AccessMethod
			gap.LocationHint = scrubbedHint
			res.CodeOpps = append(res.CodeOpps, *gap)
			res.Matched = shared.CoverageMatchedItem{
				Item:        item,
				Disposition: shared.CoverageDispositionNeedsSupport,
				Summary:     gap.Summary,
				GapIDs:      []string{gap.ID},
				ServiceID:   gap.Service,
				ServiceName: gap.ServiceName,
			}
			return res
		}
	}

	// Existing library kind with no specific new source -> Aegis already supports this kind!
	if matchedKind != nil && item.SourceName == "" {
		act := defaultKindCaptureActionForDecl(*matchedKind)
		capGap := shared.CoverageGap{
			ID:         shared.CoverageGapID(shared.CoverageGapCapture, "", matchedKind.ID, "", "checkin"),
			Signature:  "capture|" + shared.NormalizeCoverageToken(matchedKind.ID) + "|checkin",
			Category:   shared.CoverageGapCapture,
			Priority:   shared.CoveragePriorityP1,
			Source:     shared.CoverageSourceUserCheckIn,
			Title:      fmt.Sprintf("Capture %s in Aegis", matchedKind.Label),
			Summary:    "Aegis already supports " + matchedKind.Label + " — connect or import a source now",
			Kind:       matchedKind.ID,
			KindLabel:  matchedKind.Label,
			Status:     shared.CoverageStatusOpen,
			Action:     act,
		}
		return structuredMissingResolution{
			Matched: shared.CoverageMatchedItem{
				Item:        item,
				Disposition: shared.CoverageDispositionCaptureNow,
				Summary:     capGap.Summary,
				GapIDs:      []string{capGap.ID},
				Action:      act,
			},
			CaptureNow: []shared.CoverageGap{capGap},
		}
	}

	// Otherwise, record a structured support-gap proposal capturing where the data
	// lives and how it can be accessed or exported.
	svcID := shared.NormalizeCoverageToken(scrubbedSource)
	if svcID == "" && matchedDomain != nil {
		svcID = matchedDomain.ID
	}
	targetToken := item.DataKind
	if targetToken == "" || strings.EqualFold(targetToken, "other") {
		targetToken = firstNonEmpty(scrubbedKindLabel, "support")
	}
	targetToken = shared.NormalizeCoverageToken(targetToken)
	if targetToken == "" {
		targetToken = "support"
	}

	workKind := workKindForMissingItem(item.AccessMethod, matchedDomain, matchedKind)
	transport := transportForAccessMethod(item.AccessMethod)

	var title, summary, scopeText string
	switch {
	case scrubbedSource != "" && scrubbedKindLabel != "":
		if workKind == shared.CoverageWorkLocalImport {
			title = fmt.Sprintf("Add %s import support for %s", scrubbedSource, scrubbedKindLabel)
		} else {
			title = fmt.Sprintf("Add %s support for %s", scrubbedSource, scrubbedKindLabel)
		}
		summary = fmt.Sprintf("%s (%s) — %s", scrubbedSource, scrubbedKindLabel, accessLabel)
		scopeText = fmt.Sprintf("Capture %s from %s (%s).", scrubbedKindLabel, scrubbedSource, strings.ToLower(accessLabel))
	case scrubbedSource != "":
		title = fmt.Sprintf("Add capture support for %s", scrubbedSource)
		summary = fmt.Sprintf("%s — %s", scrubbedSource, accessLabel)
		scopeText = fmt.Sprintf("Capture personal data from %s (%s).", scrubbedSource, strings.ToLower(accessLabel))
	default:
		label := firstNonEmpty(scrubbedKindLabel, "missing data")
		title = fmt.Sprintf("Add %s capture support", label)
		summary = fmt.Sprintf("%s — %s", label, accessLabel)
		scopeText = fmt.Sprintf("Add %s capture support (%s).", label, strings.ToLower(accessLabel))
	}
	if scrubbedHint != "" {
		summary = summary + " (" + scrubbedHint + ")"
		scopeText = scopeText + " Details: " + scrubbedHint
	}

	targetKindID := ""
	targetKindLabel := scrubbedKindLabel
	if matchedKind != nil {
		targetKindID = matchedKind.ID
		if targetKindLabel == "" {
			targetKindLabel = matchedKind.Label
		}
	} else if matchedDomain != nil {
		targetKindID = matchedDomain.ID
		if targetKindLabel == "" {
			targetKindLabel = matchedDomain.Label
		}
	} else if !strings.EqualFold(item.DataKind, "other") {
		targetKindID = item.DataKind
	}

	wi := shared.CoverageWorkItem{
		Signature:     shared.CoverageSignature(workKind, firstNonEmpty(svcID, "general"), targetToken),
		Title:         shared.ScrubCoverageText(title),
		WorkKind:      workKind,
		Service:       svcID,
		ServiceName:   scrubbedSource,
		Kind:          targetKindID,
		KindLabel:     targetKindLabel,
		Transport:     transport,
		ProposedScope: shared.ScrubCoverageText(scopeText),
		Acceptance:    coverageAcceptanceCriteria(workKind, scrubbedSource, firstNonEmpty(targetKindLabel, scrubbedSource), ""),
		Status:        shared.CoverageWorkStatusProposed,
	}

	gapID := shared.CoverageGapID(shared.CoverageGapSupport, svcID, targetKindID, "", "")
	if gapID == "" || gapID == "support-gap" {
		gapID = shared.CoverageGapID(shared.CoverageGapSupport, svcID, targetToken, "", "")
	}

	codeGap := shared.CoverageGap{
		ID:           gapID,
		Signature:    wi.Signature,
		Category:     shared.CoverageGapSupport,
		Priority:     shared.CoveragePriorityP1,
		Source:       shared.CoverageSourceUserCheckIn,
		Title:        wi.Title,
		Summary:      shared.ScrubCoverageText(summary),
		Service:      svcID,
		ServiceName:  scrubbedSource,
		Kind:         targetKindID,
		KindLabel:    targetKindLabel,
		Status:       shared.CoverageStatusOpen,
		AccessMethod: item.AccessMethod,
		LocationHint: scrubbedHint,
		WorkItem:     &wi,
	}

	res.CodeOpps = append(res.CodeOpps, codeGap)
	res.Matched = shared.CoverageMatchedItem{
		Item:        item,
		Disposition: shared.CoverageDispositionNeedsSupport,
		Summary:     codeGap.Summary,
		GapIDs:      []string{codeGap.ID},
		ServiceID:   svcID,
		ServiceName: scrubbedSource,
	}

	// If the user named a source for an existing Aegis library kind, also surface
	// a ready-to-use capture route for that kind so they can see immediate options.
	if matchedKind != nil && len(matchedKind.UnusedRoutes) > 0 {
		act := defaultKindCaptureActionForDecl(*matchedKind)
		res.Matched.Action = act
	}
	return res
}

func findExactOrMentionedService(sourceName string, services []CoverageServiceDecl) *CoverageServiceDecl {
	low := strings.ToLower(strings.TrimSpace(sourceName))
	if low == "" {
		return nil
	}
	for i := range services {
		s := &services[i]
		if strings.EqualFold(s.ID, sourceName) || strings.EqualFold(s.Name, sourceName) {
			return s
		}
		for _, alias := range s.Aliases {
			if strings.EqualFold(alias, sourceName) {
				return s
			}
		}
	}
	return findServiceMention(low, services)
}

func matchExplicitKindOnService(dataKind, dataLabel string, matchedKind *CoverageKindDecl, svc CoverageServiceDecl, allKinds []CoverageKindDecl) *shared.CoverageGap {
	if dataKind == "" || strings.EqualFold(dataKind, "other") && strings.TrimSpace(dataLabel) == "" {
		return nil
	}
	targetID := strings.ToLower(strings.TrimSpace(dataKind))
	targetLabel := strings.ToLower(strings.TrimSpace(dataLabel))
	if matchedKind != nil {
		targetLabel = strings.ToLower(matchedKind.Label)
	}
	for _, dt := range svc.UnsupportedKinds {
		dtName := strings.ToLower(strings.TrimSpace(dt.Name))
		dtLib := strings.ToLower(strings.TrimSpace(dt.LibraryKind))
		if (dtLib != "" && (dtLib == targetID || dtLib == targetLabel)) ||
			(dtName != "" && (dtName == targetID || dtName == targetLabel)) ||
			(targetLabel != "" && containsWordPhrase(dtName, targetLabel)) ||
			(targetID != "" && containsWordPhrase(dtName, targetID)) {
			workItem := connectorKindWorkItem(svc.ID, svc.Name, "", dt, shared.CoverageWorkStatusProposed)
			gap := shared.CoverageGap{
				ID:          shared.CoverageGapID(shared.CoverageGapConnector, svc.ID, dt.Name, "", ""),
				Signature:   workItem.Signature,
				Category:    shared.CoverageGapConnector,
				Priority:    shared.CoveragePriorityP2,
				Source:      shared.CoverageSourceUserCheckIn,
				Title:       workItem.Title,
				Summary:     connectorGapSummary(svc.Name, dt),
				Service:     svc.ID,
				ServiceName: svc.Name,
				Kind:        firstNonEmpty(dt.LibraryKind, dt.Name),
				KindLabel:   dt.Name,
				Status:      shared.CoverageStatusOpen,
				WorkItem:    &workItem,
			}
			return &gap
		}
	}
	_ = allKinds
	return nil
}

func workKindForMissingItem(accessMethod string, domain *CoverageDomainDecl, kind *CoverageKindDecl) string {
	switch accessMethod {
	case shared.CoverageAccessOAuthAPI, shared.CoverageAccessProtocol:
		return shared.CoverageWorkNewConnector
	case shared.CoverageAccessExportFile, shared.CoverageAccessLocalFiles, shared.CoverageAccessManual:
		return shared.CoverageWorkLocalImport
	}
	if domain != nil && domain.WorkKind != "" {
		return domain.WorkKind
	}
	if kind != nil {
		return shared.CoverageWorkLocalImport
	}
	return shared.CoverageWorkNewConnector
}

func transportForAccessMethod(accessMethod string) string {
	switch accessMethod {
	case shared.CoverageAccessOAuthAPI:
		return "api"
	case shared.CoverageAccessProtocol:
		return "protocol"
	case shared.CoverageAccessExportFile, shared.CoverageAccessLocalFiles, shared.CoverageAccessManual:
		return "export/archive"
	default:
		return ""
	}
}

func serviceSupportsRequestedKind(svc CoverageServiceDecl, dataKind, kindLabel string) bool {
	kLow := strings.ToLower(strings.TrimSpace(dataKind))
	lLow := strings.ToLower(strings.TrimSpace(kindLabel))
	for _, sk := range svc.SupportedKinds {
		sLow := strings.ToLower(strings.TrimSpace(sk))
		if sLow == "" {
			continue
		}
		if sLow == kLow || sLow == lLow || containsWordPhrase(sLow, lLow) || containsWordPhrase(sLow, kLow) {
			return true
		}
	}
	return false
}
