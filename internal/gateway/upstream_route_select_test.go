package gateway

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/routepolicy"
)

// testRuntimeWithEndpoints builds a managed runtime with a default endpoint
// and an extra enabled endpoint.
func testRuntimeWithEndpoints(defaultURL, extraURL string) *domain.UpstreamRuntime {
	now := time.Now().UTC()
	return &domain.UpstreamRuntime{
		Source: domain.UpstreamSource{
			ID: "source", Key: "default", ServerID: "server",
			BackendUsername: "backend", BackendPassword: "password",
			BackendUserID: "user", BackendToken: "token",
			AuthGenerationID: "generation",
			ClientIdentity:   domain.BackendClientIdentity{UserAgent: "agent", Client: "client", Device: "device", DeviceID: "device-id", Version: "1"},
			TokenUpdatedAt:   &now, LastLoginAt: &now,
		},
		Endpoints: domain.UpstreamEndpoints{
			{ID: "ep-default", SourceID: "source", Key: "primary", BaseURL: defaultURL, Enabled: true, Default: true},
			{ID: "ep-ws", SourceID: "source", Key: "cf", BaseURL: extraURL, Enabled: true},
		},
	}
}

func TestSelectUpstreamSnapshotRoutesWebSocketToEndpointKey(t *testing.T) {
	store := NewMemoryStore()
	runtime := testRuntimeWithEndpoints("https://default.example", "https://cf.example")
	store.UpstreamSources["source"] = runtime.Source
	store.UpstreamEndpoints["primary"] = runtime.Endpoints[0]
	store.UpstreamEndpoints["cf"] = runtime.Endpoints[1]
	store.RouteRules = []routepolicy.Rule{
		{ID: "r1", Method: "", Path: "/socket", Transport: "websocket", Target: "cf", Priority: 10, Enabled: true},
	}
	server := NewServer(Config{}, store)

	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/emby/socket", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")

	route := resolveRoute(req, "/socket", "/socket")
	snapshot, err := server.selectUpstreamSnapshot(context.Background(), runtime, req.Method, route.rel, route.kind == routeWebSocketUpgrade)
	if err != nil {
		t.Fatalf("select snapshot: %v", err)
	}
	if snapshot.baseURL != "https://cf.example" {
		t.Fatalf("websocket snapshot base = %q, want cf", snapshot.baseURL)
	}
	if snapshot.token != "token" || snapshot.userID != "user" || snapshot.serverID != "server" {
		t.Fatalf("shared auth dropped: %#v", snapshot)
	}
	if snapshot.endpointKey != "cf" {
		t.Fatalf("endpoint key = %q, want cf", snapshot.endpointKey)
	}
}

func TestSelectUpstreamSnapshotDefaultsWhenNoRuleMatches(t *testing.T) {
	store := NewMemoryStore()
	runtime := testRuntimeWithEndpoints("https://default.example", "https://cf.example")
	store.UpstreamSources["source"] = runtime.Source
	store.UpstreamEndpoints["primary"] = runtime.Endpoints[0]
	store.UpstreamEndpoints["cf"] = runtime.Endpoints[1]
	store.RouteRules = []routepolicy.Rule{
		{ID: "r1", Method: "GET", Path: "/socket", Transport: "websocket", Target: "cf", Priority: 10, Enabled: true},
	}
	server := NewServer(Config{}, store)

	// Ordinary request to an unrelated path -> default.
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/emby/Items", nil)
	snapshot, err := server.selectUpstreamSnapshot(req.Context(), runtime, req.Method, "/Items", false)
	if err != nil {
		t.Fatalf("select snapshot: %v", err)
	}
	if snapshot.baseURL != "https://default.example" {
		t.Fatalf("default snapshot base = %q", snapshot.baseURL)
	}
	if snapshot.endpointKey != "primary" {
		t.Fatalf("default endpoint key = %q", snapshot.endpointKey)
	}
}

