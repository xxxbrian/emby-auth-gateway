package adminapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
	"github.com/pocketbase/pocketbase/tools/security"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminauth"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminquery"
	"github.com/xxxbrian/emby-auth-gateway/internal/controlplane"
	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

type reauthFixture struct {
	app      core.App
	su       *core.Record
	sessions *adminauth.Store
	h        http.Handler
	cookie   *http.Cookie
	csrf     string
}

func newReauthFixture(t *testing.T, acquire func(context.Context, bool) (func(bool), error)) *reauthFixture {
	t.Helper()
	app := newTestApp(t)
	su := createSuperuser(t, app, "reauth@example.test", "SuperSecret1!")
	sessions := adminauth.NewStore(10)
	srv, err := New(Config{
		App:                app,
		Sessions:           sessions,
		Query:              adminquery.New(app, 2),
		StartedAt:          time.Now().UTC(),
		BootID:             "test-boot",
		AcquireReconfigure: acquire,
	})
	if err != nil {
		t.Fatal(err)
	}
	r, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	srv.Mount(r)
	h, err := r.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	f := &reauthFixture{app: app, su: su, sessions: sessions, h: h}
	rr := f.do(t, http.MethodPost, "/admin/api/v1/session", map[string]string{"token": f.freshToken(t)}, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("session create code=%d body=%s", rr.Code, rr.Body.String())
	}
	var created map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &created)
	f.csrf, _ = created["csrf"].(string)
	for _, c := range rr.Result().Cookies() {
		if c.Name == adminauth.CookieDev {
			f.cookie = c
		}
	}
	if f.cookie == nil || f.csrf == "" {
		t.Fatal("missing session cookie or csrf")
	}
	return f
}

