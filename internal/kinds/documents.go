package kinds

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fudomunro/aegis/internal/shared"
)

// documentsKind owns the documents aggregate and its full-text subroute
// (issue #143): list filters, metadata-only redaction, and a separately
// gated text read that metadata access cannot use. The local mail archive
// feeds it attachment documents for archived export copies (issue #215).
type documentsKind struct {
	providerKind
	h      Host
	e      *Engine
	mail   MailArchive
	mark   func([]Document, string)
	copies func([]Document)
}

// Grant keys are routes: the library-relative path (issue #348).
const (
	documentsRouteKey         = "documents"
	documentsMetadataRouteKey = "documents/metadata"
)

// libraryArchiveDocumentCap bounds archive rows feeding the unfiltered
// documents overview. Filtered queries walk the full archive instead — the
// same shape the messages overview uses (issue #311/#215).
const libraryArchiveDocumentCap = 200

func newDocumentsKind(h Host, e *Engine, d Deps) Kind {
	k := &documentsKind{h: h, e: e, mail: d.MailArchive}
	k.mark, k.copies = Stamps(h, "documents", forEachDocumentSource)
	def := *BuiltinKindByID("documents")
	k.providerKind = providerKind{
		def:      def,
		provides: providerProvides[DocumentProvider],
		routes: []Route{
			{Pattern: def.Path, AppReadable: def.AppReadable, Handler: k.serve, GrantKey: documentsRouteKey},
			{Pattern: "/me/documents/metadata", AppReadable: true, Handler: k.serveMetadata, GrantKey: documentsMetadataRouteKey},
			// Full text is a read on the documents route: the metadata
			// route never sees it (issue #143).
			{Pattern: "/me/documents/{service}/{id}/text", Handler: k.serveText, GrantKey: documentsRouteKey},
			// Attachment bytes for archived export copies (issue #215):
			// neutral octet streams, gated like text. Live-provider
			// documents keep their own sources[].blob_url.
			{Pattern: "/me/documents/{service}/{id}/bytes", Handler: k.serveBytes, GrantKey: documentsRouteKey},
		},
	}
	return k
}

// HasProviders adds the local mail archive to the connector scan (issue #215).
func (k *documentsKind) HasProviders(h Host) bool {
	if k.providerKind.HasProviders(h) {
		return true
	}
	return k.mail != nil && k.mail.Available()
}

// serve returns the user's documents with list excerpts:
// GET /me/documents. Query filters: q, tag, after, before (issue
// #143).
func (k *documentsKind) serve(w http.ResponseWriter, r *http.Request) {
	k.serveShape(w, r, documentsRouteKey, false)
}

// serveMetadata returns titles, dates, tags, and sources only — no excerpt
// or text: GET /me/documents/metadata (issue #348).
func (k *documentsKind) serveMetadata(w http.ResponseWriter, r *http.Request) {
	k.serveShape(w, r, documentsMetadataRouteKey, true)
}

