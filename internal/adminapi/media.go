package adminapi

import (
	"net/http"
	"strings"

	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminmedia"
)

var (
	errMediaUnavailable      = newAPIError(http.StatusServiceUnavailable, "media_unavailable", "Media catalogue is unavailable")
	errMediaImageUnavailable = newAPIError(http.StatusServiceUnavailable, "media_unavailable", "Media image is unavailable")
)

func (s *Server) handleMediaItems(e *core.RequestEvent) error {
	ids, err := adminmedia.ValidateIDs(strings.Split(e.Request.URL.Query().Get("ids"), ","))
	if err != nil {
		return badRequest("invalid_media_id", "Provide 1 to 50 valid media IDs")
	}
	if s.cfg.Media == nil {
		return errMediaUnavailable
	}
	items, err := s.cfg.Media.Items(e.Request.Context(), e.Request.URL.Query().Get("source_ref"), ids, false)
	if err != nil {
		return badRequest("invalid_media_request", "Invalid media request")
	}
	return e.JSON(http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleMediaItem(e *core.RequestEvent) error {
	id := e.Request.PathValue("id")
	if !adminmedia.ValidID(id) {
		return badRequest("invalid_media_id", "Invalid media ID")
	}
	if s.cfg.Media == nil {
		return errMediaUnavailable
	}
	items, err := s.cfg.Media.Items(e.Request.Context(), e.Request.URL.Query().Get("source_ref"), []string{id}, true)
	if err != nil {
		return badRequest("invalid_media_request", "Invalid media request")
	}
	return e.JSON(http.StatusOK, items[0])
}

func (s *Server) handleMediaImage(e *core.RequestEvent) error {
	if s.cfg.Media == nil {
		return errMediaImageUnavailable
	}
	q := e.Request.URL.Query()
	size := q.Get("size")
	if size == "" {
		size = "small"
	}
	data, contentType, status := s.cfg.Media.Image(e.Request.Context(), q.Get("source_ref"), e.Request.PathValue("id"), e.Request.PathValue("type"), size)
	if status != http.StatusOK {
		if status != http.StatusBadRequest && status != http.StatusNotFound && status != http.StatusConflict {
			return errMediaImageUnavailable
		}
		return newAPIError(status, codeForStatus(status), "Media image is unavailable")
	}
	e.Response.Header().Set("Content-Type", contentType)
	e.Response.Header().Set("Cache-Control", "private, no-store")
	e.Response.WriteHeader(http.StatusOK)
	_, err := e.Response.Write(data)
	return err
}
