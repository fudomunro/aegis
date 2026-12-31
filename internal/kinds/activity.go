package kinds

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fudomunro/aegis/internal/shared"
)

const (
	activityPerSourceTimeout = 2 * time.Second
	activityDefaultSamples   = shared.MaxDailyActivityItemsPerGroup
	activityMaxLabelRunes    = 64
)

// ActivityFetchOptions bounds one daily activity extraction across a kind's
// sources.
type ActivityFetchOptions struct {
	// AllowLive permits fetching from live configured non-blocked sources when
	// true. When false, only local sources (such as the mail archive or local
	// user-defined kind files) are inspected without network calls.
	AllowLive bool
	// MaxSamples bounds how many item hints are returned per kind.
	MaxSamples int
}

// ActivitySourceFailure reports one source that could not be inspected for a kind.
type ActivitySourceFailure struct {
	ServiceID   string
	ServiceName string
	Status      string // "unauthorized", "timeout", "error"
}

// ActivityFetchResult is one kind's recent-activity evidence plus any source
// failures encountered while inspecting it.
type ActivityFetchResult struct {
	Group         shared.DailyActivityGroup
	SourcesOK     int
	SourcesFailed []ActivitySourceFailure
}

// RecentActivityExtractor is optionally implemented by a Kind to summarize
// items created, sent, visited, or modified inside [since, until]. Owned
// beside each kind's neutral model so core and admin never switch on kind IDs.
type RecentActivityExtractor interface {
	RecentActivity(ctx context.Context, since, until time.Time, opts ActivityFetchOptions) ActivityFetchResult
}

type ownerProviderBatch[T any] struct {
	serviceID   string
	serviceName string
	items       []T
}

func activityBaseGroup(def LibraryKind) shared.DailyActivityGroup {
	cls := shared.NormalizeActivityClass(def.ActivityClass)
	if cls == "" {
		cls = shared.ActivityClassPassive
	}
	lbl := strings.TrimSpace(def.ActivityLabel)
	if lbl == "" {
		lbl = def.Label
	}
	return shared.DailyActivityGroup{
		Kind:          def.ID,
		KindLabel:     lbl,
		ActivityClass: cls,
		Sources:       []string{},
		Items:         []shared.DailyActivityItem{},
	}
}

func parseActivityTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "0001-01-01") {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

func inActivityWindow(raw string, since, until time.Time) (time.Time, bool) {
	t, ok := parseActivityTime(raw)
	if !ok {
		return time.Time{}, false
	}
	if t.Before(since) || t.After(until) {
		return time.Time{}, false
	}
	return t, true
}

func inActivityWindowAny(vals []string, since, until time.Time) (time.Time, string, bool) {
	for _, raw := range vals {
		if t, ok := inActivityWindow(raw, since, until); ok {
			return t, strings.TrimSpace(raw), true
		}
	}
	return time.Time{}, "", false
}

func cleanActivityLabel(raw, fallback string) string {
	s := shared.ScrubCoverageText(strings.TrimSpace(raw))
	if s == "" {
		s = strings.TrimSpace(fallback)
	}
	if s == "" {
		return ""
	}
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > activityMaxLabelRunes {
		s = string(runes[:activityMaxLabelRunes-1]) + "…"
	}
	return s
}

func appendActivitySource(sources []string, name string) []string {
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

func appendActivitySample(items []shared.DailyActivityItem, item shared.DailyActivityItem, maxSamples int) []shared.DailyActivityItem {
	if maxSamples <= 0 {
		maxSamples = activityDefaultSamples
	}
	if len(items) >= maxSamples || strings.TrimSpace(item.Label) == "" {
		return items
	}
	for _, existing := range items {
		if strings.EqualFold(existing.Label, item.Label) && strings.EqualFold(existing.Source, item.Source) {
			return items
		}
	}
	items = append(items, item)
	return items
}

func collectOwnerProviders[T any, P any](
	ctx context.Context,
	h Host,
	provides func(any) bool,
	lister func(P) func(context.Context) ([]T, bool, error),
	opts ActivityFetchOptions,
) ([]ownerProviderBatch[T], int, []ActivitySourceFailure) {
	if !opts.AllowLive || h == nil {
		return nil, 0, nil
	}
	conns := h.Connectors()
	if len(conns) == 0 {
		return nil, 0, nil
	}
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		batches  []ownerProviderBatch[T]
		failures []ActivitySourceFailure
		okCount  int
	)
	for id, conn := range conns {
		if conn == nil || !provides(conn) {
			continue
		}
		if svc, ok := h.Service(id); ok && strings.EqualFold(svc.Action, "block") {
			continue
		}
		_, configured := h.Service(id)
		provider, ok := any(conn).(P)
		if !ok {
			continue
		}
		id := id
		name := h.SourceName(id)
		fetchFn := lister(provider)
		if fetchFn == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			callCtx, cancel := context.WithTimeout(ctx, activityPerSourceTimeout)
			defer cancel()
			var (
				items []T
				err   error
			)
			func() {
				defer func() {
					if rec := recover(); rec != nil {
						err = errors.New("provider panic")
					}
				}()
				items, _, err = fetchFn(callCtx)
			}()
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				okCount++
				batches = append(batches, ownerProviderBatch[T]{
					serviceID:   id,
					serviceName: name,
					items:       items,
				})
				return
			}
			// An unauthorized connector that is not configured in Aegis is an
			// optional unconfigured integration, not a broken source; omit it
			// so real configured gaps stay clear.
			if errors.Is(err, ErrUnauthorized) && !configured {
				return
			}
			status := "error"
			if errors.Is(err, ErrUnauthorized) {
				status = "unauthorized"
			} else if callCtx.Err() != nil {
				status = "timeout"
			}
			failures = append(failures, ActivitySourceFailure{
				ServiceID:   id,
				ServiceName: name,
				Status:      status,
			})
		}()
	}
	wg.Wait()
	sort.Slice(batches, func(i, j int) bool { return batches[i].serviceID < batches[j].serviceID })
	sort.Slice(failures, func(i, j int) bool { return failures[i].ServiceID < failures[j].ServiceID })
	return batches, okCount, failures
}

func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
