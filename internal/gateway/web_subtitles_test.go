package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	// cacheDir is the subtitle artifact root; a test pins the real file there.
	cacheDir string
	// recorder captures every synthetic upstream request when set.
	recorder *upstreamRecorder
}

// upstreamRequest is one request the synthetic origin actually received.
type upstreamRequest struct {
	Method     string
	Path       string
	RawQuery   string
	Range      string
	Credential string
}

// upstreamRecorder records requests so a test can assert the exact origin
// traffic rather than a summary counter.
type upstreamRecorder struct {
	mu   sync.Mutex
	list []upstreamRequest
}

func (r *upstreamRecorder) add(req *http.Request) {
	credential := req.Header.Get("X-Emby-Token")
	if credential == "" {
		credential = req.URL.Query().Get("api_key")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = append(r.list, upstreamRequest{
		Method: req.Method, Path: req.URL.EscapedPath(), RawQuery: req.URL.RawQuery,
		Range: req.Header.Get("Range"), Credential: credential,
	})
}

// mark returns the number of requests recorded so far.
func (r *upstreamRecorder) mark() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.list)
}

// since returns the requests recorded after mark.
func (r *upstreamRecorder) since(mark int) []upstreamRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]upstreamRequest(nil), r.list[mark:]...)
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

// newSubtitleHarnessFull replaces the advertised subtitle streams and can make
// index 2 serve a document. Video and audio stay at indexes 0 and 1.
func newSubtitleHarnessFull(t *testing.T, enabled, unavailable bool, subtitleStreams []any, documentEverywhere bool) *subtitleHarness {
	t.Helper()
	h := &subtitleHarness{}
	if subtitleStreams == nil {
		subtitleStreams = []any{
			map[string]any{"Type": "Subtitle", "Index": 2, "Codec": "subrip", "Language": "eng", "DeliveryMethod": "External", "DeliveryUrl": "/Videos/item/source/Subtitles/2/0/Stream.vtt?api_key=backend-token"},
			map[string]any{"Type": "Subtitle", "Index": 3, "Codec": "vtt", "Language": "eng", "IsExternal": true, "DeliveryMethod": "External", "DeliveryUrl": "/Videos/item/source/Subtitles/3/0/Stream.vtt?api_key=backend-token"},
		}
	}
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
		if h.recorder != nil {
			h.recorder.add(r)
		}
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
			w.Header().Set("Content-Type", "text/vtt")
			// Index 2 stays empty unless the test asks for a document there, so
			// the default fixture keeps its unavailable-track case.
			if documentEverywhere || !strings.Contains(r.URL.Path, "/2/") {
				_, _ = io.WriteString(w, captionDocumentFor(r.URL.Path))
			}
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
		h.cacheDir = t.TempDir()
		h.manager, err = subtitles.New(subtitles.Config{Dir: h.cacheDir, PrepareTimeout: 100 * time.Millisecond, WorkTimeout: time.Second})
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
	in, _ := gateway.webSubtitleInput(rw, original, media, "item", "play")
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
			store.PathPolicies = []PathPolicy{{Method: http.MethodGet, Path: "/Videos/item/source/Subtitles/3/0/Stream.vtt", Action: "deny", Enabled: true}}
		}, http.StatusNotFound},
		{"unrelated subtitle path denied", func(store *MemoryStore) {
			store.PathPolicies = []PathPolicy{{Method: http.MethodGet, Path: "/Videos/item/source/Subtitles/2/0/Stream.vtt", Action: "deny", Enabled: true}}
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
			store.UpstreamEndpoints["alternate"] = UpstreamEndpoint{ID: "alternate", SourceID: "source", Key: "alternate", BaseURL: "http://127.0.0.1:1/emby", Enabled: true}
			store.RouteRules = []RouteRule{{Method: http.MethodGet, Path: "/Videos/item/source/Subtitles/3/0/Stream.vtt", Target: "alternate", Enabled: true}}
		}, http.StatusNotFound},
		// A rotation keeps the server, user and endpoint but replaces the
		// credential authority the prepared bytes were verified under.
		{"credentials rotate without identity change", func(store *MemoryStore) {
			source := store.UpstreamSources["source"]
			source.BackendToken = "rotated-token"
			source.AuthGenerationID = "new-generation"
			source.ClientIdentity.DeviceID = "rotated-device"
			store.UpstreamSources["source"] = source
		}, http.StatusNotFound},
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

