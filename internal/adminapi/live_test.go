package adminapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminauth"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
)

func TestLiveSubscribersShareCurrentFrame(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var builds atomic.Int32
		handler := liveTestHandler(t, func() { builds.Add(1) })
		first := startLiveClient(t, handler, nil, nil)
		initial := first.next(t)
		if !first.deadline.After(time.Now()) {
			t.Fatal("first frame lacked a write deadline")
		}

		time.Sleep(liveInterval / 2)
		second := startLiveClient(t, handler, nil, nil)
		if got := second.next(t); got != initial || builds.Load() != 1 {
			t.Fatalf("late join: builds = %d, shared initial frame = %t", builds.Load(), got == initial)
		}
		time.Sleep(liveInterval / 2)
		current := first.next(t)
		if got := second.next(t); got != current || current == initial || builds.Load() != 2 {
			t.Fatalf("first tick: builds = %d, shared current frame = %t, frame advanced = %t", builds.Load(), got == current, current != initial)
		}

		first.stop()
		second.stop()
		time.Sleep(3 * liveInterval)
		if got := builds.Load(); got != 2 {
			t.Fatalf("builds while idle = %d, want 2", got)
		}
		rejoined := startLiveClient(t, handler, nil, nil)
		if got := rejoined.next(t); got == current || builds.Load() != 3 {
			t.Fatalf("restart: builds = %d, frame advanced = %t", builds.Load(), got != current)
		}
	})
}

func TestLiveSlowSubscriberSkipsToLatestFrame(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		handler := liveTestHandler(t, func() {})
		release := make(chan struct{})
		slow := startLiveClient(t, handler, nil, release)
		synctest.Wait()
		fast := startLiveClient(t, handler, nil, nil)
		initial := fast.next(t)
		time.Sleep(3 * liveInterval)
		var latest string
		for range 3 {
			latest = fast.next(t)
		}
		close(release)
		if got := slow.next(t); got != initial {
			t.Fatal("blocked write did not retain its original frame")
		}
		if got := slow.next(t); got != latest {
			t.Fatal("slow subscriber did not skip to the latest frame")
		}
		slow.stop()
		time.Sleep(liveInterval)
		if got := fast.next(t); got == latest {
			t.Fatal("remaining subscriber did not advance after disconnect")
		}
	})
}

func TestLiveSubscriberChurnDuringBuild(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var builds atomic.Int32
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		handler := liveTestHandler(t, func() {
			if builds.Add(1) == 1 {
				<-release
			}
		})
		initial := startLiveClient(t, handler, nil, nil)
		synctest.Wait()
		initial.cancel()
		initial.requireDone(t)
		for range 3 {
			var clients [8]*liveTestClient
			for index := range clients {
				clients[index] = startLiveClient(t, handler, nil, nil)
			}
			synctest.Wait()
			for _, client := range clients {
				client.stop()
			}
		}
		first := startLiveClient(t, handler, nil, nil)
		second := startLiveClient(t, handler, nil, nil)
		synctest.Wait()
		if got := builds.Load(); got != 1 {
			t.Fatalf("builds with a producer still in flight = %d, want 1", got)
		}
		unblock()
		if got, want := first.next(t), second.next(t); got != want || builds.Load() != 2 {
			t.Fatalf("builds after restart = %d, shared frame = %t", builds.Load(), got == want)
		}
	})
}

func TestLiveFirstFrameChecksRevokedSession(t *testing.T) {
	t.Parallel()
	reg := telemetry.New(nil)
	handler, revoked, sessions := historyHandler(t, nil, reg)
	prior, err := sessions.Get(revoked.Value)
	if err != nil {
		t.Fatal(err)
	}
	valid, err := sessions.Create(prior.Token, adminauth.Claims{SuperuserID: prior.SuperuserID})
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		reg.SetTranscodingProvider(func() transcode.Observation {
			<-release
			return transcode.Observation{}
		})
		first := startLiveClient(t, handler, revoked, nil)
		second := startLiveClient(t, handler, &http.Cookie{Name: adminauth.CookieDev, Value: valid.ID}, nil)
		synctest.Wait()
		sessions.Delete(revoked.Value)
		close(release)
		if got := first.next(t); got != "event: session\ndata: expired\n\n" {
			t.Fatal("revoked subscriber did not receive expiration as its first event")
		}
		if got := second.next(t); !strings.HasPrefix(got, "data: {") {
			t.Fatal("valid subscriber did not receive the first data frame")
		}
	})
}

func TestLiveProducerContainsSamplerPanic(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var failure sync.Once
		handler := liveTestHandler(t, func() {
			failure.Do(func() { panic("synthetic sampler failure") })
		})
		first := startLiveClient(t, handler, nil, nil)
		first.requireDone(t)
		if len(first.frames) != 0 {
			t.Fatal("failed build wrote a frame")
		}
		later := startLiveClient(t, handler, nil, nil)
		if got := later.next(t); !strings.HasPrefix(got, "data: {") {
			t.Fatal("later subscriber did not receive data after the panic")
		}
	})
}

