package gateway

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
}

// defaultSubtitleStreams is the fixture's video, audio and two subtitle tracks.
func defaultSubtitleStreams(id string) []any {
	return []any{
		map[string]any{"Type": "Video", "Index": 0, "Codec": "h264"},
		map[string]any{"Type": "Audio", "Index": 1, "Codec": "aac", "Channels": 2},
		map[string]any{"Type": "Subtitle", "Index": 2, "Codec": "subrip", "Language": "eng", "DeliveryMethod": "External", "DeliveryUrl": "/Videos/item/" + id + "/Subtitles/2/0/Stream.vtt?api_key=backend-token"},
		map[string]any{"Type": "Subtitle", "Index": 3, "Codec": "vtt", "Language": "eng", "IsExternal": true, "DeliveryMethod": "External", "DeliveryUrl": "/Videos/item/" + id + "/Subtitles/3/0/Stream.vtt?api_key=backend-token"},
	}
}

func newSubtitleHarness(t *testing.T, enabled, unavailable bool) *subtitleHarness {
	t.Helper()
	return newSubtitleHarnessSources(t, enabled, unavailable, 1)
}

// newSubtitleHarnessSources serves count MediaSources so one projection can be
// measured across more than one source. Each source keeps the same two
// subtitle tracks and its own delivery paths.
func newSubtitleHarnessSources(t *testing.T, enabled, unavailable bool, count int) *subtitleHarness {
	t.Helper()
	return newSubtitleHarnessStore(t, enabled, unavailable, count, nil)
}

// newSubtitleHarnessStore builds the harness around store when it is set, so a
// wrapper can observe the lookups the whole request performs.
func newSubtitleHarnessStore(t *testing.T, enabled, unavailable bool, count int, store Store) *subtitleHarness {
	t.Helper()
	return newSubtitleHarnessStreams(t, enabled, unavailable, count, store, defaultSubtitleStreams)
}

// newSubtitleHarnessStreams builds the harness with the given MediaStreams
// projection for every source.
func newSubtitleHarnessStreams(t *testing.T, enabled, unavailable bool, count int, store Store, subtitleStreams func(sourceID string) []any) *subtitleHarness {
	t.Helper()
	h := &subtitleHarness{}
	sourceID := func(index int) string {
		if index == 0 {
			return "source"
		}
		return fmt.Sprintf("source-%d", index)
	}
	media := func(index int) map[string]any {
		id := sourceID(index)
		return map[string]any{"Id": id, "Container": "mkv", "Size": 16, "RunTimeTicks": 600000000,
			"SupportsDirectPlay": true, "SupportsDirectStream": true, "SupportsTranscoding": false, "DefaultSubtitleStreamIndex": 2,
			"DirectStreamUrl": "/Videos/item/" + id + "/original.mkv?api_key=backend-token", "HasSubtitles": true,
			"MediaStreams": subtitleStreams(id)}
	}
	sources := make([]any, 0, count)
	for i := range count {
		sources = append(sources, media(i))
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
			w.Header().Set("Content-Type", "text/vtt")
			if strings.Contains(r.URL.Path, "/3/") || strings.Contains(r.URL.Path, "/7/") {
				_, _ = io.WriteString(w, captionVTT)
			}
		case strings.HasSuffix(r.URL.Path, "/original.mkv"):
			h.reads.Add(1)
			w.Header().Set("ETag", `"source-one"`)
			http.ServeContent(w, r, "source.mkv", time.Time{}, strings.NewReader("invalid-MKV-data"))
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"), strings.HasSuffix(r.URL.Path, "/Download"):
			writeTestJSON(w, map[string]any{"PlaySessionId": "play", "MediaSources": sources})
		default:
			first := sources[0].(map[string]any)
			writeTestJSON(w, map[string]any{"Id": "item", "Type": "Movie", "Name": "Example", "HasSubtitles": true, "MediaSources": sources, "MediaStreams": first["MediaStreams"]})
		}
	}))
	t.Cleanup(backend.Close)
	h.store, _ = store.(*MemoryStore)
	if h.store == nil {
		h.store = NewMemoryStore()
	}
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
	var current Store = h.store
	if store != nil {
		current = store
	}
	h.gateway = NewServer(Config{GatewayBasePath: "/emby", Subtitles: h.manager, WebContext: h.marker, WebSubtitlesEnabled: enabled}, current)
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

