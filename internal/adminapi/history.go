package adminapi

import (
	"context"
	"encoding/json"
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

const (
	liveInterval        = 2 * time.Second
	liveRevalidateEvery = time.Minute
	maxFilterLength     = 255
)

// liveFrame is the single real-time feed of the admin UI: current health and
// capacity plus everything currently playing. It carries no chart series;
// charts come from /history/metrics.
type liveFrame struct {
	Overview  adminSnapshot        `json:"overview"`
	Playbacks []telemetry.Playback `json:"playbacks"`
	Transfers []adminTransfer      `json:"transfers"`
}

func (s *Server) liveFrame() liveFrame {
	frame := liveFrame{Playbacks: []telemetry.Playback{}, Transfers: s.activeTransfers()}
	if s.cfg.Telemetry != nil {
		frame.Overview = adminSnapshot{Snapshot: s.cfg.Telemetry.LiveSnapshot(), MediaBuffer: s.mediaBufferAggregate()}
		if items := s.cfg.Telemetry.ActivePlaybacks(); items != nil {
			frame.Playbacks = items
		}
	} else {
		frame.Overview = adminSnapshot{MediaBuffer: s.mediaBufferAggregate()}
	}
	return frame
}

// handleLive streams liveFrame every two seconds. Each frame keeps the admin
// session alive (an open dashboard is in use); the superuser token is
// re-validated every minute and the stream ends when the session does.
func (s *Server) handleLive(e *core.RequestEvent) error {
	sess := sessionFromEvent(e)
	if sess == nil {
		return e.UnauthorizedError("not authenticated", nil)
	}
	w, r := e.Response, e.Request
	flusher, ok := w.(http.Flusher)
	if !ok {
		return e.InternalServerError("streaming unsupported", nil)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	write := func() bool {
		b, err := json.Marshal(s.liveFrame())
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	if !write() {
		return nil
	}
	ticker := time.NewTicker(liveInterval)
	defer ticker.Stop()
	lastCheck := time.Now()
	for {
		select {
		case <-r.Context().Done():
			return nil
		case <-ticker.C:
			current, err := s.cfg.Sessions.Touch(sess.ID)
			if err != nil {
				_, _ = fmt.Fprint(w, "event: session\ndata: expired\n\n")
				flusher.Flush()
				return nil
			}
			if time.Since(lastCheck) >= liveRevalidateEvery {
				lastCheck = time.Now()
				// Revalidate the token the session holds now: reauth swaps it in place.
				record, err := e.App.FindAuthRecordByToken(current.Token, core.TokenTypeAuth)
				if err != nil || record == nil || !record.IsSuperuser() {
					s.cfg.Sessions.Delete(sess.ID)
					_, _ = fmt.Fprint(w, "event: session\ndata: expired\n\n")
					flusher.Flush()
					return nil
				}
			}
			if !write() {
				return nil
			}
		}
	}
}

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

func (s *Server) historyUnavailable(e *core.RequestEvent) error {
	return e.JSON(http.StatusServiceUnavailable, map[string]string{"error": "history_unavailable", "message": "Admin history is unavailable"})
}

func historyError(e *core.RequestEvent, err error) error {
	switch {
	case errors.Is(err, history.ErrInvalidRange):
		return e.JSON(http.StatusBadRequest, map[string]string{"error": "invalid_range", "message": "invalid time range"})
	case errors.Is(err, history.ErrInvalidCursor):
		return e.JSON(http.StatusBadRequest, map[string]string{"error": "invalid_cursor", "message": "invalid cursor"})
	case errors.Is(err, history.ErrNotFound):
		return e.JSON(http.StatusNotFound, map[string]string{"error": "not_found", "message": "record not found"})
	case errors.Is(err, context.DeadlineExceeded):
		return e.JSON(http.StatusServiceUnavailable, map[string]string{"error": "query_timeout", "message": "history query timed out"})
	default:
		return e.InternalServerError("history query failed", err)
	}
}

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
		return s.historyUnavailable(e)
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
		return historyError(e, err)
	}
	return e.JSON(http.StatusOK, res)
}

func (s *Server) handleHistorySummary(e *core.RequestEvent) error {
	if s.cfg.History == nil {
		return s.historyUnavailable(e)
	}
	from, to, err := parseWindow(e, 7*24*time.Hour)
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	res, err := s.cfg.History.PlaybackSummary(e.Request.Context(), from, to)
	if err != nil {
		return historyError(e, err)
	}
	return e.JSON(http.StatusOK, res)
}

func (s *Server) handleHistoryPlaybacks(e *core.RequestEvent) error {
	if s.cfg.History == nil {
		return s.historyUnavailable(e)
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
		return historyError(e, err)
	}
	return e.JSON(http.StatusOK, page)
}

func (s *Server) handleHistoryPlayback(e *core.RequestEvent) error {
	if s.cfg.History == nil {
		return s.historyUnavailable(e)
	}
	id := e.Request.PathValue("id")
	if id == "" || len(id) > 32 {
		return e.BadRequestError("invalid id", nil)
	}
	res, err := s.cfg.History.Playback(e.Request.Context(), id)
	if err != nil {
		return historyError(e, err)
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
		return s.historyUnavailable(e)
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
		return e.JSON(http.StatusBadRequest, map[string]string{"error": "invalid_outcome", "message": "invalid outcome"})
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
		return historyError(e, err)
	}
	return e.JSON(http.StatusOK, page)
}

func (s *Server) handleHistoryStatus(e *core.RequestEvent) error {
	if s.cfg.HistoryStatus == nil {
		return s.historyUnavailable(e)
	}
	return e.JSON(http.StatusOK, s.cfg.HistoryStatus())
}