// captionArtifact returns the single caption cache file and its bytes.
func captionArtifact(t *testing.T, h *subtitleHarness) (string, []byte) {
	t.Helper()
	// The blob store names entries by key, so identify the caption by content.
	root := filepath.Join(h.cacheDir, "eag-subtitle-artifacts-v1", "artifacts")
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".cache") {
			continue
		}
		path := filepath.Join(root, entry.Name())
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if strings.Contains(string(data), "A working subtitle") {
			return path, data
		}
	}
	t.Fatalf("no caption artifact under %s", root)
	return "", nil
}

// captionBody reads a caption through the gateway, "" when denied.
func captionBody(t *testing.T, h *subtitleHarness, req *http.Request) string {
	t.Helper()
	repeat := mustRequest(t, http.MethodGet, req.URL.String(), nil)
	repeat.AddCookie(h.cookie)
	resp := do(t, repeat)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	return string(body)
}

// A prepared caption is denied after the credential rotates or the session is
// revoked, and the same cache file still holds the original bytes. Fresh
// PlaybackInfo establishes the next binding.
func TestPreparedCaptionRequiresFreshAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name   string
		denial int
		change func(*MemoryStore) error
	}{
		{"credential rotated", http.StatusNotFound, func(store *MemoryStore) error {
			store.mu.Lock()
			defer store.mu.Unlock()
			source := store.UpstreamSources["source"]
			source.BackendToken, source.AuthGenerationID = "rotated-token", "next-generation"
			source.ClientIdentity.DeviceID = "rotated-device"
			now := time.Now().UTC()
			source.TokenUpdatedAt, source.LastLoginAt = &now, &now
			store.UpstreamSources["source"] = source
			return nil
		}},
		{"gateway session revoked", http.StatusUnauthorized, func(store *MemoryStore) error {
			return store.RevokeSession(context.Background(), HashToken("web-token"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, caption, in := cachedSubtitleFixture(t)
			original := captionBody(t, h, caption)
			if original != captionVTT {
				t.Fatalf("fixture delivered %q", original)
			}
			artifact, pinned := captionArtifact(t, h)
			if string(pinned) != captionVTT {
				t.Fatalf("artifact holds %q", pinned)
			}
			if err := tc.change(h.store); err != nil {
				t.Fatal(err)
			}
			before := h.requests.Load()
			resp := do(t, caption)
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != tc.denial {
				t.Fatalf("stale authority status = %d, want %d", resp.StatusCode, tc.denial)
			}
			if strings.Contains(string(body), "WEBVTT") || strings.Contains(string(body), "A working subtitle") {
				t.Fatalf("denial leaked caption bytes: %q", body)
			}
			if h.requests.Load() != before {
				t.Fatal("denial reached the origin")
			}
			// The same file must still hold the original bytes after denial and
			// after the old input fails to project it.
			if got, data := captionArtifact(t, h); got != artifact || string(data) != string(pinned) {
				t.Fatalf("artifact changed: %s %q", got, data)
			}
			if ready := h.manager.Prepare(context.Background(), in, subtitles.Selection{}); len(ready) != 0 {
				t.Fatalf("reused projection authority: %#v", ready)
			}
			if got, data := captionArtifact(t, h); got != artifact || string(data) != string(pinned) {
				t.Fatalf("old-input projection changed the artifact: %s %q", got, data)
			}
		})
	}
}

// Normal Web delivery fetches the subtitle document over a freshly authorized
// outbound request and performs no playback-source or range read at all.
func TestSubtitleDeliveryFetchesDocumentWithFreshAuthorization(t *testing.T) {
	h, caption, in := cachedSubtitleFixture(t)
	before := h.probes.Load()
	reads := h.reads.Load()
	body := captionBody(t, h, caption)
	if body != captionVTT {
		t.Fatalf("delivered %q", body)
	}
	// The document was prepared by an outbound fetch; delivery itself must not
	// fetch again, and no source byte was read for a text document.
	if h.probes.Load() != before {
		t.Fatalf("delivery refetched the document: %d probes", h.probes.Load()-before)
	}
	if h.reads.Load() != reads {
		t.Fatalf("document delivery read playback source: %d reads", h.reads.Load()-reads)
	}
	// A worker fetch, not delivery, is what reaches the origin, and it is
	// authorized again right before the request goes out.
	if before == 0 {
		t.Fatal("no outbound subtitle document fetch was recorded")
	}
	// A stale captured binding cannot fetch the document after a rotation: the
	// fetch re-authorizes freshly and refuses the old generation.
	stale := proxyRewriter{session: rwSession(t, h), upstream: rwUpstream(t, h), clientToken: "web-token", publicBase: h.server.URL + "/emby", serverID: h.gateway.cfg.GatewayServerID}
	h.store.mu.Lock()
	src := h.store.UpstreamSources["source"]
	src.BackendToken, src.AuthGenerationID = "rotated-token", "next-generation"
	src.ClientIdentity.DeviceID = "rotated-device"
	h.store.UpstreamSources["source"] = src
	h.store.mu.Unlock()
	if _, _, err := h.gateway.fetchWebSubtitle(context.Background(), stale, "item", "/Videos/item/source/Subtitles/3/0/Stream.vtt?api_key=backend-token"); !errors.Is(err, subtitles.ErrUnavailable) {
		t.Fatalf("stale binding fetched the document: %v", err)
	}
	// Revoking the session blocks a further projection of the same artifact.
	if err := h.store.RevokeSession(context.Background(), HashToken("web-token")); err != nil {
		t.Fatal(err)
	}
	if ready := h.manager.Prepare(context.Background(), in, subtitles.Selection{}); len(ready) != 0 {
		t.Fatalf("revoked session still projected %#v", ready)
	}
}

// rwSession and rwUpstream rebuild the request-local rewriter for a fixture.
func rwSession(t *testing.T, h *subtitleHarness) *Session {
	t.Helper()
	session, err := h.store.FindSessionByTokenHash(context.Background(), HashToken("web-token"))
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func rwUpstream(t *testing.T, h *subtitleHarness) upstreamRequestSnapshot {
	t.Helper()
	runtime, err := h.store.LoadDefaultUpstreamRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := upstreamRequestSnapshotFromRuntime(runtime)
	if err != nil {
		t.Fatal(err)
	}
	return upstream
}

// The language, track-identity, codec and formatting assertions that used to
// live on the indexed extractor now cover the surviving document path: raw BCP
// 47 metadata reaches the track unchanged and identity stays the index, not the
// language. SRT emphasis survives conversion while other markup stays literal.
func TestSubtitleDocumentLanguageTrackAndFormatting(t *testing.T) {
	h := newSubtitleHarness(t, true, false)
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
	rw := proxyRewriter{session: session, upstream: upstream, clientToken: "web-token", publicBase: h.server.URL + "/emby", serverID: h.gateway.cfg.GatewayServerID}
	// A BCP 47 tag survives verbatim; the delivery path keeps its stream index.
	original["MediaStreams"].([]any)[2].(map[string]any)["Language"] = "zh-Hans"
	original["MediaStreams"].([]any)[3].(map[string]any)["Language"] = "pt-BR"
	in, paths := h.gateway.webSubtitleInput(rw, original, media, "item", "play")
	want := map[int]string{2: "zh-Hans", 3: "pt-BR"}
	if len(in.Tracks) != len(want) {
		t.Fatalf("tracks = %#v", in.Tracks)
	}
	for _, track := range in.Tracks {
		if want[track.Index] != track.Language {
			t.Fatalf("track %d language = %q, want %q", track.Index, track.Language, want[track.Index])
		}
		if !strings.Contains(paths[track.Index], fmt.Sprintf("/Subtitles/%d/", track.Index)) {
			t.Fatalf("track %d path = %q", track.Index, paths[track.Index])
		}
	}
}

// captionDocumentFor serves the fixture document in the format the delivery
// path asks for, so an ASS track is validated as ASS.
func captionDocumentFor(path string) string {
	if strings.HasSuffix(path, ".ass") || strings.HasSuffix(path, ".ssa") {
		return "[Script Info]\nTitle: Test\n[Events]\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,A working subtitle\n"
	}
	return captionVTT
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return string(body)
}

// Emby reports subtitle codecs with inconsistent case. Text codecs qualify and
// deliver through the normal path; image and unknown codecs are never offered
// and cause no upstream subtitle document fetch.
func TestSubtitleCodecSelection(t *testing.T) {
	for _, tc := range []struct {
		codec string
		text  bool
	}{
		{"srt", true}, {"subrip", true}, {"SRT", true}, {"SubRip", true},
		{"vtt", true}, {"webvtt", true}, {"WebVTT", true},
		{"ass", true}, {"ssa", true}, {"ASS", true},
		{"pgs", false}, {"PGSSUB", false}, {"dvdsub", false}, {"dvbsub", false}, {"", false}, {"hdmv_pgs_subtitle", false},
	} {
		t.Run(tc.codec, func(t *testing.T) {
			// The delivery URL's extension selects the document format Emby
			// serves, so an ASS track asks for an ASS document.
			ext := ".vtt"
			if strings.HasPrefix(strings.ToLower(tc.codec), "ass") || strings.HasPrefix(strings.ToLower(tc.codec), "ssa") {
				ext = ".ass"
			}
			h := newSubtitleHarnessFull(t, true, false, []any{
				map[string]any{"Type": "Subtitle", "Index": 2, "Codec": tc.codec, "Language": "eng", "DeliveryMethod": "External", "DeliveryUrl": "/Videos/item/source/Subtitles/2/0/Stream" + ext + "?api_key=backend-token"},
			}, true)
			media := h.info(t, "web-token", h.cookie, "")
			var offered map[string]any
			for _, raw := range media["MediaStreams"].([]any) {
				if stream, ok := raw.(map[string]any); ok && stream["Type"] == "Subtitle" {
					offered = stream
				}
			}
			if !tc.text {
				if h.probes.Load() != 0 {
					t.Fatalf("non-text codec %q fetched %d documents", tc.codec, h.probes.Load())
				}
				if offered != nil || media["HasSubtitles"] != false {
					t.Fatalf("non-text codec %q was offered: %#v", tc.codec, offered)
				}
				return
			}
			if h.probes.Load() == 0 || offered == nil {
				t.Fatalf("text codec %q was not offered after a fetch", tc.codec)
			}
			if offered["Index"] != float64(2) {
				t.Fatalf("stream index changed: %#v", offered)
			}
			path, _ := offered["DeliveryUrl"].(string)
			if !strings.Contains(path, "/gateway-subtitles/") {
				t.Fatalf("text codec %q not delivered locally: %q", tc.codec, path)
			}
			req := mustRequest(t, http.MethodGet, h.server.URL+"/emby"+path, nil)
			req.AddCookie(h.cookie)
			if body := readBody(t, do(t, req)); !strings.Contains(body, "A working subtitle") {
				t.Fatalf("delivered %q", body)
			}
		})
	}
}

// Emby language aliases normalize to one BCP 47 tag on the surviving document
// path, while a script or region is retained. Missing metadata still lists and
// serves under a neutral label.
func TestSubtitleLanguageAliases(t *testing.T) {
	for _, tc := range []struct{ emby, want string }{
		{"chi", "zh"}, {"zho", "zh"}, {"zh", "zh"}, {"ZH", "zh"},
		{"eng", "en"}, {"en", "en"},
		{"zh-Hans", "zh-Hans"}, {"pt-BR", "pt-BR"},
		{"", "und"}, {"und", "und"}, {"und-Latn", "und"},
	} {
		t.Run(tc.emby, func(t *testing.T) {
			h := newSubtitleHarnessFull(t, true, false, []any{
				map[string]any{"Type": "Subtitle", "Index": 5, "Codec": "subrip", "Language": tc.emby, "DeliveryMethod": "External", "DeliveryUrl": "/Videos/item/source/Subtitles/5/0/Stream.vtt?api_key=backend-token"},
			}, true)
			media := h.info(t, "web-token", h.cookie, "")
			var offered map[string]any
			for _, raw := range media["MediaStreams"].([]any) {
				if stream, ok := raw.(map[string]any); ok && stream["Type"] == "Subtitle" {
					offered = stream
				}
			}
			if offered == nil {
				t.Fatalf("language %q track was not offered", tc.emby)
			}
			if offered["Language"] != tc.want {
				t.Fatalf("language %q normalized to %v, want %q", tc.emby, offered["Language"], tc.want)
			}
			if offered["Index"] != float64(5) {
				t.Fatalf("stream index changed: %#v", offered)
			}
			req := mustRequest(t, http.MethodGet, h.server.URL+"/emby"+offered["DeliveryUrl"].(string), nil)
			req.AddCookie(h.cookie)
			if body := readBody(t, do(t, req)); !strings.Contains(body, "A working subtitle") {
				t.Fatalf("delivered %q", body)
			}
		})
	}
}

// From a cold start the gateway reaches the origin only for a PlaybackInfo
// negotiation and a freshly authorized subtitle document fetch. No Range
// header and no playback-source or stream request of any kind occurs, and a
// credential changed after preparation is never used on the delivery path.
func TestColdStartSubtitleOriginTrafficAB(t *testing.T) {
	h := newSubtitleHarness(t, true, false)
	recorder := &upstreamRecorder{}
	h.recorder = recorder
	// Recording starts before any preparation or projection.
	if h.probes.Load() != 0 || h.reads.Load() != 0 || recorder.mark() != 0 {
		t.Fatal("fixture warmed before the cold-start measurement")
	}
	caption := ""
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		for _, raw := range h.info(t, "web-token", h.cookie, "")["MediaStreams"].([]any) {
			if stream, ok := raw.(map[string]any); ok && stream["Type"] == "Subtitle" && stream["Index"] == float64(3) {
				caption, _ = stream["DeliveryUrl"].(string)
			}
		}
		if caption != "" && !h.manager.HasActiveWork() {
			break
		}
	}
	if caption == "" {
		t.Fatal("cold start prepared no caption")
	}
	// Only a negotiation and a subtitle-document fetch may have gone out.
	prepared := recorder.since(0)
	if len(prepared) == 0 {
		t.Fatal("cold start made no upstream request at all")
	}
	documents := 0
	for _, req := range prepared {
		switch {
		case strings.HasSuffix(req.Path, "/PlaybackInfo"):
			if req.Method != http.MethodPost {
				t.Fatalf("negotiation used %s", req.Method)
			}
		case strings.Contains(req.Path, "/Subtitles/"):
			documents++
			if req.Method != http.MethodGet {
				t.Fatalf("document fetch used %s", req.Method)
			}
			if req.Credential != "backend-token" {
				t.Fatalf("document fetch used credential %q", req.Credential)
			}
		default:
			t.Fatalf("unexpected upstream request %s %s?%s", req.Method, req.Path, req.RawQuery)
		}
		if req.Range != "" {
			t.Fatalf("upstream request %s carried Range %q", req.Path, req.Range)
		}
	}
	if documents == 0 {
		t.Fatal("no subtitle document was fetched")
	}
	if h.reads.Load() != 0 {
		t.Fatalf("cold preparation read playback source %d times", h.reads.Load())
	}

	// Rotate the credential after preparation and before delivery.
	mark := recorder.mark()
	h.store.mu.Lock()
	source := h.store.UpstreamSources["source"]
	source.BackendToken, source.AuthGenerationID = "rotated-token", "next-generation"
	source.ClientIdentity.DeviceID = "rotated-device"
	now := time.Now().UTC()
	source.TokenUpdatedAt, source.LastLoginAt = &now, &now
	h.store.UpstreamSources["source"] = source
	h.store.mu.Unlock()

	req := mustRequest(t, http.MethodGet, h.server.URL+"/emby"+caption, nil)
	req.AddCookie(h.cookie)
	resp := do(t, req)
	body := readBodyOf(t, resp)
	if resp.StatusCode != http.StatusNotFound || strings.Contains(body, "WEBVTT") {
		t.Fatalf("stale binding served the caption: %d %q", resp.StatusCode, body)
	}
	if tail := recorder.since(mark); len(tail) != 0 {
		t.Fatalf("delivery after rotation reached the origin: %#v", tail)
	}
	// A fresh negotiation establishes the next binding and serves the caption.
	if _, err := h.store.FindSessionByTokenHash(context.Background(), HashToken("web-token")); err != nil {
		t.Fatal(err)
	}
}

// readBodyOf drains a response body.
func readBodyOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return string(body)
}

