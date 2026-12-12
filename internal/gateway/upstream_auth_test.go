package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

func TestUpstreamAuthenticatorEnsureManagedSkipsHTTPAndCAS(t *testing.T) {
	store := &fakeUpstreamAuthStore{runtime: managedRuntime("old-token")}
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("unexpected HTTP") }))
	defer server.Close()
	store.setRuntimeEndpointBaseURL(server.URL)
	auth := newUpstreamAuthenticator(store, server.Client())
	runtime, err := auth.Ensure(context.Background())
	if err != nil || runtime.Source.BackendToken != "old-token" || store.casCalls != 0 {
		t.Fatalf("Ensure = %#v, %v; CAS=%d", runtime, err, store.casCalls)
	}
}

func TestUpstreamAuthenticatorPreContractRotatesWithFreshIdentity(t *testing.T) {
	store := &fakeUpstreamAuthStore{runtime: preContractRuntime()}
	var sawHeader, sawBody bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Users/AuthenticateByName" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		auth := domain.ParseEmbyAuthHeader(r.Header.Get("X-Emby-Authorization"))
		sawHeader = auth.DeviceID == "NEW-DEVICE" && auth.Token == "" && auth.UserID == "" && r.Header.Get("User-Agent") == "agent"
		body, _ := io.ReadAll(r.Body)
		sawBody = string(body) == `{"Pw":"password","Username":"backend"}` || string(body) == `{"Username":"backend","Pw":"password"}`
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"AccessToken":"new-token","ServerId":"server","User":{"Id":"new-user"}}`))
	}))
	defer server.Close()
	store.setRuntimeEndpointBaseURL(server.URL)
	auth := newUpstreamAuthenticator(store, server.Client())
	auth.deviceID = func() (string, error) { return "NEW-DEVICE", nil }
	auth.generation = func() (string, error) { return "new-generation", nil }
	auth.clock = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("offset", 3600)) }
	runtime, err := auth.Ensure(context.Background())
	if err != nil || !sawHeader || !sawBody || store.casCalls != 1 || runtime.Source.AuthGenerationID != "new-generation" || runtime.Source.ClientIdentity.DeviceID != "NEW-DEVICE" || runtime.Source.TokenUpdatedAt.Location() != time.UTC {
		t.Fatalf("Ensure = %#v, %v header=%v body=%v CAS=%d", runtime, err, sawHeader, sawBody, store.casCalls)
	}
}

func TestUpstreamAuthenticatorRefreshSkipsChangedTokenAndRotatesMatchingToken(t *testing.T) {
	store := &fakeUpstreamAuthStore{runtime: managedRuntime("current")}
	var logins int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Users/AuthenticateByName" {
			logins++
		}
		_, _ = w.Write([]byte(`{"AccessToken":"new","ServerId":"server","User":{"Id":"user"}}`))
	}))
	defer server.Close()
	store.setRuntimeEndpointBaseURL(server.URL)
	auth := newUpstreamAuthenticator(store, server.Client())
	auth.deviceID = func() (string, error) { return "NEW", nil }
	auth.generation = func() (string, error) { return "next", nil }
	if _, err := auth.Refresh(context.Background(), "stale"); err != nil || logins != 0 {
		t.Fatalf("changed Refresh err=%v logins=%d", err, logins)
	}
	if runtime, err := auth.Refresh(context.Background(), "current"); err != nil || logins != 1 || runtime.Source.BackendToken != "new" {
		t.Fatalf("matching Refresh = %#v, %v logins=%d", runtime, err, logins)
	}
}

func TestUpstreamAuthenticatorConcurrentEnsureUsesOneLoginAndCAS(t *testing.T) {
	store := &fakeUpstreamAuthStore{runtime: preContractRuntime()}
	started := make(chan struct{})
	allow := make(chan struct{})
	var once sync.Once
	var logins int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Users/AuthenticateByName" {
			logins++
		}
		once.Do(func() { close(started) })
		<-allow
		_, _ = w.Write([]byte(`{"AccessToken":"new","ServerId":"server","User":{"Id":"user"}}`))
	}))
	defer server.Close()
	store.setRuntimeEndpointBaseURL(server.URL)
	auth := newUpstreamAuthenticator(store, server.Client())
	auth.deviceID = func() (string, error) { return "NEW", nil }
	auth.generation = func() (string, error) { return "next", nil }
	errs := make(chan error, 2)
	for range 2 {
		go func() { _, err := auth.Ensure(context.Background()); errs <- err }()
	}
	<-started
	close(allow)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("Ensure: %v", err)
		}
	}
	if logins != 1 || store.casCalls != 1 {
		t.Fatalf("logins=%d CAS=%d", logins, store.casCalls)
	}
}

func TestUpstreamAuthenticatorSharesLoginAfterFirstWaiterCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &fakeUpstreamAuthStore{runtime: preContractRuntime()}
		release := make(chan struct{})
		logins := 0
		auth := configuredAuth(store, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			logins++
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"AccessToken":"new","ServerId":"server","User":{"Id":"user"}}`))}, nil
		})})
		firstCtx, cancelFirst := context.WithCancel(t.Context())
		defer cancelFirst()
		firstDone := make(chan error, 1)
		go func() { _, err := auth.Ensure(firstCtx); firstDone <- err }()
		synctest.Wait()
		liveDone := make(chan error, 1)
		go func() { _, err := auth.Ensure(t.Context()); liveDone <- err }()
		synctest.Wait()
		cancelFirst()
		if err := <-firstDone; !errors.Is(err, context.Canceled) {
			t.Errorf("canceled waiter error = %v", err)
		}
		synctest.Wait()
		close(release)
		if err := <-liveDone; err != nil {
			t.Fatalf("live waiter error = %v", err)
		}
		if logins != 1 || store.casCalls != 1 {
			t.Fatalf("logins=%d CAS=%d, want one login and one CAS", logins, store.casCalls)
		}
	})
}

