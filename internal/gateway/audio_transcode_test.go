package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
)

func requireAudioTestFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil && os.Getenv("GATEWAY_REQUIRE_FFMPEG_TESTS") != "1" {
		t.Skip("ffmpeg unavailable")
	}
}

func newAudioTestBackend(t *testing.T, size int64, mediaFile string) string {
	t.Helper()
	streams := []map[string]any{
		{"Index": 0, "Type": "Video", "Codec": "h264", "Width": 64, "Height": 64, "Profile": "Constrained Baseline", "Level": 10},
		{"Index": 1, "Type": "Audio", "Codec": "eac3", "Channels": 6, "BitRate": 448000, "SampleRate": 48000},
	}
	if mediaFile == "" {
		streams = append(streams, map[string]any{"Index": 2, "Type": "Audio", "Codec": "aac", "Channels": 2, "BitRate": 192000, "SampleRate": 48000})
	}
	media := map[string]any{
		"Id": "source-1", "Name": "HD source", "Container": "mkv", "Size": size,
		"Bitrate": 1000000, "RunTimeTicks": 200000000,
		"SupportsDirectPlay": true, "SupportsDirectStream": true, "SupportsTranscoding": false,
		"DefaultAudioStreamIndex": 1,
		"DirectStreamUrl":         "/Videos/item-1/original.mkv?MediaSourceId=source-1&api_key=backend-token",
		"MediaStreams":            streams,
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			w.Header()["Content-Type"] = nil
			if mediaFile == "" {
				w.Header().Set("Content-Type", "application/json")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"PlaySessionId": "upstream-play", "MediaSources": []any{media}})
		case mediaFile != "" && strings.HasSuffix(r.URL.Path, "/original.mkv"):
			if r.Header.Get("X-Emby-Token") != "backend-token" || r.URL.Query().Get("api_key") != "backend-token" {
				http.Error(w, "auth", http.StatusUnauthorized)
				return
			}
			http.ServeFile(w, r, mediaFile)
		case strings.HasSuffix(r.URL.Path, "/Items/item-1"):
			writeTestJSON(w, map[string]any{"Id": "item-1", "Type": "Movie", "Name": "Fixture movie", "MediaType": "Video", "RunTimeTicks": 200000000, "MediaSources": []any{media}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(backend.Close)
	return backend.URL + "/emby"
}

func newAudioTestGateway(t *testing.T, store *MemoryStore, cfg transcode.Config) (*transcode.Manager, *Server) {
	t.Helper()
	cfg.CacheDir = t.TempDir()
	manager, err := transcode.New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	return manager, NewServer(Config{GatewayBasePath: "/emby", Transcoder: manager, Meter: telemetry.NewByteMeter()}, store)
}

func TestGatewayAudioPlaybackLifecycle(t *testing.T) {
	requireAudioTestFFmpeg(t)
	mediaFile := filepath.Join(t.TempDir(), "source.mkv")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi", "-i", "testsrc2=size=64x64:rate=24", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "20", "-c:v", "libx264", "-preset", "ultrafast", "-threads:v", "1", "-g", "48", "-sc_threshold", "0", "-c:a", "eac3", "-ac", "6", mediaFile).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	st, _ := os.Stat(mediaFile)
	store := NewMemoryStore()
	configureTestUpstream(store, newAudioTestBackend(t, st.Size(), mediaFile))
	store.Sessions[HashToken("gateway-token")] = testSession()
	manager, server := newAudioTestGateway(t, store, transcode.Config{Workers: 2, CacheBytes: 32 << 20})
	gateway := httptest.NewServer(server)
	defer gateway.Close()
	profile := `{"AudioStreamIndex":null,"SubtitleStreamIndex":null,"MaxAudioChannels":2,"StartTimeTicks":null,"MaxStreamingBitrate":null,"DeviceProfile":{"MaxStreamingBitrate":"120000000","DirectPlayProfiles":[{"Type":"Video","Container":"mkv,mp4","VideoCodec":"h264","AudioCodec":"aac"}],"TranscodingProfiles":[{"Type":"Video","Container":"m4s,ts","Protocol":"hls","VideoCodec":"h264","AudioCodec":"aac","MaxAudioChannels":2}]}}`
	req := mustRequest(t, http.MethodPost, gateway.URL+"/emby/Items/item-1/PlaybackInfo?IsPlayback=true&MaxAudioChannels=02&MediaSourceId=source-1&api_key=gateway-token", strings.NewReader(profile))
	req.Header.Set("Content-Type", "application/json")
	response := do(t, req)
	var result map[string]any
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	id, _ := result["PlaySessionId"].(string)
	if !strings.HasPrefix(id, "eag-") {
		t.Fatalf("local playback not negotiated: %+v", result)
	}
	source := result["MediaSources"].([]any)[0].(map[string]any)
	if source["SupportsDirectStream"] != false || source["SupportsTranscoding"] != true {
		t.Fatalf("flags: %+v", source)
	}
	playlistURL := gateway.URL + "/emby" + source["TranscodingUrl"].(string)
	response = do(t, mustRequest(t, http.MethodGet, playlistURL, nil))
	playlist, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != 200 || !strings.Contains(string(playlist), "#EXT-X-ENDLIST") {
		t.Fatalf("playlist %d %s", response.StatusCode, playlist)
	}
	base := gateway.URL + "/emby/Videos/item-1/audio/" + id + "/"
	for _, file := range []string{"init.mp4", "3.m4s", "0.m4s"} {
		response = do(t, mustRequest(t, http.MethodGet, base+file+"?api_key=gateway-token", nil))
		data, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if response.StatusCode != 200 || len(data) < 32 {
			t.Fatalf("%s: %d %s", file, response.StatusCode, data)
		}
	}
	if len(store.PlaybackStates) != 0 {
		t.Fatal("preparation mutated playback state")
	}
	response = do(t, mustRequest(t, http.MethodGet, strings.Replace(base, "item-1", "another-item", 1)+"0.m4s?api_key=gateway-token", nil))
	_ = response.Body.Close()
	if response.StatusCode != 404 {
		t.Fatal("item binding was bypassed")
	}
	response = do(t, mustRequest(t, http.MethodPost, gateway.URL+"/emby/Videos/ActiveEncodings/Delete?PlaySessionId="+id+"&api_key=gateway-token", nil))
	_ = response.Body.Close()
	if response.StatusCode != 204 {
		t.Fatal("local encoding stop failed")
	}
	response = do(t, mustRequest(t, http.MethodGet, base+"0.m4s?api_key=gateway-token", nil))
	_ = response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatal("encoding stop removed playback")
	}

	reportURL := gateway.URL + "/emby/Sessions/Playing"
	for _, report := range []struct {
		contentType string
		query       string
		body        string
		position    int64
	}{
		{"application/json", "&PositionTicks=50000000", `{"ItemId":"item-1","PlaySessionId":"` + id + `","PositionTicks":null}`, 50000000},
		{"application/x-www-form-urlencoded", "&ItemId=item-1", "PlaySessionId=" + id + "&PlaybackPositionTicks=60000000&IsPaused=true", 60000000},
		{"application/json", "", `{"Item":{"Id":"item-1"},"PlaySessionId":"` + id + `","PlaybackPositionTicks":"70000000"}`, 70000000},
		{"application/json", "", `{"ItemId":"item-1","PlaySessionId":"` + id + `","PositionTicks":null}`, 70000000},
	} {
		progress := mustRequest(t, http.MethodPost, reportURL+"/Progress?api_key=gateway-token"+report.query, strings.NewReader(report.body))
		progress.Header.Set("Content-Type", report.contentType)
		response := do(t, progress)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusNoContent {
			t.Fatalf("progress via %s: status %d", report.contentType, response.StatusCode)
		}
		state, err := store.FindPlaybackState(t.Context(), "u1", "item-1")
		if err != nil || state == nil || state.PlaybackPositionTicks != report.position {
			t.Fatalf("progress via %s: state %+v, want %d ticks, err %v", report.contentType, state, report.position, err)
		}
	}
	stopURL := reportURL + "/Stopped?api_key=gateway-token&ItemId=item-1&PlaySessionId=" + id
	guardKey := playbackGuardKey{GatewayTokenHash: HashToken("gateway-token"), ItemID: "item-1"}
	server.playbackGuards.deny(guardKey)
	response = do(t, mustRequest(t, http.MethodPost, stopURL, nil))
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent || !manager.OwnsItem(guardKey.GatewayTokenHash, id, guardKey.ItemID) {
		t.Fatalf("suppressed stop changed audio playback ownership: status %d", response.StatusCode)
	}
	server.playbackGuards.clearIfGeneration(guardKey, server.playbackGuards.snapshot(guardKey))
	response = do(t, mustRequest(t, http.MethodPost, stopURL, nil))
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent || manager.OwnsItem(HashToken("gateway-token"), id, "item-1") {
		t.Fatalf("query stop did not release audio playback: status %d", response.StatusCode)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		recent := manager.Snapshot().Recent
		if len(recent) > 0 {
			job := recent[0]
			if job.ID != id || job.PositionTicks == nil || *job.PositionTicks != 70000000 || job.Paused == nil || !*job.Paused {
				t.Fatalf("transcode job did not preserve progress and pause state: %+v", job)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stopped audio playback was not observed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := store.RevokeSession(context.Background(), HashToken("gateway-token")); err != nil {
		t.Fatal(err)
	}
	response = do(t, mustRequest(t, http.MethodGet, base+"0.m4s?api_key=gateway-token", nil))
	_ = response.Body.Close()
	if response.StatusCode != 401 {
		t.Fatal("revoked session can read media")
	}
}

func TestGatewayPlaybackInfoCapacityFallbackAndOwnerRetirement(t *testing.T) {
	requireAudioTestFFmpeg(t)
	store := NewMemoryStore()
	configureTestUpstream(store, newAudioTestBackend(t, 1024, ""))
	ownerA, ownerB := testSession(), testSession()
	ownerB.GatewayTokenHash, ownerB.GatewayUserID, ownerB.GatewayUsername, ownerB.SyntheticUserID = HashToken("token-b"), "u2", "bob", "synthetic-u2"
	store.Sessions[ownerA.GatewayTokenHash], store.Sessions[ownerB.GatewayTokenHash] = ownerA, ownerB

	cfg := transcode.Config{Workers: 1, MaxJobs: 1, CacheBytes: 16 << 20}
	manager, server := newAudioTestGateway(t, store, cfg)
	post := func(path, body string, status int) io.Reader {
		t.Helper()
		return playbackLifecycleRequest(t, server, http.MethodPost, path, body, status).Body
	}

	profile := `{"DeviceProfile":{"DirectPlayProfiles":[{"Type":"Video","Container":"mkv,mp4","VideoCodec":"h264","AudioCodec":"aac"}],"TranscodingProfiles":[{"Type":"Video","Container":"m4s,ts","Protocol":"hls","VideoCodec":"h264","AudioCodec":"aac","MaxAudioChannels":"2"}]}}`
	postInfo := func(query string) (string, map[string]any) {
		t.Helper()
		var body map[string]any
		decodeJSON(t, post("/Items/item-1/PlaybackInfo?IsPlayback=true&MediaSourceId=source-1&"+query, profile, http.StatusOK), &body)
		id, _ := body["PlaySessionId"].(string)
		return id, body
	}
	owns := func(owner *domain.Session, id string) bool {
		return manager.OwnsItem(owner.GatewayTokenHash, id, "item-1")
	}

	jobA, first := postInfo("AudioStreamIndex=1&api_key=gateway-token")
	if !strings.HasPrefix(jobA, "eag-") {
		t.Fatalf("local playback = %+v", first)
	}
	fallbackID, fallback := postInfo("AudioStreamIndex=1&api_key=token-b")
	if fallbackID != "upstream-play" {
		t.Fatalf("capacity fallback = %+v", fallback)
	}
	fbSource := fallback["MediaSources"].([]any)[0].(map[string]any)
	if fbSource["SupportsDirectPlay"] != true || fbSource["SupportsDirectStream"] != true {
		t.Fatalf("capacity fallback changed play methods: %+v", fbSource)
	}
	if got, _ := fbSource["DirectStreamUrl"].(string); !strings.Contains(got, "api_key=token-b") || strings.Contains(got, "backend-token") {
		t.Fatalf("capacity fallback skipped rewrite: %q", got)
	}

	const switchToDirectPlay = "AudioStreamIndex=2&api_key=gateway-token&CurrentPlaySessionId="
	postInfo(switchToDirectPlay + jobA)
	post("/Videos/ActiveEncodings/Delete?PlaySessionId="+jobA+"&api_key=gateway-token", "", http.StatusNoContent)
	if owns(ownerA, jobA) {
		t.Fatal("encoding remained after a direct-play switch and stop")
	}

	cfg.MaxJobs = 4
	manager, server = newAudioTestGateway(t, store, cfg)
	jobA, _ = postInfo("AudioStreamIndex=1&api_key=gateway-token")
	jobB, _ := postInfo("AudioStreamIndex=1&api_key=token-b")
	postInfo(switchToDirectPlay + jobA)
	const playing = "/Sessions/Playing"

	post(playing+"/Progress", `{"ItemId":"item-1"}`, http.StatusNoContent)
	post(playing, `{"ItemId":"item-1","PlayMethod":"DirectPlay"}`, http.StatusNoContent)
	post(playing+"/Progress", `{"ItemId":"item-1","PlaySessionId":"`+jobB+`"}`, http.StatusNoContent)
	if !owns(ownerA, jobA) {
		t.Error("playback report without a valid transition retired the current encoding")
	}
	post(playing, `{"ItemId":"item-1","PlaySessionId":"upstream-play","PlayMethod":"DirectPlay"}`, http.StatusNoContent)
	if owns(ownerA, jobA) || !owns(ownerB, jobB) {
		t.Fatal("identified direct-play start did not retire only the caller's encoding")
	}

	jobA, _ = postInfo("AudioStreamIndex=1&api_key=gateway-token")
	post("/Sessions/Logout?api_key=token-b", "", http.StatusOK)
	if owns(ownerB, jobB) || !owns(ownerA, jobA) {
		t.Fatal("logout did not retire only the caller's encoding")
	}
}

// TestPlaybackReportsRetainTranscodingTelemetry feeds playback reports as
// clients actually send them through the full gateway report path: progress
// posts that omit the optional PlaySessionId must not clear the /live
// transcoding reference, while a replacement id and a stop still do.
func TestPlaybackReportsRetainTranscodingTelemetry(t *testing.T) {
	requireAudioTestFFmpeg(t)
	store := NewMemoryStore()
	configureTestUpstream(store, newAudioTestBackend(t, 1024, ""))
	store.Sessions[HashToken("gateway-token")] = testSession()

	emitter := observe.NewEmitter(128)
	t.Cleanup(emitter.Close)
	registry := telemetry.New(emitter)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go registry.Start(ctx)

	manager, err := transcode.New(t.Context(), transcode.Config{CacheDir: t.TempDir(), Workers: 1, CacheBytes: 16 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	server := NewServer(Config{GatewayBasePath: "/emby", Transcoder: manager, Emitter: emitter}, store)

	profile := `{"DeviceProfile":{"DirectPlayProfiles":[{"Type":"Video","Container":"mkv,mp4","VideoCodec":"h264","AudioCodec":"aac"}],"TranscodingProfiles":[{"Type":"Video","Container":"m4s,ts","Protocol":"hls","VideoCodec":"h264","AudioCodec":"aac","MaxAudioChannels":"2"}]}}`
	post := func(path, body string, status int) {
		t.Helper()
		playbackLifecycleRequest(t, server, http.MethodPost, path, body, status)
	}
	var body map[string]any
	decodeJSON(t, playbackLifecycleRequest(t, server, http.MethodPost, "/Items/item-1/PlaybackInfo?IsPlayback=true&MediaSourceId=source-1&api_key=gateway-token", profile, http.StatusOK).Body, &body)
	id, _ := body["PlaySessionId"].(string)
	if !strings.HasPrefix(id, "eag-") {
		t.Fatalf("local playback not negotiated: %+v", body)
	}

	playback := func() (telemetry.Playback, bool) {
		for _, p := range registry.ActivePlaybacks() {
			if p.SessionID == HashToken("gateway-token") && p.ItemID == "item-1" {
				return p, true
			}
		}
		return telemetry.Playback{}, false
	}
	referenceJob := func() string {
		if p, ok := playback(); ok && p.Transcoding != nil {
			return p.Transcoding.JobID
		}
		return ""
	}
	const playing = "/Sessions/Playing"
	post(playing, `{"ItemId":"item-1","PlaySessionId":"`+id+`"}`, http.StatusNoContent)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && referenceJob() != id; time.Sleep(5 * time.Millisecond) {
	}
	if got := referenceJob(); got != id {
		t.Fatalf("initial conversion reference = %q, want %q", got, id)
	}

	// The client omits PlaySessionId on ordinary progress reports; telemetry
	// must keep associating the playback with its conversion.
	post(playing+"/Progress", `{"ItemId":"item-1","PositionTicks":50000000}`, http.StatusNoContent)
	// Wait for a positive signal — the position landing in the playback —
	// so a slow emitter cannot make this negative assertion pass vacuously.
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if p, ok := playback(); ok && p.PositionTicks == 50000000 {
			break
		}
	}
	if p, ok := playback(); !ok || p.PositionTicks != 50000000 {
		t.Fatalf("progress never landed in the playback: %+v ok=%v", p, ok)
	}
	if got := referenceJob(); got != id {
		t.Fatalf("omitted-id progress cleared the reference: job = %q, want %q", got, id)
	}

	// An explicit switch to upstream playback ends the conversion without
	// the raw upstream id reaching telemetry; carrying the conversion id
	// again afterwards exercises explicit replacement.
	post(playing+"/Progress", `{"ItemId":"item-1","PlaySessionId":"upstream-raw-id","PositionTicks":70000000}`, http.StatusNoContent)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && referenceJob() != ""; time.Sleep(5 * time.Millisecond) {
	}
	if got := referenceJob(); got != "" {
		t.Fatalf("upstream playback kept the conversion reference: job = %q", got)
	}
	post(playing+"/Progress", `{"ItemId":"item-1","PlaySessionId":"`+id+`","PositionTicks":80000000}`, http.StatusNoContent)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && referenceJob() != id; time.Sleep(5 * time.Millisecond) {
	}
	if got := referenceJob(); got != id {
		t.Fatalf("conversion id did not re-establish the reference: job = %q, want %q", got, id)
	}

	// A stop ends the playback even without the conversion id.
	post(playing+"/Stopped", `{"ItemId":"item-1"}`, http.StatusNoContent)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if _, ok := playback(); !ok {
			return
		}
	}
	if p, ok := playback(); ok {
		t.Fatalf("stopped playback still active: %+v", p)
	}
}

func TestAudioStopRecognizesPlaySessionIdCaseInsensitively(t *testing.T) {
	// Emby clients spell PlaySessionId in different cases; the local stop must match all of them, exact spelling winning.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(418) // any upstream response proves the stop missed the local path
	}))
	defer backend.Close()
	manager, err := transcode.New(context.Background(), transcode.Config{CacheDir: t.TempDir(), Workers: 1, CacheBytes: 16 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	server := NewServer(Config{GatewayBasePath: "/emby", Transcoder: manager}, testStoreWithSession(backend))
	gateway := httptest.NewServer(server)
	defer gateway.Close()
	for _, test := range []struct {
		name, query string
		want        int
	}{
		{"canonical spelling", "PlaySessionId=eag-one", http.StatusNoContent},
		{"lower spelling", "playsessionid=eag-one", http.StatusNoContent},
		{"mixed spelling", "PlaySessionID=eag-one", http.StatusNoContent},
		{"upstream spelling", "PlaySessionId=upstream-play", 418},
		{"exact spelling wins over variant", "playsessionid=eag-one&PlaySessionId=upstream-play", 418},
		// The canonical key's presence wins even when empty, and competing aliases resolve in sorted key order.
		{"empty canonical presence beats a variant", "PlaySessionId=&playsessionid=eag-one", 418},
		{"competing aliases use the sorted first key", "playsessionid=upstream-play&PlaySessionID=eag-one", http.StatusNoContent},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, method := range []string{http.MethodDelete, http.MethodPost} {
				url := gateway.URL + "/emby/Videos/ActiveEncodings?" + test.query + "&api_key=gateway-token"
				if method == http.MethodPost {
					url = gateway.URL + "/emby/Videos/ActiveEncodings/Delete?" + test.query + "&api_key=gateway-token"
				}
				for repeat := 0; repeat < 4; repeat++ {
					response := do(t, mustRequest(t, method, url, nil))
					_ = response.Body.Close()
					if response.StatusCode != test.want {
						t.Fatalf("%s %s: status = %d, want %d", method, test.query, response.StatusCode, test.want)
					}
				}
			}
		})
	}
}

func testStoreWithSession(backend *httptest.Server) *MemoryStore {
	store := NewMemoryStore()
	configureTestUpstream(store, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	return store
}
