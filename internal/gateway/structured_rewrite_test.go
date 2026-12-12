package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/pathpolicy"
)

func TestBackendURLPreservesEscapingAndTrailingSlash(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, base, rel, want string
		wantErr               bool
	}{
		{"escaped base", "https://up.test/viewer//%62ase", "/Items/item-1/PlaybackInfo", "/viewer//%62ase/Items/item-1/PlaybackInfo", false},
		{"escaped slash in base", "https://up.test/media%2Ftenant/emby", "/Items/item-1/PlaybackInfo", "/media%2Ftenant/emby/Items/item-1/PlaybackInfo", false},
		{"trailing slash", "https://up.test/viewer/%62ase", "/web/", "/viewer/%62ase/web/", false},
		{"root slash", "https://up.test/viewer/%62ase", "/", "/viewer/%62ase/", false},
		{"base trailing slash", "https://up.test/viewer/%62ase/", "/Items/a", "/viewer/%62ase/Items/a", false},
		{"base without relative path", "https://up.test/viewer//%62ase/", "", "/viewer//%62ase/", false},
		{"escaped relative", "https://up.test/viewer/%62ase", "/Videos/item-1/original%20clip%2Bnotes.mkv", "/viewer/%62ase/Videos/item-1/original%20clip%2Bnotes.mkv", false},
		{"empty base path", "https://up.test", "/web/", "/web/", false},
		{"dotdot contained", "https://up.test/viewer/%62ase", "/../secret", "/viewer/%62ase/secret", false},
		{"invalid escape", "https://up.test/viewer/%62ase", "/Items/%zz", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, err := backendURL(tc.base, tc.rel)
			if (err != nil) != tc.wantErr {
				t.Fatalf("backendURL(%q, %q) = %v, %v, want error %t", tc.base, tc.rel, u, err, tc.wantErr)
			}
			if err == nil && u.EscapedPath() != tc.want {
				t.Fatalf("EscapedPath() = %q, want %q", u.EscapedPath(), tc.want)
			}
		})
	}
}