func (k *documentsKind) serveShape(w http.ResponseWriter, r *http.Request, grantKey string, metadataOnly bool) {
	kind := k.def
	filters := parseDocumentFilters(r)
	if kind.Search != nil {
		// Free-text q is owned by the search index (issue #178). tag/after/
		// before stay handler-side filters over whatever produced the items.
		filters.Q = ""
	}
	Aggregate(k.h, k.e, w, r, Spec[Document]{
		Kind:     kind,
		GrantKey: grantKey,
		Targets: func(r *http.Request) ([]NamedLister[Document], []string) {
			targets, denied := documentsProviderTargets(k.h, r, grantKey)
			// The local mail archive is another source of the same
			// collection (archived export attachments). Access is the
			// documents grant the aggregate already checked; rows are
			// dataset-scoped. Fail-open with the live providers when the
			// archive is disabled (issue #215).
			if k.mail != nil {
				mail := k.mail
				dataset := shared.Dataset(r)
				cap := libraryArchiveDocumentCap
				if !filters.empty() {
					cap = 0
				}
				targets = append(targets, NamedLister[Document]{
					ID:    MailArchiveSourceID,
					Local: true,
					List: func(ctx context.Context) ([]Document, bool, error) {
						return mail.ListAttachments(ctx, MailAttachmentQuery{
							Dataset: dataset,
							Q:       filters.Q,
							After:   filters.After,
							Before:  filters.Before,
							Cap:     cap,
						})
					},
				})
			}
			return targets, denied
		},
		ServiceOf: documentServiceName,
		SortKey:   DocumentIdentityKey,
		Merge:     MergeDocuments,
		Encode: func(items []Document, page PageRequest, bySvc map[string]LibraryServiceStatus) any {
			filtered := filterDocuments(items, filters)
			if metadataOnly {
				filtered = redactDocumentsMetadata(filtered)
			}
			pageItems, pr := SlicePage(filtered, page)
			return DocumentList{
				Documents:       pageItems,
				LibraryListMeta: MetaForPage(pr, true, AnyServiceTruncated(bySvc), bySvc),
			}
		},
		MarkCanonical: k.mark,
		StampCopies:   k.copies,
		CacheKey:      "library:" + grantKey + filters.cacheKeySuffix(),
	})
}

// serveText returns full extracted text for one document:
// GET /me/documents/{service}/{id}/text. Gated separately from
// list metadata: metadata access cannot read content (issue #143).
func (k *documentsKind) serveText(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	kind := k.def
	logger := k.h.Logger(r, "library_documents_text")
	agent := k.h.Agent(r)

	serviceID := r.PathValue("service")
	id := r.PathValue("id")
	if serviceID == "" || id == "" {
		shared.WriteJSONError(w, http.StatusNotFound, "expected /me/documents/{service}/{id}/text")
		return
	}

	// Full text is a read on the documents route (issue #348): a
	// documents/metadata-only key is denied here.
	grants, _ := k.h.Grants(r)
	level := grants.Level(documentsRouteKey)
	if !grants.AllowsKindMethod(documentsRouteKey, r.Method) {
		k.h.RecordAccess(r, AccessEvent{
			Agent:    agent,
			Surface:  SurfaceLibrary,
			Target:   kind.ID,
			Kind:     kind.ID,
			Decision: DecisionDeny,
			Reason:   "data_grant",
			Method:   r.Method,
			Status:   http.StatusForbidden,
		})
		shared.WriteJSONError(w, http.StatusForbidden,
			"denied: data grant for documents is "+level)
		return
	}
	svc, known := k.h.Service(serviceID)
	if known {
		// Data-scope isolation: foreign partitions look missing (docs/data-scopes.md).
		if !shared.ServiceVisible(svc.Dataset, shared.DataScopeFrom(r)) {
			shared.WriteJSONError(w, http.StatusNotFound, "unknown service "+serviceID)
			return
		}
	}
	if known && svc.Action == "block" {
		shared.WriteJSONError(w, http.StatusForbidden, "denied: service is blocked")
		return
	}

	// Live provider first so provider-backed documents behave unchanged;
	// archived export copies fall to the local mail archive (issue #215).
	if connector, ok := k.h.Connectors()[serviceID]; ok {
		if provider, ok := connector.(DocumentProvider); ok {
			text, truncated, err := provider.FetchDocumentText(r.Context(), id)
			switch {
			case err == nil:
				// ok
			case errors.Is(err, ErrUnauthorized) || strings.Contains(strings.ToLower(err.Error()), "unauthorized"):
				shared.WriteJSONError(w, http.StatusUnauthorized,
					"not authorized — connect at /v1/auth/"+serviceID+"/login")
				return
			default:
				logger.Warn("document text failed", "service", serviceID, "id", id, "error", err)
				shared.WriteJSONError(w, http.StatusBadGateway, "failed to fetch document text")
				return
			}
			shared.WriteJSON(w, DocumentText{
				Service:   serviceID,
				ID:        id,
				Text:      text,
				Truncated: truncated,
			})
			k.h.RecordAccess(r, AccessEvent{
				Agent:   agent,
				Surface: SurfaceLibrary,
				Target:  kind.ID,
				Kind:    kind.ID,
				Cache:   CacheMiss,
			})
			return
		}
	}
	if k.mail != nil {
		if text, ok := k.mail.AttachmentText(shared.Dataset(r), serviceID, id); ok {
			shared.WriteJSON(w, DocumentText{
				Service: serviceID,
				ID:      id,
				Text:    text,
			})
			k.h.RecordAccess(r, AccessEvent{
				Agent:   agent,
				Surface: SurfaceLibrary,
				Target:  kind.ID,
				Kind:    kind.ID,
				Cache:   CacheMiss,
			})
			return
		}
	}
	if _, ok := k.h.Connectors()[serviceID]; ok {
		shared.WriteJSONError(w, http.StatusNotFound, "service does not provide documents")
		return
	}
	shared.WriteJSONError(w, http.StatusNotFound, "unknown service "+serviceID)
}

