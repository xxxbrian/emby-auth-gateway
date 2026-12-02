package main

import (
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
)

func TestTrustedProxyFromSettingsFollowsSavedSettings(t *testing.T) {
	app, err := tests.NewTestAppWithConfig(core.BaseAppConfig{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("new test app: %v", err)
	}
	defer app.Cleanup()

	trusted := trustedProxyFromSettings(app)
	if got := trusted(); len(got.Headers) != 0 || got.UseLeftmostIP {
		t.Fatalf("default trusted proxy = %#v, want none", got)
	}

	settings := app.Settings()
	settings.TrustedProxy.Headers = []string{"CF-Connecting-IP", "X-Forwarded-For"}
	settings.TrustedProxy.UseLeftmostIP = true
	if err := app.Save(settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	got := trusted()
	if len(got.Headers) != 2 || got.Headers[0] != "CF-Connecting-IP" || got.Headers[1] != "X-Forwarded-For" || !got.UseLeftmostIP {
		t.Fatalf("trusted proxy after save = %#v", got)
	}
	got.Headers[0] = "mutated"
	if app.Settings().TrustedProxy.Headers[0] != "CF-Connecting-IP" {
		t.Fatal("caller mutation leaked into app settings")
	}
}