func TestEscapedUpstreamBaseOrdinaryAndDownloadFallbackRegression(t *testing.T) {
	t.Parallel()
	const base = "/tenant%2fregion//%62ase"
	const escapedItem = "%69tem%201"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.EscapedPath() {
		case "GET " + base + "/web/clip%20notes/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		case "GET " + base + "/Users/backend-user/Items/Latest":
			if query := r.URL.Query(); query.Get("UserId") != "backend-user" || query.Get("SearchTerm") != "test" || query.Get("api_key") != "backend-token" {
				t.Errorf("latest query = %v", query)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"Id":"movie-1","Type":"Movie","Name":"My latest test","ServerId":"backend-server"}]`)
		case "GET " + base + "/Items/" + escapedItem + "/Download":
			http.Error(w, "download forbidden", http.StatusForbidden)
		case "POST " + base + "/Items/" + escapedItem + "/PlaybackInfo":
			writeTestJSON(w, embyPlaybackInfoResponseDTO{
				PlaySessionID: "play-session",
				MediaSources: []embyMediaSourceInfoDTO{{
					ID: "source-1", Name: "clip", Container: "mkv",
					DirectStreamURL:    "/Videos/" + escapedItem + "/original%20clip%2Bnotes.mkv/?MediaSourceId=source-1&api_key=backend-token",
					SupportsDirectPlay: true, SupportsDirectStream: true,
				}},
			})
		case "GET " + base + "/Videos/" + escapedItem + "/original%20clip%2Bnotes.mkv/":
			w.Header().Set("Content-Type", "video/x-matroska")
			_, _ = io.WriteString(w, "stream-bytes")
		case "GET " + base + "/Items/redirect":
			w.Header().Set("Location", base+r.URL.Query().Get("target"))
			w.WriteHeader(http.StatusFound)
		default:
			t.Errorf("unexpected upstream request %s %s", r.Method, r.URL.EscapedPath())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer backend.Close()

	store, session := testStore(backend.URL+base), testSession()
	session.SyntheticUserID = "test"
	store.Sessions[session.GatewayTokenHash] = session
	store.PathPolicies = []pathpolicy.Policy{{ID: "deny-sys", Method: http.MethodGet, Path: "/System/Configuration", Action: "deny", Enabled: true}}
	gw := NewServer(Config{GatewayBasePath: "/emby", GatewayServerID: "gateway-server"}, store)
	get := func(path string) (int, string) {
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/emby"+path, nil))
		return rec.Code, rec.Body.String()
	}
	if code, _ := get("/web/clip%20notes/?api_key=gateway-token"); code != http.StatusOK {
		t.Errorf("ordinary escaped+trailing-slash status = %d, want 200", code)
	}
	if code, body := get("/Users/test/Items/Latest?SearchTerm=test&UserId=test&api_key=gateway-token"); code != http.StatusOK || !strings.Contains(body, `"Name":"My latest test"`) || !strings.Contains(body, `"ServerId":"gateway-server"`) {
		t.Errorf("latest response = %d %s", code, body)
	}
	if code, body := get("/Items/" + escapedItem + "/Download?MediaSourceId=source-1&api_key=gateway-token"); code != http.StatusOK || body != "stream-bytes" {
		t.Errorf("download fallback = %d %q", code, body)
	}
	for _, tc := range []struct {
		target string
		status int
	}{
		{"/web/clip%20notes/", http.StatusOK},
		{"/System/%43onfiguration", http.StatusForbidden},
		{"/Items/invalid%2Fpart", http.StatusBadGateway},
		{"-elsewhere/Items/fixture", http.StatusBadGateway},
	} {
		if code, _ := get("/Items/redirect?api_key=gateway-token&target=" + url.QueryEscape(tc.target)); code != tc.status {
			t.Errorf("redirect to %q = %d, want %d", tc.target, code, tc.status)
		}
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

	// Request JSON, form, and plain text: exact ID/key boundaries, embedded literal tokens, valid serialization.
	playbackRoute := resolveRoute(httptest.NewRequest(http.MethodPost, "/emby/Items/test/PlaybackInfo", nil), "/Items/test/PlaybackInfo", "/Items/test/PlaybackInfo")
	rawReq := []byte(`{"Id":"test","UserId":"test","ControllingUserId":"test","ServerId":"gateway-server","Token":"gateway-token","Name":"My latest test list with gateway-token","User":{"Id":"test"},"Ids":["test","ref gateway-token"],"k-gateway-token":{"UserId":"test"}}`)
	var gotReq map[string]any
	if err := json.NewDecoder(rw.rewriteRequestBodyData("application/json", playbackRoute, rawReq)).Decode(&gotReq); err != nil {
		t.Fatal(err)
	}
	if gotReq["Id"] != "test" || gotReq["UserId"] != "backend-user" || gotReq["ControllingUserId"] != "backend-user" ||
		gotReq["ServerId"] != "backend-server" || gotReq["Token"] != "backend-token" ||
		gotReq["Name"] != "My latest test list with backend-token" || gotReq["User"].(map[string]any)["Id"] != "backend-user" ||
		gotReq["Ids"].([]any)[0] != "test" || gotReq["Ids"].([]any)[1] != "ref backend-token" ||
		gotReq["k-backend-token"].(map[string]any)["UserId"] != "backend-user" || gotReq["k-gateway-token"] != nil {
		t.Fatalf("rewritten request = %#v", gotReq)
	}
	quoteRW := rw
	quoteRW.upstream.token = `back"end`
	var quoteReq map[string]string
	if err := json.NewDecoder(quoteRW.rewriteRequestBodyData("application/json", playbackRoute, []byte(`{"k-gateway-token":"a gateway-token b"}`))).Decode(&quoteReq); err != nil || quoteReq[`k-back"end`] != `a back"end b` {
		t.Fatalf("quoted JSON token serialization = %#v (%v)", quoteReq, err)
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
	if got, _ := io.ReadAll(rw.rewriteRequestBodyData("text/plain", playbackRoute, []byte("my latest test note with gateway-token"))); string(got) != "my latest test note with backend-token" {
		t.Fatalf("plain text rewrite = %q", got)
	}
	formBody, _ := io.ReadAll(rw.rewriteRequestBodyData("application/x-www-form-urlencoded", playbackRoute, []byte("UserId=test&SearchTerm=test&Note=before+test+gateway-token+after&k-gateway-token=test&api_key=stale")))
	if vals, err := url.ParseQuery(string(formBody)); err != nil || vals.Get("UserId") != "backend-user" || vals.Get("SearchTerm") != "test" ||
		vals.Get("Note") != "before test backend-token after" || vals.Get("k-backend-token") != "test" || vals.Has("k-gateway-token") || vals.Get("api_key") != "backend-token" {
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
	s1 := &domain.Session{GatewayUserID: "u1", GatewayUsername: "alice", SyntheticUserID: "test", GatewayTokenHash: HashToken("token-alice")}
	s2 := &domain.Session{GatewayUserID: "u2", GatewayUsername: "bob", SyntheticUserID: "other", GatewayTokenHash: HashToken("token-bob")}
	store.Sessions[s1.GatewayTokenHash], store.Sessions[s2.GatewayTokenHash] = s1, s2
	_ = store.SavePlaybackState(t.Context(), domain.PlaybackState{GatewayUserID: "u1", SyntheticUserID: "test", ItemID: "movie-1", ItemType: "Movie", ItemName: "Stale Name", IsFavorite: true})
	_ = store.SavePlaybackState(t.Context(), domain.PlaybackState{GatewayUserID: "u2", SyntheticUserID: "other", ItemID: "movie-1", ItemType: "Movie", Played: true})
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

func TestBufferedRequestCredentialRewriteLoopback(t *testing.T) {
	t.Parallel()
	bodies := make(chan string, 4)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		bodies <- string(data)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()
	store, session := testStore(backend.URL+"/emby"), testSession()
	session.SyntheticUserID = "test"
	store.Sessions[session.GatewayTokenHash] = session
	srv := NewServer(Config{GatewayBasePath: "/emby", GatewayServerID: "gateway-server"}, store)
	for _, tc := range []struct{ ct, in, want string }{
		{"application/json", `{"UserId":"test","Note":"test \u0067ateway-token","k-gateway-token-backend-token":"first","k-backend-token-backend-token":"middle","k-backend-token-\u0067ateway-token":"last"}`,
			`{"UserId":"backend-user","Note":"test backend-token","k-backend-token-backend-token":"first","k-backend-token-backend-token":"middle","k-backend-token-backend-token":"last"}`},
		{"application/x-www-form-urlencoded", "userid=test&UserId=other&userid=third", "userid=backend-user&UserId=other&userid=third"},
		{"application/x-www-form-urlencoded", "UserId=test&Note=before+test+gateway-token+after&k-gateway-token-backend-token=first&userid=other&k-backend-token-backend-token=middle&k-gateway-token-backend-token=test&k-backend-token-%67ateway-token=last",
			"UserId=backend-user&Note=before+test+backend-token+after&k-backend-token-backend-token=first&userid=other&k-backend-token-backend-token=middle&k-backend-token-backend-token=test&k-backend-token-backend-token=last"},
		{"application/x-www-form-urlencoded", "flag&Note=before%20after", "flag&Note=before%20after"},
		{"application/x-www-form-urlencoded", "UserId=test&Note=%zzgateway-token", "UserId=test&Note=%zzbackend-token"},
		{"text/plain", "before test gateway-token after", "before test backend-token after"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/emby/Items/fixture?api_key=gateway-token", strings.NewReader(tc.in))
		req.Header.Set("Content-Type", tc.ct)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != http.StatusNoContent {
			t.Errorf("%s: status = %d, want 204", tc.ct, w.Code)
		} else if got := <-bodies; got != tc.want {
			t.Errorf("%s: body = %q, want %q", tc.ct, got, tc.want)
		}
	}
}
