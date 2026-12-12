package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/pathpolicy"
	"github.com/xxxbrian/emby-auth-gateway/internal/routepolicy"
	"github.com/xxxbrian/emby-auth-gateway/internal/subtitles"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
	"github.com/xxxbrian/emby-auth-gateway/internal/webcontext"
)

const captionVTT = "WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nA working subtitle\n"

type subtitleHarness struct {
	server     *httptest.Server
	gateway    *Server
	manager    *subtitles.Manager
	store      *MemoryStore
	marker     *webcontext.Manager
	cookie     *http.Cookie
	probes     atomic.Int32
	reads      atomic.Int32
	cookieLeak atomic.Bool
	requests   atomic.Int32
	// subtitleStreams is the source's advertised subtitle tracks; the origin
	// serves a caption only for one of their delivery paths.
	subtitleStreams []any
}

func webContextCookie(t *testing.T, marker *webcontext.Manager, url string) *http.Cookie {
	t.Helper()
	recorder := httptest.NewRecorder()
	marker.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "<html></html>")
	})).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, url, nil))
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == webcontext.CookieName {
			return cookie
		}
	}
	t.Fatal("missing Web context")
	return nil
}

func newSubtitleHarness(t *testing.T, enabled, unavailable bool) *subtitleHarness {
	t.Helper()
	return newSubtitleHarnessFull(t, enabled, unavailable, nil, false)
}

// captionFor returns the document the fixture origin serves for one of the
// subtitle delivery paths this harness advertises, and "" for any other path.
// Only the expected item, source and stream index are recognized, so serving a
// caption proves index-specific delivery rather than any reachable document.
func (h *subtitleHarness) captionFor(path string) string {
	for _, raw := range h.subtitleStreams {
		stream, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		delivery, _ := stream["DeliveryUrl"].(string)
		delivery, _, _ = strings.Cut(delivery, "?")
		// The routed upstream path keeps the gateway's mount prefix; the
		// advertised path is the exact route and stream suffix that must match.
		if delivery != "" && strings.HasSuffix(path, delivery) {
			return captionVTT
		}
	}
	return ""
}

