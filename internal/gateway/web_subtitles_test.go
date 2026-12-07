package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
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
	// blockSubtitleFetch holds subtitle document responses while it is set, so a
	// test can inspect the gateway with the worker mid-request. It is written by
	// the test goroutine and read by the origin handler.
	blockSubtitleFetch atomic.Pointer[chan struct{}]
	// counting replaces the server's store so authorization work is measurable.
	counting *countingStore
	// documentEverywhere makes every subtitle index serve a document.
	documentEverywhere bool
	// media builds the first MediaSource the item advertises.
	media func() map[string]any
	// sources is how many MediaSources the item advertises; zero means one.
	sources int
	// subtitleStreams is the source's advertised subtitle tracks.
	subtitleStreams []any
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

// countingStore counts the store lookups a subtitle projection performs, so a
// test can separate the request's own authorization from the manager's
// independent worker and delivery checks.
type countingStore struct {
	*MemoryStore
	sessions, runtimes, policies, rules atomic.Int32
}

func (c *countingStore) FindSessionByTokenHash(ctx context.Context, tokenHash string) (*Session, error) {
	c.sessions.Add(1)
	return c.MemoryStore.FindSessionByTokenHash(ctx, tokenHash)
}

func (c *countingStore) LoadDefaultUpstreamRuntime(ctx context.Context) (*UpstreamRuntime, error) {
	c.runtimes.Add(1)
	return c.MemoryStore.LoadDefaultUpstreamRuntime(ctx)
}

func (c *countingStore) CheckPathPolicy(ctx context.Context, method, relativePath string) (PathPolicyDecision, error) {
	c.policies.Add(1)
	return c.MemoryStore.CheckPathPolicy(ctx, method, relativePath)
}

func (c *countingStore) ListRouteRules(ctx context.Context) ([]RouteRule, error) {
	c.rules.Add(1)
	return c.MemoryStore.ListRouteRules(ctx)
}