func TestUpstreamAuthenticatorBacksOffMatchingConfiguration(t *testing.T) {
	store := &fakeUpstreamAuthStore{runtime: managedRuntime("old")}
	var logins int
	auth := configuredAuth(store, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusNoContent, ""
		if r.URL.Path == "/Users/AuthenticateByName" {
			logins++
			status, body = http.StatusUnauthorized, "fixture credential rejected"
			if r.Body != nil {
				data, _ := io.ReadAll(r.Body)
				if strings.Contains(string(data), "replacement-password") {
					status, body = http.StatusOK, `{"AccessToken":"new","ServerId":"server","User":{"Id":"user"}}`
				}
			}
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})})
	now := time.Now().UTC()
	auth.clock = func() time.Time { return now }
	_, firstErr := auth.Refresh(t.Context(), "old")
	if firstErr == nil {
		t.Fatal("first login succeeded with rejected credentials")
	}
	now = now.Add(4 * time.Second)
	if _, err := auth.Refresh(t.Context(), "old"); err != firstErr || logins != 1 {
		t.Fatalf("within first backoff: logins=%d err=%v", logins, err)
	}
	now = now.Add(time.Second)
	if _, err := auth.Refresh(t.Context(), "old"); err == nil || logins != 2 {
		t.Fatalf("after first backoff: logins=%d err=%v", logins, err)
	}
	now = now.Add(5 * time.Second)
	if _, err := auth.Refresh(t.Context(), "old"); err == nil || logins != 2 {
		t.Fatalf("within doubled backoff: logins=%d err=%v", logins, err)
	}
	store.mu.Lock()
	store.runtime.Source.BackendPassword = "replacement-password"
	store.mu.Unlock()
	if runtime, err := auth.Refresh(t.Context(), "old"); err != nil || runtime.Source.BackendToken != "new" || logins != 3 {
		t.Fatalf("replacement credentials: logins=%d runtime=%v err=%v", logins, runtime, err)
	}
}