func TestGatewayKeepsOrdinaryRequestsOnHTTP(t *testing.T) {
	t.Parallel()
	store := testStore("http://backend.test/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	store.UpstreamEndpoints["cf"] = domain.UpstreamEndpoint{ID: "cf", SourceID: "source", Key: "cf", BaseURL: "http://socket.test/emby", Enabled: true}
	store.RouteRules = []routepolicy.Rule{{ID: "r1", Path: "/*", Transport: "websocket", Target: "cf", Enabled: true}}
	for _, tt := range []struct{ method, path, upgrade string }{
		{http.MethodGet, "/fixture", "websocket"},
		{http.MethodPost, "/socket", "websocket"},
		{http.MethodGet, "/socket/fixture", "websocket"},
		{http.MethodGet, "/socket", "fixture"},
	} {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			hits := 0
			transport := lifecycleRoundTripper(func(req *http.Request) (*http.Response, error) {
				hits++
				if req.Method != tt.method || req.URL.Host != "backend.test" || req.URL.Path != "/emby"+tt.path {
					t.Errorf("upstream request = %s %s, want %s http://backend.test/emby%s", req.Method, req.URL, tt.method, tt.path)
				}
				if req.Header.Get("Connection") != "" || req.Header.Get("Upgrade") != "" || req.Header.Get("X-Emby-Token") != "backend-token" {
					t.Error("ordinary upstream request must carry mapped auth and omit upgrade headers")
				}
				body := newLifecycleCloseBody(`{"AccessToken":"backend-token","UserId":"backend-user","ServerId":"backend-server","Fixture":"backend-token backend-user backend-server"}`, nil)
				return lifecycleResponse(http.StatusOK, "application/json", body), nil
			})
			server := NewServer(Config{HTTPClient: &http.Client{Transport: transport}, GatewayServerID: "gateway-server"}, store)
			req := httptest.NewRequest(tt.method, "http://gateway.test/emby"+tt.path, nil)
			req.Header.Set("X-Emby-Token", "gateway-token")
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", tt.upgrade)
			writer := httptest.NewRecorder()
			server.ServeHTTP(writer, req)
			if hits != 1 || writer.Code != http.StatusOK {
				t.Fatalf("upstream requests = %d, status = %d, want one request and 200", hits, writer.Code)
			}
			if got, want := strings.TrimSpace(writer.Body.String()), `{"AccessToken":"gateway-token","Fixture":"[redacted] backend-user backend-server","ServerId":"gateway-server","UserId":"gateway-user"}`; got != want {
				t.Errorf("response payload = %q, want %q", got, want)
			}
		})
	}
}

func TestSelectUpstreamSnapshotRuleTargetMissingFallsBackToDefault(t *testing.T) {
	store := NewMemoryStore()
	runtime := testRuntimeWithEndpoints("https://default.example", "https://cf.example")
	store.UpstreamSources["source"] = runtime.Source
	store.UpstreamEndpoints["primary"] = runtime.Endpoints[0]
	// Drop the cf endpoint so the rule target is unavailable.
	store.RouteRules = []routepolicy.Rule{
		{ID: "r1", Method: "", Path: "/socket", Transport: "websocket", Target: "missing", Priority: 10, Enabled: true},
	}
	server := NewServer(Config{}, store)

	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/emby/socket", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	route := resolveRoute(req, "/socket", "/socket")
	snapshot, err := server.selectUpstreamSnapshot(context.Background(), runtime, req.Method, route.rel, route.kind == routeWebSocketUpgrade)
	if err != nil {
		t.Fatalf("select snapshot: %v", err)
	}
	if snapshot.baseURL != "https://default.example" || snapshot.endpointKey != "primary" {
		t.Fatalf("fallback = %q/%q, want default", snapshot.baseURL, snapshot.endpointKey)
	}
}