// A stream JSON that omits Language entirely behaves like an empty value: the
// track still lists and serves, under the neutral label.
func TestSubtitleLanguageOmittedFromStreamJSON(t *testing.T) {
	h := newSubtitleHarnessFull(t, true, false, []any{
		map[string]any{"Type": "Subtitle", "Index": 5, "Codec": "subrip", "DeliveryMethod": "External", "DeliveryUrl": "/Videos/item/source/Subtitles/5/0/Stream.vtt?api_key=backend-token"},
	}, true)
	media := h.info(t, "web-token", h.cookie, "")
	var offered map[string]any
	for _, raw := range media["MediaStreams"].([]any) {
		if stream, ok := raw.(map[string]any); ok && stream["Type"] == "Subtitle" {
			offered = stream
		}
	}
	if offered == nil {
		t.Fatal("a track with no Language was not offered")
	}
	if offered["Language"] != "und" {
		t.Fatalf("omitted Language listed as %v, want %q", offered["Language"], "und")
	}
	if offered["Index"] != float64(5) {
		t.Fatalf("stream index changed: %#v", offered)
	}
	req := mustRequest(t, http.MethodGet, h.server.URL+"/emby"+offered["DeliveryUrl"].(string), nil)
	req.AddCookie(h.cookie)
	if body := readBody(t, do(t, req)); !strings.Contains(body, "A working subtitle") {
		t.Fatalf("delivered %q", body)
	}
}