func TestUpstreamAuthenticatorRejectsCollisionAndDoesNotLeakSecrets(t *testing.T) {
	store := &fakeUpstreamAuthStore{runtime: managedRuntime("old-token")}
	store.runtime.Source.AuthGenerationID = ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"AccessToken":"old-token","ServerId":"server","User":{"Id":"user"}}`))
	}))
	defer server.Close()
	store.setRuntimeEndpointBaseURL(server.URL)
	auth := newUpstreamAuthenticator(store, server.Client())
	auth.deviceID = func() (string, error) { return "NEW", nil }
	auth.generation = func() (string, error) { return "next", nil }
	_, err := auth.Ensure(context.Background())
	if err == nil || store.casCalls != 0 || strings.Contains(err.Error(), "old-token") || strings.Contains(err.Error(), "backend") || strings.Contains(err.Error(), "password") {
		t.Fatalf("collision error = %v CAS=%d", err, store.casCalls)
	}
}

func TestUpstreamAuthenticatorChildTimeoutDoesNotRetryFlight(t *testing.T) {
	store := &fakeUpstreamAuthStore{runtime: preContractRuntime()}
	var mu sync.Mutex
	logins := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		logins++
		mu.Unlock()
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	store.setRuntimeEndpointBaseURL("http://upstream.test")
	auth := newUpstreamAuthenticator(store, client)
	auth.authTimeout = 10 * time.Millisecond
	auth.deviceID = func() (string, error) { return "NEW", nil }
	auth.generation = func() (string, error) { return "next", nil }
	if _, err := auth.Ensure(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout error = %v", err)
	}
	mu.Lock()
	got := logins
	mu.Unlock()
	if got != 1 {
		t.Fatalf("logins=%d, want 1", got)
	}
}

func TestUpstreamAuthenticatorClientDoesNotShareCookies(t *testing.T) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	store := &fakeUpstreamAuthStore{runtime: preContractRuntime()}
	var sawCookie string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawCookie = r.Header.Get("Cookie")
		http.SetCookie(w, &http.Cookie{Name: "upstream", Value: "cookie"})
		_, _ = w.Write([]byte(`{"AccessToken":"new","ServerId":"server","User":{"Id":"user"}}`))
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	jar.SetCookies(u, []*http.Cookie{{Name: "ambient", Value: "cookie"}})
	client := &http.Client{Jar: jar}
	store.setRuntimeEndpointBaseURL(server.URL)
	auth := newUpstreamAuthenticator(store, client)
	auth.deviceID = func() (string, error) { return "NEW", nil }
	auth.generation = func() (string, error) { return "next", nil }
	if _, err := auth.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sawCookie != "" || len(jar.Cookies(u)) != 1 || jar.Cookies(u)[0].Name != "ambient" {
		t.Fatalf("cookie isolation failed request=%q cookies=%#v", sawCookie, jar.Cookies(u))
	}
}

func TestUpstreamAuthenticatorAcceptsNewerWinnerAfterCASSuccess(t *testing.T) {
	store := &fakeUpstreamAuthStore{runtime: preContractRuntime()}
	store.afterCAS = func(runtime *domain.UpstreamRuntime) {
		runtime.Source.AuthGenerationID = "winner-generation"
		runtime.Source.ClientIdentity.DeviceID = "WINNER"
		runtime.Source.BackendUserID = "winner-user"
		runtime.Source.BackendToken = "winner-token"
		now := time.Now().UTC()
		runtime.Source.TokenUpdatedAt, runtime.Source.LastLoginAt = &now, &now
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"AccessToken":"new","ServerId":"server","User":{"Id":"user"}}`))
	}))
	defer server.Close()
	store.setRuntimeEndpointBaseURL(server.URL)
	auth := newUpstreamAuthenticator(store, server.Client())
	auth.deviceID = func() (string, error) { return "NEW", nil }
	auth.generation = func() (string, error) { return "submitted", nil }
	runtime, err := auth.Ensure(context.Background())
	if err != nil || runtime.Source.AuthGenerationID != "winner-generation" || runtime.Source.BackendToken != "winner-token" {
		t.Fatalf("newer winner = %#v, %v", runtime, err)
	}
}

