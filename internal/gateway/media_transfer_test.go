package gateway

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

// Audio was not an item route, so every music transfer ended with an empty item
// ID and ByteMeter.End dropped it from admin traffic and history. HLS is
// recognised by an exact hls/hls1 segment, not only by suffix: Emby serves fMP4
// fragments as /Videos/{id}/hls1/.../{n}.m4s.
func TestMediaClassification(t *testing.T) {
	items := []struct{ rel, id, mode, rangeHeader string }{
		{"/Videos/42/stream", "42", observe.MediaDirect, ""},
		{"/Items/42/Download", "42", observe.MediaDirect, ""},
		{"/Items/42/Download", "42", observe.MediaRange, "bytes=0-"},
		{"/Audio/42/universal", "42", observe.MediaDirect, ""},
		{"/Videos/42/master.m3u8", "42", observe.MediaHLS, ""},
		{"/Videos/42/hls/main/0.ts", "42", observe.MediaHLS, ""},
		{"/Videos/42/hls1/main/1.m4s", "42", observe.MediaHLS, ""},
		{"/videos/42/HLS1/main/2.m4s", "42", observe.MediaHLS, ""},
		{"/Audio/42/hls1/main/0.aac", "42", observe.MediaHLS, ""},
		{"/Videos/42/hls1/main/0.mp4", "42", observe.MediaHLS, "bytes=0-"},
		{"/Videos/hlsnotes/stream", "hlsnotes", observe.MediaDirect, ""},
		{"/Items/42/Images/Primary", "42", observe.MediaDirect, ""},
		{"/Users/me/Items", "", observe.MediaDirect, ""},
	}
	for _, tc := range items {
		req := httptest.NewRequest(http.MethodGet, "http://gateway.test/emby"+tc.rel, nil)
		if tc.rangeHeader != "" {
			req.Header.Set("Range", tc.rangeHeader)
		}
		if got := mediaItemIDForRequest(tc.rel); got != tc.id {
			t.Errorf("mediaItemIDForRequest(%q)=%q want %q", tc.rel, got, tc.id)
		}
		if got := mediaModeForRequest(req, tc.rel); got != tc.mode {
			t.Errorf("mediaModeForRequest(%q, range=%q)=%q want %q", tc.rel, tc.rangeHeader, got, tc.mode)
		}
	}
	if got := mediaModeForRequest(nil, "/Videos/42/hls1/main/0.m4s"); got != observe.MediaHLS {
		t.Fatalf("nil request lost HLS classification: %q", got)
	}
}

// A music transfer must reach the ended-transfer handoff the history recorder
// drains; ByteMeter.End silently drops one with an empty item ID.
func TestAudioTransferKeepsItemAttribution(t *testing.T) {
	rel := "/Audio/song-1/universal"
	meter := telemetry.NewByteMeter()
	server := NewServer(Config{GatewayBasePath: "/emby", Meter: meter}, NewMemoryStore())
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/emby"+rel, nil)
	server.copyMediaReaderOrAbort(server.testExchange(httptest.NewRecorder(), req, rel, &domain.Session{}), bytes.NewReader([]byte("music")), 5, http.StatusOK)
	if ended := meter.DrainEnded(10); len(ended) != 1 || ended[0].ItemID != "song-1" || ended[0].BytesOut != 5 {
		t.Fatalf("ended transfers = %+v", ended)
	}
}
