package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
	"github.com/xxxbrian/emby-auth-gateway/internal/webcontext"
)

func TestPlaybackOptionsNormalizeQueryAndJSON(t *testing.T) {
	const body = `{"IsPlayback":"TRUE","EnableDirectStream":"false","AudioStreamIndex":null,"SubtitleStreamIndex":-1,"StartTimeTicks":"9007199254740993","MaxAudioChannels":6,"DeviceProfile":{"MaxStreamingBitrate":"120000000","TranscodingProfiles":[{"Type":"Video","MaxAudioChannels":6}]},"MediaSourceId":"0007","CurrentPlaySessionId":"0015"}`
	r := httptest.NewRequest(http.MethodPost, "/emby/Items/1/PlaybackInfo?IsPlayback=true&MaxAudioChannels=06&EnableDirectStream=False&SubtitleStreamIndex=-01&AudioStreamIndex=0&StartTimeTicks=9007199254740993", strings.NewReader(body))
	r = withPlaybackOptions(r)
	options, _ := r.Context().Value(playbackOptionsKey{}).(*playbackOptions)
	if options == nil || !options.playback || options.start != 9007199254740993 || options.sourceID != "0007" || options.previousID != "0015" {
		t.Fatalf("playback options: %+v", options)
	}
	request := options.request
	if request.AudioStreamIndex == nil || *request.AudioStreamIndex != 0 || request.SubtitleStreamIndex == nil || *request.SubtitleStreamIndex != -1 || request.MaxAudioChannels != 6 {
		t.Fatalf("integer playback options: %+v", request)
	}
	if request.EnableDirectStream == nil || *request.EnableDirectStream || request.EnableTranscoding != nil {
		t.Fatalf("boolean playback options: %+v", request)
	}
	profile := request.Profile
	if profile.MaxStreamingBitrate != 120000000 || len(profile.TranscodingProfiles) != 1 || profile.TranscodingProfiles[0].MaxAudioChannels != "6" {
		t.Fatalf("device profile: %+v", profile)
	}
	got, err := io.ReadAll(r.Body)
	if err != nil || string(got) != body {
		t.Fatalf("proxy request body changed: %q, %v", got, err)
	}
}

func TestNullablePlaybackOptionsUseDefaults(t *testing.T) {
	const body = `{"DeviceProfile":{"MaxStreamingBitrate":null},"AudioStreamIndex":null,"SubtitleStreamIndex":null,"MaxAudioChannels":null,"MaxStreamingBitrate":null,"StartTimeTicks":null,"MediaSourceId":null}`
	options, err := parsePlaybackOptions(http.MethodPost, nil, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	request := options.request
	if request.AudioStreamIndex != nil || request.SubtitleStreamIndex != nil || request.MaxAudioChannels != 0 || request.MaxStreamingBitrate != 0 || options.start != 0 || options.sourceID != "" {
		t.Fatalf("null options changed defaults: %+v", options)
	}
}

func TestPlaybackOptionsNormalizeBitrate(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, wire, query string
		want              int64
	}{
		{name: "decimal number", wire: `7200000.75`, query: "7200000", want: 7200000},
		{name: "quoted decimal", wire: `"7200000.25"`, query: "7.2e6", want: 7200000},
		{name: "empty string", wire: `""`},
		{name: "large integer", wire: `"9007199254740993"`, query: "9007199254740993", want: 9007199254740993},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := `{"MaxStreamingBitrate":` + test.wire + `,"DeviceProfile":{"MaxStreamingBitrate":` + test.wire + `}}`
			query := url.Values{"MaxStreamingBitrate": {test.query}}
			options, err := parsePlaybackOptions(http.MethodPost, query, []byte(body))
			if err != nil {
				t.Fatal(err)
			}
			if options.request.MaxStreamingBitrate != test.want || options.request.Profile.MaxStreamingBitrate != test.want {
				t.Fatalf("request and profile bitrates = %d, %d, want %d", options.request.MaxStreamingBitrate, options.request.Profile.MaxStreamingBitrate, test.want)
			}
		})
	}
}

