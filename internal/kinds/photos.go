package kinds

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/shared"
)

type photosKind struct {
	providerKind
	h      Host
	e      *Engine
	mark   func([]Photo, string)
	copies func([]Photo)
}

func newPhotosKind(h Host, e *Engine, d Deps) Kind {
	k := &photosKind{h: h, e: e}
	k.mark, k.copies = Stamps(h, "photos", forEachPhotoSource)
	def := *BuiltinKindByID("photos")
	k.providerKind = providerKind{
		def:          def,
		provides:     providerProvides[PhotoProvider],
		writeCapable: providerProvides[PhotoWriteProvider],
		converge:     photosConvergePlan(h),
		routes: []Route{{
			Pattern:     def.Path,
			AppReadable: def.AppReadable,
			Handler:     k.serve,
		}},
	}
	return k
}

func (k *photosKind) serve(w http.ResponseWriter, r *http.Request) {
	kind := k.def
	Aggregate(k.h, k.e, w, r, Spec[Photo]{
		Kind: kind,
		Targets: func(r *http.Request) ([]NamedLister[Photo], []string) {
			return Collect[Photo, PhotoProvider](k.h, r, kind.PermType,
				func(p PhotoProvider) func(context.Context) ([]Photo, bool, error) {
					return p.ListUserPhotos
				})
		},
		ServiceOf: photoServiceName,
		SortKey:   PhotoIdentityKey,
		Merge:     MergePhotos,
		Encode: func(items []Photo, page PageRequest, bySvc map[string]LibraryServiceStatus) any {
			pageItems, pr := SlicePage(items, page)
			return PhotoList{Photos: pageItems, LibraryListMeta: MetaForPage(pr, true, AnyServiceTruncated(bySvc), bySvc)}
		},
		MarkCanonical: k.mark,
		StampCopies:   k.copies,
	})
}

func photoServiceName(p Photo) string {
	return PhotoServiceName(p)
}

func forEachPhotoSource(item *Photo, f func(SourceMut)) {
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

// RecentActivity inspects photos captured, added, or updated inside [since, until].
func (k *photosKind) RecentActivity(ctx context.Context, since, until time.Time, opts ActivityFetchOptions) ActivityFetchResult {
	res := ActivityFetchResult{Group: activityBaseGroup(k.def)}
	batches, okCount, failed := collectOwnerProviders[Photo, PhotoProvider](
		ctx, k.h, k.provides,
		func(p PhotoProvider) func(context.Context) ([]Photo, bool, error) {
			return p.ListUserPhotos
		}, opts,
	)
	res.SourcesOK = okCount
	res.SourcesFailed = failed
	maxSamples := opts.MaxSamples
	for _, b := range batches {
		for _, ph := range b.items {
			_, rawTS, ok := inActivityWindowAny(photoActivityTimes(ph), since, until)
			if !ok {
				continue
			}
			res.Group.AuthoredCount++
			res.Group.TotalCount++
			res.Group.Sources = appendActivitySource(res.Group.Sources, b.serviceName)
			label := cleanActivityLabel(ph.Caption, cleanActivityLabel(ph.Filename, "Photo"))
			res.Group.Items = appendActivitySample(res.Group.Items, shared.DailyActivityItem{
				Label:    label,
				Source:   b.serviceName,
				At:       rawTS,
				Authored: true,
				Action:   shared.ActivityActionCreated,
			}, maxSamples)
		}
	}
	if res.Group.TotalCount > 0 {
		res.Group.Summary = fmt.Sprintf("%d photo%s added", res.Group.TotalCount, pluralS(res.Group.TotalCount))
	}
	return res
}

func photoActivityTimes(p Photo) []string {
	var out []string
	if ts := ExtraString(p.Extra, "created_at"); ts != "" {
		out = append(out, ts)
	}
	if ts := ExtraString(p.Extra, "updated_at"); ts != "" {
		out = append(out, ts)
	}
	if strings.TrimSpace(p.TakenAt) != "" {
		out = append(out, p.TakenAt)
	}
	for _, s := range p.Sources {
		if ts := ExtraString(s.Extra, "created_at"); ts != "" {
			out = append(out, ts)
		}
		if ts := ExtraString(s.Extra, "updated_at"); ts != "" {
			out = append(out, ts)
		}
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