func TestExtractUpstreamAccessTokenToleratesTrailingFailure(t *testing.T) {
	for _, data := range [][]byte{
		[]byte(`{"AccessToken":"token","User":`),
		append([]byte(`{"AccessToken":"token","x":"`), make([]byte, upstreamAuthBodyLimit)...),
	} {
		if token := extractUpstreamAccessToken(data); token != "token" {
			t.Fatalf("token = %q", token)
		}
	}
}

func TestUpstreamAuthenticatorRedirectDoesNotLeakLocation(t *testing.T) {
	store := &fakeUpstreamAuthStore{runtime: preContractRuntime()}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Users/AuthenticateByName" {
			t.Fatal("redirect was followed")
		}
		http.Redirect(w, r, "/next?username=sentinel-user&password=sentinel-password&token=sentinel-token", http.StatusFound)
	}))
	defer server.Close()
	store.setRuntimeEndpointBaseURL(server.URL)
	auth := configuredAuth(store, server.Client())
	_, err := auth.Ensure(context.Background())
	if err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("redirect error = %v", err)
	}
	for _, secret := range []string{"sentinel-user", "sentinel-password", "sentinel-token", "/next"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("redirect error leaked %q: %v", secret, err)
		}
	}
}

func TestUpstreamAuthenticatorFailureTokensAreGuardedlyLoggedOut(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"malformed", http.StatusOK, `{"AccessToken":"invoke","ServerId":`},
		{"non-2xx", http.StatusUnauthorized, `{"AccessToken":"invoke"}`},
		{"oversized", http.StatusOK, `{"AccessToken":"invoke","x":"` + strings.Repeat("x", upstreamAuthBodyLimit)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeUpstreamAuthStore{runtime: preContractRuntime()}
			store.runtime.Source.BackendToken = "old"
			var logoutToken, logoutDevice, logoutUser string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/Sessions/Logout" {
					logoutToken = r.Header.Get("X-Emby-Token")
					auth := domain.ParseEmbyAuthHeader(r.Header.Get("X-Emby-Authorization"))
					logoutDevice, logoutUser = auth.DeviceID, auth.UserID
					return
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			store.setRuntimeEndpointBaseURL(server.URL)
			auth := configuredAuth(store, server.Client())
			if _, err := auth.Ensure(context.Background()); err == nil {
				t.Fatal("expected authentication failure")
			}
			if logoutToken != "invoke" || logoutDevice != "NEW" || (tc.name == "malformed" && logoutUser != "") {
				t.Fatalf("logout token=%q device=%q user=%q", logoutToken, logoutDevice, logoutUser)
			}
		})
	}
}

func TestUpstreamAuthenticatorCASConflictAndAmbiguousOwnership(t *testing.T) {
	t.Run("conflict cleans loser", func(t *testing.T) {
		store := &fakeUpstreamAuthStore{runtime: preContractRuntime(), casErr: domain.ErrUpstreamAuthConflict}
		store.casHook = func(runtime *domain.UpstreamRuntime) {
			now := time.Now().UTC()
			runtime.Source.AuthGenerationID = "winner-generation"
			runtime.Source.BackendToken = "winner"
			runtime.Source.BackendUserID = "winner-user"
			runtime.Source.ClientIdentity.DeviceID = "WINNER"
			runtime.Source.TokenUpdatedAt, runtime.Source.LastLoginAt = &now, &now
		}
		var logout string
		server := lifecycleServer(t, &logout)
		defer server.Close()
		store.setRuntimeEndpointBaseURL(server.URL)
		if runtime, err := configuredAuth(store, server.Client()).Ensure(context.Background()); err != nil || runtime.Source.BackendToken != "winner" || logout != "new" {
			t.Fatalf("conflict runtime=%#v err=%v logout=%q", runtime, err, logout)
		}
	})
	t.Run("ambiguous persisted tuple transfers", func(t *testing.T) {
		store := &fakeUpstreamAuthStore{runtime: preContractRuntime(), casErr: errors.New("ambiguous"), persistOnCASErr: true}
		var logout string
		server := lifecycleServer(t, &logout)
		defer server.Close()
		store.setRuntimeEndpointBaseURL(server.URL)
		if runtime, err := configuredAuth(store, server.Client()).Ensure(context.Background()); err != nil || runtime.Source.BackendToken != "new" || logout != "" {
			t.Fatalf("ambiguous runtime=%#v err=%v logout=%q", runtime, err, logout)
		}
	})
}

