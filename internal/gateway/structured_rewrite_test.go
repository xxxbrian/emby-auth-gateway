package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestBackendURLPreservesEscapingAndTrailingSlash(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, base, rel, want string
		wantErr               bool
	}{
		{"escaped base", "https://up.test/viewer/%62ase", "/Items/item-1/PlaybackInfo", "/viewer/%62ase/Items/item-1/PlaybackInfo", false},
		{"escaped slash in base", "https://up.test/media%2Ftenant/emby", "/Items/item-1/PlaybackInfo", "/media%2Ftenant/emby/Items/item-1/PlaybackInfo", false},
		{"trailing slash", "https://up.test/viewer/%62ase", "/web/", "/viewer/%62ase/web/", false},
		{"root slash", "https://up.test/viewer/%62ase", "/", "/viewer/%62ase/", false},
		{"base trailing slash", "https://up.test/viewer/%62ase/", "/Items/a", "/viewer/%62ase/Items/a", false},
		{"escaped relative", "https://up.test/viewer/%62ase", "/Videos/item-1/original%20clip%2Bnotes.mkv", "/viewer/%62ase/Videos/item-1/original%20clip%2Bnotes.mkv", false},
		{"empty base path", "https://up.test", "/web/", "/web/", false},
		{"dotdot contained", "https://up.test/viewer/%62ase", "/../secret", "/viewer/%62ase/secret", false},
		{"invalid escape", "https://up.test/viewer/%62ase", "/Items/%zz", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, err := backendURL(tc.base, tc.rel)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("backendURL(%q, %q) = %q, want error", tc.base, tc.rel, u)
				}
				return
			}
			if err != nil {
				t.Fatalf("backendURL(%q, %q): %v", tc.base, tc.rel, err)
			}
			if got := u.EscapedPath(); got != tc.want {
				t.Fatalf("EscapedPath() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEscapedUpstreamBaseOrdinaryAndDownloadFallbackRegression(t *testing.T) {
	t.Parallel()
	const base, escapedBase = "/viewer/base", "/viewer/%62ase"
	const escapedItem = "%69tem%201"
	var mu sync.Mutex
	var recorded []string
	var latestQuery url.Values

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		recorded = append(recorded, r.Method+" "+r.URL.EscapedPath())
		mu.Unlock()
		switch strings.TrimSuffix(r.URL.Path, "/") {
		case base + "/web/clip notes":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		case base + "/Users/backend-user/Items/Latest":
			mu.Lock()
			latestQuery = r.URL.Query()
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"Id":"movie-1","Type":"Movie","Name":"My latest test","ServerId":"backend-server"}]`)
		case base + "/Items/item 1/Download":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "download forbidden")
		case base + "/Items/item 1/PlaybackInfo":
			writeTestJSON(w, embyPlaybackInfoResponseDTO{
				PlaySessionID: "play-session",
				MediaSources: []embyMediaSourceInfoDTO{{
					ID: "source-1", Name: "clip", Container: "mkv",
					DirectStreamURL:    "/Videos/" + escapedItem + "/original%20clip%2Bnotes.mkv/?MediaSourceId=source-1&api_key=backend-token",
					SupportsDirectPlay: true, SupportsDirectStream: true,
				}},
			})
		case base + "/Videos/item 1/original clip+notes.mkv":
			w.Header().Set("Content-Type", "video/x-matroska")
			_, _ = io.WriteString(w, "stream-bytes")
		case base + "/Items/redirect-denied":
			w.Header().Set("Location", escapedBase+"/System/Configuration")
			w.WriteHeader(http.StatusFound)
		default:
			http.Error(w, "unexpected path: "+r.URL.EscapedPath(), http.StatusNotFound)
		}
	}))
	defer backend.Close()

	store := testStore(backend.URL + escapedBase)
	session := testSession()
	session.SyntheticUserID = "test"
	store.Sessions[session.GatewayTokenHash] = session
	store.PathPolicies = []PathPolicy{{ID: "deny-sys", Method: http.MethodGet, Path: "/System/Configuration", Action: "deny", Enabled: true}}
	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby", GatewayServerID: "gateway-server"}, store))
	defer gw.Close()

	if resp := do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby/web/clip%20notes/?api_key=gateway-token", nil)); resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		t.Fatalf("ordinary escaped+trailing-slash status = %d, want 200", resp.StatusCode)
	} else {
		_ = resp.Body.Close()
	}

	latestResp := do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby/Users/test/Items/Latest?SearchTerm=test&UserId=test&api_key=gateway-token", nil))
	latestBody, _ := io.ReadAll(latestResp.Body)
	_ = latestResp.Body.Close()
	if latestResp.StatusCode != http.StatusOK || !strings.Contains(string(latestBody), `"Name":"My latest test"`) || !strings.Contains(string(latestBody), `"ServerId":"gateway-server"`) {
		t.Fatalf("latest response = %d %s", latestResp.StatusCode, latestBody)
	}

	dlResp := do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby/Items/"+escapedItem+"/Download?MediaSourceId=source-1&api_key=gateway-token", nil))
	dlBody, _ := io.ReadAll(dlResp.Body)
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK || string(dlBody) != "stream-bytes" {
		t.Fatalf("download fallback = %d %q", dlResp.StatusCode, dlBody)
	}

	if redirectResp := do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby/Items/redirect-denied?api_key=gateway-token", nil)); redirectResp.StatusCode != http.StatusForbidden {
		_ = redirectResp.Body.Close()
		t.Fatalf("denied redirect status = %d, want 403", redirectResp.StatusCode)
	} else {
		_ = redirectResp.Body.Close()
	}

	mu.Lock()
	defer mu.Unlock()
	wantPaths := []string{
		"GET " + escapedBase + "/web/clip%20notes/",
		"GET " + escapedBase + "/Users/backend-user/Items/Latest",
		"GET " + escapedBase + "/Items/" + escapedItem + "/Download",
		"POST " + escapedBase + "/Items/" + escapedItem + "/PlaybackInfo",
		"GET " + escapedBase + "/Videos/" + escapedItem + "/original%20clip%2Bnotes.mkv/",
		"GET " + escapedBase + "/Items/redirect-denied",
	}
	if !slices.Equal(recorded, wantPaths) {
		t.Errorf("upstream paths =\n%v\nwant\n%v", recorded, wantPaths)
	}
	if latestQuery.Get("UserId") != "backend-user" || latestQuery.Get("SearchTerm") != "test" || latestQuery.Get("api_key") != "backend-token" {
		t.Fatalf("latest query = %v", latestQuery)
	}
}

func TestStructuredRewritesPreserveLegacyIDTextAndScrubCredentials(t *testing.T) {
	t.Parallel()
	session := testSession()
	session.SyntheticUserID = "test"
	rw := proxyRewriter{
		session:     session,
		upstream:    upstreamRequestSnapshot{baseURL: "https://backend.example.com/emby", serverID: "backend-server", userID: "backend-user", token: "backend-token"},
		clientToken: "gateway-token", publicBase: "https://gateway.example.com/emby", serverID: "gateway-server",
	}

	// Request JSON, form, and plain text: exact ID/key boundaries, preserve arbitrary text.
	playbackRoute := resolveRoute(httptest.NewRequest(http.MethodPost, "/emby/Items/test/PlaybackInfo", nil), "/Items/test/PlaybackInfo", "/Items/test/PlaybackInfo")
	rawReq := []byte(`{"Id":"test","UserId":"test","ControllingUserId":"test","ServerId":"gateway-server","Token":"gateway-token","Name":"My latest test list","User":{"Id":"test"},"Ids":["test","123"]}`)
	var gotReq map[string]any
	if err := json.NewDecoder(rw.rewriteRequestBodyData("application/json", playbackRoute, rawReq)).Decode(&gotReq); err != nil {
		t.Fatal(err)
	}
	if gotReq["Id"] != "test" || gotReq["UserId"] != "backend-user" || gotReq["ControllingUserId"] != "backend-user" ||
		gotReq["ServerId"] != "backend-server" || gotReq["Token"] != "backend-token" ||
		gotReq["Name"] != "My latest test list" || gotReq["User"].(map[string]any)["Id"] != "backend-user" ||
		gotReq["Ids"].([]any)[0] != "test" {
		t.Fatalf("rewritten request = %#v", gotReq)
	}
	userRoute := resolveRoute(httptest.NewRequest(http.MethodPost, "/emby/Users/test", nil), "/Users/test", "/Users/test")
	var gotUser map[string]any
	if err := json.NewDecoder(rw.rewriteRequestBodyData("application/json", userRoute, []byte(`{"Id":"test","Name":"test"}`))).Decode(&gotUser); err != nil || gotUser["Id"] != "backend-user" || gotUser["Name"] != "test" {
		t.Fatalf("rewritten /Users/{id} request = %#v (%v)", gotUser, err)
	}
	cleanJSON := []byte(`{"Name":"no targets","RunTimeTicks":9223372036854775807}`)
	if got, _ := io.ReadAll(rw.rewriteRequestBodyData("application/json", playbackRoute, cleanJSON)); string(got) != string(cleanJSON) {
		t.Fatalf("clean JSON changed: %q", got)
	}
	if got, _ := io.ReadAll(rw.rewriteRequestBodyData("text/plain", playbackRoute, []byte("my latest test note"))); string(got) != "my latest test note" {
		t.Fatalf("plain text corrupted legacy ID: %q", got)
	}
	formBody, _ := io.ReadAll(rw.rewriteRequestBodyData("application/x-www-form-urlencoded", playbackRoute, []byte("UserId=test&SearchTerm=test&api_key=gateway-token")))
	if vals, err := url.ParseQuery(string(formBody)); err != nil || vals.Get("UserId") != "backend-user" || vals.Get("SearchTerm") != "test" || vals.Get("api_key") != "backend-token" {
		t.Fatalf("form rewrite = %q (%v)", formBody, err)
	}

	// Response JSON (in-place): explicit fields, URLs, legacy text preservation, credential scrubbing.
	respObj := map[string]any{
		"AccessToken": "backend-token", "userid": "backend-user", "serverid": "", "Id": "backend-user-cut",
		"Name": "Movie about backend-user and backend-server", "Note": "echo backend-token",
		"EncodedNote": "echo %62ackend-token", "HtmlNote": "&#98;ackend-token",
		"DeliveryUrl":     "https://backend.example.com/emby/Videos/item/source/Subtitles/2/0/Stream.vtt?api_key=backend-token",
		"DirectStreamUrl": "/Videos/item/original.mkv?SearchTerm=backend-user&UserId=backend-user&ServerId=backend-server&api_key=backend-token",
		"LocalAddress":    "http://lan:8096/emby", "RemoteAddresses": []any{"http://wan:8096/emby"},
	}
	rewritten := rw.rewriteJSONValue(respObj).(map[string]any)
	rewritten["_probe"] = true
	if _, ok := respObj["_probe"]; !ok {
		t.Fatal("rewriteJSONValue allocated a copy instead of mutating in place")
	}
	if rewritten["AccessToken"] != "gateway-token" || rewritten["userid"] != "test" || rewritten["serverid"] != "gateway-server" ||
		rewritten["Id"] != "backend-user-cut" || rewritten["Name"] != "Movie about backend-user and backend-server" ||
		rewritten["Note"] != "echo [redacted]" || rewritten["EncodedNote"] != "[redacted]" || rewritten["HtmlNote"] != "[redacted]" ||
		rewritten["DeliveryUrl"] != "/Videos/item/source/Subtitles/2/0/Stream.vtt?api_key=gateway-token" ||
		rewritten["DirectStreamUrl"] != "/Videos/item/original.mkv?SearchTerm=backend-user&UserId=test&ServerId=gateway-server&api_key=gateway-token" ||
		rewritten["LocalAddress"] != "https://gateway.example.com/emby" {
		t.Fatalf("response JSON rewrite = %#v", rewritten)
	}

	// Location, M3U8, headers, and opaque fallback scrubbing.
	if got := rw.rewriteResponseLocation("https://backend.example.com/emby/Users/backend-user/Items/1?SearchTerm=backend-user&UserId=backend-user&api_key=backend-token", "/Items/a"); got != "https://gateway.example.com/emby/Users/test/Items/1?SearchTerm=backend-user&UserId=test" {
		t.Fatalf("Location rewrite = %q", got)
	}
	if got := string(rw.rewriteM3U8([]byte("#EXTM3U\n#EXT-X-COMMENT:backend-token\nseg.ts?SearchTerm=backend-user&UserId=backend-user&api_key=backend-token\n"), "/Videos/a/master.m3u8")); got != "#EXTM3U\n#EXT-X-COMMENT:[redacted]\nhttps://gateway.example.com/emby/Videos/a/seg.ts?SearchTerm=backend-user&UserId=test&api_key=gateway-token\n" {
		t.Fatalf("M3U8 rewrite = %q", got)
	}
	if got, ok := rw.scrubHeaderValue(`attachment; filename="backend-user.mkv"`); !ok || got != `attachment; filename="backend-user.mkv"` {
		t.Fatalf("header ID preservation = %q, %v", got, ok)
	}
	if got, ok := rw.scrubHeaderValue("bad %62ackend-token"); ok || got != "" {
		t.Fatalf("encoded header token should be dropped: %q, %v", got, ok)
	}
	if got, err := rw.scrubCredentialBytes([]byte("text backend-user backend-token")); err != nil || string(got) != "text backend-user [redacted]" {
		t.Fatalf("scrubCredentialBytes literal = %q, %v", got, err)
	}
	if _, err := rw.scrubCredentialBytes([]byte("text %62ackend-token")); err == nil {
		t.Fatal("scrubCredentialBytes should fail closed on encoded token")
	}

	srv := NewServer(Config{}, NewMemoryStore())
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/emby/Items/1", nil)
	badResp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"a":1} %62ackend-token`)), Request: req}
	w := httptest.NewRecorder()
	srv.writeProxyResponseWithSnapshot(w, req, "/Items/1", badResp, session, rw.upstream, "gateway-token", rw.publicBase)
	if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "backend-token") {
		t.Fatalf("opaque encoded token fallback = %d %q, want 502", w.Code, w.Body.String())
	}
}

