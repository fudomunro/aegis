package kinds

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/shared"
)

// placesKind owns the visits/trips aggregate (issue #142): city/read/
// precise redaction per source, query filters, and a filter-scoped cache
// key. The Timeline import store is a declared local source (issue #312).
type placesKind struct {
	providerKind
	h           Host
	e           *Engine
	mark        func([]PlaceVisit, string)
	localSource func(kind string) bool
}

// Grant keys are routes: the library-relative path (issue #348).
const (
	placesRouteKey      = "places"
	placesNamesRouteKey = "places/names"
	placesCityRouteKey  = "places/city"
)

func newPlacesKind(h Host, e *Engine, d Deps) Kind {
	k := &placesKind{h: h, e: e, localSource: d.LocalSource}
	k.mark, _ = Stamps(h, "places", forEachPlaceVisitSource)
	def := *BuiltinKindByID("places")
	k.providerKind = providerKind{
		def:      def,
		provides: providerProvides[PlaceVisitProvider],
		routes: []Route{
			{Pattern: def.Path, AppReadable: def.AppReadable, Handler: k.serve, GrantKey: placesRouteKey},
			{Pattern: "/me/places/names", AppReadable: true, Handler: k.serveNames, GrantKey: placesNamesRouteKey},
			{Pattern: "/me/places/city", AppReadable: true, Handler: k.serveCity, GrantKey: placesCityRouteKey},
		},
	}
	return k
}

// placeShape selects what a route returns (issue #348).
type placeShape int

const (
	// placeFull is names, addresses, and coordinates.
	placeFull placeShape = iota
	// placeNames is names and addresses without coordinates.
	placeNames
	// placeCity is locality, country, and the time window only.
	placeCity
)

// HasProviders adds the local import store to the connector scan (issue
// #142).
func (k *placesKind) HasProviders(h Host) bool {
	if k.providerKind.HasProviders(h) {
		return true
	}
	return k.localSource != nil && k.localSource(k.def.PermType)
}

// serve returns visits and trips with full detail including coordinates:
// GET /me/places. Query filters: after, before, locality, kind
// (issue #142).
func (k *placesKind) serve(w http.ResponseWriter, r *http.Request) {
	k.serveShape(w, r, placesRouteKey, placeFull)
}

// serveNames returns visits with place names and addresses but no
// coordinates: GET /me/places/names (issue #348).
func (k *placesKind) serveNames(w http.ResponseWriter, r *http.Request) {
	k.serveShape(w, r, placesNamesRouteKey, placeNames)
}

// serveCity returns locality, country, and the visit/trip window only:
// GET /me/places/city (issue #348).
func (k *placesKind) serveCity(w http.ResponseWriter, r *http.Request) {
	k.serveShape(w, r, placesCityRouteKey, placeCity)
}

func (k *placesKind) serveShape(w http.ResponseWriter, r *http.Request, grantKey string, shape placeShape) {
	kind := k.def
	filters := ParsePlaceVisitFilters(r)
	Aggregate(k.h, k.e, w, r, Spec[PlaceVisit]{
		Kind:     kind,
		GrantKey: grantKey,
		Targets: func(r *http.Request) ([]NamedLister[PlaceVisit], []string) {
			return placesProviderTargets(k.h, r, grantKey)
		},
		ServiceOf: PlaceVisitServiceName,
		SortKey:   PlaceIdentityKey,
		Merge:     MergePlaceVisits,
		Encode: func(items []PlaceVisit, page PageRequest, bySvc map[string]LibraryServiceStatus) any {
			filtered := filterPlaceVisits(items, filters)
			switch shape {
			case placeCity:
				filtered = redactPlaceVisits(filtered, redactPlaceVisitCity)
			case placeNames:
				filtered = redactPlaceVisits(filtered, redactPlaceVisitRead)
			}
			pageItems, pr := SlicePage(filtered, page)
			return PlaceVisitList{
				Visits:          pageItems,
				LibraryListMeta: MetaForPage(pr, true, AnyServiceTruncated(bySvc), bySvc),
			}
		},
		MarkCanonical: k.mark,
		CacheKey:      "library:" + grantKey + filters.CacheKeySuffix(),
	})
}

// placesProviderTargets collects providers; the route's encode owns the
// disclosure shape (issue #348).
func placesProviderTargets(h Host, r *http.Request, grantKey string) ([]NamedLister[PlaceVisit], []string) {
	return Collect[PlaceVisit, PlaceVisitProvider](h, r, grantKey,
		func(p PlaceVisitProvider) func(context.Context) ([]PlaceVisit, bool, error) {
			return p.ListUserPlaceVisits
		})
}

func filterPlaceVisits(in []PlaceVisit, f PlaceVisitFilters) []PlaceVisit {
	if f.Empty() {
		return in
	}
	out := make([]PlaceVisit, 0, len(in))
	for _, v := range in {
		if f.Matches(v) {
			out = append(out, v)
		}
	}
	return out
}