func TestUpstreamAuthenticatorRetiresOnlyManagedOldIdentity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &fakeUpstreamAuthStore{runtime: managedRuntime("old")}
		store.runtime.Source.ClientIdentity.DeviceID = "OLD-DEVICE"
		release := make(chan struct{})
		var logout domain.AuthHeader
		var logoutToken string
		auth := configuredAuth(store, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/Sessions/Logout" {
				logoutToken = r.Header.Get("X-Emby-Token")
				logout = domain.ParseEmbyAuthHeader(r.Header.Get("X-Emby-Authorization"))
				<-release
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"AccessToken":"new","ServerId":"server","User":{"Id":"new-user"}}`))}, nil
		})})
		done := make(chan error, 1)
		go func() { _, err := auth.Refresh(t.Context(), "old"); done <- err }()
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("refresh error = %v", err)
			}
		default:
			t.Error("refresh waited for old identity logout")
		}
		close(release)
		if logoutToken != "old" || logout.DeviceID != "OLD-DEVICE" || logout.UserID != "user" {
			t.Fatalf("old logout token=%q device=%q user=%q", logoutToken, logout.DeviceID, logout.UserID)
		}
	})
}

func TestUpstreamAuthenticatorGeneratorCollisionStopsBeforeLogin(t *testing.T) {
	store := &fakeUpstreamAuthStore{runtime: preContractRuntime()}
	auth := newUpstreamAuthenticator(store, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected login")
		return nil, nil
	})})
	auth.deviceID = func() (string, error) { return "OLD", nil }
	auth.generation = func() (string, error) { return "next", nil }
	if _, err := auth.Ensure(context.Background()); err == nil || store.casCalls != 0 {
		t.Fatalf("collision error=%v CAS=%d", err, store.casCalls)
	}
}

func TestUpstreamAuthenticatorCASLoserEqualWinnerSkipsLogout(t *testing.T) {
	store := &fakeUpstreamAuthStore{runtime: preContractRuntime(), casErr: domain.ErrUpstreamAuthConflict}
	store.casHook = makeManagedWinner("winner", "WINNER")
	var logout string
	server := lifecycleServer(t, &logout)
	defer server.Close()
	store.setRuntimeEndpointBaseURL(server.URL)
	// The login token deliberately equals the winner token.
	auth := configuredAuth(store, server.Client())
	auth.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/Users/AuthenticateByName" {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"AccessToken":"winner","ServerId":"server","User":{"Id":"user"}}`)), Header: make(http.Header), Request: r}, nil
		}
		return server.Client().Transport.RoundTrip(r)
	})}
	if runtime, err := auth.Ensure(context.Background()); err != nil || runtime.Source.BackendToken != "winner" || logout != "" {
		t.Fatalf("runtime=%#v err=%v logout=%q", runtime, err, logout)
	}
}

