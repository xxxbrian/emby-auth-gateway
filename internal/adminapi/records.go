package adminapi

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminmedia"
)

func (s *Server) handleAuditDetail(e *core.RequestEvent) error {
	item, err := s.cfg.Query.GetAudit(e.Request.Context(), e.Request.PathValue("id"))
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, item)
}

func (s *Server) handleUserMedia(e *core.RequestEvent) error {
	// One media page read is bounded so enrichment never outlives the client.
	ctx, cancel := context.WithTimeout(e.Request.Context(), 5*time.Second)
	defer cancel()
	q := e.Request.URL.Query()
	limit := 50
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return e.BadRequestError("limit must be a positive integer", nil)
		}
		limit = n
	}
	// The configured Emby server is pinned by controlplane. Resolve the access
	// scope before and after the local read so concurrent reconfiguration never
	// associates a page with an unverified account scope.
	var sourceRef string
	var initialSourceErr error
	if s.cfg.Media != nil {
		// A failed initial lookup leaves the source unverified; the rows are
		// reported unavailable rather than stripped or left unclassified.
		sourceRef, initialSourceErr = s.cfg.Media.SourceRef(ctx)
	}
	page, err := s.cfg.Query.ListUserMedia(ctx, e.Request.PathValue("id"), q.Get("view"), q.Get("cursor"), limit)
	if err != nil {
		return err
	}
	if initialSourceErr != nil && s.cfg.Media != nil {
		for i := range page.Items {
			if !page.Items[i].Orphaned {
				page.Items[i].MetadataStatus = "unavailable"
			}
		}
	}
	if initialSourceErr == nil && sourceRef != "" && s.cfg.Media != nil {
		// Resolve bounded batches without repairing or saving personal state.
		// A same-server item ID can be reused: verify the existing fingerprint
		// before attaching a shared catalogue reference to saved progress.
		for start := 0; start < len(page.Items); start += adminmedia.MaxBatch {
			end := min(start+adminmedia.MaxBatch, len(page.Items))
			ids := make([]string, 0, end-start)
			for i := start; i < end; i++ {
				if !page.Items[i].Orphaned && adminmedia.ValidID(page.Items[i].ItemID) {
					ids = append(ids, page.Items[i].ItemID)
				}
			}
			if len(ids) == 0 {
				continue
			}
			metadata, readErr := s.cfg.Media.Items(ctx, sourceRef, ids, false)
			byID := make(map[string]adminmedia.Item, len(metadata))
			for _, item := range metadata {
				byID[item.ID] = item
			}
			for i := start; i < end; i++ {
				row := &page.Items[i]
				if row.Orphaned {
					continue
				}
				item, present := byID[row.ItemID]
				row.MetadataStatus = "unavailable"
				if readErr != nil || !present {
					continue
				}
				row.MetadataStatus = item.Status
				if item.Status != "available" {
					continue
				}
				matches := row.Fingerprint == ""
				if s.cfg.MatchMediaIdentity != nil {
					matches = s.cfg.MatchMediaIdentity(row.Fingerprint, item.Type, item.Name, item.SeriesID)
				}
				if !matches {
					row.MetadataStatus = "identity_mismatch"
					continue
				}
				row.SourceRef = sourceRef
			}
		}
		// The final comparison is a fresh bounded read inside the request's
		// cancellation chain: cancellation or a failed recheck leaves the
		// source unverified, which is reported unavailable. Only a verified
		// mismatch means the source changed; a timeout never masquerades as
		// one.
		freshCtx, freshCancel := context.WithTimeout(ctx, time.Second)
		current, sourceErr := s.cfg.Media.SourceRef(freshCtx)
		freshCancel()
		if sourceErr != nil || current != sourceRef {
			status := "source_changed"
			if sourceErr != nil {
				status = "unavailable"
			}
			for i := range page.Items {
				if page.Items[i].Orphaned {
					continue
				}
				page.Items[i].SourceRef = ""
				if sourceErr != nil || page.Items[i].MetadataStatus != "missing" {
					page.Items[i].MetadataStatus = status
				}
			}
		}
	}
	return e.JSON(http.StatusOK, page)
}