func (f *reauthFixture) freshToken(t *testing.T) string {
	t.Helper()
	token, err := f.su.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (f *reauthFixture) credentialToken(t *testing.T, method string) string {
	t.Helper()
	rr := httptest.NewRecorder()
	event := &core.RequestEvent{App: f.app, Event: router.Event{Request: httptest.NewRequest(http.MethodPost, "/", nil), Response: rr}}
	if err := apis.RecordAuthResponse(event, f.su, method, nil); err != nil {
		t.Fatal(err)
	}
	token, _ := decodeObject(t, rr)["token"].(string)
	return token
}

// tokenIssuedAgo signs a refreshable superuser auth token as if issued `ago` earlier.
func (f *reauthFixture) tokenIssuedAgo(t *testing.T, ago time.Duration) string {
	t.Helper()
	col := f.su.Collection()
	token, err := security.NewJWT(map[string]any{
		core.TokenClaimType:         core.TokenTypeAuth,
		core.TokenClaimId:           f.su.Id,
		core.TokenClaimCollectionId: col.Id,
		core.TokenClaimRefreshable:  true,
		credentialAuthTimeClaim:     time.Now().Add(-ago).Unix(),
	}, f.su.TokenKey()+col.AuthToken.Secret, col.AuthToken.DurationTime()-ago)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (f *reauthFixture) do(t *testing.T, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := withSameOrigin(httptest.NewRequest(method, path, bytes.NewReader(raw)))
	req.Header.Set("Content-Type", "application/json")
	if f.csrf != "" {
		req.Header.Set(adminauth.CSRFHeader, f.csrf)
	}
	if f.cookie != nil {
		req.AddCookie(f.cookie)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	f.h.ServeHTTP(rr, req)
	return rr
}

func (f *reauthFixture) ticket(t *testing.T) string {
	t.Helper()
	rr := f.do(t, http.MethodPost, "/admin/api/v1/session/reauth", map[string]string{"token": f.credentialToken(t, core.MFAMethodPassword)}, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("reauth code=%d body=%s", rr.Code, rr.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	ticket, _ := out["reauth_ticket"].(string)
	if ticket == "" {
		t.Fatalf("no ticket: %s", rr.Body.String())
	}
	return ticket
}

func TestReauthRefreshesSessionInPlace(t *testing.T) {
	f := newReauthFixture(t, noMediaGate)
	before, err := f.sessions.Get(f.cookie.Value)
	if err != nil {
		t.Fatal(err)
	}
	token := f.credentialToken(t, core.MFAMethodOTP)
	rr := f.do(t, http.MethodPost, "/admin/api/v1/session/reauth", map[string]string{"token": token}, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("reauth code=%d body=%s", rr.Code, rr.Body.String())
	}
	if cookies := rr.Result().Cookies(); len(cookies) != 0 {
		t.Fatalf("reauth must not rotate the cookie: %v", cookies)
	}
	var out map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	if out["csrf"] != f.csrf || out["reauth_ticket"] == "" {
		t.Fatalf("response=%v", out)
	}
	after, err := f.sessions.Get(f.cookie.Value)
	if err != nil {
		t.Fatalf("session gone after reauth: %v", err)
	}
	if after.ID != before.ID || after.CSRF != before.CSRF || after.Token != token {
		t.Fatalf("session not refreshed in place: before=%+v after=%+v", before, after)
	}
	// The original cookie and CSRF keep working.
	if rr := f.do(t, http.MethodGet, "/admin/api/v1/session", nil, nil); rr.Code != http.StatusOK {
		t.Fatalf("session after reauth code=%d", rr.Code)
	}
}

func TestReauthRejectsStaleOrStaticTokens(t *testing.T) {
	f := newReauthFixture(t, noMediaGate)
	if reauthTokenFresh(f.freshToken(t), time.Now()) {
		t.Fatal("a token without credential provenance should not qualify for reauth")
	}
	static, err := f.su.NewStaticAuthToken(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]string{
		"stale":  f.tokenIssuedAgo(t, 10*time.Minute),
		"static": static,
	} {
		rr := f.do(t, http.MethodPost, "/admin/api/v1/session/reauth", map[string]string{"token": token}, nil)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("%s: code=%d body=%s", name, rr.Code, rr.Body.String())
		}
	}
	// A token issued a moment ago is fresh.
	if rr := f.do(t, http.MethodPost, "/admin/api/v1/session/reauth", map[string]string{"token": f.tokenIssuedAgo(t, 30*time.Second)}, nil); rr.Code != http.StatusOK {
		t.Fatalf("recent token code=%d body=%s", rr.Code, rr.Body.String())
	}
}

// reconfigureUpstream is a fake Emby issuing a new token per login.
type reconfigureUpstream struct {
	*httptest.Server
	mu     sync.Mutex
	logins int
	events []string
}

func (u *reconfigureUpstream) record(event string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.events = append(u.events, event)
}

func (u *reconfigureUpstream) snapshot() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.events...)
}

func newReconfigureUpstream(t *testing.T, app core.App) *reconfigureUpstream {
	t.Helper()
	u := &reconfigureUpstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/System/Info/Public":
			_, _ = w.Write([]byte(`{"Id":"server","ServerName":"Test Emby","Version":"4.8.0"}`))
		case "/Users/AuthenticateByName":
			_, _ = io.Copy(io.Discard, r.Body)
			u.mu.Lock()
			u.logins++
			token := fmt.Sprintf("token-%d", u.logins)
			u.events = append(u.events, "login")
			u.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"AccessToken":%q,"ServerId":"server","User":{"Id":"backend-user"}}`, token)
		case "/Sessions/Logout":
			u.record("logout")
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(u.Close)
	if _, err := controlplane.ReconfigureUpstream(context.Background(), app, controlplane.UpstreamReconfigureInput{
		EmbyBaseURL: u.URL, BackendUsername: "backend", BackendPassword: "secret", AllowCreate: true,
	}); err != nil {
		t.Fatalf("seed upstream: %v", err)
	}
	u.mu.Lock()
	u.events = nil
	u.mu.Unlock()
	return u
}

func reconfigureBody(url string, force bool) map[string]any {
	return map[string]any{"emby_base_url": url, "backend_username": "backend2", "backend_password": "secret", "force": force}
}

func TestReconfigureKeepsTicketWhenRefusedBeforeTheSwap(t *testing.T) {
	var busy bool
	var upstream *reconfigureUpstream
	f := newReauthFixture(t, func(_ context.Context, force bool) (func(bool), error) {
		if busy {
			return nil, errors.New("active media")
		}
		upstream.record(fmt.Sprintf("gate force=%t", force))
		return func(swapped bool) { upstream.record(fmt.Sprintf("release swapped=%t", swapped)) }, nil
	})
	upstream = newReconfigureUpstream(t, f.app)
	ticket := f.ticket(t)
	reauth := map[string]string{adminauth.ReauthHeader: ticket}

	// Malformed URL: 400, ticket kept, nothing sent upstream.
	if rr := f.do(t, http.MethodPost, "/admin/api/v1/upstream/reconfigure", reconfigureBody("not a url", false), reauth); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad url code=%d body=%s", rr.Code, rr.Body.String())
	}
	// Active media without force: 409, ticket kept, no upstream login spent.
	busy = true
	rr := f.do(t, http.MethodPost, "/admin/api/v1/upstream/reconfigure", reconfigureBody(upstream.URL, false), reauth)
	if rr.Code != http.StatusConflict || !bytes.Contains(rr.Body.Bytes(), []byte("active_media_load")) {
		t.Fatalf("busy code=%d body=%s", rr.Code, rr.Body.String())
	}
	if events := upstream.snapshot(); len(events) != 0 {
		t.Fatalf("refused change reached upstream: %v", events)
	}
	// Forced, but the bounded wait runs out: 409, ticket kept, probe token logged out.
	rr = f.do(t, http.MethodPost, "/admin/api/v1/upstream/reconfigure", reconfigureBody(upstream.URL, true), reauth)
	if rr.Code != http.StatusConflict {
		t.Fatalf("forced busy code=%d body=%s", rr.Code, rr.Body.String())
	}
	if events := upstream.snapshot(); fmt.Sprint(events) != "[login logout]" {
		t.Fatalf("forced busy events=%v", events)
	}
	// Missing ticket: 403 before anything else.
	if rr := f.do(t, http.MethodPost, "/admin/api/v1/upstream/reconfigure", reconfigureBody(upstream.URL, false), nil); rr.Code != http.StatusForbidden {
		t.Fatalf("no ticket code=%d", rr.Code)
	}
	if err := f.sessions.CheckReauth(f.cookie.Value, ticket); err != nil {
		t.Fatalf("ticket spent by refused requests: %v", err)
	}

	// The retry with the same ticket succeeds; the gate wraps only the swap.
	busy = false
	upstream.mu.Lock()
	upstream.events = nil
	upstream.mu.Unlock()
	rr = f.do(t, http.MethodPost, "/admin/api/v1/upstream/reconfigure", reconfigureBody(upstream.URL, false), reauth)
	if rr.Code != http.StatusOK {
		t.Fatalf("retry code=%d body=%s", rr.Code, rr.Body.String())
	}
	// Pre-check (gate+release), probe login, gate+release around the swap, old token logout.
	want := "[gate force=false release swapped=false login gate force=false release swapped=true logout]"
	if events := upstream.snapshot(); fmt.Sprint(events) != want {
		t.Fatalf("events=%v want %s", events, want)
	}
	if err := f.sessions.CheckReauth(f.cookie.Value, ticket); !errors.Is(err, adminauth.ErrReauthInvalid) {
		t.Fatalf("ticket must be consumed by the change: %v", err)
	}
	if rr := f.do(t, http.MethodPost, "/admin/api/v1/upstream/reconfigure", reconfigureBody(upstream.URL, false), reauth); rr.Code != http.StatusForbidden {
		t.Fatalf("reused ticket code=%d", rr.Code)
	}
}

func TestReconfigureCommitConflictSpendsTicketAndRollsBackProbe(t *testing.T) {
	t.Parallel()
	var source *core.Record
	var upstream *reconfigureUpstream
	var f *reauthFixture
	f = newReauthFixture(t, func(_ context.Context, force bool) (func(bool), error) {
		source.Set("auth_generation_id", "concurrent-generation")
		if err := f.app.Save(source); err != nil {
			return nil, err
		}
		return func(swapped bool) { upstream.record(fmt.Sprintf("gate force=%t release swapped=%t", force, swapped)) }, nil
	})
	upstream = newReconfigureUpstream(t, f.app)
	before, err := controlplane.LoadUpstreamState(f.app)
	if err != nil {
		t.Fatal(err)
	}
	source = before.Source
	ticket := f.ticket(t)
	headers := map[string]string{adminauth.ReauthHeader: ticket}
	rr := f.do(t, http.MethodPost, "/admin/api/v1/upstream/reconfigure", reconfigureBody(upstream.URL, true), headers)
	decodeEnvelope(t, rr, http.StatusConflict, "upstream_conflict")
	if events := upstream.snapshot(); fmt.Sprint(events) != "[login gate force=true release swapped=false logout]" {
		t.Fatalf("commit conflict events = %v", events)
	}
	if err := f.sessions.CheckReauth(f.cookie.Value, ticket); !errors.Is(err, adminauth.ErrReauthInvalid) {
		t.Fatalf("ticket after commit conflict = %v, want spent ticket", err)
	}
	after, err := controlplane.LoadUpstreamState(f.app)
	if err != nil {
		t.Fatal(err)
	}
	if after.Source.GetString("auth_generation_id") != "concurrent-generation" || after.Source.GetString("backend_token") != source.GetString("backend_token") {
		t.Fatal("commit conflict overwrote the concurrent source")
	}
}

func TestInvalidProbeMetadataKeepsReauthTicket(t *testing.T) {
	t.Parallel()
	const (
		tempToken = "synthetic-probe-credential"
		validUser = `{"Id":"backend-user"}`
	)
	for _, test := range []struct {
		name, key, token, user, version string
		protected                       bool
	}{
		{name: "public version", key: "AccessToken", token: tempToken, user: validUser, version: strings.Repeat("v", 81)},
		{name: "public version with alternate key", key: "accessToken", token: tempToken, user: validUser, version: strings.Repeat("v", 81)},
		{name: "token limit with alternate key", key: "accessToken", token: strings.Repeat("t", 5001), user: validUser, version: "4.8.0"},
		{name: "invalid user with alternate key", key: "accessToken", token: tempToken, user: `false`, version: "4.8.0"},
		{name: "protected token with alternate key", key: "accessToken", user: validUser, version: "4.8.0", protected: true},
		{name: "protected token with invalid user", key: "accessToken", user: `false`, version: "4.8.0", protected: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var swaps int
			f := newReauthFixture(t, func(context.Context, bool) (func(bool), error) {
				swaps++
				return func(bool) {}, nil
			})
			upstream := newReconfigureUpstream(t, f.app)
			before, err := controlplane.LoadUpstreamState(f.app)
			if err != nil {
				t.Fatal(err)
			}
			storedToken := before.Source.GetString("backend_token")
			token, wantLogouts := test.token, int32(1)
			status, code := http.StatusBadGateway, "upstream_probe_failed"
			if test.protected {
				token, wantLogouts = storedToken, 0
			}
			if test.protected && test.user == validUser {
				status, code = http.StatusInternalServerError, "internal_error"
			}
			var logouts atomic.Int32
			probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/System/Info/Public":
					_, _ = fmt.Fprintf(w, `{"Id":"server","Version":%q}`, test.version)
				case "/Users/AuthenticateByName":
					_, _ = fmt.Fprintf(w, `{"ServerId":"server","User":%s,%q:%q}`, test.user, test.key, token)
				case "/Sessions/Logout":
					got := domain.ParseEmbyAuthHeader(r.Header.Get("X-Emby-Authorization")).Token
					if got != token || got == storedToken {
						t.Error("logout did not use a temporary probe credential")
					}
					logouts.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected upstream path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer probe.Close()

			config := reconfigureBody(probe.URL, true)
			if test.protected && test.user == validUser {
				rr := f.do(t, http.MethodPost, "/admin/api/v1/upstream/probe", config, nil)
				if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), storedToken) {
					t.Fatalf("standalone probe code = %d, want a successful response without credentials", rr.Code)
				}
			}
			ticket := f.ticket(t)
			reauth := map[string]string{adminauth.ReauthHeader: ticket}
			const path = "/admin/api/v1/upstream/reconfigure"
			rr := f.do(t, http.MethodPost, path, config, reauth)
			if strings.Contains(rr.Body.String(), token) || strings.Contains(rr.Body.String(), storedToken) {
				t.Fatal("probe failure returned an upstream credential")
			}
			body := decodeEnvelope(t, rr, status, code)
			if len(body["data"]) != 0 || (status == http.StatusBadGateway && string(body["message"]) != `"Upstream probe failed"`) {
				t.Fatal("probe failure exposed internal validation details")
			}
			if swaps != 0 || logouts.Load() != wantLogouts {
				t.Fatalf("swap gates = %d, probe logouts = %d, want 0 and %d", swaps, logouts.Load(), wantLogouts)
			}
			after, err := controlplane.LoadUpstreamState(f.app)
			if err != nil || after.Fingerprint != before.Fingerprint {
				t.Fatalf("rejected probe changed stored configuration: %v", err)
			}
			rr = f.do(t, http.MethodPost, path, reconfigureBody(upstream.URL, true), reauth)
			if rr.Code != http.StatusOK || swaps != 1 {
				t.Fatalf("retry with same ticket: code = %d, swaps = %d, want 200 and 1", rr.Code, swaps)
			}
			if err := f.sessions.CheckReauth(f.cookie.Value, ticket); !errors.Is(err, adminauth.ErrReauthInvalid) {
				t.Fatalf("retry did not consume the ticket: %v", err)
			}
		})
	}
}
