package connectors

import (
	"errors"
	"strings"

	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/shared"
)

// Provider-neutral entity and library delete helpers shared by connector
// delete implementations (issue #369). Keep per-record error classification
// uniform: 404/410 becomes AlreadyGone (idempotent), 409/412 becomes a
// PlaceConflict (never overwriting a concurrently edited copy).

var (
	_ kinds.ContactDeleteProvider       = (*GoogleContactsConnector)(nil)
	_ kinds.CalendarEventDeleteProvider = (*GoogleCalendarConnector)(nil)
	_ kinds.ContactDeleteProvider       = (*MicrosoftContactsConnector)(nil)
	_ kinds.CalendarEventDeleteProvider = (*MicrosoftCalendarConnector)(nil)
	_ kinds.ContactDeleteProvider       = (*CardDAVConnector)(nil)
	_ kinds.CalendarEventDeleteProvider = (*CalDAVConnector)(nil)
	_ kinds.PlaylistDeleteProvider      = (*SpotifyConnector)(nil)
	_ kinds.PlaylistEmptyProvider       = (*SpotifyConnector)(nil)
	_ kinds.LikedTrackDeleteProvider    = (*SpotifyConnector)(nil)
	_ kinds.AlbumDeleteProvider         = (*SpotifyConnector)(nil)
	_ kinds.ArtistDeleteProvider        = (*SpotifyConnector)(nil)
	_ kinds.PlaylistDeleteProvider      = (*YouTubeMusicConnector)(nil)
	_ kinds.PlaylistEmptyProvider       = (*YouTubeMusicConnector)(nil)
	_ kinds.LikedTrackDeleteProvider    = (*YouTubeMusicConnector)(nil)
	_ kinds.ArtistDeleteProvider        = (*YouTubeMusicConnector)(nil)
	_ kinds.PlaylistDeleteProvider      = (*AppleMusicConnector)(nil)
	_ kinds.PlaylistEmptyProvider       = (*AppleMusicConnector)(nil)
	_ kinds.LikedTrackDeleteProvider    = (*AppleMusicConnector)(nil)
	_ kinds.AlbumDeleteProvider         = (*AppleMusicConnector)(nil)
)

// isDeleteAlreadyGone reports whether err indicates the remote record was
// already deleted upstream (404 / 410).
func isDeleteAlreadyGone(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, shared.ErrHygieneAlreadyApplied)
}

// isDeleteConflict reports whether err indicates an optimistic-concurrency
// etag mismatch (409 / 412 / ErrConflict).
func isDeleteConflict(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrConflict)
}

func runEntityDeletes(service string, refs []kinds.DeleteEntityRef, conflictReason string, del func(ref kinds.DeleteEntityRef) (alreadyGone bool, err error)) (kinds.DeleteEntitiesResult, error) {
	var res kinds.DeleteEntitiesResult
	for _, ref := range refs {
		id := strings.TrimSpace(ref.ID)
		name := strings.TrimSpace(ref.Name)
		entityName := strings.TrimSpace(ref.EntityName)
		if entityName == "" {
			entityName = name
		}
		if id == "" {
			res.AlreadyGone++
			continue
		}
		alreadyGone, err := del(ref)
		if err == nil {
			if alreadyGone {
				res.AlreadyGone++
			} else {
				res.Deleted++
			}
			continue
		}
		if isDeleteAlreadyGone(err) {
			res.AlreadyGone++
			continue
		}
		if isDeleteConflict(err) {
			res.Conflicts = append(res.Conflicts, kinds.PlaceConflict{
				Name:       name,
				Service:    service,
				ID:         id,
				Reason:     conflictReason,
				EntityName: entityName,
			})
			continue
		}
		// Propagate upstream HTTP (429/5xx/403), auth, and transport errors so
		// SyncWorker retry/backoff and Retry-After pacing trigger cleanly rather
		// than misclassifying transient failures as skips (issue #369).
		return res, err
	}
	return res, nil
}
