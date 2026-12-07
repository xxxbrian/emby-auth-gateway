package controlplane

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase/core"
)

func TestGenerationRotatesOnUpdatesAndStaysOnNoop(t *testing.T) {
	t.Parallel()
	app, upstream, opts := establishedUpstream(t)
	source, _ := app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	oldGeneration := source.GetString("auth_generation_id")
	opts.BackendUsername = "changed"
	upstream.setToken("new-token")
	if _, err := ReconfigureUpstream(t.Context(), app, opts); err != nil {
		t.Fatal(err)
	}
	source, _ = app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	genCollisionAssertRotatedTuple(t, source, oldGeneration, "new-token", "user")
	generation := source.GetString("auth_generation_id")
	if _, err := ReconfigureUpstream(t.Context(), app, opts); err != nil {
		t.Fatal(err)
	}
	source, _ = app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	if source.GetString("auth_generation_id") != generation {
		t.Fatalf("no-op generation changed from %q to %q", generation, source.GetString("auth_generation_id"))
	}
}

func TestGenerationOnlyDriftCleansOnlyInvocationToken(t *testing.T) {
	t.Parallel()
	app, upstream, opts := establishedUpstream(t)
	opts.BackendUsername = "changed"
	upstream.setToken("new-token")
	source, _ := app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	opts.Gate = func(context.Context) (func(bool), error) {
		source.Set("auth_generation_id", "concurrent-generation")
		return nil, app.Save(source)
	}
	if _, err := ReconfigureUpstream(t.Context(), app, opts); !errors.Is(err, ErrUpstreamConflict) {
		t.Fatalf("generation-only drift: error = %v, want upstream conflict", err)
	}
	source, _ = app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	logouts := upstream.loggedOut()
	if source.GetString("backend_token") != "old-token" || source.GetString("auth_generation_id") != "concurrent-generation" || strings.Join(logouts, ",") != "new-token" {
		t.Fatalf("source token=%q generation=%q logouts=%q", source.GetString("backend_token"), source.GetString("auth_generation_id"), logouts)
	}
}

func genCollisionAssertRotatedTuple(t *testing.T, source *core.Record, oldGeneration, token, user string) {
	t.Helper()
	if source.GetString("backend_token") != token || source.GetString("backend_user_id") != user || source.GetString("backend_authorization_device_id") == "" || source.GetString("auth_generation_id") == "" || source.GetString("auth_generation_id") == oldGeneration {
		t.Fatalf("auth tuple was not atomically refreshed")
	}
}