// TestGatewayWebSocketRoutesToRuleEndpointEndToEnd verifies that a WebSocket
// Upgrade matching a route rule is proxied to the rule's endpoint (not the
// default), while ordinary HTTP stays on the default endpoint.
func TestGatewayWebSocketRoutesToRuleEndpointEndToEnd(t *testing.T) {
	const (
		backendToken    = "backend-token-secret"
		backendUserID   = "backend-user-id"
		syntheticUserID = "gateway-user-id"
	)
	var defaultWSHits int32

	// Default backend: REST + auth only. It must never see the WS upgrade.
	defaultBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users/AuthenticateByName":
			writeTestJSON(w, map[string]any{"AccessToken": backendToken, "ServerId": "backend-server-id", "User": map[string]any{"Id": backendUserID, "Name": "shared"}})
		case "/emby/System/Info":
			w.WriteHeader(http.StatusOK)
		case "/emby/embywebsocket":
			atomic.AddInt32(&defaultWSHits, 1)
			t.Fatalf("default backend received websocket upgrade")
		default:
			t.Fatalf("unexpected default backend request %s %s", r.Method, r.URL.String())
		}
	}))
	defer defaultBackend.Close()

	// CDN backend: WebSocket endpoint only.
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/emby/embywebsocket" {
			t.Fatalf("unexpected cdn request %s %s", r.Method, r.URL.String())
		}
		if r.URL.Query().Get("api_key") != backendToken || r.Header.Get("X-Emby-Token") != backendToken {
			t.Fatalf("cdn upgrade missing token: query=%q header=%q", r.URL.RawQuery, r.Header.Get("X-Emby-Token"))
		}
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			t.Fatalf("expected websocket upgrade on cdn, got %q", r.Header.Get("Upgrade"))
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("response writer does not support hijacking")
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			t.Fatalf("hijack cdn: %v", err)
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\ncdn-upgrade-ok")
		_ = rw.Flush()
	}))
	defer cdn.Close()

	store := NewMemoryStore()
	store.Users["u1"] = MemoryUser{GatewayUser: domain.GatewayUser{ID: "u1", Username: "alice", SyntheticUserID: syntheticUserID, Enabled: true}, Password: "alice-pass"}
	configureTestUpstream(store, defaultBackend.URL+"/emby")
	source := store.UpstreamSources["source"]
	source.BackendToken = backendToken
	source.BackendUserID = backendUserID
	source.ServerID = "backend-server-id"
	store.UpstreamSources["source"] = source
	store.UpstreamEndpoints["cf"] = domain.UpstreamEndpoint{ID: "cf", SourceID: "source", Key: "cf", BaseURL: cdn.URL + "/emby", Enabled: true, Default: false}
	store.RouteRules = []routepolicy.Rule{
		{ID: "r-ws", Method: "", Path: "/embywebsocket", Transport: "websocket", Target: "cf", Priority: 100, Enabled: true},
	}

	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
	defer gw.Close()

	// Login (goes to default backend).
	loginReq := mustRequest(t, http.MethodPost, gw.URL+"/emby/Users/AuthenticateByName", strings.NewReader(`{"Username":"alice","Pw":"alice-pass"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginResp := do(t, loginReq)
	defer loginResp.Body.Close()
	var login map[string]any
	decodeJSON(t, loginResp.Body, &login)
	gatewayToken, _ := login["AccessToken"].(string)
	if gatewayToken == "" {
		t.Fatal("missing gateway token")
	}

	// Ordinary REST request stays on default backend.
	infoReq := mustRequest(t, http.MethodGet, gw.URL+"/emby/System/Info", nil)
	infoReq.Header.Set("X-Emby-Token", gatewayToken)
	infoResp := do(t, infoReq)
	_ = infoResp.Body.Close()

	// WebSocket Upgrade goes to the cf endpoint.
	gwURL, err := url.Parse(gw.URL)
	if err != nil {
		t.Fatalf("parse gateway url: %v", err)
	}
	conn, err := net.Dial("tcp", gwURL.Host)
	if err != nil {
		t.Fatalf("dial gateway: %v", err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("GET /emby/embywebsocket?api_key=" + gatewayToken + "&deviceId=web-device HTTP/1.1\r\n" +
		"Host: " + gwURL.Host + "\r\n" +
		"Connection: Upgrade\r\n" +
		"Upgrade: websocket\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"))

	reader := bufio.NewReader(conn)
	status, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read upgrade status: %v", err)
	}
	if !strings.Contains(status, "101") {
		t.Fatalf("expected 101 upgrade via cdn, got %q", status)
	}
	if got := atomic.LoadInt32(&defaultWSHits); got != 0 {
		t.Fatalf("default backend saw %d websocket upgrades, want 0", got)
	}
}

// TestRefreshAfterUnauthorizedOnRoutedEndpointDoesNotRotateWhenDefaultHealthy
// guards H1: a 401 observed on a routed (non-default) endpoint must not rotate
// the shared token when the default endpoint still accepts it.
func TestRefreshAfterUnauthorizedDoesNotRotateWhenOnlyRoutedEndpoint401s(t *testing.T) {
	var defaultInfoHits, cdnInfoHits int
	var logins int

	defaultBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users/AuthenticateByName":
			logins++
			writeTestJSON(w, map[string]any{"AccessToken": "fresh-token", "ServerId": "backend-server-id", "User": map[string]any{"Id": "backend-user", "Name": "shared"}})
		case "/emby/System/Info":
			defaultInfoHits++
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected default request %s %s", r.Method, r.URL.String())
		}
	}))
	defer defaultBackend.Close()

	// CDN endpoint: WS-only; REST /System/Info returns 401 (CDN gating).
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/System/Info":
			cdnInfoHits++
			w.WriteHeader(http.StatusUnauthorized)
		case "/emby/embywebsocket":
			w.WriteHeader(http.StatusSwitchingProtocols)
		default:
			t.Fatalf("unexpected cdn request %s %s", r.Method, r.URL.String())
		}
	}))
	defer cdn.Close()

	store := NewMemoryStore()
	store.Users["u1"] = MemoryUser{GatewayUser: domain.GatewayUser{ID: "u1", Username: "alice", SyntheticUserID: "g1", Enabled: true}, Password: "alice-pass"}
	configureTestUpstream(store, defaultBackend.URL+"/emby")
	source := store.UpstreamSources["source"]
	source.BackendToken = "original-token"
	source.BackendUserID = "backend-user"
	source.ServerID = "backend-server-id"
	source.AuthGenerationID = "gen-1"
	store.UpstreamSources["source"] = source
	store.UpstreamEndpoints["cf"] = domain.UpstreamEndpoint{ID: "cf", SourceID: "source", Key: "cf", BaseURL: cdn.URL + "/emby", Enabled: true, Default: false}
	// Wire the source client identity token used by rewriteRequestHeaders.
	store.RouteRules = []routepolicy.Rule{
		{ID: "r-ws", Method: "", Path: "/embywebsocket", Transport: "websocket", Target: "cf", Priority: 100, Enabled: true},
	}

	server := NewServer(Config{GatewayBasePath: "/emby"}, store)
	// Build a snapshot for the cf endpoint and simulate the WS 401 flow.
	runtime, err := store.LoadDefaultUpstreamRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cfSnapshot, err := upstreamRequestSnapshotFromRuntimeEndpoint(runtime, "cf")
	if err != nil {
		t.Fatal(err)
	}
	refreshed, confirmed, err := server.refreshAfterUnauthorized(context.Background(), cfSnapshot, true)
	if err != nil {
		t.Fatalf("refreshAfterUnauthorized: %v", err)
	}
	if confirmed {
		t.Fatalf("token rotated even though default endpoint is healthy (logins=%d)", logins)
	}
	if refreshed.token != "original-token" {
		t.Fatalf("token changed without rotation: %q", refreshed.token)
	}
	if defaultInfoHits == 0 {
		t.Fatalf("default endpoint was never probed for authoritative confirmation")
	}
	if logins != 0 {
		t.Fatalf("unexpected login attempt: %d", logins)
	}
}

// TestRefreshAfterUnauthorizedRotatesWhenDefaultEndpoint401s verifies the
// legacy behavior still works: when the authoritative default endpoint itself
// returns 401 for the shared token, rotation proceeds.
func TestRefreshAfterUnauthorizedRotatesWhenDefaultEndpoint401s(t *testing.T) {
	var logins int
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users/AuthenticateByName":
			logins++
			writeTestJSON(w, map[string]any{"AccessToken": "fresh-token", "ServerId": "backend-server-id", "User": map[string]any{"Id": "backend-user", "Name": "shared"}})
		case "/emby/System/Info":
			w.WriteHeader(http.StatusUnauthorized)
		case "/emby/Sessions/Logout":
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer backend.Close()

	store := NewMemoryStore()
	configureTestUpstream(store, backend.URL+"/emby")
	source := store.UpstreamSources["source"]
	source.BackendToken = "stale-token"
	source.BackendUserID = "backend-user"
	source.ServerID = "backend-server-id"
	store.UpstreamSources["source"] = source

	server := NewServer(Config{GatewayBasePath: "/emby"}, store)
	runtime, err := store.LoadDefaultUpstreamRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := upstreamRequestSnapshotFromRuntime(runtime)
	if err != nil {
		t.Fatal(err)
	}
	refreshed, confirmed, err := server.refreshAfterUnauthorized(context.Background(), snapshot, false)
	if err != nil {
		t.Fatalf("refreshAfterUnauthorized: %v", err)
	}
	if !confirmed {
		t.Fatal("expected confirmed rotation for genuinely expired token")
	}
	if refreshed.token != "fresh-token" {
		t.Fatalf("token = %q, want fresh-token", refreshed.token)
	}
	if logins != 1 {
		t.Fatalf("logins = %d, want 1", logins)
	}
}

func TestRoutedWebSocketRetriesWithRefreshedToken(t *testing.T) {
	t.Parallel()

	var handshakes, routedProbes, logins int
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		status, body := http.StatusUnauthorized, ""
		token := req.Header.Get("X-Emby-Token")
		route := req.URL.Host + req.URL.Path
		switch route {
		case "primary.test/System/Info":
			if token != "backend-token" {
				t.Errorf("default probe used token %q", token)
			}
		case "primary.test/Users/AuthenticateByName":
			logins++
			status, body = http.StatusOK, `{"AccessToken":"replacement","ServerId":"backend-server","User":{"Id":"backend-user"}}`
		case "primary.test/Sessions/Logout":
			status = http.StatusNoContent
		case "routed.test/System/Info":
			routedProbes++
			status = http.StatusNotFound
		case "routed.test/embywebsocket":
			handshakes++
			if req.URL.Query().Get("api_key") != token || req.Header.Get("Upgrade") != "websocket" {
				t.Error("routed handshake lost its upgrade headers or token")
			}
			if token == "replacement" {
				status = http.StatusSwitchingProtocols
			}
		default:
			t.Errorf("unexpected upstream route %s", route)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	store := testStore("http://primary.test")
	store.UpstreamEndpoints["cf"] = domain.UpstreamEndpoint{ID: "cf", SourceID: "source", Key: "cf", BaseURL: "http://routed.test", Enabled: true}
	server := NewServer(Config{HTTPClient: client}, store)
	runtime, err := store.LoadDefaultUpstreamRuntime(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := upstreamRequestSnapshotFromRuntimeEndpoint(runtime, "cf")
	if err != nil {
		t.Fatal(err)
	}
	original := httptest.NewRequest(http.MethodGet, "http://gateway.test/emby/embywebsocket?api_key=gateway-token", nil)
	original.Header.Set("Connection", "Upgrade")
	original.Header.Set("Upgrade", "websocket")
	request := httptest.NewRequest(http.MethodGet, "http://routed.test/embywebsocket?api_key=backend-token", nil)
	request.Header = original.Header.Clone()
	server.rewriteRequestHeaders(request.Header, upstream)
	ex := server.testExchange(httptest.NewRecorder(), original, "/embywebsocket", testSession())
	ex.upstream, ex.clientToken = upstream, "gateway-token"
	transport := upgradeRetryTransport{base: client.Transport, ex: ex}
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusSwitchingProtocols || handshakes != 2 || logins != 1 || routedProbes != 0 {
		t.Fatalf("status=%d handshakes=%d logins=%d routed probes=%d, want 101/2/1/0", response.StatusCode, handshakes, logins, routedProbes)
	}
}

func TestRefreshAfterUnauthorizedValidatesReplacementOnRoutedEndpoint(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var probes, retries int
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				code := http.StatusUnauthorized
				switch {
				case req.URL.Host == "routed.test" && req.URL.Path == "/System/Info" && req.Header.Get("X-Emby-Token") == "replacement":
					probes++
					code = status
				case req.URL.Host == "routed.test" && req.URL.Path == "/Items":
					if req.Header.Get("X-Emby-Token") == "replacement" {
						retries++
						code = http.StatusOK
					}
				default:
					t.Errorf("unexpected upstream request %s %s", req.Method, req.URL)
				}
				return &http.Response{StatusCode: code, Body: http.NoBody}, nil
			})}
			store := testStore("http://primary.test")
			store.UpstreamEndpoints["cf"] = domain.UpstreamEndpoint{ID: "cf", SourceID: "source", Key: "cf", BaseURL: "http://routed.test", Enabled: true}
			runtime, err := store.LoadDefaultUpstreamRuntime(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			upstream, err := upstreamRequestSnapshotFromRuntimeEndpoint(runtime, "cf")
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CompareAndSwapUpstreamAuth(t.Context(), domain.UpstreamAuthUpdate{
				SourceID: "source", ExpectedGenerationID: runtime.Source.AuthGenerationID,
				GenerationID: "replacement-generation", DeviceID: "replacement-device",
				BackendUserID: "backend-user", BackendToken: "replacement", AuthenticatedAt: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
			server := NewServer(Config{HTTPClient: client}, store)
			result, err := server.doUpstreamWithRefresh(t.Context(), upstream, upstreamCall{
				build: func(up upstreamRequestSnapshot, _ bool) (*http.Request, error) {
					target, err := url.Parse(up.baseURL + "/Items")
					if err != nil {
						return nil, err
					}
					return server.newUpstreamRequest(t.Context(), http.MethodGet, target, nil, nil, nil, up)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer result.resp.Body.Close()
			wantRetries := 0
			if status == http.StatusOK {
				wantRetries = 1
			}
			if result.resp.StatusCode != status || probes != 1 || retries != wantRetries {
				t.Fatalf("status=%d routed probes=%d retries=%d, want %d/1/%d", result.resp.StatusCode, probes, retries, status, wantRetries)
			}
		})
	}
}
