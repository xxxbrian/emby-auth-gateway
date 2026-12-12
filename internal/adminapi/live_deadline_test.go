package adminapi

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminauth"
)

func TestLiveRenewsWriteDeadlineAcrossFrames(t *testing.T) {
	t.Parallel()
	handler, cookie, sessions := historyHandler(t, nil, nil)
	server := httptest.NewUnstartedServer(handler)
	server.Config.WriteTimeout = liveInterval / 2
	server.Start()
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 8*liveInterval)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/admin/api/v1/live", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookie)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("live status = %d, want 200", resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	for frame := 1; frame <= 3; frame++ {
		if line, err := reader.ReadString('\n'); err != nil || !strings.HasPrefix(line, "data: {") {
			t.Fatalf("frame %d = %q, %v", frame, line, err)
		}
		if line, err := reader.ReadString('\n'); err != nil || line != "\n" {
			t.Fatalf("frame %d separator = %q, %v", frame, line, err)
		}
	}
	sessions.Delete(cookie.Value)
	if line, err := reader.ReadString('\n'); err != nil || line != "event: session\n" {
		t.Fatalf("expired-session frame = %q, %v", line, err)
	}
	if line, err := reader.ReadString('\n'); err != nil || line != "data: expired\n" {
		t.Fatalf("expired-session data = %q, %v", line, err)
	}
}

func TestLiveStopsOnStalledFlush(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sessions := adminauth.NewStore(1)
		session, err := sessions.Create("example-token", adminauth.Claims{SuperuserID: "superuser"})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 8*liveInterval)
		defer cancel()
		writer := &stalledLiveWriter{ResponseRecorder: httptest.NewRecorder()}
		event := liveEvent(ctx, writer, session)
		server := &Server{cfg: Config{Sessions: sessions}}
		if err := server.handleLive(event); err != nil {
			t.Fatal(err)
		}
		if !writer.flushed || writer.deadline.IsZero() || ctx.Err() != nil {
			t.Fatalf("flush attempted = %v, deadline = %v, context error = %v", writer.flushed, writer.deadline, ctx.Err())
		}
	})
}

func TestLiveSkipsFirstFrameWhenCanceled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	writer := httptest.NewRecorder()
	event := liveEvent(ctx, writer, &adminauth.Session{})
	server := &Server{}
	if err := server.handleLive(event); err != nil {
		t.Fatal(err)
	}
	if body := writer.Body.String(); body != "" {
		t.Fatalf("canceled request wrote %q", body)
	}
}

func liveEvent(ctx context.Context, writer http.ResponseWriter, session *adminauth.Session) *core.RequestEvent {
	event := &core.RequestEvent{Event: router.Event{
		Request:  httptest.NewRequest(http.MethodGet, "/admin/api/v1/live", nil).WithContext(ctx),
		Response: writer,
	}}
	event.Set(ctxSessionKey, session)
	return event
}

type stalledLiveWriter struct {
	*httptest.ResponseRecorder
	deadline time.Time
	flushed  bool
}

func (w *stalledLiveWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func (w *stalledLiveWriter) FlushError() error {
	w.flushed = true
	time.Sleep(time.Until(w.deadline))
	return os.ErrDeadlineExceeded
}
