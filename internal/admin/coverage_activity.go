package admin

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/core/mail"
	"github.com/fudomunro/aegis/internal/core/tokens"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
	"github.com/fudomunro/aegis/internal/syncjobs"
)

const (
	dailyActivityLiveTTL   = 2 * time.Minute
	dailyActivityLocalTTL  = 15 * time.Second
	dailyActivityLiveLimit = 3500 * time.Millisecond
	dailyActivityLocalLim  = 2 * time.Second
	dailyActivityMaxGaps   = 12
)

// DailyActivity computes a concise, prioritized summary of recently modified
// data over windowRaw ("12h", "24h", "48h", "72h", "7d"; default "24h").
// Active creation (such as newly added items, documents, or sent correspondence)
// is prioritized ahead of passively generated streams (such as locations visited
// or media played). Fail-open throughout.
func (h *Handlers) DailyActivity(ctx context.Context, windowRaw string, allowLive, forceRefresh bool) (shared.DailyActivitySummary, error) {
	windowDur, windowLabel, err := shared.ParseActivityWindow(windowRaw)
	if err != nil {
		return shared.DailyActivitySummary{}, err
	}
	if h == nil {
		now := time.Now().UTC()
		return emptyDailyActivity(now, windowDur, windowLabel), nil
	}
	now := time.Now().UTC()
	if !forceRefresh {
		if cached, ok := h.readDailyActivityCache(windowLabel, now, allowLive); ok {
			return *cached, nil
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	summary := h.buildDailyActivity(ctx, now, windowDur, windowLabel, allowLive)
	h.writeDailyActivityCache(windowLabel, now, allowLive, summary)
	return summary, nil
}

// cachedOrLocalDailyActivity returns a warm cached live summary for the default
// 24h window when fresh, otherwise computes a fast local-only summary so
// GET /v1/admin/coverage stays immediate while still embedding a concise daily
// view.
func (h *Handlers) cachedOrLocalDailyActivity(now time.Time) *shared.DailyActivitySummary {
	if h == nil {
		return nil
	}
	if cached, ok := h.readDailyActivityCache("24h", now, false); ok {
		return cached
	}
	summary := h.buildDailyActivity(context.Background(), now, 24*time.Hour, "24h", false)
	h.writeDailyActivityCache("24h", now, false, summary)
	return &summary
}

func (h *Handlers) readDailyActivityCache(windowLabel string, now time.Time, requireLive bool) (*shared.DailyActivitySummary, bool) {
	if h == nil {
		return nil, false
	}
	h.activityMu.Lock()
	defer h.activityMu.Unlock()
	if h.activityCache == nil {
		return nil, false
	}
	ent, ok := h.activityCache[windowLabel]
	if !ok || ent.summary == nil || now.After(ent.expiresAt) {
		return nil, false
	}
	if requireLive && !ent.allowLive {
		return nil, false
	}
	cp := *ent.summary
	return &cp, true
}

func (h *Handlers) writeDailyActivityCache(windowLabel string, now time.Time, allowLive bool, summary shared.DailyActivitySummary) {
	if h == nil {
		return
	}
	ttl := dailyActivityLocalTTL
	if allowLive {
		ttl = dailyActivityLiveTTL
	}
	cp := summary
	h.activityMu.Lock()
	defer h.activityMu.Unlock()
	if h.activityCache == nil {
		h.activityCache = map[string]cachedDailyActivityEntry{}
	}
	h.activityCache[windowLabel] = cachedDailyActivityEntry{
		summary:   &cp,
		allowLive: allowLive,
		expiresAt: now.Add(ttl),
	}
}

func emptyDailyActivity(now time.Time, windowDur time.Duration, windowLabel string) shared.DailyActivitySummary {
	now = now.UTC()
	return shared.DailyActivitySummary{
		Window:         windowLabel,
		Since:          now.Add(-windowDur),
		Until:          now,
		GeneratedAt:    now,
		Headline:       "No data changes observed across connected sources.",
		ActiveCreation: []shared.DailyActivityGroup{},
		Passive:        []shared.DailyActivityGroup{},
		KnownGaps:      []shared.DailyActivityGap{},
	}
}

func (h *Handlers) buildDailyActivity(ctx context.Context, now time.Time, windowDur time.Duration, windowLabel string, allowLive bool) shared.DailyActivitySummary {
	now = now.UTC()
	// Small forward tolerance avoids dropping fresh writes due to minor clock
	// skew while strictly excluding corrupt future dates (e.g. year 2038).
	since := now.Add(-windowDur)
	until := now.Add(5 * time.Minute)

	timeout := dailyActivityLocalLim
	if allowLive {
		timeout = dailyActivityLiveLimit
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	kindMeta := map[string]kinds.LibraryKind{}
	if h.KindCatalog != nil {
		for _, k := range h.KindCatalog.AllLibraryKinds() {
			kindMeta[k.ID] = k
		}
	}

	groupsByKind := map[string]*shared.DailyActivityGroup{}
	sourcesChecked := 0
	var liveFailures []kinds.ActivitySourceFailure

	// 1. Fan out registered library kinds implementing RecentActivityExtractor.
	checkedKinds := map[string]bool{}
	if h.KindCatalog != nil && len(kindMeta) > 0 {
		type kindCall struct {
			def kinds.LibraryKind
			ext kinds.RecentActivityExtractor
		}
		var calls []kindCall
		for _, def := range h.KindCatalog.AllLibraryKinds() {
			regKind, ok := h.KindCatalog.RegistryKind(def.ID)
			if !ok || regKind == nil {
				continue
			}
			if ext, ok := regKind.(kinds.RecentActivityExtractor); ok {
				calls = append(calls, kindCall{def: def, ext: ext})
			}
		}
		results := make([]kinds.ActivityFetchResult, len(calls))
		var wg sync.WaitGroup
		for i, c := range calls {
			i, c := i, c
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					_ = recover()
				}()
				results[i] = c.ext.RecentActivity(runCtx, since, until, kinds.ActivityFetchOptions{
					AllowLive:  allowLive,
					MaxSamples: shared.MaxDailyActivityItemsPerGroup,
				})
			}()
		}
		wg.Wait()
		for i, c := range calls {
			checkedKinds[c.def.ID] = true
			res := results[i]
			sourcesChecked += res.SourcesOK
			liveFailures = append(liveFailures, res.SourcesFailed...)
			if res.Group.TotalCount > 0 {
				g := res.Group
				if g.Kind == "" {
					g.Kind = c.def.ID
				}
				if g.KindLabel == "" {
					g.KindLabel = activityKindLabel(c.def)
				}
				if g.ActivityClass == "" {
					g.ActivityClass = activityKindClass(c.def)
				}
				groupsByKind[g.Kind] = &g
			}
		}
	}

	// 2. Local import stores (SQL time-window queries, no network calls).
	for _, spec := range connectors.LocalImportStoreSpecs() {
		store := h.LocalStores[spec.Stem]
		if store == nil || !store.Enabled() {
			continue
		}
		rap, ok := store.(connectors.RecentActivityProvider)
		if !ok {
			continue
		}
		srcChecked := false
		func() {
			defer func() { _ = recover() }()
			for _, res := range rap.RecentActivity(since, until) {
				if !srcChecked {
					sourcesChecked++
					srcChecked = true
				}
				if res.TotalCount <= 0 || strings.TrimSpace(res.Kind) == "" {
					continue
				}
				mergeLocalStoreActivity(groupsByKind, kindMeta, res)
			}
		}()
	}

	// 3. Mail archive fallback when KindCatalog is absent (e.g. isolated admin
	// fixtures); when KindCatalog is wired, the archive's owning kinds already
	// inspected MailArchive above without double-counting.
	if h.Mail != nil && h.Mail.Path() != "" && h.KindCatalog == nil {
		if mk := kinds.MailArchiveLibraryKind(); mk != nil && !checkedKinds[mk.ID] {
			res, err := h.Mail.Search(mail.SearchQuery{
				After:  since.Format(time.RFC3339),
				Before: until.Format(time.RFC3339),
				Limit:  100,
				Sort:   "desc",
			})
			if err == nil {
				sourcesChecked++
				g := activityGroupFromMailSearch(*mk, res.Messages, since, until)
				if g != nil {
					groupsByKind[g.Kind] = g
				}
			}
		}
	}

	// 4. Copy ledger recent modifications (local SQLite, fail-open).
	if h.Copies != nil {
		records := h.Copies.List(copies.Filter{})
		applyCopyLedgerActivity(groupsByKind, kindMeta, records, since, until)
	}

	// 5. Sync operation log & tombstones (local SQLite, fail-open).
	if h.SyncJobs != nil {
		if page, err := h.SyncJobs.ListOperations(syncjobs.SyncOperationFilter{
			Since: since,
			Until: until,
			Limit: 200,
		}); err == nil {
			applySyncOperationActivity(groupsByKind, kindMeta, page.Operations, since, until)
		}
	}
	if h.SyncTombstones != nil && h.SyncTombstones.Enabled() {
		tombstones := h.SyncTombstones.List(syncjobs.TombstoneFilter{Limit: 200})
		applyTombstoneActivity(groupsByKind, kindMeta, tombstones, since, until)
	}

	// 6. Prioritize active creation ahead of passive streams and compute headline + gaps.
	activeCreation, passive, totalModified := partitionDailyActivity(groupsByKind)
	knownGaps := h.dailyActivityKnownGaps(liveFailures)
	headline := buildDailyActivityHeadline(windowLabel, activeCreation, passive, knownGaps, sourcesChecked)

	return shared.DailyActivitySummary{
		Window:         windowLabel,
		Since:          since,
		Until:          until,
		GeneratedAt:    now,
		Headline:       headline,
		ActiveCreation: activeCreation,
		Passive:        passive,
		KnownGaps:      knownGaps,
		TotalModified:  totalModified,
		SourcesChecked: sourcesChecked,
	}
}

func activityKindLabel(def kinds.LibraryKind) string {
	if strings.TrimSpace(def.ActivityLabel) != "" {
		return strings.TrimSpace(def.ActivityLabel)
	}
	if strings.TrimSpace(def.Label) != "" {
		return strings.TrimSpace(def.Label)
	}
	return def.ID
}

func activityKindClass(def kinds.LibraryKind) string {
	cls := shared.NormalizeActivityClass(def.ActivityClass)
	if cls == "" {
		return shared.ActivityClassPassive
	}
	return cls
}

func ensureActivityGroup(groupsByKind map[string]*shared.DailyActivityGroup, kindID string, kindMeta map[string]kinds.LibraryKind) *shared.DailyActivityGroup {
	if g, ok := groupsByKind[kindID]; ok {
		return g
	}
	def := kindMeta[kindID]
	lbl := kindID
	cls := shared.ActivityClassPassive
	if def.ID != "" {
		lbl = activityKindLabel(def)
		cls = activityKindClass(def)
	}
	g := &shared.DailyActivityGroup{
		Kind:          kindID,
		KindLabel:     lbl,
		ActivityClass: cls,
		Sources:       []string{},
		Items:         []shared.DailyActivityItem{},
	}
	groupsByKind[kindID] = g
	return g
}

func appendUniqueSource(sources []string, name string) []string {
	name = strings.TrimSpace(name)
	if name == "" {
		return sources
	}
	for _, s := range sources {
		if strings.EqualFold(s, name) {
			return sources
		}
	}
	sources = append(sources, name)
	sort.Strings(sources)
	return sources
}

func appendBoundedItem(items []shared.DailyActivityItem, item shared.DailyActivityItem) []shared.DailyActivityItem {
	if len(items) >= shared.MaxDailyActivityItemsPerGroup || strings.TrimSpace(item.Label) == "" {
		return items
	}
	item.Label = shared.ScrubCoverageText(item.Label)
	if item.Label == "" {
		return items
	}
	for _, existing := range items {
		if strings.EqualFold(existing.Label, item.Label) && strings.EqualFold(existing.Source, item.Source) {
			return items
		}
	}
	return append(items, item)
}

func mergeLocalStoreActivity(groupsByKind map[string]*shared.DailyActivityGroup, kindMeta map[string]kinds.LibraryKind, res connectors.RecentActivityResult) {
	g := ensureActivityGroup(groupsByKind, res.Kind, kindMeta)
	if g.KindLabel == res.Kind && strings.TrimSpace(res.KindLabel) != "" {
		g.KindLabel = strings.TrimSpace(res.KindLabel)
	}
	if _, ok := kindMeta[res.Kind]; !ok && strings.TrimSpace(res.ActivityClass) != "" {
		if cls := shared.NormalizeActivityClass(res.ActivityClass); cls != "" {
			g.ActivityClass = cls
		}
	}
	// Deduplicate against existing items (e.g. a local import store whose
	// connector already reported the exact same rows under a configured name).
	if len(g.Items) > 0 && len(res.Items) > 0 && allActivityItemsAlreadyPresent(g.Items, res.Items) {
		if res.TotalCount > g.TotalCount && res.TotalCount == len(g.Items) && len(g.Sources) == 1 {
			g.TotalCount = res.TotalCount
			g.AuthoredCount = res.AuthoredCount
			g.ReceivedCount = res.ReceivedCount
		}
		return
	}
	sourceAlreadyPresent := false
	for _, s := range g.Sources {
		if strings.EqualFold(s, res.Source) {
			sourceAlreadyPresent = true
			break
		}
	}
	if sourceAlreadyPresent && g.TotalCount >= res.TotalCount {
		return
	}
	if sourceAlreadyPresent && res.TotalCount > g.TotalCount && len(g.Sources) == 1 {
		g.AuthoredCount = res.AuthoredCount
		g.ReceivedCount = res.ReceivedCount
		g.TotalCount = res.TotalCount
		g.Summary = res.Summary
		g.Items = append([]shared.DailyActivityItem(nil), res.Items...)
		return
	}
	g.AuthoredCount += res.AuthoredCount
	g.ReceivedCount += res.ReceivedCount
	g.TotalCount += res.TotalCount
	if strings.TrimSpace(res.Source) != "" {
		g.Sources = appendUniqueSource(g.Sources, res.Source)
	}
	for _, it := range res.Items {
		g.Items = appendBoundedItem(g.Items, it)
	}
	if g.Summary == "" || !sourceAlreadyPresent {
		if g.AuthoredCount > 0 && g.ReceivedCount > 0 {
			g.Summary = fmt.Sprintf("%d sent, %d received", g.AuthoredCount, g.ReceivedCount)
		} else if res.Summary != "" && g.TotalCount == res.TotalCount {
			g.Summary = res.Summary
		} else {
			g.Summary = shared.FormatActivityCount(g.TotalCount, g.KindLabel, activityVerbForGroup(*g))
		}
	}
}

func allActivityItemsAlreadyPresent(existing, incoming []shared.DailyActivityItem) bool {
	if len(existing) == 0 || len(incoming) == 0 {
		return false
	}
	matched := 0
	for _, inc := range incoming {
		for _, ex := range existing {
			if strings.EqualFold(strings.TrimSpace(ex.Label), strings.TrimSpace(inc.Label)) &&
				strings.TrimSpace(ex.At) == strings.TrimSpace(inc.At) {
				matched++
				break
			}
		}
	}
	return matched == len(incoming)
}

func activityVerbForGroup(g shared.DailyActivityGroup) string {
	switch {
	case g.DeletedCount > 0 && g.TotalCount == g.DeletedCount:
		return "removed"
	case g.AuthoredCount > 0 && g.ActivityClass == shared.ActivityClassCreation:
		return "added or updated"
	case g.ActivityClass == shared.ActivityClassCreation:
		return "updated"
	case g.ActivityClass == shared.ActivityClassPassive:
		return "recorded"
	default:
		return "updated"
	}
}

func activityGroupFromMailSearch(def kinds.LibraryKind, msgs []kinds.Message, since, until time.Time) *shared.DailyActivityGroup {
	g := &shared.DailyActivityGroup{
		Kind:          def.ID,
		KindLabel:     activityKindLabel(def),
		ActivityClass: activityKindClass(def),
		Sources:       []string{},
		Items:         []shared.DailyActivityItem{},
	}
	for _, m := range msgs {
		rawTS := strings.TrimSpace(m.SentAt)
		if rawTS == "" {
			rawTS = strings.TrimSpace(m.ReceivedAt)
		}
		t, ok := parseAdminActivityTime(rawTS)
		if !ok || t.Before(since) || t.After(until) {
			continue
		}
		srcName := kinds.MessageServiceName(m)
		if srcName == "" {
			srcName = "Mail archive"
		}
		outbound := strings.EqualFold(strings.TrimSpace(m.Direction), "outbound")
		g.TotalCount++
		if outbound {
			g.AuthoredCount++
		} else {
			g.ReceivedCount++
		}
		g.Sources = appendUniqueSource(g.Sources, srcName)
		lbl := strings.TrimSpace(m.Subject)
		if lbl == "" && m.From != nil {
			lbl = strings.TrimSpace(m.From.Name)
		}
		if lbl == "" {
			lbl = "Message"
		}
		act := shared.ActivityActionReceived
		if outbound {
			act = shared.ActivityActionSent
		}
		g.Items = appendBoundedItem(g.Items, shared.DailyActivityItem{
			Label:    lbl,
			Source:   srcName,
			At:       rawTS,
			Authored: outbound,
			Action:   act,
		})
	}
		if g.TotalCount == 0 {
			return nil
		}
		switch {
		case g.AuthoredCount > 0 && g.ReceivedCount > 0:
			g.Summary = fmt.Sprintf("%d sent, %d received", g.AuthoredCount, g.ReceivedCount)
		case g.AuthoredCount > 0:
			g.Summary = fmt.Sprintf("%d message%s sent", g.AuthoredCount, pluralWordS(g.AuthoredCount))
		default:
			g.Summary = fmt.Sprintf("%d message%s received", g.ReceivedCount, pluralWordS(g.ReceivedCount))
		}
		return g
	}

	func applyCopyLedgerActivity(groupsByKind map[string]*shared.DailyActivityGroup, kindMeta map[string]kinds.LibraryKind, records []copies.Record, since, until time.Time) {
		for _, rec := range records {
			kindID := strings.TrimSpace(rec.Kind)
			if kindID == "" {
				continue
			}
			rawTS := firstTimestampInWindow([]string{rec.Version.ModifiedAt, rec.LastSyncedAt}, since, until)
			if rawTS == "" && !rec.UpdatedAt.IsZero() && !rec.UpdatedAt.Before(since) && !rec.UpdatedAt.After(until) {
				rawTS = rec.UpdatedAt.UTC().Format(time.RFC3339)
			}
			if rawTS == "" && !rec.CreatedAt.IsZero() && !rec.CreatedAt.Before(since) && !rec.CreatedAt.After(until) {
				rawTS = rec.CreatedAt.UTC().Format(time.RFC3339)
			}
			if rawTS == "" {
				continue
			}
			// If the kind already has live items, avoid appending archive file names
			// (e.g. .mbox/.zip) or mirrored copy names onto a cleaner live item list.
			if existing, ok := groupsByKind[kindID]; ok && existing.TotalCount > 0 {
				if len(existing.Items) > 0 {
					continue
				}
				if name := strings.TrimSpace(rec.Version.Name); name != "" {
					lower := strings.ToLower(name)
					if strings.HasSuffix(lower, ".mbox") || strings.HasSuffix(lower, ".zip") {
						continue
					}
					srcName := ""
					if rec.Service != "" {
						if catName, ok := connectors.ServiceName(rec.Service); ok {
							srcName = catName
						} else {
							srcName = rec.Service
						}
					}
					existing.Items = appendBoundedItem(existing.Items, shared.DailyActivityItem{
						Label:  name,
						Source: srcName,
						At:     rawTS,
						Action: shared.ActivityActionUpdated,
					})
				}
				continue
			}
			g := ensureActivityGroup(groupsByKind, kindID, kindMeta)
			g.AuthoredCount++
			g.TotalCount++
			srcName := strings.TrimSpace(rec.Service)
			if srcName != "" {
				if catName, ok := connectors.ServiceName(srcName); ok {
					srcName = catName
				}
				g.Sources = appendUniqueSource(g.Sources, srcName)
			}
			if name := strings.TrimSpace(rec.Version.Name); name != "" {
				g.Items = appendBoundedItem(g.Items, shared.DailyActivityItem{
					Label:    name,
					Source:   srcName,
					At:       rawTS,
					Authored: true,
					Action:   shared.ActivityActionCreated,
				})
			}
			verb := activityVerbForGroup(*g)
			if g.AuthoredCount > 0 && g.ActivityClass == shared.ActivityClassCreation {
				verb = "added"
			}
			g.Summary = shared.FormatActivityCount(g.TotalCount, g.KindLabel, verb)
		}
	}

func applySyncOperationActivity(groupsByKind map[string]*shared.DailyActivityGroup, kindMeta map[string]kinds.LibraryKind, ops []syncjobs.SyncOperation, since, until time.Time) {
	for _, op := range ops {
		if op.DryRun {
			continue
		}
		ts := op.FinishedAt
		if ts.IsZero() {
			ts = op.StartedAt
		}
		if ts.IsZero() || ts.Before(since) || ts.After(until) {
			continue
		}
		created := op.Counts.Created
		updated := op.Counts.Updated
		deleted := op.Counts.Deleted
		merged := op.Counts.Merged
		renamed := op.Counts.Renamed
		mutations := created + updated + deleted + merged + renamed
		if mutations <= 0 {
			continue
		}
		kindID := strings.TrimSpace(op.Kind)
		if kindID == "" {
			continue
		}
		g := ensureActivityGroup(groupsByKind, kindID, kindMeta)
		srcName := strings.TrimSpace(op.Service)
		if srcName != "" {
			if catName, ok := connectors.ServiceName(srcName); ok {
				srcName = catName
			}
			g.Sources = appendUniqueSource(g.Sources, srcName)
		}
		if deleted > 0 {
			g.DeletedCount += deleted
		}
		// If live providers already reported item counts for this kind, avoid
		// double-counting created/updated items from sync logs; still surface
		// deletions when not already counted.
		if g.TotalCount == 0 || g.TotalCount < g.DeletedCount {
			if g.TotalCount == 0 {
				g.AuthoredCount += created + renamed
				g.UpdatedCount += updated + merged
				g.TotalCount += mutations
				g.Summary = syncOpSummary(created+renamed, updated+merged, deleted)
			} else if g.DeletedCount > g.TotalCount {
				g.TotalCount = g.DeletedCount
			}
		}
	}
}

func applyTombstoneActivity(groupsByKind map[string]*shared.DailyActivityGroup, kindMeta map[string]kinds.LibraryKind, tombstones []shared.SyncTombstone, since, until time.Time) {
	addedPerKind := map[string]int{}
	for _, ts := range tombstones {
		if ts.Status == shared.TombstoneStatusRestored || ts.Status == shared.TombstoneStatusDismissed || ts.Status == shared.TombstoneStatusExpired {
			continue
		}
		deletedAt := ts.DeletedAt
		if deletedAt.IsZero() {
			deletedAt = ts.CreatedAt
		}
		if deletedAt.IsZero() || deletedAt.Before(since) || deletedAt.After(until) {
			continue
		}
		kindID := strings.TrimSpace(ts.Kind)
		if kindID == "" {
			continue
		}
		g := ensureActivityGroup(groupsByKind, kindID, kindMeta)
		addedPerKind[kindID]++
		srcName := strings.TrimSpace(ts.SourceService)
		if srcName != "" {
			if catName, ok := connectors.ServiceName(srcName); ok {
				srcName = catName
			}
			g.Sources = appendUniqueSource(g.Sources, srcName)
		}
		if subj := strings.TrimSpace(ts.Subject); subj != "" {
			g.Items = appendBoundedItem(g.Items, shared.DailyActivityItem{
				Label:  subj,
				Source: srcName,
				At:     deletedAt.UTC().Format(time.RFC3339),
				Action: "deleted",
			})
		}
	}
	for kindID, count := range addedPerKind {
		g := groupsByKind[kindID]
		if g == nil || count <= 0 {
			continue
		}
		if count > g.DeletedCount {
			g.TotalCount += count - g.DeletedCount
			g.DeletedCount = count
		}
		if g.Summary == "" {
			g.Summary = fmt.Sprintf("%d removed", g.DeletedCount)
		} else if !strings.Contains(g.Summary, "removed") && !strings.Contains(g.Summary, "deleted") {
			g.Summary += fmt.Sprintf(", %d removed", g.DeletedCount)
		}
	}
}

func syncOpSummary(created, updated, deleted int) string {
	parts := make([]string, 0, 3)
	if created > 0 {
		parts = append(parts, fmt.Sprintf("%d added", created))
	}
	if updated > 0 {
		parts = append(parts, fmt.Sprintf("%d updated", updated))
	}
	if deleted > 0 {
		parts = append(parts, fmt.Sprintf("%d removed", deleted))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, ", ")
}

func partitionDailyActivity(groupsByKind map[string]*shared.DailyActivityGroup) (activeCreation, passive []shared.DailyActivityGroup, totalModified int) {
	activeCreation = make([]shared.DailyActivityGroup, 0, len(groupsByKind))
	passive = make([]shared.DailyActivityGroup, 0, len(groupsByKind))
	for _, g := range groupsByKind {
		if g == nil || g.TotalCount <= 0 {
			continue
		}
		if strings.TrimSpace(g.Summary) == "" {
			g.Summary = defaultActivityGroupSummary(*g)
		}
		totalModified += g.TotalCount
		cls := shared.NormalizeActivityClass(g.ActivityClass)
		switch cls {
		case shared.ActivityClassCreation:
			activeCreation = append(activeCreation, *g)
		case shared.ActivityClassCorrespondence:
			if g.AuthoredCount > 0 {
				activeCreation = append(activeCreation, *g)
			} else {
				passive = append(passive, *g)
			}
		default:
			passive = append(passive, *g)
		}
	}
	sort.SliceStable(activeCreation, func(i, j int) bool {
		a, b := activeCreation[i], activeCreation[j]
		if (a.AuthoredCount > 0) != (b.AuthoredCount > 0) {
			return a.AuthoredCount > 0
		}
		ra, rb := shared.ActivityClassRank(a.ActivityClass), shared.ActivityClassRank(b.ActivityClass)
		if ra != rb {
			return ra < rb
		}
		if a.AuthoredCount != b.AuthoredCount {
			return a.AuthoredCount > b.AuthoredCount
		}
		if a.TotalCount != b.TotalCount {
			return a.TotalCount > b.TotalCount
		}
		return strings.ToLower(a.KindLabel) < strings.ToLower(b.KindLabel)
	})
	sort.SliceStable(passive, func(i, j int) bool {
		a, b := passive[i], passive[j]
		ra, rb := shared.ActivityClassRank(a.ActivityClass), shared.ActivityClassRank(b.ActivityClass)
		if ra != rb {
			return ra < rb
		}
		if a.TotalCount != b.TotalCount {
			return a.TotalCount > b.TotalCount
		}
		return strings.ToLower(a.KindLabel) < strings.ToLower(b.KindLabel)
	})
	return activeCreation, passive, totalModified
}

func defaultActivityGroupSummary(g shared.DailyActivityGroup) string {
	switch {
	case g.AuthoredCount > 0 && g.ReceivedCount > 0:
		return fmt.Sprintf("%d sent, %d received", g.AuthoredCount, g.ReceivedCount)
	case g.DeletedCount > 0 && g.TotalCount == g.DeletedCount:
		return shared.FormatActivityCount(g.DeletedCount, g.KindLabel, "removed")
	default:
		return shared.FormatActivityCount(g.TotalCount, g.KindLabel, activityVerbForGroup(g))
	}
}

func buildDailyActivityHeadline(windowLabel string, activeCreation, passive []shared.DailyActivityGroup, knownGaps []shared.DailyActivityGap, sourcesChecked int) string {
	winPhrase := activityWindowPhrase(windowLabel)
	activePhrases := make([]string, 0, 3)
	for _, g := range activeCreation {
		if len(activePhrases) >= 3 {
			break
		}
		if s := strings.TrimSpace(g.Summary); s != "" {
			activePhrases = append(activePhrases, s)
		}
	}
	if len(activePhrases) > 0 {
		joined := joinEnglishList(activePhrases)
		if len(activeCreation) > 3 {
			extra := len(activeCreation) - 3
			joined += fmt.Sprintf(" (+%d more)", extra)
		}
		if len(passive) > 0 {
			return fmt.Sprintf("In %s: %s (plus %d passive activity stream%s).", winPhrase, joined, len(passive), pluralWordS(len(passive)))
		}
		return fmt.Sprintf("In %s: %s.", winPhrase, joined)
	}
	if len(passive) > 0 {
		if len(passive) == 1 {
			return fmt.Sprintf("In %s: no new creations detected; %s observed.", winPhrase, passive[0].Summary)
		}
		return fmt.Sprintf("In %s: no new creations detected; %d passive activity streams observed.", winPhrase, len(passive))
	}
	authGapCount := 0
	for _, g := range knownGaps {
		if g.Action != nil && (g.Action.Kind == shared.OwnershipActionConnect || g.Action.Kind == shared.OwnershipActionImport) {
			authGapCount++
		}
	}
	if authGapCount > 0 {
		return fmt.Sprintf("No data changes observed in %s, and %d source%s need attention before their activity can be checked.", winPhrase, authGapCount, pluralWordS(authGapCount))
	}
	if sourcesChecked == 0 {
		return fmt.Sprintf("No active sources were checked in %s.", winPhrase)
	}
	return fmt.Sprintf("No data changes observed in %s across checked sources.", winPhrase)
}

func activityWindowPhrase(windowLabel string) string {
	switch strings.TrimSpace(strings.ToLower(windowLabel)) {
	case "12h":
		return "the last 12 hours"
	case "48h":
		return "the last 48 hours"
	case "72h":
		return "the last 3 days"
	case "7d":
		return "the last 7 days"
	default:
		return "the last 24 hours"
	}
}

func joinEnglishList(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	default:
		return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
	}
}