// redactPlaceVisitCity keeps only locality, country, and the time window —
// enough for "was I out of town?" without names, addresses, coordinates, or
// raw point IDs (issue #142).
func redactPlaceVisitCity(v PlaceVisit) PlaceVisit {
	v.Place = Place{
		Locality: v.Place.Locality,
		Country:  v.Place.Country,
	}
	v.Confidence = ""
	v.EntityID = ""
	v.Match = ""
	v.Extra = nil
	for i := range v.Sources {
		v.Sources[i].ID = ""
		v.Sources[i].URL = ""
		v.Sources[i].PointIDs = nil
		v.Sources[i].Extra = nil
		v.Sources[i].Copy = nil
	}
	return v
}

// redactPlaceVisitRead keeps full place names and addresses but drops
// coordinates and raw point IDs (issue #142).
func redactPlaceVisitRead(v PlaceVisit) PlaceVisit {
	v.Place.Lat = 0
	v.Place.Lng = 0
	for i := range v.Sources {
		v.Sources[i].PointIDs = nil
	}
	return v
}

// redactPlaceVisits applies one disclosure shape to visits.
func redactPlaceVisits(items []PlaceVisit, shape func(PlaceVisit) PlaceVisit) []PlaceVisit {
	out := make([]PlaceVisit, len(items))
	for i, v := range items {
		out[i] = shape(v)
	}
	return out
}

func forEachPlaceVisitSource(item *PlaceVisit, f func(SourceMut)) {
	for i := range item.Sources {
		src := &item.Sources[i]
		f(SourceMut{
			Service:       src.Service,
			ID:            src.ID,
			MarkCanonical: func() { src.Canonical = true },
			SetCopy:       func(info *CopyInfo) { src.Copy = info },
		})
	}
}

// RecentActivity inspects place visits and trips recorded inside [since, until].
func (k *placesKind) RecentActivity(ctx context.Context, since, until time.Time, opts ActivityFetchOptions) ActivityFetchResult {
	res := ActivityFetchResult{Group: activityBaseGroup(k.def)}
	batches, okCount, failed := collectOwnerProviders[PlaceVisit, PlaceVisitProvider](
		ctx, k.h, k.provides,
		func(p PlaceVisitProvider) func(context.Context) ([]PlaceVisit, bool, error) {
			return p.ListUserPlaceVisits
		}, opts,
	)
	res.SourcesOK = okCount
	res.SourcesFailed = failed
	maxSamples := opts.MaxSamples
	var tripCount int
	for _, b := range batches {
		for _, v := range b.items {
			_, rawTS, ok := inActivityWindowAny(placeActivityTimes(v), since, until)
			if !ok {
				continue
			}
			res.Group.ReceivedCount++
			res.Group.TotalCount++
			if v.Kind == PlaceKindTrip {
				tripCount++
			}
			res.Group.Sources = appendActivitySource(res.Group.Sources, b.serviceName)
			label := placeActivityLabel(v)
			res.Group.Items = appendActivitySample(res.Group.Items, shared.DailyActivityItem{
				Label:  cleanActivityLabel(label, "Location visit"),
				Source: b.serviceName,
				At:     rawTS,
				Action: shared.ActivityActionVisited,
			}, maxSamples)
		}
	}
	if res.Group.TotalCount > 0 {
		if tripCount == res.Group.TotalCount && tripCount > 0 {
			res.Group.Summary = fmt.Sprintf("%d trip%s recorded", tripCount, pluralS(tripCount))
		} else {
			res.Group.Summary = fmt.Sprintf("%d location%s visited", res.Group.TotalCount, pluralS(res.Group.TotalCount))
		}
	}
	return res
}

func placeActivityTimes(v PlaceVisit) []string {
	var out []string
	if strings.TrimSpace(v.StartAt) != "" {
		out = append(out, v.StartAt)
	}
	if strings.TrimSpace(v.EndAt) != "" {
		out = append(out, v.EndAt)
	}
	for _, s := range v.Sources {
		if s.Copy != nil {
			if s.Copy.AsOf != "" {
				out = append(out, s.Copy.AsOf)
			}
			if s.Copy.CheckedAt != "" {
				out = append(out, s.Copy.CheckedAt)
			}
		}
	}
	return out
}

func placeActivityLabel(v PlaceVisit) string {
	if name := strings.TrimSpace(v.Place.Name); name != "" {
		return name
	}
	parts := make([]string, 0, 2)
	if loc := strings.TrimSpace(v.Place.Locality); loc != "" {
		parts = append(parts, loc)
	}
	if c := strings.TrimSpace(v.Place.Country); c != "" && (len(parts) == 0 || !strings.EqualFold(parts[0], c)) {
		parts = append(parts, c)
	}
	if len(parts) > 0 {
		return strings.Join(parts, ", ")
	}
	if v.Kind == PlaceKindTrip {
		return "Trip"
	}
	return "Location visit"
}
