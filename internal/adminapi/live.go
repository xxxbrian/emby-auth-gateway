package adminapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

const (
	liveInterval        = 2 * time.Second
	liveRevalidateEvery = time.Minute
	liveWriteTimeout    = 2 * liveInterval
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
	transfers := s.activeTransfers()
	overview := adminSnapshot{Snapshot: s.cfg.Telemetry.LiveSnapshot(), MediaBuffer: s.mediaBufferAggregate()}
	playbacks := s.cfg.Telemetry.ActivePlaybacks()
	if playbacks == nil {
		playbacks = []telemetry.Playback{}
	}
	return liveFrame{Overview: overview, Playbacks: playbacks, Transfers: transfers}
}

// liveHub owns one producer across successive groups of subscribers. Only a
// group with subscribers can retain a frame, and the producer discards any
// build still in flight when that group empties.
type liveHub struct {
	mu      sync.Mutex
	active  *liveGroup
	done    chan struct{}
	stopped bool
}

type liveGroup struct {
	subscribers int
	idle        chan struct{}
	changed     chan struct{}
	latest      []byte
}

// CloseLive stops subscriptions and waits for any in-flight frame build.
func (s *Server) CloseLive(ctx context.Context) error {
	hub := &s.live
	hub.mu.Lock()
	hub.stopped = true
	hub.discardGroup()
	done := hub.done
	hub.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return fmt.Errorf("stop admin live producer: %w", ctx.Err())
		}
	}
	return nil
}

func (s *Server) subscribeLive(ctx context.Context) *liveGroup {
	hub := &s.live
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.stopped || ctx.Err() != nil {
		return nil
	}
	if hub.active == nil {
		hub.active = &liveGroup{idle: make(chan struct{}), changed: make(chan struct{})}
	}
	hub.active.subscribers++
	if hub.done == nil {
		hub.done = make(chan struct{})
		go s.runLive()
	}
	return hub.active
}

func (s *Server) unsubscribeLive(group *liveGroup) {
	s.live.mu.Lock()
	defer s.live.mu.Unlock()
	group.subscribers--
	if group.subscribers == 0 && s.live.active == group {
		s.live.discardGroup()
	}
}

func (hub *liveHub) discardGroup() {
	if group := hub.active; group != nil {
		group.latest = nil
		close(group.idle)
		hub.active = nil
	}
}

func (s *Server) runLive() {
	hub := &s.live
	ticker := time.NewTicker(liveInterval)
	hub.mu.Lock()
	var lastGroup *liveGroup
	for hub.active != nil {
		group := hub.active
		if group != lastGroup {
			ticker.Reset(liveInterval)
			lastGroup = group
		}
		hub.mu.Unlock()

		frame := s.buildLivePayload()
		hub.mu.Lock()
		if hub.active != group {
			continue
		}
		if frame == nil {
			hub.discardGroup()
			continue
		}
		group.latest = frame
		close(group.changed)
		group.changed = make(chan struct{})
		hub.mu.Unlock()

		select {
		case <-group.idle:
		case <-ticker.C:
		}
		hub.mu.Lock()
	}
	ticker.Stop()
	close(hub.done)
	hub.done = nil
	hub.mu.Unlock()
}

func (s *Server) buildLivePayload() []byte {
	defer func() {
		if failure := recover(); failure != nil {
			slog.Error("admin live frame construction panicked", "panic_type", fmt.Sprintf("%T", failure))
		}
	}()
	var event bytes.Buffer
	event.WriteString("data: ")
	if err := json.NewEncoder(&event).Encode(s.liveFrame()); err != nil {
		return nil
	}
	event.WriteByte('\n')
	return event.Bytes()
}

func (s *Server) handleLive(e *core.RequestEvent) error {
	sess := sessionFromEvent(e)
	if sess == nil {
		return e.UnauthorizedError("not authenticated", nil)
	}
	w, ctx := e.Response, e.Request.Context()
	if _, ok := w.(http.Flusher); !ok {
		return e.InternalServerError("streaming unsupported", nil)
	}
	lastCheck := time.Now()
	group := s.subscribeLive(ctx)
	if group == nil {
		return nil
	}
	defer s.unsubscribeLive(group)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	write := func(data []byte) bool {
		if err := controller.SetWriteDeadline(time.Now().Add(liveWriteTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-group.idle:
			return false
		default:
		}
		if _, err := w.Write(data); err != nil {
			return false
		}
		return controller.Flush() == nil
	}

	var last <-chan struct{}
	for {
		s.live.mu.Lock()
		frame, changed := group.latest, group.changed
		s.live.mu.Unlock()
		if frame == nil || changed == last {
			select {
			case <-ctx.Done():
				return nil
			case <-group.idle:
				return nil
			case <-changed:
				continue
			}
		}
		if ctx.Err() != nil {
			return nil
		}
		_, err := s.cfg.Sessions.Touch(sess.ID)
		if err == nil && time.Since(lastCheck) >= liveRevalidateEvery {
			lastCheck = time.Now()
			_, err = s.loadSession(e)
			if err != nil && !errors.Is(err, errInvalidSuperuserToken) {
				return err
			}
		}
		if err != nil {
			write([]byte("event: session\ndata: expired\n\n"))
			return nil
		}
		if !write(frame) {
			return nil
		}
		last = changed
	}
}
