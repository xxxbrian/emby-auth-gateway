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

	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
)

func TestGatewayAudioPlaybackLifecycle(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		if os.Getenv("GATEWAY_REQUIRE_FFMPEG_TESTS") == "1" {
			t.Fatal(err)
		}
		t.Skip("ffmpeg unavailable")
	}
	mediaFile := filepath.Join(t.TempDir(), "source.mkv")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi", "-i", "testsrc2=size=64x64:rate=24", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "20", "-c:v", "libx264", "-preset", "ultrafast", "-threads:v", "1", "-g", "48", "-sc_threshold", "0", "-c:a", "eac3", "-ac", "6", mediaFile).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	st, _ := os.Stat(mediaFile)
	media := map[string]any{"Id": "source-1", "Name": "HD source", "Container": "mkv", "Size": st.Size(), "Bitrate": 1000000, "RunTimeTicks": 200000000, "SupportsDirectPlay": true, "SupportsDirectStream": true, "SupportsTranscoding": false, "DefaultAudioStreamIndex": 1, "DirectStreamUrl": "/Videos/item-1/original.mkv?MediaSourceId=source-1&api_key=backend-token", "MediaStreams": []any{map[string]any{"Index": 0, "Type": "Video", "Codec": "h264", "Width": 64, "Height": 64, "Profile": "Constrained Baseline", "Level": 10}, map[string]any{"Index": 1, "Type": "Audio", "Codec": "eac3", "Channels": 6, "BitRate": 448000, "SampleRate": 48000}}}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			w.Header()["Content-Type"] = nil
			_ = json.NewEncoder(w).Encode(map[string]any{"PlaySessionId": "upstream-play", "MediaSources": []any{media}})
		case strings.HasSuffix(r.URL.Path, "/original.mkv"):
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
	defer backend.Close()
	store := NewMemoryStore()
	configureTestUpstream(store, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	manager, err := transcode.New(context.Background(), transcode.Config{CacheDir: t.TempDir(), Workers: 2, CacheBytes: 32 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	server := NewServer(Config{GatewayBasePath: "/emby", Transcoder: manager, Meter: telemetry.NewByteMeter()}, store)
	gateway := httptest.NewServer(server)
	defer gateway.Close()
	profile := `{"AudioStreamIndex":null,"SubtitleStreamIndex":null,"MaxAudioChannels":2,"StartTimeTicks":null,"MaxStreamingBitrate":null,"DeviceProfile":{"MaxStreamingBitrate":"120000000","DirectPlayProfiles":[{"Type":"Video","Container":"mkv,mp4","VideoCodec":"h264","AudioCodec":"aac"}],"TranscodingProfiles":[{"Type":"Video","Container":"m4s,ts","Protocol":"hls","VideoCodec":"h264","AudioCodec":"aac","MaxAudioChannels":2}]}}`
	req := mustRequest(t, http.MethodPost, gateway.URL+"/emby/Items/item-1/PlaybackInfo?IsPlayback=true&MaxAudioChannels=02&MediaSourceId=source-1&api_key=gateway-token", strings.NewReader(profile))
	req.Header.Set("Content-Type", "application/json")
	response := do(t, req)
	var result map[string]any
	if err = json.NewDecoder(response.Body).Decode(&result); err != nil {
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
	if err = store.RevokeSession(context.Background(), HashToken("gateway-token")); err != nil {
		t.Fatal(err)
	}
	response = do(t, mustRequest(t, http.MethodGet, base+"0.m4s?api_key=gateway-token", nil))
	_ = response.Body.Close()
	if response.StatusCode != 401 {
		t.Fatal("revoked session can read media")
	}
}

func TestAudioStopRecognizesPlaySessionIdCaseInsensitively(t *testing.T) {
	// Emby clients spell PlaySessionId in different cases; the local stop must
	// match all of them, with the exact spelling winning over case variants.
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
		name  string
		query string
		want  int
	}{
		{name: "canonical spelling", query: "PlaySessionId=eag-one", want: http.StatusNoContent},
		{name: "lower spelling", query: "playsessionid=eag-one", want: http.StatusNoContent},
		{name: "mixed spelling", query: "PlaySessionID=eag-one", want: http.StatusNoContent},
		{name: "upstream spelling", query: "PlaySessionId=upstream-play", want: 418},
		{name: "exact spelling wins over variant", query: "playsessionid=eag-one&PlaySessionId=upstream-play", want: 418},
		// The canonical key's presence wins even when its value is empty, and
		// competing aliases resolve in sorted key order; either way one request
		// must dispatch identically every time.
		{name: "empty canonical presence beats a variant", query: "PlaySessionId=&playsessionid=eag-one", want: 418},
		{name: "competing aliases use the sorted first key", query: "playsessionid=upstream-play&PlaySessionID=eag-one", want: http.StatusNoContent},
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