func TestSubtitleValidatorDoesNotReuseMissingETag(t *testing.T) {
	var calls atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("ETag", `"first-version"`)
		}
		http.ServeContent(w, r, "source.mkv", time.Time{}, bytes.NewReader([]byte("01234567")))
	}))
	defer backend.Close()
	store := NewMemoryStore()
	configureTestUpstream(store, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	s := NewServer(Config{}, store)
	media := transcode.MediaSource{ID: "source", Size: 8, Container: "mkv", DirectStreamURL: "/Videos/item/original.mkv?api_key=backend-token"}
	// The captured binding must carry the endpoint key and generation a real
	// request would, so build it from the store.
	runtime, err := store.LoadDefaultUpstreamRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := upstreamRequestSnapshotFromRuntime(runtime)
	if err != nil {
		t.Fatal(err)
	}
	rw := proxyRewriter{session: testSession(), upstream: upstream, clientToken: "gateway-token", publicBase: "http://gateway/emby", serverID: s.cfg.GatewayServerID}
	in, _ := s.webSubtitleInput(rw, map[string]any{"MediaStreams": []any{}}, media, "item", "play")
	version, strong, err := in.Validate(context.Background())
	if err != nil || !strong || version != `"first-version"` {
		t.Fatalf("initial validator: %q %v %v", version, strong, err)
	}
	reader, err := in.Open(context.Background(), 0, 4)
	if reader != nil {
		_ = reader.Close()
	}
	if !errors.Is(err, transcode.ErrSource) {
		t.Fatal("indexed reads accepted a response that lost its bound validator")
	}
	version, strong, err = in.Validate(context.Background())
	if err != nil || strong || version == `"first-version"` {
		t.Fatalf("missing validator reused old strong ETag: %q %v %v", version, strong, err)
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

// countingStore wraps MemoryStore to count the lookups a Web subtitle
// projection performs. The projection must share them across every source and
// track in one request, while delivery and workers keep their own checks.
type countingStore struct {
	*MemoryStore
	sessions, runtimes, policies, rules atomic.Int32
}

func (s *countingStore) FindSessionByTokenHash(ctx context.Context, hash string) (*Session, error) {
	s.sessions.Add(1)
	return s.MemoryStore.FindSessionByTokenHash(ctx, hash)
}

func (s *countingStore) LoadDefaultUpstreamRuntime(ctx context.Context) (*UpstreamRuntime, error) {
	s.runtimes.Add(1)
	return s.MemoryStore.LoadDefaultUpstreamRuntime(ctx)
}

func (s *countingStore) CheckPathPolicy(ctx context.Context, method, path string) (PathPolicyDecision, error) {
	s.policies.Add(1)
	return s.MemoryStore.CheckPathPolicy(ctx, method, path)
}

func (s *countingStore) ListRouteRules(ctx context.Context) ([]RouteRule, error) {
	s.rules.Add(1)
	return s.MemoryStore.ListRouteRules(ctx)
}

func newCountingSubtitleHarnessSources(t *testing.T, sources int) (*subtitleHarness, *countingStore) {
	t.Helper()
	counting := &countingStore{MemoryStore: NewMemoryStore()}
	h := newSubtitleHarnessStore(t, true, false, sources, counting)
	counting.MemoryStore = h.store
	return h, counting
}

// One PlaybackInfo projection must perform one session, runtime and rule
// lookup for the projection (plus the request's own authentication), and one
// path policy check per distinct delivery path, no matter how many MediaSources
// and tracks the response carries.
func TestWebSubtitleProjectionReusesRequestAuthorization(t *testing.T) {
	h, counting := newCountingSubtitleHarnessSources(t, 3)
	// Warm the projection so the measured request only projects ready captions.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.info(t, "web-token", h.cookie, "")
		if !h.manager.HasActiveWork() {
			tracks := 0
			for _, job := range h.manager.Snapshot().Jobs {
				for _, track := range job.Tracks {
					if track.State == "ready" {
						tracks++
					}
				}
			}
			if tracks >= 3 {
				break
			}
		}
		time.Sleep(time.Millisecond)
	}
	if tracks := h.manager.Snapshot().Jobs; len(tracks) != 3 {
		t.Fatalf("prepared sources = %d", len(tracks))
	}
	sessions, runtimes := counting.sessions.Load(), counting.runtimes.Load()
	policies, rules := counting.policies.Load(), counting.rules.Load()
	h.info(t, "web-token", h.cookie, "")
	for _, tc := range []struct {
		name  string
		got   int32
		limit int32
	}{
		{"session lookups", counting.sessions.Load() - sessions, 2},
		{"runtime loads", counting.runtimes.Load() - runtimes, 2},
		{"route rule lookups", counting.rules.Load() - rules, 2},
		{"path policy checks", counting.policies.Load() - policies, 6},
	} {
		if tc.got > tc.limit {
			t.Fatalf("%s in one three-source projection = %d, want at most %d", tc.name, tc.got, tc.limit)
		}
	}
}

// Projection reuse must not survive the request. A rotated or revoked
// credential blocks the already prepared caption even though its artifact and
// matching IDs remain on disk.
func TestPreparedCaptionRequiresFreshAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*MemoryStore) error
	}{
		{"credential rotated", func(store *MemoryStore) error {
			store.mu.Lock()
			defer store.mu.Unlock()
			source, endpoint := store.UpstreamSources["source"], store.UpstreamEndpoints["endpoint"]
			source.BackendToken, source.AuthGenerationID = "rotated-token", "next-generation"
			source.ClientIdentity.DeviceID = "rotated-device"
			now := time.Now().UTC()
			source.TokenUpdatedAt, source.LastLoginAt = &now, &now
			store.UpstreamSources["source"] = source
			store.UpstreamEndpoints["endpoint"] = endpoint
			return nil
		}},
		{"gateway session revoked", func(store *MemoryStore) error {
			return store.RevokeSession(context.Background(), HashToken("web-token"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, caption, in := cachedSubtitleFixture(t)
			artifacts := len(h.manager.Snapshot().Jobs)
			if artifacts == 0 {
				t.Fatal("fixture prepared no artifact")
			}
			if err := tc.change(h.store); err != nil {
				t.Fatal(err)
			}
			before := h.requests.Load()
			resp := do(t, caption)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				t.Fatalf("stale authority served prepared caption bytes (probes=%d)", h.probes.Load())
			}
			if h.requests.Load() != before {
				t.Fatal("denial reached the origin")
			}
			if len(h.manager.Snapshot().Jobs) != artifacts {
				t.Fatal("denial discarded the artifact instead of rechecking authority")
			}
			if ready := h.manager.Prepare(context.Background(), in, subtitles.Selection{}); len(ready) != 0 {
				t.Fatalf("reused projection authority: %#v", ready)
			}
		})
	}
}