// newSubtitleHarnessFull replaces the advertised subtitle streams and can make
// every advertised index serve a document. Video and audio stay at indexes 0
// and 1, and an unadvertised delivery path never serves one.
func newSubtitleHarnessFull(t *testing.T, enabled, unavailable bool, subtitleStreams []any, documentEverywhere bool) *subtitleHarness {
	t.Helper()
	h := &subtitleHarness{}
	if subtitleStreams == nil {
		subtitleStreams = []any{
			map[string]any{"Type": "Subtitle", "Index": 2, "Codec": "subrip", "Language": "eng", "DeliveryMethod": "External", "DeliveryUrl": "/Videos/item/source/Subtitles/2/0/Stream.vtt?api_key=backend-token"},
			map[string]any{"Type": "Subtitle", "Index": 3, "Codec": "vtt", "Language": "eng", "IsExternal": true, "DeliveryMethod": "External", "DeliveryUrl": "/Videos/item/source/Subtitles/3/0/Stream.vtt?api_key=backend-token"},
		}
	}
	h.subtitleStreams = subtitleStreams
	media := func() map[string]any {
		streams := append([]any{
			map[string]any{"Type": "Video", "Index": 0, "Codec": "h264"},
			map[string]any{"Type": "Audio", "Index": 1, "Codec": "aac", "Channels": 2},
		}, subtitleStreams...)
		return map[string]any{"Id": "source", "Container": "mkv", "Size": 16, "RunTimeTicks": 600000000,
			"SupportsDirectPlay": true, "SupportsDirectStream": true, "SupportsTranscoding": false, "DefaultSubtitleStreamIndex": 2,
			"DirectStreamUrl": "/Videos/item/original.mkv?api_key=backend-token", "HasSubtitles": true,
			"MediaStreams": streams}
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.requests.Add(1)
		if strings.Contains(r.Header.Get("Cookie"), webcontext.CookieName) {
			h.cookieLeak.Store(true)
		}
		switch {
		case strings.Contains(r.URL.Path, "/Subtitles/"):
			h.probes.Add(1)
			if r.Header.Get("X-Emby-Token") != "backend-token" || r.URL.Query().Get("api_key") != "backend-token" {
				http.Error(w, "invalid backend credentials", http.StatusUnauthorized)
				return
			}
			// Only a path this fixture advertises at the expected item, source
			// and stream index serves a document; anything else is a miss, so a
			// delivery assertion proves index-specific delivery rather than any
			// caption the origin happens to hold. Index 2 stays empty unless the
			// test asks for it, so the default fixture keeps its unavailable case.
			document := h.captionFor(r.URL.Path)
			if document == "" || !documentEverywhere && strings.Contains(r.URL.Path, "/2/") {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/vtt")
			_, _ = io.WriteString(w, document)
		case strings.HasSuffix(r.URL.Path, "/original.mkv"):
			h.reads.Add(1)
			w.Header().Set("ETag", `"source-one"`)
			http.ServeContent(w, r, "source.mkv", time.Time{}, strings.NewReader("invalid-MKV-data"))
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"), strings.HasSuffix(r.URL.Path, "/Download"):
			writeTestJSON(w, map[string]any{"PlaySessionId": "play", "MediaSources": []any{media()}})
		default:
			m := media()
			writeTestJSON(w, map[string]any{"Id": "item", "Type": "Movie", "Name": "Example", "HasSubtitles": true, "MediaSources": []any{m}, "MediaStreams": m["MediaStreams"]})
		}
	}))
	t.Cleanup(backend.Close)
	h.store = NewMemoryStore()
	configureTestUpstream(h.store, backend.URL+"/emby")
	for token, client := range map[string]string{"web-token": "Emby Web", "native-token": "SenPlayer", "unknown-token": ""} {
		session := testSession()
		session.GatewayTokenHash, session.Client, session.DeviceID = HashToken(token), client, "device"
		h.store.Sessions[HashToken(token)] = session
	}
	var err error
	h.marker, err = webcontext.New()
	if err != nil {
		t.Fatal(err)
	}
	if enabled && !unavailable {
		h.manager, err = subtitles.New(subtitles.Config{Dir: t.TempDir(), PrepareTimeout: 100 * time.Millisecond, WorkTimeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.manager.Close() })
	}
	h.gateway = NewServer(Config{GatewayBasePath: "/emby", Subtitles: h.manager, WebContext: h.marker, WebSubtitlesEnabled: enabled}, h.store)
	h.server = httptest.NewServer(h.gateway)
	t.Cleanup(h.server.Close)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, h.server.URL+"/emby/web/", nil)
	h.marker.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html></html>")
	})).ServeHTTP(w, r)
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == webcontext.CookieName {
			h.cookie = cookie
		}
	}
	if h.cookie == nil {
		t.Fatal("missing Web context")
	}
	return h
}