func TestUpstreamAuthenticatorCASReconciliationLoadFailureFailsClosed(t *testing.T) {
	store := &fakeUpstreamAuthStore{runtime: preContractRuntime(), casErr: domain.ErrStoreUnavailable}
	store.casHook = func(*domain.UpstreamRuntime) { store.loadErr = domain.ErrStoreUnavailable }
	var logout string
	server := lifecycleServer(t, &logout)
	defer server.Close()
	store.setRuntimeEndpointBaseURL(server.URL)
	_, err := configuredAuth(store, server.Client()).Ensure(context.Background())
	if !errors.Is(err, domain.ErrStoreUnavailable) || logout != "" {
		t.Fatalf("error=%v logout=%q", err, logout)
	}
}

func TestUpstreamAuthenticatorPreContractStaleTokenIsNotRetired(t *testing.T) {
	store := &fakeUpstreamAuthStore{runtime: preContractRuntime()}
	store.runtime.Source.BackendToken = "stale"
	store.runtime.Source.BackendUserID = "stale-user"
	store.runtime.Source.ClientIdentity.DeviceID = "STALE-DEVICE"
	var logout string
	server := lifecycleServer(t, &logout)
	defer server.Close()
	store.setRuntimeEndpointBaseURL(server.URL)
	if _, err := configuredAuth(store, server.Client()).Ensure(context.Background()); err != nil || logout != "" {
		t.Fatalf("error=%v logout=%q", err, logout)
	}
}

func TestUpstreamAuthenticatorCleanupFailureAndTimeoutKeepPrimaryError(t *testing.T) {
	for _, timeout := range []time.Duration{upstreamCleanupTimeout, time.Nanosecond} {
		t.Run(timeout.String(), func(t *testing.T) {
			store := &fakeUpstreamAuthStore{runtime: preContractRuntime()}
			store.runtime.Source.BackendToken = "old"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/Sessions/Logout" {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_, _ = w.Write([]byte(`{"AccessToken":"invoke","ServerId":`))
			}))
			defer server.Close()
			store.setRuntimeEndpointBaseURL(server.URL)
			auth := configuredAuth(store, server.Client())
			auth.cleanupTimeout = timeout
			if _, err := auth.Ensure(context.Background()); err == nil || !strings.Contains(err.Error(), "malformed") {
				t.Fatalf("primary error = %v", err)
			}
		})
	}
}

func TestUpstreamAuthenticatorTerminalReadErrorAfterTokenCleansWithoutCAS(t *testing.T) {
	store := &fakeUpstreamAuthStore{runtime: preContractRuntime()}
	store.runtime.Source.BackendToken = "old"
	var logout string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/Sessions/Logout" {
			logout = r.Header.Get("X-Emby-Token")
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header), Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: &tokenThenErrorReader{data: []byte(`{"AccessToken":"invoke","ServerId":"server"}`), err: errors.New("read failure")}, Header: make(http.Header), Request: r}, nil
	})}
	store.setRuntimeEndpointBaseURL("http://upstream.test")
	if _, err := configuredAuth(store, client).Ensure(context.Background()); err == nil || store.casCalls != 0 || logout != "invoke" {
		t.Fatalf("error=%v CAS=%d logout=%q", err, store.casCalls, logout)
	}
}

func makeManagedWinner(token, device string) func(*domain.UpstreamRuntime) {
	return func(runtime *domain.UpstreamRuntime) {
		now := time.Now().UTC()
		runtime.Source.AuthGenerationID = "winner-generation"
		runtime.Source.BackendToken = token
		runtime.Source.BackendUserID = "winner-user"
		runtime.Source.ClientIdentity.DeviceID = device
		runtime.Source.TokenUpdatedAt, runtime.Source.LastLoginAt = &now, &now
	}
}

type tokenThenErrorReader struct {
	data []byte
	err  error
}

func (r *tokenThenErrorReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func (r *tokenThenErrorReader) Close() error { return nil }

func configuredAuth(store *fakeUpstreamAuthStore, client *http.Client) *upstreamAuthenticator {
	auth := newUpstreamAuthenticator(store, client)
	auth.deviceID = func() (string, error) { return "NEW", nil }
	auth.generation = func() (string, error) { return "next", nil }
	return auth
}

func lifecycleServer(t *testing.T, logout *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Sessions/Logout" {
			*logout = r.Header.Get("X-Emby-Token")
			return
		}
		_, _ = w.Write([]byte(`{"AccessToken":"new","ServerId":"server","User":{"Id":"invoke-user"}}`))
	}))
}