func TestPlaybackOptionsReplayUnsupportedRequests(t *testing.T) {
	for _, test := range []struct {
		name  string
		body  string
		query string
	}{
		{name: "ambiguous query and body", body: `{"AudioStreamIndex":2}`, query: "?AudioStreamIndex=1"},
		{name: "duplicate body keys", body: `{"AudioStreamIndex":1,"AudioStreamIndex":2}`},
		{name: "case variant body keys", body: `{"SubtitleStreamIndex":1,"subtitleStreamIndex":-1}`},
		{name: "opaque source ID", body: `{"MediaSourceId":7}`, query: "?MediaSourceId=007"},
		{name: "integer overflow", body: `{"StartTimeTicks":9223372036854775808}`},
		{name: "fractional integer", body: `{"AudioStreamIndex":1.5}`},
		{name: "ambiguous bitrate", body: `{"MaxStreamingBitrate":8000000.5}`, query: "?MaxStreamingBitrate=9000000"},
		{name: "bitrate overflow", body: `{"MaxStreamingBitrate":9223372036854775808.0}`},
		{name: "unsupported profile bitrate", body: `{"DeviceProfile":{"MaxStreamingBitrate":"unlimited"}}`},
		{name: "future profile", body: `{"DeviceProfile":{"CodecProfiles":"future-profile-shape"}}`},
		{name: "invalid JSON", body: `{"DeviceProfile":{}{"StartTimeTicks":1}}`},
		{name: "trailing JSON", body: `{} {}`},
		{name: "oversize profile", body: strings.Repeat("x", playbackOptionsBodyLimit+8)},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/emby/Items/item/PlaybackInfo"+test.query, strings.NewReader(test.body))
			r = withPlaybackOptions(r)
			if r.Context().Value(playbackOptionsKey{}) != nil {
				t.Fatal("unsupported input enabled local negotiation")
			}
			got, err := io.ReadAll(r.Body)
			if err != nil || string(got) != test.body {
				t.Fatalf("replayed request has %d bytes, want %d, err=%v", len(got), len(test.body), err)
			}
		})
	}
}

type resettingPlaybackRequestBody struct{ *strings.Reader }

func (body *resettingPlaybackRequestBody) Read(buffer []byte) (int, error) {
	count, err := body.Reader.Read(buffer)
	if err == io.EOF {
		_, _ = body.Reader.Seek(0, io.SeekStart)
	}
	return count, err
}

func TestPlaybackOptionsReplayPocketBaseBodyExactlyOnce(t *testing.T) {
	const body = `{"DeviceProfile":{},"SubtitleStreamIndex":-1}`
	r := httptest.NewRequest(http.MethodPost, "/emby/Items/item/PlaybackInfo?IsPlayback=true", nil)
	closed := false
	r.Body = closeTrackingReadCloser{Reader: &resettingPlaybackRequestBody{strings.NewReader(body)}, closed: &closed}
	r = withPlaybackOptions(r)
	got, err := io.ReadAll(r.Body)
	if err != nil || string(got) != body {
		t.Fatalf("proxy body duplicated or changed: %q, %v", got, err)
	}
	if err := r.Body.Close(); err != nil || !closed {
		t.Fatalf("proxy did not close original request body: %v", err)
	}
}

func TestPlaybackOptionsReplayBodyReadError(t *testing.T) {
	const body = `{"DeviceProfile":{}}`
	const prefixLength = 5
	r := httptest.NewRequest(http.MethodPost, "/emby/Items/item/PlaybackInfo", &recoveringErrorReader{remaining: []byte(body), first: prefixLength})
	r = withPlaybackOptions(r)
	got, err := io.ReadAll(r.Body)
	if err == nil || string(got) != body[:prefixLength] || r.Context().Value(playbackOptionsKey{}) != nil {
		t.Fatalf("request body error was changed: %q, %v", got, err)
	}
}