// Opening an item detail page is a metadata read. It may project an artifact
// that is already ready, but it never probes upstream subtitle delivery.
func TestItemDetailDoesNotProbeSubtitles(t *testing.T) {
	h := newSubtitleHarness(t, true, false)
	detail := func() *http.Response {
		req := mustRequest(t, http.MethodGet, h.server.URL+"/emby/Items/item?api_key=web-token", nil)
		req.AddCookie(h.cookie)
		return do(t, req)
	}
	resp := detail()
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("detail status=%d", resp.StatusCode)
	}
	if h.probes.Load() != 0 || h.manager.Snapshot().Active != 0 {
		t.Fatalf("detail read started subtitle work: probes=%d active=%d", h.probes.Load(), h.manager.Snapshot().Active)
	}
	// PlaybackInfo is the deliberate negotiation that may prepare a caption.
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if h.manager.HasActiveWork() {
			continue
		}
		for _, raw := range h.info(t, "web-token", h.cookie, "")["MediaStreams"].([]any) {
			if url, _ := raw.(map[string]any)["DeliveryUrl"].(string); strings.Contains(url, "/gateway-subtitles/") {
				return
			}
		}
	}
	t.Fatalf("PlaybackInfo prepared no caption: probes=%d snapshot=%#v", h.probes.Load(), h.manager.Snapshot())
}

// The upstream subtitle-document path keeps the Emby stream index and its
// language verbatim, including BCP 47 forms and a non-contiguous index. P35
// replaces the indexed extractor behind this path, so the adapter contract it
// integrates against is pinned here.
func TestUpstreamSubtitleDocumentsPreserveIndexAndBCP47Metadata(t *testing.T) {
	h := newSubtitleHarnessStreams(t, true, false, 1, nil, func(id string) []any {
		return []any{
			map[string]any{"Type": "Video", "Index": 0, "Codec": "h264"},
			map[string]any{"Type": "Subtitle", "Index": 4, "Codec": "vtt", "Language": "zh-Hans", "IsExternal": true, "DeliveryMethod": "External", "DeliveryUrl": "/Videos/item/" + id + "/Subtitles/4/0/Stream.vtt?api_key=backend-token"},
			map[string]any{"Type": "Subtitle", "Index": 7, "Codec": "subrip", "Language": "pt-BR", "IsExternal": true, "DeliveryMethod": "External", "DeliveryUrl": "/Videos/item/" + id + "/Subtitles/7/0/Stream.vtt?api_key=backend-token"},
		}
	})
	original := h.info(t, "native-token", nil, "")
	rw := subtitleInputRewriter(t, h)
	in, paths := h.gateway.webSubtitleInput(rw, original, subtitleMedia(t, original), "item", "play")
	want := map[int]string{4: "zh-Hans", 7: "pt-BR"}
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
	// The document is served through the same adapter and index.
	if body, format, err := h.gateway.fetchWebSubtitle(context.Background(), rw, "item", paths[7]); err != nil || format != "vtt" || !strings.Contains(string(body), "WEBVTT") {
		t.Fatalf("upstream document path: format=%q err=%v", format, err)
	}
}

// subtitleInputRewriter builds the rewriter a real Web request would carry.
func subtitleInputRewriter(t *testing.T, h *subtitleHarness) proxyRewriter {
	t.Helper()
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
	return proxyRewriter{session: session, upstream: upstream, clientToken: "web-token", publicBase: h.server.URL + "/emby", serverID: h.gateway.cfg.GatewayServerID}
}

func subtitleMedia(t *testing.T, original map[string]any) transcode.MediaSource {
	t.Helper()
	data, _ := json.Marshal(original)
	var media transcode.MediaSource
	if err := json.Unmarshal(data, &media); err != nil {
		t.Fatal(err)
	}
	return media
}