type fakeUpstreamAuthStore struct {
	mu              sync.Mutex
	runtime         *domain.UpstreamRuntime
	casCalls        int
	casErr          error
	afterCAS        func(*domain.UpstreamRuntime)
	casHook         func(*domain.UpstreamRuntime)
	persistOnCASErr bool
	loadErr         error
}

func (s *fakeUpstreamAuthStore) LoadDefaultUpstreamRuntime(ctx context.Context) (*domain.UpstreamRuntime, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	copy := *s.runtime
	copy.Source = cloneUpstreamSource(s.runtime.Source)
	copy.Endpoints = append(domain.UpstreamEndpoints(nil), s.runtime.Endpoints...)
	return &copy, nil
}

func (s *fakeUpstreamAuthStore) RecordUpstreamAuthFailure(ctx context.Context, expected *domain.UpstreamRuntime, at time.Time, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.runtime.MatchesAuthConfiguration(expected) {
		return domain.ErrUpstreamAuthConflict
	}
	s.runtime.Source.LastLoginAt, s.runtime.Source.LastLoginError = &at, message
	return nil
}

func (s *fakeUpstreamAuthStore) CompareAndSwapUpstreamAuth(ctx context.Context, update domain.UpstreamAuthUpdate) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.casCalls++
	if s.runtime.Source.AuthGenerationID != update.ExpectedGenerationID ||
		(update.ExpectedRuntime != nil && !s.runtime.MatchesAuthConfiguration(update.ExpectedRuntime)) {
		return domain.ErrUpstreamAuthConflict
	}
	if s.casErr != nil && !s.persistOnCASErr {
		if s.casHook != nil {
			s.casHook(s.runtime)
		}
		return s.casErr
	}
	at := update.AuthenticatedAt.UTC()
	s.runtime.Source.AuthGenerationID = update.GenerationID
	s.runtime.Source.ClientIdentity.DeviceID = update.DeviceID
	s.runtime.Source.BackendUserID = update.BackendUserID
	s.runtime.Source.BackendToken = update.BackendToken
	s.runtime.Source.TokenUpdatedAt = &at
	s.runtime.Source.LastLoginAt = &at
	s.runtime.Source.LastLoginError = ""
	if s.afterCAS != nil {
		s.afterCAS(s.runtime)
	}
	return s.casErr
}

func preContractRuntime() *domain.UpstreamRuntime {
	return &domain.UpstreamRuntime{
		Source:    domain.UpstreamSource{ID: "source", Key: "default", ServerID: "server", BackendUsername: "backend", BackendPassword: "password", ClientIdentity: domain.BackendClientIdentity{UserAgent: "agent", Client: "client", Device: "device", DeviceID: "OLD", Version: "1"}},
		Endpoints: domain.UpstreamEndpoints{{ID: "endpoint", SourceID: "source", Key: "primary", BaseURL: "http://invalid", Enabled: true, Default: true}},
	}
}

func managedRuntime(token string) *domain.UpstreamRuntime {
	runtime := preContractRuntime()
	now := time.Now().UTC()
	runtime.Source.AuthGenerationID = "generation"
	runtime.Source.BackendUserID = "user"
	runtime.Source.BackendToken = token
	runtime.Source.TokenUpdatedAt = &now
	runtime.Source.LastLoginAt = &now
	return runtime
}

func (s *fakeUpstreamAuthStore) setRuntimeEndpointBaseURL(url string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.runtime.Endpoints {
		if s.runtime.Endpoints[i].Default {
			s.runtime.Endpoints[i].BaseURL = url
			return
		}
	}
}

var _ upstreamAuthStore = (*fakeUpstreamAuthStore)(nil)