// serveBytes returns one archived attachment's raw bytes:
// GET /me/documents/{service}/{id}/bytes. The neutral byte read for
// export copies (issue #215) — live-provider documents keep their own
// sources[].blob_url. Gated like full text: metadata access cannot read it.
func (k *documentsKind) serveBytes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		shared.WriteJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	kind := k.def
	logger := k.h.Logger(r, "library_documents_bytes")
	agent := k.h.Agent(r)

	serviceID := r.PathValue("service")
	id := r.PathValue("id")
	if serviceID == "" || id == "" {
		shared.WriteJSONError(w, http.StatusNotFound, "expected /me/documents/{service}/{id}/bytes")
		return
	}

	grants, _ := k.h.Grants(r)
	level := grants.Level(documentsRouteKey)
	if !grants.AllowsKindMethod(documentsRouteKey, r.Method) {
		k.h.RecordAccess(r, AccessEvent{
			Agent:    agent,
			Surface:  SurfaceLibrary,
			Target:   kind.ID,
			Kind:     kind.ID,
			Decision: DecisionDeny,
			Reason:   "data_grant",
			Method:   r.Method,
			Status:   http.StatusForbidden,
		})
		shared.WriteJSONError(w, http.StatusForbidden,
			"denied: data grant for documents is "+level)
		return
	}
	if k.mail == nil {
		shared.WriteJSONError(w, http.StatusNotFound, "attachment not found")
		return
	}
	data, mimeType, filename, ok := k.mail.AttachmentBytes(shared.Dataset(r), serviceID, id)
	if !ok {
		logger.Warn("document bytes not found", "service", serviceID, "id", id)
		shared.WriteJSONError(w, http.StatusNotFound, "attachment not found")
		return
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", mimeType)
	if filename != "" {
		if disp := mime.FormatMediaType("attachment", map[string]string{"filename": filename}); disp != "" {
			w.Header().Set("Content-Disposition", disp)
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
	k.h.RecordAccess(r, AccessEvent{
		Agent:   agent,
		Surface: SurfaceLibrary,
		Target:  kind.ID,
		Kind:    kind.ID,
		Cache:   CacheMiss,
	})
}

// documentServiceName returns the first source service name for stable
// pre-sort.
func documentServiceName(d Document) string {
	return DocumentServiceName(d)
}

// documentFilters are agent-facing list filters for GET /me/documents.
type documentFilters struct {
	Q      string // free-text on title/correspondent/document_type/tags/excerpt
	Tag    string // exact tag name (case-insensitive)
	After  string // inclusive lower bound on created_at (date or RFC3339)
	Before string // exclusive upper bound on created_at (date or RFC3339)
}

// parseDocumentFilters reads query parameters from the request.
// The issue's API shape is GET /me/documents?q=&tag=&after=&before=.
func parseDocumentFilters(r *http.Request) documentFilters {
	q := r.URL.Query()
	return documentFilters{
		Q:      strings.TrimSpace(q.Get("q")),
		Tag:    strings.TrimSpace(q.Get("tag")),
		After:  strings.TrimSpace(q.Get("after")),
		Before: strings.TrimSpace(q.Get("before")),
	}
}

// empty reports whether no filter is active.
func (f documentFilters) empty() bool {
	return f.Q == "" && f.Tag == "" && f.After == "" && f.Before == ""
}

// cacheKeySuffix so filtered requests do not share unfiltered cache entries.
func (f documentFilters) cacheKeySuffix() string {
	if f.empty() {
		return ""
	}
	var b strings.Builder
	write := func(k, v string) {
		if v == "" {
			return
		}
		b.WriteByte('|')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(v)
	}
	write("q", strings.ToLower(f.Q))
	write("tag", strings.ToLower(f.Tag))
	write("after", f.After)
	write("before", f.Before)
	return b.String()
}

// matches reports whether a document passes every active filter.
func (f documentFilters) matches(d Document) bool {
	if f.empty() {
		return true
	}
	day := documentDay(d.CreatedAt)
	if f.After != "" {
		if day == "" || !DateAtOrAfter(day, f.After) {
			return false
		}
	}
	if f.Before != "" {
		if day == "" || !DateBefore(day, f.Before) {
			return false
		}
	}
	if f.Tag != "" {
		need := strings.ToLower(f.Tag)
		found := false
		for _, t := range d.Tags {
			if strings.ToLower(strings.TrimSpace(t)) == need {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if f.Q != "" {
		need := strings.ToLower(f.Q)
		hay := strings.ToLower(strings.Join([]string{
			d.Title, d.Correspondent, d.DocumentType, d.Excerpt,
		}, " ") + " " + strings.Join(d.Tags, " "))
		if !strings.Contains(hay, need) {
			return false
		}
	}
	return true
}

func documentDay(raw string) string {
	return TransactionDay(raw)
}

func filterDocuments(in []Document, f documentFilters) []Document {
	if f.empty() {
		return in
	}
	out := make([]Document, 0, len(in))
	for _, d := range in {
		if f.matches(d) {
			out = append(out, d)
		}
	}
	return out
}

// redactDocumentMetadata strips excerpt/text from a document while keeping
// titles, dates, tags, and sources (issue #143).
func redactDocumentMetadata(d Document) Document {
	d.Excerpt = ""
	return d
}

// redactDocumentsMetadata strips excerpt/text from documents while keeping
// titles, dates, tags, and sources (issue #143).
func redactDocumentsMetadata(items []Document) []Document {
	out := make([]Document, len(items))
	for i, d := range items {
		out[i] = redactDocumentMetadata(d)
	}
	return out
}

// documentsProviderTargets collects providers; the route's encode owns the
// disclosure shape (issue #348).
func documentsProviderTargets(h Host, r *http.Request, grantKey string) ([]NamedLister[Document], []string) {
	return Collect[Document, DocumentProvider](h, r, grantKey,
		func(p DocumentProvider) func(context.Context) ([]Document, bool, error) {
			return p.ListUserDocuments
		})
}

func forEachDocumentSource(item *Document, f func(SourceMut)) {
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

// RecentActivity inspects documents created or modified inside [since, until]
// across live document providers and archived mail attachments.
func (k *documentsKind) RecentActivity(ctx context.Context, since, until time.Time, opts ActivityFetchOptions) ActivityFetchResult {
	res := ActivityFetchResult{Group: activityBaseGroup(k.def)}
	batches, okCount, failed := collectOwnerProviders[Document, DocumentProvider](
		ctx, k.h, k.provides,
		func(p DocumentProvider) func(context.Context) ([]Document, bool, error) {
			return p.ListUserDocuments
		}, opts,
	)
	res.SourcesOK = okCount
	res.SourcesFailed = failed

	type docEntry struct {
		doc        Document
		sourceName string
	}
	var entries []docEntry
	seen := map[string]bool{}
	addDocs := func(docs []Document, sourceName string) {
		for _, d := range docs {
			key := DocumentIdentityKey(d)
			if key == "" {
				key = strings.TrimSpace(d.Title) + "|" + strings.TrimSpace(d.CreatedAt)
			}
			if key != "" && seen[key] {
				continue
			}
			if key != "" {
				seen[key] = true
			}
			entries = append(entries, docEntry{doc: d, sourceName: sourceName})
		}
	}

	for _, b := range batches {
		addDocs(b.items, b.serviceName)
	}

	if k.mail != nil && k.mail.Available() {
		mailArch := k.mail
		mailCtx, cancel := context.WithTimeout(ctx, activityPerSourceTimeout)
		docs, _, err := func() (docs []Document, truncated bool, err error) {
			defer func() {
				if rec := recover(); rec != nil {
					err = errors.New("mail attachments panic")
				}
			}()
			return mailArch.ListAttachments(mailCtx, MailAttachmentQuery{
				After:  since.UTC().Format("2006-01-02"),
				Before: until.UTC().Format("2006-01-02"),
				Cap:    100,
			})
		}()
		cancel()
		if err == nil {
			res.SourcesOK++
			addDocs(docs, "Mail archive")
		} else {
			res.SourcesFailed = append(res.SourcesFailed, ActivitySourceFailure{
				ServiceID:   MailArchiveSourceID,
				ServiceName: "Mail archive",
				Status:      "error",
			})
		}
	}

	maxSamples := opts.MaxSamples
	var createdCount, updatedCount int
	for _, ent := range entries {
		action := shared.ActivityActionUpdated
		var rawTS string
		if _, ts, ok := inActivityWindowAny(documentCreatedTimes(ent.doc), since, until); ok {
			action = shared.ActivityActionCreated
			rawTS = ts
			createdCount++
		} else if _, ts, ok := inActivityWindowAny(documentModifiedTimes(ent.doc), since, until); ok {
			action = shared.ActivityActionUpdated
			rawTS = ts
			updatedCount++
		} else {
			continue
		}
		res.Group.AuthoredCount++
		res.Group.TotalCount++
		res.Group.Sources = appendActivitySource(res.Group.Sources, ent.sourceName)
		res.Group.Items = appendActivitySample(res.Group.Items, shared.DailyActivityItem{
			Label:    cleanActivityLabel(ent.doc.Title, "Document"),
			Source:   ent.sourceName,
			At:       rawTS,
			Authored: true,
			Action:   action,
		}, maxSamples)
	}
	if res.Group.TotalCount > 0 {
		if updatedCount > 0 && createdCount > 0 {
			res.Group.Summary = fmt.Sprintf("%d document%s added or updated", res.Group.TotalCount, pluralS(res.Group.TotalCount))
		} else if updatedCount > 0 {
			res.Group.Summary = fmt.Sprintf("%d document%s updated", updatedCount, pluralS(updatedCount))
		} else {
			res.Group.Summary = fmt.Sprintf("%d document%s added", createdCount, pluralS(createdCount))
		}
	}
	return res
}

func documentCreatedTimes(d Document) []string {
	var out []string
	if strings.TrimSpace(d.CreatedAt) != "" {
		out = append(out, d.CreatedAt)
	}
	if ts := ExtraString(d.Extra, "created_at"); ts != "" {
		out = append(out, ts)
	}
	return out
}

func documentModifiedTimes(d Document) []string {
	var out []string
	if strings.TrimSpace(d.ModifiedAt) != "" {
		out = append(out, d.ModifiedAt)
	}
	if ts := ExtraString(d.Extra, "updated_at"); ts != "" {
		out = append(out, ts)
	}
	for _, s := range d.Sources {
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