func TestPerRequestJSONOwnershipAndFieldPrecedence(t *testing.T) {
	t.Parallel()
	if got, ok := field(map[string]any{"Id": "exact", "id": "folded"}, "Id"); !ok || got != "exact" {
		t.Fatalf("field exact precedence = %v (%v), want exact", got, ok)
	}
	if got, ok := field(map[string]any{"id": "folded"}, "Id"); !ok || got != "folded" {
		t.Fatalf("field folded fallback = %v (%v), want folded", got, ok)
	}

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"Items":[{"Id":"movie-1","Type":"Movie","Name":"Original Title","ServerId":"backend-server","UserId":"backend-user","UserData":{"Played":true}}],"TotalRecordCount":1}`)
	}))
	defer backend.Close()

	store := testStore(backend.URL + "/emby")
	s1 := &Session{GatewayUserID: "u1", GatewayUsername: "alice", SyntheticUserID: "test", GatewayTokenHash: HashToken("token-alice")}
	s2 := &Session{GatewayUserID: "u2", GatewayUsername: "bob", SyntheticUserID: "other", GatewayTokenHash: HashToken("token-bob")}
	store.Sessions[s1.GatewayTokenHash], store.Sessions[s2.GatewayTokenHash] = s1, s2
	_ = store.SavePlaybackState(t.Context(), PlaybackState{GatewayUserID: "u1", SyntheticUserID: "test", ItemID: "movie-1", ItemType: "Movie", ItemName: "Stale Name", IsFavorite: true})
	_ = store.SavePlaybackState(t.Context(), PlaybackState{GatewayUserID: "u2", SyntheticUserID: "other", ItemID: "movie-1", ItemType: "Movie", Played: true})
	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby", GatewayServerID: "gateway-server"}, store))
	defer gw.Close()

	fetch := func(userID, token string) (map[string]any, int, error) {
		resp, err := http.Get(gw.URL + "/emby/Users/" + userID + "/Items?api_key=" + token)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, resp.StatusCode, nil
		}
		var page map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
			return nil, resp.StatusCode, err
		}
		return page["Items"].([]any)[0].(map[string]any), resp.StatusCode, nil
	}

	var wg sync.WaitGroup
	var item1, item2 map[string]any
	var st1, st2 int
	var err1, err2 error
	wg.Add(2)
	go func() { defer wg.Done(); item1, st1, err1 = fetch("test", "token-alice") }()
	go func() { defer wg.Done(); item2, st2, err2 = fetch("other", "token-bob") }()
	wg.Wait()
	if err1 != nil || st1 != http.StatusOK || err2 != nil || st2 != http.StatusOK {
		t.Fatalf("concurrent fetch failed: alice=%d/%v bob=%d/%v", st1, err1, st2, err2)
	}
	if item1["UserId"] != "test" || item1["UserData"].(map[string]any)["IsFavorite"] != true || item1["UserData"].(map[string]any)["Played"] != false ||
		item2["UserId"] != "other" || item2["UserData"].(map[string]any)["IsFavorite"] != false || item2["UserData"].(map[string]any)["Played"] != true {
		t.Fatalf("per-request isolation failed: alice=%#v bob=%#v", item1, item2)
	}
	if state, err := store.FindPlaybackState(t.Context(), "u1", "movie-1"); err != nil || state == nil || state.ItemName != "Original Title" {
		t.Fatalf("reconcileReadState should observe original metadata, got %#v (%v)", state, err)
	}
}