func cachedSubtitleFixture(t *testing.T) (*subtitleHarness, *http.Request, subtitles.Input) {
	t.Helper()
	h := newSubtitleHarness(t, true, false)
	var caption string
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		media := h.info(t, "web-token", h.cookie, "")
		for _, raw := range media["MediaStreams"].([]any) {
			stream := raw.(map[string]any)
			if stream["Type"] == "Subtitle" && stream["Index"] == float64(3) {
				caption, _ = stream["DeliveryUrl"].(string)
			}
		}
		if caption != "" && !h.manager.HasActiveWork() {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if caption == "" {
		t.Fatal("caption was not prepared")
	}
	original := h.info(t, "native-token", nil, "")
	data, _ := json.Marshal(original)
	var media transcode.MediaSource
	if err := json.Unmarshal(data, &media); err != nil {
		t.Fatal(err)
	}
	runtime, err := h.store.LoadDefaultUpstreamRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := upstreamRequestSnapshotFromRuntime(runtime)
	if err != nil {
		t.Fatal(err)
	}
	session, err := h.store.FindSessionByTokenHash(context.Background(), HashToken("web-token"))
	if err != nil {
		t.Fatal(err)
	}
	gateway := h.server.Config.Handler.(*Server)
	rw := proxyRewriter{session: session, upstream: upstream, clientToken: "web-token", publicBase: h.server.URL + "/emby", serverID: gateway.cfg.GatewayServerID}
	in := gateway.webSubtitleInput(rw, original, media, "item", "play")
	req := mustRequest(t, http.MethodGet, h.server.URL+"/emby"+caption, nil)
	req.AddCookie(h.cookie)
	resp := do(t, req)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cached caption initial status=%d", resp.StatusCode)
	}
	return h, req, in
}

func TestCachedWebSubtitleRechecksOriginalPolicyAndUpstreamBinding(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*MemoryStore)
		want   int
	}{
		{"original subtitle path denied", func(store *MemoryStore) {
			store.PathPolicies = []pathpolicy.Policy{{Method: http.MethodGet, Path: "/Videos/item/source/Subtitles/3/0/Stream.vtt", Action: "deny", Enabled: true}}
		}, http.StatusNotFound},
		{"unrelated subtitle path denied", func(store *MemoryStore) {
			store.PathPolicies = []pathpolicy.Policy{{Method: http.MethodGet, Path: "/Videos/item/source/Subtitles/2/0/Stream.vtt", Action: "deny", Enabled: true}}
		}, http.StatusOK},
		{"backend identity replaced", func(store *MemoryStore) {
			source := store.UpstreamSources["source"]
			source.BackendUserID = "different-user"
			store.UpstreamSources["source"] = source
		}, http.StatusNotFound},
		{"server identity replaced", func(store *MemoryStore) {
			source := store.UpstreamSources["source"]
			source.ServerID = "different-server"
			store.UpstreamSources["source"] = source
		}, http.StatusNotFound},
		{"endpoint replaced", func(store *MemoryStore) {
			endpoint := store.UpstreamEndpoints["endpoint"]
			endpoint.BaseURL = "http://127.0.0.1:1/emby"
			store.UpstreamEndpoints["endpoint"] = endpoint
		}, http.StatusNotFound},
		{"original caption route replaced", func(store *MemoryStore) {
			store.UpstreamEndpoints["alternate"] = domain.UpstreamEndpoint{ID: "alternate", SourceID: "source", Key: "alternate", BaseURL: "http://127.0.0.1:1/emby", Enabled: true}
			store.RouteRules = []routepolicy.Rule{{Method: http.MethodGet, Path: "/Videos/item/source/Subtitles/3/0/Stream.vtt", Target: "alternate", Enabled: true}}
		}, http.StatusNotFound},
		{"credentials rotate without identity change", func(store *MemoryStore) {
			source := store.UpstreamSources["source"]
			source.BackendToken = "rotated-token"
			source.AuthGenerationID = "new-generation"
			source.ClientIdentity.DeviceID = "rotated-device"
			store.UpstreamSources["source"] = source
		}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, req, in := cachedSubtitleFixture(t)
			before := h.requests.Load()
			h.store.mu.Lock()
			tc.change(h.store)
			h.store.mu.Unlock()
			resp := do(t, req)
			_ = resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("cached caption status=%d want=%d", resp.StatusCode, tc.want)
			}
			ready := h.manager.Prepare(context.Background(), in, subtitles.Selection{})
			if (len(ready) == 1) != (tc.want == http.StatusOK) {
				t.Fatalf("ready projection after permission change=%#v", ready)
			}
			if h.requests.Load() != before {
				t.Fatal("cached permission validation probed the origin")
			}
		})
	}
}

