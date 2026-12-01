package gateway

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPlaybackDetailsCapturePlayMethod(t *testing.T) {
	body := `{"ItemId":"42","PlayMethod":"transcode","IsPaused":true,"PositionTicks":10}`
	r := httptest.NewRequest("POST", "/Sessions/Playing/Progress", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	details := playbackDetailsFromRequest(r, []byte(body))
	if details.PlayMethod != "Transcode" || details.IsPaused == nil || !*details.IsPaused {
		t.Fatalf("details = %+v", details)
	}
	q := httptest.NewRequest("POST", "/Sessions/Playing?ItemId=7&PlayMethod=DirectStream", nil)
	if got := playbackDetailsFromRequest(q, nil).PlayMethod; got != "DirectStream" {
		t.Fatalf("query play method = %q", got)
	}
	for in, want := range map[string]string{"DirectPlay": "DirectPlay", " directstream ": "DirectStream", "bogus": "", "": ""} {
		if got := normalizePlayMethod(in); got != want {
			t.Fatalf("normalizePlayMethod(%q) = %q", in, got)
		}
	}
}

func TestTransferErrorIgnoresClientCancellation(t *testing.T) {
	r := httptest.NewRequest("GET", "/Videos/1/stream", nil)
	failure := io.ErrUnexpectedEOF
	if got := transferError(r, failure); got != failure {
		t.Fatalf("live request error = %v", got)
	}
	ctx, cancel := context.WithCancel(r.Context())
	cancel()
	if got := transferError(r.WithContext(ctx), failure); got != nil {
		t.Fatalf("client cancellation counted as error: %v", got)
	}
	if got := transferError(r, nil); got != nil {
		t.Fatalf("nil error = %v", got)
	}
}