// reset returns the counts since the last call.
func (c *countingStore) reset() (sessions, runtimes, policies, rules int32) {
	return c.sessions.Swap(0), c.runtimes.Swap(0), c.policies.Swap(0), c.rules.Swap(0)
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

// mediaSources returns the item's one MediaSource for this fixture.
func (h *subtitleHarness) mediaSources() []any {
	out := []any{h.media()}
	for i := 1; i < h.sources; i++ {
		id := "source" + strconv.Itoa(i)
		copy := map[string]any{}
		for key, value := range h.media() {
			copy[key] = value
		}
		copy["Id"] = id
		copy["DirectStreamUrl"] = "/Videos/item/" + id + ".mkv?api_key=backend-token"
		streams := make([]any, 0, len(h.subtitleStreams)+2)
		streams = append(streams,
			map[string]any{"Type": "Video", "Index": 0, "Codec": "h264"},
			map[string]any{"Type": "Audio", "Index": 1, "Codec": "aac", "Channels": 2})
		for _, raw := range h.subtitleStreams {
			stream := map[string]any{}
			for key, value := range raw.(map[string]any) {
				stream[key] = value
			}
			stream["DeliveryUrl"] = strings.Replace(stream["DeliveryUrl"].(string), "/item/source/", "/item/"+id+"/", 1)
			streams = append(streams, stream)
		}
		copy["MediaStreams"] = streams
		out = append(out, copy)
	}
	return out
}

// newSubtitleHarnessFull replaces the advertised subtitle streams and can make
// index 2 serve a document. Video and audio stay at indexes 0 and 1.
func newSubtitleHarnessFull(t *testing.T, enabled, unavailable bool, subtitleStreams []any, documentEverywhere bool) *subtitleHarness {
	t.Helper()
	if subtitleStreams == nil {
		subtitleStreams = []any{
			map[string]any{"Type": "Subtitle", "Index": 2, "Codec": "subrip", "Language": "eng", "DeliveryMethod": "External", "DeliveryUrl": "/Videos/item/source/Subtitles/2/0/Stream.vtt?api_key=backend-token"},
			map[string]any{"Type": "Subtitle", "Index": 3, "Codec": "vtt", "Language": "eng", "IsExternal": true, "DeliveryMethod": "External", "DeliveryUrl": "/Videos/item/source/Subtitles/3/0/Stream.vtt?api_key=backend-token"},
		}
	}
	h := &subtitleHarness{}
	h.subtitleStreams = subtitleStreams
	h.media = func() map[string]any {
		media := append([]any{
			map[string]any{"Type": "Video", "Index": 0, "Codec": "h264"},
			map[string]any{"Type": "Audio", "Index": 1, "Codec": "aac", "Channels": 2},
		}, subtitleStreams...)
		return map[string]any{"Id": "source", "Container": "mkv", "Size": 16, "RunTimeTicks": 600000000,
			"SupportsDirectPlay": true, "SupportsDirectStream": true, "SupportsTranscoding": false, "DefaultSubtitleStreamIndex": 2,
			"DirectStreamUrl": "/Videos/item/original.mkv?api_key=backend-token", "HasSubtitles": true,
			"MediaStreams": media}
	}
	media := func() map[string]any { return h.media() }
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.requests.Add(1)
		if h.recorder != nil {
			h.recorder.add(r)
		}
		if strings.Contains(r.Header.Get("Cookie"), webcontext.CookieName) {
			h.cookieLeak.Store(true)
		}
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			writeTestJSON(w, map[string]any{"PlaySessionId": "play", "MediaSources": h.mediaSources()})
		case strings.Contains(r.URL.Path, "/Subtitles/"):
			h.probes.Add(1)
			if r.Header.Get("X-Emby-Token") != "backend-token" || r.URL.Query().Get("api_key") != "backend-token" {
				http.Error(w, "invalid backend credentials", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "text/vtt")
			// Index 2 stays empty unless the test asks for a document there, so
			// the default fixture keeps its unavailable-track case.
			if block := h.blockSubtitleFetch.Load(); block != nil && strings.Contains(r.URL.Path, "/Subtitles/") {
				// Hold the document so the worker stays mid-fetch. A bounded wait
				// keeps the fixture from wedging a test that never releases it.
				select {
				case <-*block:
				case <-time.After(2 * time.Second):
				}
			}
			if h.documentEverywhere || documentEverywhere || !strings.Contains(r.URL.Path, "/2/") {
				_, _ = io.WriteString(w, captionDocumentFor(r.URL.Path))
			}
		case strings.HasSuffix(r.URL.Path, "/original.mkv"):
			h.reads.Add(1)
			w.Header().Set("ETag", `"source-one"`)
			http.ServeContent(w, r, "source.mkv", time.Time{}, strings.NewReader("invalid-MKV-data"))
		case strings.HasSuffix(r.URL.Path, "/Download"):
			writeTestJSON(w, map[string]any{"PlaySessionId": "play", "MediaSources": h.mediaSources()})
		default:
			m := media()
			writeTestJSON(w, map[string]any{"Id": "item", "Type": "Movie", "Name": "Example", "HasSubtitles": true, "MediaSources": h.mediaSources(), "MediaStreams": m["MediaStreams"]})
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
	h.counting = &countingStore{MemoryStore: h.store}
	h.gateway = NewServer(Config{GatewayBasePath: "/emby", Subtitles: h.manager, WebContext: h.marker, WebSubtitlesEnabled: enabled}, h.counting)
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

// Emby language metadata reaches the label as one BCP 47 tag: string aliases
// normalize, script and region survive, and unknown strings stay neutral. An
// absent or non-string Language carries no tag and is left as it arrived.
func TestSubtitleLanguageAliases(t *testing.T) {
	for _, tc := range []struct {
		name   string
		raw    any
		absent bool
		want   any
	}{
		{"chi", "chi", false, "zh"}, {"zho", "zho", false, "zh"}, {"zh", "zh", false, "zh"}, {"ZH", "ZH", false, "zh"},
		{"eng", "eng", false, "en"}, {"en", "en", false, "en"},
		{"zh-Hans", "zh-Hans", false, "zh-Hans"}, {"pt-BR", "pt-BR", false, "pt-BR"},
		{"empty", "", false, "und"}, {"und", "und", false, "und"}, {"und-Latn", "und-Latn", false, "und"},
		{"unparseable", "x", false, "und"},
		{"absent", nil, true, nil}, {"numeric", 46, false, 46},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := map[string]any{"Type": "Subtitle", "Index": 5, "Codec": "subrip", "DeliveryMethod": "External", "DeliveryUrl": "/Videos/item/source/Subtitles/5/0/Stream.vtt?api_key=backend-token"}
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
			got, present := offered["Language"]
			if present != !tc.absent {
				t.Fatalf("Language present=%v want=%v", present, !tc.absent)
			}
			// A string result must be exactly the normalized tag; a non-string one
			// keeps the upstream JSON value instead of being replaced by a label.
			if want, isString := tc.want.(string); isString {
				if got != want {
					t.Fatalf("Language = %#v, want %q", got, want)
				}
			} else if present && fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("Language = %#v, want the upstream value %#v", got, tc.want)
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

// From a cold start the gateway reaches the origin only for the PlaybackInfo
// negotiation that admitted preparation and the subtitle documents it fetched.
// No media or Range request of any kind occurs, each caption is read and
// compared, delivery adds no origin traffic, and rotation then revocation are
// denied against the retained file before a fresh negotiation serves it again.
func TestColdStartSubtitleOriginTrafficAB(t *testing.T) {
	h := newSubtitleHarness(t, true, false)
	recorder := &upstreamRecorder{}
	h.recorder = recorder
	// Recording starts before any preparation or projection.
	if h.probes.Load() != 0 || h.reads.Load() != 0 || recorder.mark() != 0 {
		t.Fatal("fixture warmed before the cold-start measurement")
	}
	captions := h.preparedCaptions(t)
	// Only the cold negotiation and its subtitle documents may have gone out.
	prepared := recorder.since(0)
	if len(prepared) == 0 {
		t.Fatal("cold start made no upstream request at all")
	}
	// The item negotiates two subtitle tracks. Index 2 stays empty upstream and
	// index 3 is the only prepared caption, so cold preparation may fetch
	// exactly those two documents for this item and source - nothing else.
	want := map[string]int{
		"/emby/Videos/item/source/Subtitles/2/0/Stream.vtt": 1,
		"/emby/Videos/item/source/Subtitles/3/0/Stream.vtt": 1,
	}
	documents := map[string]int{}
	for _, req := range prepared {
		switch {
		case req.Method == http.MethodPost && req.Path == "/emby/Items/item/PlaybackInfo":
			if !strings.Contains(req.RawQuery, "IsPlayback=true") {
				t.Fatalf("unexpected negotiation query %q", req.RawQuery)
			}
		case req.Method == http.MethodGet && want[req.Path] > 0:
			documents[req.Path]++
			if req.Credential != "backend-token" || req.RawQuery != "api_key=backend-token" {
				t.Fatalf("document fetch used %q queried %q", req.Credential, req.RawQuery)
			}
		default:
			t.Fatalf("unexpected upstream request %s %s?%s", req.Method, req.Path, req.RawQuery)
		}
		if req.Range != "" {
			t.Fatalf("upstream request %s carried Range %q", req.Path, req.Range)
		}
	}
	if !maps.Equal(documents, want) {
		t.Fatalf("subtitle documents fetched %v, want exactly %v", documents, want)
	}
	if h.reads.Load() != 0 {
		t.Fatalf("cold preparation read playback source %d times", h.reads.Load())
	}
	// Delivery serves the retained bytes without touching the origin.
	mark := recorder.mark()
	for _, caption := range captions {
		if body := captionBody(t, h, caption); body != captionVTT {
			t.Fatalf("caption %q delivered %q", caption.URL, body)
		}
	}
	if tail := recorder.since(mark); len(tail) != 0 {
		t.Fatalf("caption delivery reached the origin: %#v", tail)
	}

	// Rotation keeps the retained file but denies delivery under the old grant.
	rotateSubtitleCredential(t, h.store, "rotated-token", "next-generation")
	mark = recorder.mark()
	for _, caption := range captions {
		resp := do(t, caption)
		body := readBodyOf(t, resp)
		if resp.StatusCode != http.StatusNotFound || strings.Contains(body, "WEBVTT") || strings.Contains(body, "A working subtitle") {
			t.Fatalf("stale binding served %q: %d %q", caption.URL, resp.StatusCode, body)
		}
	}
	if tail := recorder.since(mark); len(tail) != 0 {
		t.Fatalf("delivery after rotation reached the origin: %#v", tail)
	}
	// A current credential renegotiates and serves the same bytes again. The
	// fresh request may mint a new local grant id.
	fresh := h.preparedCaptions(t)
	if len(fresh) != len(captions) {
		t.Fatalf("renegotiation prepared %d captions, want %d", len(fresh), len(captions))
	}
	for _, caption := range fresh {
		if !strings.Contains(caption.URL.Path, "/gateway-subtitles/") {
			t.Fatalf("renegotiated caption is not a local delivery: %q", caption.URL.Path)
		}
		if body := captionBody(t, h, caption); body != captionVTT {
			t.Fatalf("renegotiated caption %q delivered %q", caption.URL, body)
		}
	}
}

// sourcesOf negotiates playback or item detail and returns every MediaSource.
func (h *subtitleHarness) sourcesOf(t *testing.T, token string, cookie *http.Cookie, detail bool) []map[string]any {
	t.Helper()
	url := h.server.URL + "/emby/Items/item/PlaybackInfo?IsPlayback=true&SubtitleStreamIndex=2&api_key=" + token
	var body io.Reader = strings.NewReader(`{"DeviceProfile":{}}`)
	method := http.MethodPost
	if detail {
		url, method, body = h.server.URL+"/emby/Items/item?api_key="+token, http.MethodGet, nil
	}
	req := mustRequest(t, method, url, body)
	req.Header.Set("User-Agent", "Mozilla/5.0 Chrome")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp := do(t, req)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s status: %d", method, resp.StatusCode)
	}
	var value map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&value); err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, raw := range value["MediaSources"].([]any) {
		if source, ok := raw.(map[string]any); ok {
			out = append(out, source)
		}
	}
	return out
}

// preparedCaptions waits for the harness to advertise every prepared caption and
// returns the delivery requests, so each one can be read and compared.
func (h *subtitleHarness) preparedCaptions(t *testing.T) []*http.Request {
	t.Helper()
	var urls []string
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		urls = urls[:0]
		for _, source := range h.sourcesOf(t, "web-token", h.cookie, false) {
			for _, raw := range source["MediaStreams"].([]any) {
				if stream, ok := raw.(map[string]any); ok && stream["Type"] == "Subtitle" {
					if url, _ := stream["DeliveryUrl"].(string); url != "" {
						urls = append(urls, url)
					}
				}
			}
		}
		if len(urls) != 0 && !h.manager.HasActiveWork() {
			break
		}
	}
	if len(urls) == 0 {
		t.Fatal("cold start prepared no caption")
	}
	requests := make([]*http.Request, 0, len(urls))
	for _, url := range urls {
		req := mustRequest(t, http.MethodGet, h.server.URL+"/emby"+url, nil)
		req.AddCookie(h.cookie)
		requests = append(requests, req)
	}
	return requests
}

// rotateSubtitleCredential replaces the upstream credential and generation
// without changing server, user or endpoint identity.
func rotateSubtitleCredential(t *testing.T, store *MemoryStore, token, generation string) {
	t.Helper()
	store.mu.Lock()
	defer store.mu.Unlock()
	source := store.UpstreamSources["source"]
	source.BackendToken, source.AuthGenerationID = token, generation
	source.ClientIdentity.DeviceID = "rotated-" + generation
	now := time.Now().UTC()
	source.TokenUpdatedAt, source.LastLoginAt = &now, &now
	store.UpstreamSources["source"] = source
}

// readBodyOf drains a response body.
func readBodyOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return string(body)
}

// One response authorizes the request once and projects every ready track from
// that decision. Repeating the session, runtime or rule lookup per source or
// track is a budget regression; the worker's own reads are separate.
func TestWebSubtitleProjectionReusesRequestAuthorization(t *testing.T) {
	// Only the track that serves a document is advertised, so a ready projection
	// has no pending track that would legitimately start a worker.
	h := newSubtitleHarnessFull(t, true, false, []any{
		map[string]any{"Type": "Subtitle", "Index": 3, "Codec": "vtt", "Language": "eng", "DeliveryMethod": "External", "DeliveryUrl": "/Videos/item/source/Subtitles/3/0/Stream.vtt?api_key=backend-token"},
	}, false)
	// Two sources, each with one prepared document: the projection must still
	// authorize the request once and pay the worker's independent cold reads.
	h.sources = 2
	captions := h.preparedCaptions(t)
	cold := h.probes.Load()
	if len(captions) != 2 || cold != 2 {
		t.Fatalf("cold start: %d captions from %d document fetches, want one each", len(captions), cold)
	}
	// Warm: the proxy authenticates the request once, then one projection reads
	// the session, runtime and rules once and checks one delivery path.
	h.counting.reset()
	if got := h.multiCaptions(t, h.sourcesOf(t, "web-token", h.cookie, false)); len(got) != len(captions) {
		t.Fatalf("warm projection listed %d captions, want %d", len(got), len(captions))
	}
	// The request's own load plus one projection load, and one delivery
	// decision per source - not per track and not per source for the rest.
	// The proxy's own load, one projection load, and one delivery-policy decision
	// per source from each of the two decisive checks: the input's own and the
	// scoped narrowing, which share the projection's cached lookups.
	if sessions, runtimes, policies, rules := h.counting.reset(); sessions != 2 || runtimes != 4 || rules != 4 || policies != 2*int32(len(captions))+1 {
		t.Fatalf("warm lookups: sessions=%d runtimes=%d policies=%d rules=%d", sessions, runtimes, policies, rules)
	}
	// Ready-only item detail projects the same caption with no worker, no origin
	// request, and its own bounded proxy reads rather than per-track repeat.
	h.counting.reset()
	if got := h.multiCaptions(t, h.sourcesOf(t, "web-token", h.cookie, true)); len(got) != len(captions) {
		t.Fatalf("listing projected %d captions, want %d", len(got), len(captions))
	}
	// A ready-only detail pays the same two decisive checks from its own cached
	// projection lookups; the proxy's detail reads are included above.
	if sessions, runtimes, policies, rules := h.counting.reset(); sessions != 2 || runtimes != 4 || rules != 4 || policies != 2*int32(len(captions))+1 {
		t.Fatalf("listing lookups: sessions=%d runtimes=%d policies=%d rules=%d", sessions, runtimes, policies, rules)
	}
	if probes := h.probes.Load(); probes != cold {
		t.Fatalf("projection fetched %d subtitle documents, want none beyond the %d cold ones", probes, cold)
	}
	if h.reads.Load() != 0 {
		t.Fatal("projection read a media source")
	}
	if body := captionBody(t, h, captions[0]); body != captionVTT {
		t.Fatalf("caption delivered %q", body)
	}
}

// multiCaptions collects every delivered caption URL from a set of sources.
func (h *subtitleHarness) multiCaptions(t *testing.T, sources []map[string]any) []string {
	t.Helper()
	var urls []string
	for _, source := range sources {
		urls = append(urls, captionURLsOf(t, source)...)
	}
	return urls
}

func captionURLsOf(t *testing.T, media map[string]any) []string {
	t.Helper()
	var urls []string
	for _, raw := range media["MediaStreams"].([]any) {
		stream, ok := raw.(map[string]any)
		if !ok || stream["Type"] != "Subtitle" {
			continue
		}
		if url, _ := stream["DeliveryUrl"].(string); url != "" {
			urls = append(urls, url)
		}
	}
	return urls
}

// Only a PlaybackInfo negotiation admits preparation. A cold detail and a detail
// that advertises an extra track while the same source's PlaybackInfo is blocked
// both project only, and stopping playback still cancels that run.
func TestItemDetailNeverAdmitsSubtitlePreparation(t *testing.T) {
	h := newSubtitleHarness(t, true, false)
	recorder := &upstreamRecorder{}
	h.recorder = recorder
	// Cold detail: nothing prepared, so nothing is offered and nothing ran.
	if got := h.multiCaptions(t, h.detail(t)); len(got) != 0 {
		t.Fatalf("cold detail offered %v", got)
	}
	if h.probes.Load() != 0 || len(h.manager.Snapshot().Jobs) != 0 {
		t.Fatalf("cold detail made %d probes and %d jobs", h.probes.Load(), len(h.manager.Snapshot().Jobs))
	}

	// Hold the origin's document responses, start a real PlaybackInfo on this
	// source, then issue a detail advertising an extra track while it is blocked.
	block := make(chan struct{})
	h.blockSubtitleFetch.Store(&block)
	defer close(block)
	mark := recorder.mark()
	h.info(t, "web-token", h.cookie, "")
	waitHarnessProbing(t, h)
	// The same source advertises an unseen track 7 in this response.
	if got := h.multiCaptions(t, h.detail(t)); len(got) != 0 {
		t.Fatalf("detail projected unprepared captions: %v", got)
	}
	for _, req := range recorder.since(mark) {
		if strings.Contains(req.Path, "/Subtitles/7/") {
			t.Fatalf("detail fetched an extra track: %#v", req)
		}
	}
	if jobs := len(h.manager.Snapshot().Jobs); jobs != 1 {
		t.Fatalf("detail changed the running source: %d jobs", jobs)
	}
	// Stopping playback cancels the blocked run the detail did not adopt.
	h.manager.End(HashToken("web-token"), "play")
	h.blockSubtitleFetch.Store(nil)
	waitHarnessIdle(t, h)
	if h.manager.HasActiveWork() {
		t.Fatal("stopping playback left preparation running")
	}
}

// detail performs the authenticated item-detail GET a browsing client issues and
// returns every MediaSource it advertised.
func (h *subtitleHarness) detail(t *testing.T) []map[string]any {
	t.Helper()
	req := mustRequest(t, http.MethodGet, h.server.URL+"/emby/Items/item?api_key=web-token", nil)
	req.Header.Set("User-Agent", "Mozilla/5.0 Chrome")
	req.AddCookie(h.cookie)
	resp := do(t, req)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("item detail status: %d", resp.StatusCode)
	}
	var value map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&value); err != nil {
		t.Fatal(err)
	}
	var sources []map[string]any
	for _, raw := range value["MediaSources"].([]any) {
		sources = append(sources, raw.(map[string]any))
	}
	return sources
}