func TestLiveSubscribersAuthorizeIndependently(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	firstAdmin := createSuperuser(t, app, "first-live@example.test", "FirstPassword1!")
	secondAdmin := createSuperuser(t, app, "second-live@example.test", "SecondPassword1!")
	sessions := adminauth.NewStore(10)
	handler := buildHandler(t, app, sessions)
	synctest.Test(t, func(t *testing.T) {
		anonymous := get(t, handler, &http.Cookie{Name: adminauth.CookieDev, Value: "unknown"}, apiPrefix+"/live")
		decodeEnvelope(t, anonymous, http.StatusUnauthorized, "unauthorized")

		firstCookie := liveTestCookie(t, sessions, firstAdmin)
		secondCookie := liveTestCookie(t, sessions, secondAdmin)
		first := startLiveClient(t, handler, firstCookie, nil)
		second := startLiveClient(t, handler, secondCookie, nil)
		first.next(t)
		second.next(t)
		started := time.Now()

		firstAdmin.RefreshTokenKey()
		if err := app.Save(firstAdmin); err != nil {
			t.Fatal(err)
		}
		time.Sleep(liveRevalidateEvery)
		synctest.Wait()
		if !first.deadline.After(time.Now()) || !second.deadline.After(time.Now()) {
			t.Fatal("data or expiration event lacked a refreshed deadline")
		}
		var firstLast, secondLast string
		for range len(first.frames) {
			firstLast = <-first.frames
		}
		for range len(second.frames) {
			secondLast = <-second.frames
		}
		if firstLast != "event: session\ndata: expired\n\n" || secondLast == "" || firstLast == secondLast {
			t.Fatalf("revoked stream ended with %q, valid stream sent a frame = %t", firstLast, secondLast != "" && firstLast != secondLast)
		}
		first.requireDone(t)
		if _, err := sessions.Get(firstCookie.Value); err != adminauth.ErrSessionMissing {
			t.Fatalf("revoked session lookup = %v, want missing", err)
		}
		if session, err := sessions.Get(secondCookie.Value); err != nil || !session.LastSeen.After(started) {
			t.Fatalf("valid session was not touched: %v", err)
		}
	})
}

func liveTestHandler(t *testing.T, sample func()) http.Handler {
	t.Helper()
	reg := telemetry.New(nil)
	reg.SetTranscodingProvider(func() transcode.Observation {
		sample()
		return transcode.Observation{}
	})
	sessions := adminauth.NewStore(10)
	session, err := sessions.Create("fixture-token", adminauth.Claims{SuperuserID: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{cfg: Config{Sessions: sessions, Telemetry: reg}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		event := &core.RequestEvent{}
		event.Request, event.Response = r, w
		event.Set(ctxSessionKey, session)
		if err := server.handleLive(event); err != nil {
			t.Error(err)
		}
	})
}

func liveTestCookie(t *testing.T, sessions *adminauth.Store, record *core.Record) *http.Cookie {
	t.Helper()
	token, err := record.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	session, err := sessions.Create(token, adminauth.Claims{SuperuserID: record.Id})
	if err != nil {
		t.Fatal(err)
	}
	return &http.Cookie{Name: adminauth.CookieDev, Value: session.ID}
}

type liveTestClient struct {
	*httptest.ResponseRecorder
	frames   chan string
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	unblock  <-chan struct{}
	deadline time.Time
}

func startLiveClient(t *testing.T, handler http.Handler, cookie *http.Cookie, unblock <-chan struct{}) *liveTestClient {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	client := &liveTestClient{
		ResponseRecorder: httptest.NewRecorder(),
		frames:           make(chan string, int(liveRevalidateEvery/liveInterval)+2),
		ctx:              ctx,
		cancel:           cancel,
		done:             make(chan struct{}),
		unblock:          unblock,
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, apiPrefix+"/live", nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	go func() {
		defer close(client.done)
		handler.ServeHTTP(client, req)
	}()
	t.Cleanup(client.stop)
	return client
}

func (client *liveTestClient) stop() {
	client.cancel()
	<-client.done
}

func (client *liveTestClient) requireDone(t *testing.T) {
	t.Helper()
	synctest.Wait()
	select {
	case <-client.done:
	default:
		t.Fatal("live subscriber did not exit")
	}
}

func (client *liveTestClient) Write(data []byte) (int, error) {
	if client.unblock != nil {
		select {
		case <-client.unblock:
			client.unblock = nil
		case <-client.ctx.Done():
			return 0, client.ctx.Err()
		}
	}
	return client.ResponseRecorder.Write(data)
}

func (client *liveTestClient) Flush() {
	client.frames <- client.Body.String()
	client.Body.Reset()
}

func (client *liveTestClient) SetWriteDeadline(deadline time.Time) error {
	client.deadline = deadline
	return nil
}

func (client *liveTestClient) next(t *testing.T) string {
	t.Helper()
	synctest.Wait()
	select {
	case frame := <-client.frames:
		return frame
	default:
		t.Fatal("no live frame ready")
		return ""
	}
}
