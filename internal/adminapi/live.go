package adminapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

const (
	liveInterval        = 2 * time.Second
	liveRevalidateEvery = time.Minute
	liveWriteTimeout    = 10 * time.Second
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

// liveHub owns one producer across successive groups of subscribers. Only a
// group with subscribers can retain a frame, and the producer discards any
// build still in flight when that group empties.
type liveHub struct {
	mu      sync.Mutex
	active  *liveGroup
	running bool
}

type liveGroup struct {
	subscribers int
	idle        chan struct{}
	changed     chan struct{}
	latest      *liveEvent
}

// liveEvent holds the immutable wire payload shared by all subscribers.
type liveEvent struct {
	data []byte
}

func (s *Server) subscribeLive() *liveGroup {
	hub := &s.live
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.active == nil {
		hub.active = &liveGroup{idle: make(chan struct{}), changed: make(chan struct{})}
	}
	hub.active.subscribers++
	if !hub.running {
		hub.running = true
		go s.runLive()
	}
	return hub.active
}

func (s *Server) unsubscribeLive(group *liveGroup) {
	s.live.mu.Lock()
	defer s.live.mu.Unlock()
	group.subscribers--
	if group.subscribers == 0 {
		s.live.active = nil
		group.latest = nil
		close(group.idle)
	}
}

func (s *Server) currentLiveEvent(group *liveGroup) (*liveEvent, <-chan struct{}) {
	s.live.mu.Lock()
	defer s.live.mu.Unlock()
	return group.latest, group.changed
}

func (s *Server) runLive() {
	for {
		s.live.mu.Lock()
		group := s.live.active
		if group == nil {
			s.live.running = false
			s.live.mu.Unlock()
			return
		}
		s.live.mu.Unlock()
		s.publishLive(group)
	}
}

func (s *Server) publishLive(group *liveGroup) {
	ticker := time.NewTicker(liveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-group.idle:
			return
		default:
		}

		var event bytes.Buffer
		event.WriteString("data: ")
		frame := &liveEvent{}
		if err := json.NewEncoder(&event).Encode(s.liveFrame()); err == nil {
			event.WriteByte('\n')
			frame.data = event.Bytes()
		}

		s.live.mu.Lock()
		if s.live.active != group {
			s.live.mu.Unlock()
			return
		}
		group.latest = frame
		close(group.changed)
		group.changed = make(chan struct{})
		s.live.mu.Unlock()

		select {
		case <-group.idle:
			return
		case <-ticker.C:
		}
	}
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
	group := s.subscribeLive()
	defer s.unsubscribeLive(group)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(w)
	write := func(data []byte) bool {
		if err := controller.SetWriteDeadline(time.Now().Add(liveWriteTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return false
		}
		if _, err := w.Write(data); err != nil {
			return false
		}
		return controller.Flush() == nil
	}

	var last <-chan struct{}
	var lastCheck time.Time
	for {
		frame, changed := s.currentLiveEvent(group)
		if frame == nil || changed == last {
			select {
			case <-ctx.Done():
				return nil
			case <-changed:
				continue
			}
		}
		if ctx.Err() != nil {
			return nil
		}
		if last != nil {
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
		}
		if len(frame.data) == 0 || !write(frame.data) {
			return nil
		}
		if last == nil {
			lastCheck = time.Now()
		}
		last = changed
	}
}