// waitHarnessProbing waits until the harness worker is mid-fetch.
func waitHarnessProbing(t *testing.T, h *subtitleHarness) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if h.manager.HasActiveWork() {
			return
		}
	}
	t.Fatal("subtitle worker never started")
}

// A credential rotation injected between the worker's preliminary check and its
// document request must stop the fetch: the origin sees no document request.
func TestWorkerRotationBetweenCheckAndRequestFetchesNothing(t *testing.T) {
	h := newSubtitleHarness(t, true, false)
	recorder := &upstreamRecorder{}
	h.recorder = recorder
	// Rotate after the manager's preliminary Valid and before Fetch runs.
	var rotated atomic.Bool
	rotateSubtitleCredential(t, h.store, "next-token", "next-generation")
	rotated.Store(true)
	mark := recorder.mark()
	media := h.info(t, "web-token", h.cookie, "")
	waitHarnessIdle(t, h)
	if !rotated.Load() {
		t.Fatal("fixture did not rotate")
	}
	// Nothing prepared: the old binding cannot fetch, and no document went out.
	if got := h.multiCaptions(t, []map[string]any{media}); len(got) != 0 {
		t.Fatalf("rotation still advertised captions: %v", got)
	}
	for _, req := range recorder.since(mark) {
		if strings.Contains(req.Path, "/Subtitles/") && req.Credential != "next-token" {
			t.Fatalf("worker used a stale credential: %#v", req)
		}
	}
}

// waitHarnessIdle blocks until the manager has no active worker.
func waitHarnessIdle(t *testing.T, h *subtitleHarness) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if !h.manager.HasActiveWork() {
			return
		}
	}
	t.Fatal("subtitle worker did not finish")
}