func TestGatewayPlaybackCapabilityFallback(t *testing.T) {
	t.Parallel()
	const video = `{"Index":0,"Type":"Video","Codec":"h264"}`
	const audio = `{"Index":1,"Type":"Audio","Codec":"eac3","Channels":6,"BitRate":448000}`
	const profile = `{"DeviceProfile":{"TranscodingProfiles":[{"Type":"Video","Container":"ts","Protocol":"hls","VideoCodec":"h264","AudioCodec":"aac"}]}}`
	for _, test := range []struct {
		name, query, body, size, streams  string
		unknownBitrate, upstreamTranscode bool
		webPreview                        bool
		status                            int
	}{
		{name: "empty capabilities", body: `{"DeviceProfile":{}}`, size: `10`, status: 200},
		{name: "new profile shape", body: `{"DeviceProfile":{"CodecProfiles":"future"}}`, size: `10`, status: 200},
		{name: "incomplete HLS profile", body: `{"DeviceProfile":{"TranscodingProfiles":[{"Type":"Video","Container":"ts","Protocol":"hls","VideoCodec":"h264"}]}}`, size: `10`, status: 200},
		{name: "audio only", body: profile, size: `10`, streams: audio, upstreamTranscode: true, status: 200},
		{name: "silent video", body: profile, size: `10`, streams: video, status: 200},
		{name: "unknown video bitrate", body: profile, size: `10`, unknownBitrate: true, status: 200},
		{name: "Web preview with hidden subtitle", query: "&IsPlayback=false&SubtitleStreamIndex=2", body: profile, size: `10`, streams: video + "," + audio + `,{"Index":2,"Type":"Subtitle","Codec":"subrip"}`, webPreview: true, status: 200},
		{name: "contradictory options", query: "&AudioStreamIndex=1", body: `{"AudioStreamIndex":2,"DeviceProfile":{}}`, size: `10`, status: 200},
		{name: "unknown media field representation", body: `{"DeviceProfile":{"DirectPlayProfiles":[{"Type":"Video","Container":"mkv"}]}}`, size: `"unknown"`, status: 200},
		{name: "invalid body rejected by Emby", body: `{"DeviceProfile":`, status: 422},
	} {
		t.Run(test.name, func(t *testing.T) {
			streams := test.streams
			if streams == "" {
				streams = video + "," + audio
			}
			bitrate := "1000000"
			if test.unknownBitrate {
				bitrate = "0"
			}
			transcoding := `"SupportsTranscoding":false`
			if test.upstreamTranscode {
				transcoding = `"SupportsTranscoding":true,"TranscodingUrl":"/Videos/item/master.m3u8?api_key=backend-token"`
			}
			received := make(chan string, 1)
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/emby/Items/item/PlaybackInfo" {
					http.NotFound(w, req)
					return
				}
				data, err := io.ReadAll(req.Body)
				if err != nil || req.Header.Get("X-Emby-Token") != "backend-token" || req.URL.Query().Get("api_key") != "backend-token" {
					http.Error(w, "invalid upstream request", http.StatusBadRequest)
					return
				}
				received <- string(data)
				if !json.Valid(data) {
					http.Error(w, "upstream validation", http.StatusUnprocessableEntity)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"PlaySessionId":"upstream-play","MediaSources":[{"Id":"0007","Container":"mkv","Size":`+test.size+`,"Bitrate":`+bitrate+`,"RunTimeTicks":600000000,"SupportsDirectPlay":true,"SupportsDirectStream":true,`+transcoding+`,"DirectStreamUrl":"/Videos/item/original.mkv?api_key=backend-token","MediaStreams":[`+streams+`]}]}`)
			}))
			defer backend.Close()
			store := NewMemoryStore()
			configureTestUpstream(store, backend.URL+"/emby")
			session := testSession()
			store.Sessions[HashToken("gateway-token")] = session
			cfg := Config{GatewayBasePath: "/emby", Transcoder: new(transcode.Manager)}
			target := "/emby/Items/item/PlaybackInfo?api_key=gateway-token" + test.query
			if !test.webPreview {
				target += "&IsPlayback=true"
			}
			r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(test.body))
			if test.webPreview {
				marker, err := webcontext.New()
				if err != nil {
					t.Fatal(err)
				}
				session.Client = "Emby Web"
				cfg.WebContext, cfg.WebSubtitlesEnabled = marker, true
				page := httptest.NewRecorder()
				marker.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = io.WriteString(w, "<html></html>")
				})).ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/emby/web/", nil))
				for _, cookie := range page.Result().Cookies() {
					r.AddCookie(cookie)
				}
			}
			r.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			NewServer(cfg, store).ServeHTTP(response, r)
			if response.Code != test.status {
				t.Fatalf("status=%d, want %d: %s", response.Code, test.status, response.Body)
			}
			select {
			case body := <-received:
				if body != test.body {
					t.Fatalf("upstream received %q, want %q", body, test.body)
				}
			default:
				t.Fatal("request did not reach Emby")
			}
			if test.status == 200 && (!strings.Contains(response.Body.String(), `"SupportsDirectPlay":true`) ||
				!strings.Contains(response.Body.String(), `"SupportsDirectStream":true`) ||
				!strings.Contains(response.Body.String(), `"PlaySessionId":"upstream-play"`) ||
				!strings.Contains(response.Body.String(), `api_key=gateway-token`) ||
				strings.Contains(response.Body.String(), `backend-token`)) {
				t.Fatalf("upstream result was not safely preserved: %s", response.Body)
			}
			if test.upstreamTranscode && (!strings.Contains(response.Body.String(), `"SupportsTranscoding":true`) ||
				!strings.Contains(response.Body.String(), `"TranscodingUrl":"/Videos/item/master.m3u8?api_key=gateway-token"`)) {
				t.Fatalf("upstream HLS was not preserved: %s", response.Body)
			}
			if test.webPreview && (!strings.Contains(response.Body.String(), `"DefaultSubtitleStreamIndex":-1`) ||
				!strings.Contains(response.Body.String(), `"SupportsTranscoding":true`) || strings.Contains(response.Body.String(), `"TranscodingUrl"`)) {
				t.Fatalf("preview did not advertise audio conversion for the visible subtitle choice: %s", response.Body)
			}
		})
	}
}
