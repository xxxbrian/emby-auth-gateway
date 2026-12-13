package adminapi

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

func TestMediaBufferStreamsPageCompletenessIsFreshPerRequest(t *testing.T) {
	for _, wiring := range []struct {
		name    string
		enabled func() bool
	}{
		{"implicit", nil},
		{"explicit", func() bool { return true }},
	} {
		t.Run(wiring.name, func(t *testing.T) {
			registry := telemetry.New(nil)
			controller := telemetry.MediaBufferControllerSnapshot{Available: true, Enabled: true, ActiveRequests: 1}
			calls := 0
			registry.SetMediaBufferProvider(func() telemetry.MediaBufferControllerSnapshot {
				calls++
				return controller
			})
			row := &adminLiveState{id: 1, snapshot: telemetry.MediaBufferLiveSnapshot{StartedAt: time.Now()}}
			if !registry.MediaBufferLive().Register(row) {
				t.Fatal("register live row")
			}
			handler, cookie := buildPhase2Handler(t, registry, wiring.enabled)
			assertPage := func(want telemetry.MediaBufferObservation, items, reads int) {
				t.Helper()
				calls = 0
				res := phase2Get(t, handler, cookie, "/admin/api/v1/media-buffer/streams")
				var page telemetry.MediaBufferLivePageDTO
				if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil {
					t.Fatal(err)
				}
				if res.Code != http.StatusOK || page.BootID != registry.BootID() || len(page.Items) != items || page.ObservationCompleteness != want || calls != reads {
					t.Fatalf("want %s, %d items and %d provider reads, got HTTP %d, %d reads, page %+v", want, items, reads, res.Code, calls, page)
				}
			}
			assertPage(telemetry.ObservationComplete, 1, 1)
			if !registry.SampleMediaBufferOnce(time.Now()) {
				t.Fatal("sample media buffer")
			}
			// Coverage must change immediately in both directions between gauge ticks.
			controller.ActiveRequests = 2
			assertPage(telemetry.ObservationLimited, 1, 1)
			controller.ActiveRequests = 1
			assertPage(telemetry.ObservationComplete, 1, 1)
			controller.Enabled = false
			assertPage(telemetry.ObservationUnavailable, 0, 1)
			registry.SetMediaBufferProvider(nil)
			if wiring.enabled == nil {
				assertPage(telemetry.ObservationUnavailable, 0, 0)
			} else {
				res := phase2Get(t, handler, cookie, "/admin/api/v1/media-buffer/streams")
				decodeEnvelope(t, res, http.StatusServiceUnavailable, "provider_unavailable")
			}
		})
	}
}