func (h *subtitleHarness) info(t *testing.T, token string, cookie *http.Cookie, extra string) map[string]any {
	t.Helper()
	req := mustRequest(t, http.MethodPost, h.server.URL+"/emby/Items/item/PlaybackInfo?IsPlayback=true&SubtitleStreamIndex=2&api_key="+token+extra, strings.NewReader(`{"DeviceProfile":{}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 Chrome")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp := do(t, req)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("PlaybackInfo status: %d", resp.StatusCode)
	}
	var value map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&value); err != nil {
		t.Fatal(err)
	}
	return value["MediaSources"].([]any)[0].(map[string]any)
}

func TestWebSubtitleNativeAndDisabledPathsDoNoWork(t *testing.T) {
	for _, tc := range []struct {
		name, token, extra string
		enabled, cookie    bool
	}{
		{"disabled Web", "web-token", "", false, true},
		{"native", "native-token", "", true, false},
		{"native with cookie", "native-token", "", true, true},
		{"native claim override", "native-token", "&X-Emby-Client=Emby+Web", true, true},
		{"unknown with cookie", "unknown-token", "", true, true},
		{"Web without context", "web-token", "", true, false},
		{"Web different device", "web-token", "&X-Emby-Device-Id=another", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSubtitleHarness(t, tc.enabled, false)
			var cookie *http.Cookie
			if tc.cookie {
				cookie = h.cookie
			}
			m := h.info(t, tc.token, cookie, tc.extra)
			if len(m["MediaStreams"].([]any)) != 4 || m["DefaultSubtitleStreamIndex"] != float64(2) || m["SupportsDirectPlay"] != true {
				t.Fatalf("original client metadata changed: %+v", m)
			}
			if h.probes.Load() != 0 || h.reads.Load() != 0 || h.cookieLeak.Load() {
				t.Fatalf("unexpected work or cookie forwarding: probes=%d reads=%d leak=%v", h.probes.Load(), h.reads.Load(), h.cookieLeak.Load())
			}
			if h.manager != nil && len(h.manager.Snapshot().Jobs) != 0 {
				t.Fatal("native/disabled request registered subtitle work")
			}
		})
	}
}

func TestWebSubtitlesReadyOnlyAndNativeMetadataIsolation(t *testing.T) {
	h := newSubtitleHarness(t, true, false)
	var m map[string]any
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m = h.info(t, "web-token", h.cookie, "")
		if len(m["MediaStreams"].([]any)) == 3 {
			break
		}
	}
	streams := m["MediaStreams"].([]any)
	if len(streams) != 3 || m["DefaultSubtitleStreamIndex"] != float64(-1) || m["SupportsDirectPlay"] != true {
		t.Fatalf("unavailable caption affected playback: %+v", m)
	}
	caption := streams[2].(map[string]any)
	if caption["Index"] != float64(3) {
		t.Fatal("subtitle track index was renumbered")
	}
	path := caption["DeliveryUrl"].(string)
	if !strings.Contains(path, "/gateway-subtitles/") {
		t.Fatal("unverified upstream URL was advertised")
	}
	req := mustRequest(t, http.MethodGet, h.server.URL+"/emby"+path, nil)
	req.AddCookie(h.cookie)
	resp := do(t, req)
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(data) != captionVTT {
		t.Fatalf("ready subtitle: %d %q", resp.StatusCode, data)
	}
	before := h.probes.Load()
	original := h.info(t, "native-token", h.cookie, "")
	if len(original["MediaStreams"].([]any)) != 4 || h.probes.Load() != before {
		t.Fatal("shared Web availability changed native metadata or caused work")
	}
	downloadReq := mustRequest(t, http.MethodGet, h.server.URL+"/emby/Items/item/Download?api_key=web-token", nil)
	downloadReq.AddCookie(h.cookie)
	downloadResp := do(t, downloadReq)
	defer downloadResp.Body.Close()
	var download map[string]any
	decodeJSON(t, downloadResp.Body, &download)
	if source := download["MediaSources"].([]any)[0].(map[string]any); downloadResp.StatusCode != http.StatusOK || download["HasSubtitles"] != false || len(source["MediaStreams"].([]any)) != 2 {
		t.Fatalf("download without item metadata = %d %+v", downloadResp.StatusCode, download)
	}
	if h.cookieLeak.Load() {
		t.Fatal("Web context reached origin")
	}
	if err := h.store.RevokeSession(context.Background(), HashToken("web-token")); err != nil {
		t.Fatal(err)
	}
	resp = do(t, req)
	_ = resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatal("revoked session can access a prepared caption")
	}
}

func TestWebSubtitleStopUsesReportedQuerySession(t *testing.T) {
	h, caption, input := cachedSubtitleFixture(t)
	response := do(t, caption)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("prepared caption status %d", response.StatusCode)
	}
	stop := func() {
		stopped := mustRequest(t, http.MethodPost, h.server.URL+"/emby/Sessions/Playing/Stopped?api_key=web-token&ItemId=item&PlaySessionId="+input.PlaybackID, nil)
		stopped.AddCookie(h.cookie)
		response := do(t, stopped)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusNoContent {
			t.Fatalf("stop report status %d", response.StatusCode)
		}
	}
	guardKey := playbackGuardKey{GatewayTokenHash: HashToken("web-token"), ItemID: "item"}
	h.gateway.playbackGuards.deny(guardKey)
	stop()
	response = do(t, caption)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("suppressed stop revoked caption grant: status %d", response.StatusCode)
	}
	h.gateway.playbackGuards.clearIfGeneration(guardKey, h.gateway.playbackGuards.snapshot(guardKey))
	stop()
	response = do(t, caption)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("stopped playback retained its caption grant: status %d", response.StatusCode)
	}
}

func TestUnavailableSubtitleRuntimeHidesWebTracksWithoutWork(t *testing.T) {
	h := newSubtitleHarness(t, true, true)
	m := h.info(t, "web-token", h.cookie, "")
	if len(m["MediaStreams"].([]any)) != 2 || m["HasSubtitles"] != false || m["DefaultSubtitleStreamIndex"] != float64(-1) || m["SupportsDirectPlay"] != true {
		t.Fatalf("failed optional runtime affected main playback: %+v", m)
	}
	if h.reads.Load() != 0 || h.probes.Load() != 0 {
		t.Fatal("unavailable module performed work")
	}
	if native := h.info(t, "native-token", nil, ""); len(native["MediaStreams"].([]any)) != 4 {
		t.Fatal("unavailable module filtered native metadata")
	}
}

func TestSubtitleSourceIdentityIgnoresTransportAndWebProjection(t *testing.T) {
	upstream := testUpstreamSnapshot("https://upstream.invalid/emby")
	media := transcode.MediaSource{ID: "source", Size: 123456, Container: "mkv", RunTimeTicks: 123000000,
		MediaStreams: []transcode.Stream{{Type: "Video", Index: 0, Codec: "h264"}, {Type: "Subtitle", Index: 1, Codec: "subrip", DeliveryURL: "/one?token=secret"}}}
	want := subtitleSourceKey(upstream, "item", media)
	media.DirectStreamURL = "/rotated?api_key=another"
	media.MediaStreams = media.MediaStreams[:1]
	if got := subtitleSourceKey(upstream, "item", media); got != want {
		t.Fatal("token rotation or Web subtitle filtering changed raw source identity")
	}
	media.Size++
	if got := subtitleSourceKey(upstream, "item", media); got == want {
		t.Fatal("source replacement retained identity")
	}
}

func TestUnsupportedPlaybackOptionsDisableSubtitlePreparation(t *testing.T) {
	h := newSubtitleHarness(t, true, false)
	req := mustRequest(t, http.MethodPost, h.server.URL+"/emby/Items/item/PlaybackInfo?IsPlayback=true&api_key=web-token", strings.NewReader(`{"DeviceProfile":{"CodecProfiles":"future-profile-shape"}}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(h.cookie)
	resp := do(t, req)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || h.probes.Load() != 0 || h.reads.Load() != 0 {
		t.Fatal("optional parser introduced a proxy failure or preparation")
	}
}

func TestExplicitSubtitleOffWithoutDeviceProfileDoesNotExtract(t *testing.T) {
	for _, test := range []struct {
		body  string
		query string
	}{
		{body: `{"SubtitleStreamIndex":-1}`},
		{body: `{}`, query: "&SubtitleStreamIndex=-1"},
		{body: `{"SubtitleStreamIndex":null}`, query: "&SubtitleStreamIndex=-1"},
	} {
		h := newSubtitleHarness(t, true, false)
		req := mustRequest(t, http.MethodPost, h.server.URL+"/emby/Items/item/PlaybackInfo?IsPlayback=true&api_key=web-token"+test.query, strings.NewReader(test.body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(h.cookie)
		resp := do(t, req)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("status=%d", resp.StatusCode)
		}
		if err := h.manager.Close(); err != nil {
			t.Fatal(err)
		}
		if h.reads.Load() != 0 {
			t.Fatal("explicit Off caused original-media reads without a DeviceProfile")
		}
	}
}

func TestWebSubtitleFilteringSkipsNonSuccessResponses(t *testing.T) {
	// A playback error body carries no playable media. Filtering it would strip the subtitle tracks it mentions and probe upstream for nothing.
	probes := atomic.Int32{}
	errorBody := `{"ErrorCode":"ffmpeg_error","PlaySessionId":"play","MediaSources":[{"Id":"source","Container":"mkv","Size":16,"RunTimeTicks":600000000,"DefaultSubtitleStreamIndex":2,"MediaStreams":[{"Type":"Video","Index":0,"Codec":"h264"},{"Type":"Audio","Index":1,"Codec":"aac","Channels":2},{"Type":"Subtitle","Index":2,"Codec":"subrip","DeliveryMethod":"External","DeliveryUrl":"/Videos/item/source/Subtitles/2/0/Stream.vtt?api_key=backend-token"}]}]}`
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/Subtitles/"):
			probes.Add(1)
			w.Header().Set("Content-Type", "text/vtt")
			_, _ = io.WriteString(w, captionVTT)
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, errorBody)
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()
	store := testStoreWithSession(backend)
	store.Sessions[HashToken("gateway-token")].Client = "Emby Web"
	store.Sessions[HashToken("gateway-token")].DeviceID = "device"
	marker, err := webcontext.New()
	if err != nil {
		t.Fatal(err)
	}
	gateway := NewServer(Config{GatewayBasePath: "/emby", WebContext: marker, WebSubtitlesEnabled: true}, store)
	server := httptest.NewServer(gateway)
	defer server.Close()
	cookie := webContextCookie(t, marker, server.URL+"/emby/web/")
	req := mustRequest(t, http.MethodGet, server.URL+"/emby/Items/item/PlaybackInfo?api_key=gateway-token", nil)
	req.AddCookie(cookie)
	response := do(t, req)
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d: %s", response.StatusCode, body)
	}
	// Proxied playback JSON is re-marshaled canonically and delivery URLs are rescoped to the gateway token, so compare
	// semantic content modulo that one required substitution: filtering must contribute nothing.
	canonical := func(s string) string {
		var value any
		if err := json.Unmarshal([]byte(s), &value); err != nil {
			t.Fatalf("non-JSON response: %v %s", err, s)
		}
		encoded, _ := json.Marshal(value)
		return string(encoded)
	}
	if got, want := canonical(string(body)), canonical(strings.ReplaceAll(errorBody, "backend-token", "gateway-token")); got != want {
		t.Fatalf("non-success response content changed beyond token scoping:\ngot  %s\nwant %s", got, want)
	}
	if probes.Load() != 0 {
		t.Fatalf("error responses must not probe subtitle delivery upstream: %d probes", probes.Load())
	}
}

// Emby language metadata reaches the projected label as one BCP 47 tag on the
// surviving document path: string aliases normalize, script and region survive,
// and unknown strings stay neutral. Absent or non-string metadata carries no tag
// to normalize and is passed through as it arrived. Identity is the stream index,
// and the track is delivered either way. The manager keeps the normalized tag
// too, so a chi/zho/zh alias set lists as one language rather than three.
func TestSubtitleLanguageAliases(t *testing.T) {
	for _, tc := range []struct {
		name   string
		raw    any
		absent bool
		want   any
	}{
		{"primary subtag", "zh", false, "zh"}, {"ISO 639-2B", "chi", false, "zh"}, {"ISO 639-2T", "zho", false, "zh"},
		{"mixed case", "ZH", false, "zh"}, {"ISO 639-1 english", "en", false, "en"}, {"ISO 639-2B english", "eng", false, "en"},
		{"script", "zh-Hans", false, "zh-Hans"}, {"region", "pt-BR", false, "pt-BR"},
		{"empty", "", false, "und"}, {"unspecified", "und", false, "und"}, {"unspecified with subtag", "und-Latn", false, "und"},
		{"unparseable", "x", false, "und"},
		{"absent", nil, true, nil},
		// A JSON number decodes to float64; the assertion is on that decoded type.
		{"numeric", 46, false, float64(46)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := map[string]any{"Type": "Subtitle", "Index": 5, "Codec": "subrip", "DisplayTitle": "Chinese (SUBRIP)", "DeliveryMethod": "External", "DeliveryUrl": "/Videos/item/source/Subtitles/5/0/Stream.vtt?api_key=backend-token"}
			if !tc.absent {
				stream["Language"] = tc.raw
			}
			h := newSubtitleHarnessFull(t, true, false, []any{stream}, true)
			media := h.info(t, "web-token", h.cookie, "")
			var offered map[string]any
			for _, raw := range media["MediaStreams"].([]any) {
				if stream, ok := raw.(map[string]any); ok && stream["Type"] == "Subtitle" {
					offered = stream
				}
			}
			if offered == nil {
				t.Fatalf("track with %#v was not offered", tc.raw)
			}
			// Key presence and value are separate contracts: an absent key must
			// stay absent, and a present one must keep its decoded JSON type.
			got, present := offered["Language"]
			if present != !tc.absent {
				t.Fatalf("Language present=%v want=%v", present, !tc.absent)
			}
			if present {
				if reflect.TypeOf(got) != reflect.TypeOf(tc.want) || got != tc.want {
					t.Fatalf("Language = %#v (%T), want %#v (%T)", got, got, tc.want, tc.want)
				}
			}
			if offered["Index"] != float64(5) {
				t.Fatalf("stream index changed: %#v", offered)
			}
			req := mustRequest(t, http.MethodGet, h.server.URL+"/emby"+offered["DeliveryUrl"].(string), nil)
			req.AddCookie(h.cookie)
			resp := do(t, req)
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "A working subtitle") {
				t.Fatalf("delivered: %d %q", resp.StatusCode, body)
			}
			if tc.want != "zh" {
				return
			}
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				snapshot := h.manager.Snapshot()
				if len(snapshot.Jobs) == 1 && len(snapshot.Jobs[0].Tracks) == 1 && snapshot.Jobs[0].Tracks[0].State == "ready" {
					if language := snapshot.Jobs[0].Tracks[0].Language; language != "zh" {
						t.Fatalf("track language = %q, want zh", language)
					}
					return
				}
				time.Sleep(time.Millisecond)
			}
			t.Fatalf("track did not reach ready: %#v", h.manager.Snapshot())
		})
	}
}
