package adminapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/history"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

// HistoryReader is the persisted admin history query surface.
type HistoryReader interface {
	Metrics(ctx context.Context, from, to time.Time, step time.Duration) (history.MetricsResult, error)
	PlaybackSummary(ctx context.Context, from, to time.Time) (history.PlaybackSummary, error)
	Playbacks(ctx context.Context, q history.PlaybackQuery) (history.PlaybackPage, error)
	Playback(ctx context.Context, id string) (history.PlaybackDetail, error)
	Streams(ctx context.Context, q history.StreamQuery) (history.StreamPage, error)
}

const maxFilterLength = 255

func parseTimeParam(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// parseWindow reads from/to with a default span ending now.
func parseWindow(e *core.RequestEvent, defaultSpan time.Duration) (time.Time, time.Time, error) {
	q := e.Request.URL.Query()
	from, err := parseTimeParam(q.Get("from"))
	if err != nil {
		return time.Time{}, time.Time{}, errors.New("invalid from")
	}
	to, err := parseTimeParam(q.Get("to"))
	if err != nil {
		return time.Time{}, time.Time{}, errors.New("invalid to")
	}
	if to.IsZero() {
		to = time.Now().UTC()
	}
	if from.IsZero() {
		from = to.Add(-defaultSpan)
	}
	if !from.Before(to) {
		return time.Time{}, time.Time{}, errors.New("from must be before to")
	}
	return from, to, nil
}

var errHistoryUnavailable = newAPIError(http.StatusServiceUnavailable, "history_unavailable", "Admin history is unavailable")

func filterParam(e *core.RequestEvent, name string) (string, error) {
	v := strings.TrimSpace(e.Request.URL.Query().Get(name))
	if len(v) > maxFilterLength {
		return "", fmt.Errorf("%s is too long", name)
	}
	return v, nil
}

func limitParam(e *core.RequestEvent) (int, error) {
	v := e.Request.URL.Query().Get("limit")
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, errors.New("invalid limit")
	}
	return n, nil
}

func (s *Server) handleHistoryMetrics(e *core.RequestEvent) error {
	if s.cfg.History == nil {
		return errHistoryUnavailable
	}
	from, to, err := parseWindow(e, 24*time.Hour)
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	var step time.Duration
	if v := e.Request.URL.Query().Get("step"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return e.BadRequestError("invalid step", nil)
		}
		step = time.Duration(n) * time.Second
	}
	res, err := s.cfg.History.Metrics(e.Request.Context(), from, to, step)
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, res)
}

func (s *Server) handleHistorySummary(e *core.RequestEvent) error {
	if s.cfg.History == nil {
		return errHistoryUnavailable
	}
	from, to, err := parseWindow(e, 7*24*time.Hour)
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	res, err := s.cfg.History.PlaybackSummary(e.Request.Context(), from, to)
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, res)
}

func (s *Server) handleHistoryPlaybacks(e *core.RequestEvent) error {
	if s.cfg.History == nil {
		return errHistoryUnavailable
	}
	q := e.Request.URL.Query()
	from, err := parseTimeParam(q.Get("from"))
	if err != nil {
		return e.BadRequestError("invalid from", nil)
	}
	to, err := parseTimeParam(q.Get("to"))
	if err != nil {
		return e.BadRequestError("invalid to", nil)
	}
	f := history.PlaybackQuery{From: from, To: to, Cursor: q.Get("cursor")}
	for name, dst := range map[string]*string{"user_id": &f.UserID, "item_id": &f.ItemID, "q": &f.Search} {
		if *dst, err = filterParam(e, name); err != nil {
			return e.BadRequestError(err.Error(), nil)
		}
	}
	if f.Limit, err = limitParam(e); err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	page, err := s.cfg.History.Playbacks(e.Request.Context(), f)
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, page)
}

func (s *Server) handleHistoryPlayback(e *core.RequestEvent) error {
	if s.cfg.History == nil {
		return errHistoryUnavailable
	}
	id := e.Request.PathValue("id")
	if id == "" || len(id) > 32 {
		return e.BadRequestError("invalid id", nil)
	}
	res, err := s.cfg.History.Playback(e.Request.Context(), id)
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, res)
}

var streamOutcomes = map[string]bool{"": true, "errors": true}

func init() {
	for _, o := range []telemetry.MediaBufferOutcome{telemetry.OutcomeSuccess, telemetry.OutcomeCanceled, telemetry.OutcomeUpstreamError, telemetry.OutcomeDownstreamError, telemetry.OutcomeShortWrite, telemetry.OutcomeLengthMismatch, telemetry.OutcomeInvalidRead, telemetry.OutcomeInvalidWrite, telemetry.OutcomeNoProgress, telemetry.OutcomeInvariantError} {
		streamOutcomes[string(o)] = true
	}
}

func (s *Server) handleHistoryStreams(e *core.RequestEvent) error {
	if s.cfg.History == nil {
		return errHistoryUnavailable
	}
	q := e.Request.URL.Query()
	from, err := parseTimeParam(q.Get("from"))
	if err != nil {
		return e.BadRequestError("invalid from", nil)
	}
	to, err := parseTimeParam(q.Get("to"))
	if err != nil {
		return e.BadRequestError("invalid to", nil)
	}
	f := history.StreamQuery{From: from, To: to, Cursor: q.Get("cursor"), Outcome: q.Get("outcome")}
	if !streamOutcomes[f.Outcome] {
		return badRequest("invalid_outcome", "Invalid outcome")
	}
	for name, dst := range map[string]*string{"user_id": &f.UserID, "item_id": &f.ItemID} {
		if *dst, err = filterParam(e, name); err != nil {
			return e.BadRequestError(err.Error(), nil)
		}
	}
	if f.Limit, err = limitParam(e); err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	page, err := s.cfg.History.Streams(e.Request.Context(), f)
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, page)
}

func (s *Server) handleHistoryStatus(e *core.RequestEvent) error {
	if s.cfg.HistoryStatus == nil {
		return errHistoryUnavailable
	}
	return e.JSON(http.StatusOK, s.cfg.HistoryStatus())
}