// dailyActivityKnownGaps collects concise, actionable blind spots affecting
// today's activity summary: unreachable/expired configured sources, empty
// import stores, captured kinds with agent access off, and kinds with no source
// capturing data yet. Strictly declaration-driven — zero hardcoded provider or
// built-in kind names.
func (h *Handlers) dailyActivityKnownGaps(liveFailures []kinds.ActivitySourceFailure) []shared.DailyActivityGap {
	type rankedGap struct {
		rank int
		gap  shared.DailyActivityGap
	}
	var collected []rankedGap
	seenService := map[string]bool{}
	addServiceGap := func(rank int, svcID, svcName, label, detail string, action *shared.OwnershipAction) {
		key := strings.ToLower(strings.TrimSpace(svcID))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(svcName))
		}
		if key != "" && seenService[key] {
			return
		}
		if key != "" {
			seenService[key] = true
		}
		id := shared.CoverageGapID("activity", svcID, "", "", "source")
		collected = append(collected, rankedGap{
			rank: rank,
			gap: shared.DailyActivityGap{
				ID:      id,
				Service: svcID,
				Label:   shared.ScrubCoverageText(label),
				Detail:  shared.ScrubCoverageText(detail),
				Action:  action,
			},
		})
	}

	// 1. Live source failures observed during this activity check.
	svcUse := h.ownershipServiceUse()
	enabledLocalIDs := map[string]bool{}
	for _, spec := range connectors.LocalImportStoreSpecs() {
		if st := h.LocalStores[spec.Stem]; st != nil && st.Enabled() {
			enabledLocalIDs[spec.Service.ID] = true
		}
	}
	svcNameByID := map[string]string{}
	svcConfigured := map[string]bool{}
	var svcRows []ServiceFacts
	if h.Host != nil {
		svcRows = h.Host.ServiceRows()
	}
	for _, svc := range svcRows {
		svcNameByID[svc.ID] = h.coverageServiceName(svc.ID, svc.Name)
		u := svcUse[svc.ID]
		if u.inUse || u.issue != "" || enabledLocalIDs[svc.ID] {
			svcConfigured[svc.ID] = true
		}
	}

	for _, f := range liveFailures {
		// Skip noise from default-registered connectors that were never
		// configured on this instance (no credentials, no connection, no enabled store).
		if f.ServiceID != "" && !svcConfigured[f.ServiceID] && !enabledLocalIDs[f.ServiceID] {
			continue
		}
		name := strings.TrimSpace(f.ServiceName)
		if name == "" {
			name = svcNameByID[f.ServiceID]
		}
		if name == "" {
			name = f.ServiceID
		}
		label := name + ": couldn't check recent activity"
		detail := "Source returned an error during today's check"
		rank := 2
		var action *shared.OwnershipAction
		if svcConfigured[f.ServiceID] {
			rank = 0
			action = &shared.OwnershipAction{
				Kind:   shared.OwnershipActionConnect,
				Target: f.ServiceID,
				Label:  "Reconnect " + name,
			}
		}
		switch f.Status {
		case "unauthorized":
			label = name + ": sign-in expired"
			detail = "Reconnect so Aegis doesn't miss recent changes"
		case "timeout":
			label = name + ": timed out checking activity"
			detail = "Did not respond in time for this summary"
		}
		addServiceGap(rank, f.ServiceID, name, label, detail, action)
	}

	// 2. Configured services with expired tokens, missing auth, missing scopes,
	// empty local import stores, or unsynced mail archive.
	var tokenStatus map[string]tokens.TokenStatus
	if h.Tokens != nil {
		tokenStatus = h.Tokens.Status()
	}
	localCounts := h.localImportCounts()
	localStoreIDs := connectors.LocalImportStoreIDs()
	var mailByService map[string]int
	if h.Mail != nil {
		if st, err := h.Mail.Status(); err == nil {
			mailByService = st.ByService
		}
	}
	mailKind := ""
	for _, svc := range svcRows {
		if strings.EqualFold(svc.Action, "block") {
			continue
		}
		name := svcNameByID[svc.ID]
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
		switch status {
		case FlowStatusExpired:
			addServiceGap(0, svc.ID, name,
				name+": sign-in expired",
				"Reconnect so recent activity can be included",
				&shared.OwnershipAction{Kind: shared.OwnershipActionConnect, Target: svc.ID, Label: "Reconnect " + name})
		case FlowStatusNeedsAuth:
			addServiceGap(1, svc.ID, name,
				name+": not connected yet",
				"Configured in Aegis, waiting for sign-in",
				&shared.OwnershipAction{Kind: shared.OwnershipActionConnect, Target: svc.ID, Label: "Connect " + name})
		default:
			if hasTok && !tokSt.Expired && h.Host != nil {
				if missing := h.Host.MissingOAuthScopes(svc.ID); len(missing) > 0 {
					addServiceGap(1, svc.ID, name,
						name+": missing permissions",
						"Needs additional access: "+strings.Join(missing, ", "),
						&shared.OwnershipAction{Kind: shared.OwnershipActionConnect, Target: svc.ID, Label: "Update " + name})
				}
			}
		}
		if localStoreIDs[svc.ID] {
			if enabledLocalIDs[svc.ID] {
				if lc := localCounts[svc.ID]; lc.enabled && lc.total == 0 {
					m := connectors.MaturityByService()[svc.ID]
					act := declaredStartAction(m, svc.ID, "Import "+name)
					addServiceGap(1, svc.ID, name,
						name+": nothing imported yet",
						"Import an export so Aegis can include recent changes",
						&act)
				}
			}
		} else if h.MailIngests != nil && mailByService != nil {
			if _, isMailIngest := h.MailIngests[svc.ID]; isMailIngest && mailByService[svc.ID] == 0 && status == FlowStatusConnected {
				if mailKind == "" {
					mailKind = primarySupportedKind(connectors.MaturityByService()[svc.ID])
				}
				addServiceGap(2, svc.ID, name,
					name+": no archived rows yet",
					"Run a sync so recent correspondence is included",
					&shared.OwnershipAction{Kind: "sync", Target: svc.ID, Label: "Sync " + name})
			}
		}
	}

	// 3. Per-kind blind spots from Data Ownership: agent access off on captured
	// data, or kinds with no source capturing data yet.
	kindsEmpty := make([]rankedGap, 0)
	for _, own := range h.OwnershipStatuses() {
		if own.GrantDisabled {
			collected = append(collected, rankedGap{
				rank: 2,
				gap: shared.DailyActivityGap{
					ID:     shared.CoverageGapID("activity", "", own.Kind, "", "grant"),
					Kind:   own.Kind,
					Label:  own.Label + ": agent access is off",
					Detail: "Captured locally, but assistants cannot read it",
					Action: &shared.OwnershipAction{Kind: "grants", Target: own.Kind, Label: "Enable " + own.Label},
				},
			})
			continue
		}
		if len(own.UnderManagement) == 0 && !own.Confirmed {
			act := defaultKindCaptureAction(own.Label, own.Kind, own.UnusedRoutes)
			kindsEmpty = append(kindsEmpty, rankedGap{
				rank: 3,
				gap: shared.DailyActivityGap{
					ID:     shared.CoverageGapID("activity", "", own.Kind, "", "empty"),
					Kind:   own.Kind,
					Label:  "No source capturing " + own.Label + " yet",
					Detail: "Connect or import a source to include it in daily summaries",
					Action: act,
				},
			})
		}
	}
	collected = append(collected, kindsEmpty...)

	sort.SliceStable(collected, func(i, j int) bool {
		if collected[i].rank != collected[j].rank {
			return collected[i].rank < collected[j].rank
		}
		return strings.ToLower(collected[i].gap.Label) < strings.ToLower(collected[j].gap.Label)
	})
	out := make([]shared.DailyActivityGap, 0, min(len(collected), dailyActivityMaxGaps))
	for i := 0; i < len(collected) && i < dailyActivityMaxGaps; i++ {
		out = append(out, collected[i].gap)
	}
	return out
}

func parseAdminActivityTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "0001-01-01") {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func firstTimestampInWindow(raws []string, since, until time.Time) string {
	for _, raw := range raws {
		if t, ok := parseAdminActivityTime(raw); ok && !t.Before(since) && !t.After(until) {
			return strings.TrimSpace(raw)
		}
	}
	return ""
}

func pluralWordS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
