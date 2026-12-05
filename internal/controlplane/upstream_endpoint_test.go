package controlplane

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbschema"
	"github.com/xxxbrian/emby-auth-gateway/internal/routepolicy"
)

func TestNormalizeUpstreamURLPreservesEscapedBase(t *testing.T) {
	t.Parallel()
	paths := make(chan string, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- r.URL.EscapedPath()
		_, _ = w.Write([]byte(`{"Id":"fixture"}`))
	}))
	defer upstream.Close()
	for _, prefix := range []string{"/tenant%2fregion//%62ase", "/tenant%2f"} {
		want := upstream.URL + prefix
		got, err := NormalizeUpstreamURL(want + "/")
		if err != nil || got != want {
			t.Fatalf("NormalizeUpstreamURL(%q) = %q, %v, want %q", want+"/", got, err, want)
		}
		if _, _, _, err := probeUpstreamPublic(t.Context(), upstream.Client(), upstreamProbeRequest{baseURL: got}); err != nil {
			t.Fatal(err)
		}
		if path := <-paths; path != prefix+"/System/Info/Public" {
			t.Errorf("upstream probe path = %q, want %q", path, prefix+"/System/Info/Public")
		}
	}
}

// seedEndpointTestApp creates a test app with the canonical schema and seeds a
// default source plus one enabled default endpoint (as fresh setup would).
func seedEndpointTestApp(t *testing.T) *tests.TestApp {
	t.Helper()
	app, err := tests.NewTestAppWithConfig(core.BaseAppConfig{DataDir: t.TempDir(), EncryptionEnv: "test"})
	if err != nil {
		t.Fatalf("new test app: %v", err)
	}
	t.Cleanup(app.Cleanup)
	if err := pbschema.Ensure(app); err != nil {
		t.Fatalf("ensure schema: %v", err)
	}
	// Seed source.
	srcCollection, err := app.FindCollectionByNameOrId("upstream_sources")
	if err != nil {
		t.Fatal(err)
	}
	source := core.NewRecord(srcCollection)
	for field, value := range map[string]any{
		"key": "default", "server_id": "server", "backend_username": "backend", "backend_password": "secret",
		"backend_user_agent": "agent", "backend_authorization_client": "client", "backend_authorization_device": "device",
		"backend_authorization_device_id": "device-id", "backend_authorization_version": "1.0",
	} {
		source.Set(field, value)
	}
	if err := app.Save(source); err != nil {
		t.Fatal(err)
	}
	// Seed primary endpoint (enabled default).
	epCollection, err := app.FindCollectionByNameOrId("upstream_endpoints")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := core.NewRecord(epCollection)
	endpoint.Set("source", source.Id)
	endpoint.Set("key", "primary")
	endpoint.Set("base_url", "https://primary.example")
	endpoint.Set("enabled", true)
	endpoint.Set("is_default", true)
	if err := app.Save(endpoint); err != nil {
		t.Fatal(err)
	}
	return app
}

func endpointByKey(t *testing.T, app core.App, key string) EndpointDTO {
	t.Helper()
	state, err := LoadUpstreamState(app)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range state.Endpoints {
		if record.GetString("key") == key {
			return endpointDTOFromRecord(record)
		}
	}
	t.Fatalf("endpoint %q not found", key)
	return EndpointDTO{}
}

func TestUpsertEndpointAddsSecondEndpointAndPromotesDefault(t *testing.T) {
	app := seedEndpointTestApp(t)
	dto, err := UpsertEndpoint(context.Background(), app, EndpointUpsertInput{Key: "cf", BaseURL: "https://cf.example", Enabled: true, IsDefault: false})
	if err != nil {
		t.Fatalf("upsert cf: %v", err)
	}
	if !dto.Enabled || dto.IsDefault || dto.Key != "cf" {
		t.Fatalf("cf dto = %#v", dto)
	}
	// Promote cf to default: primary must be cleared.
	if _, err := UpsertEndpoint(context.Background(), app, EndpointUpsertInput{ID: dto.ID, Key: "cf", BaseURL: "https://cf.example", Enabled: true, IsDefault: true}); err != nil {
		t.Fatalf("promote cf: %v", err)
	}
	if got := endpointByKey(t, app, "cf"); !got.IsDefault {
		t.Fatalf("cf not default after promote: %#v", got)
	}
	if got := endpointByKey(t, app, "primary"); got.IsDefault {
		t.Fatal("primary still default after promote")
	}
	if err := validateEndpointTopologyAfterMutation(app); err != nil {
		t.Fatalf("topology invalid: %v", err)
	}
}

func TestUpsertEndpointRejectsDuplicateKeyOrURL(t *testing.T) {
	app := seedEndpointTestApp(t)
	if _, err := UpsertEndpoint(context.Background(), app, EndpointUpsertInput{Key: "cf", BaseURL: "https://cf.example", Enabled: true, IsDefault: false}); err != nil {
		t.Fatalf("add cf: %v", err)
	}
	if _, err := UpsertEndpoint(context.Background(), app, EndpointUpsertInput{Key: "cf", BaseURL: "https://other.example", Enabled: true, IsDefault: false}); !errors.Is(err, ErrEndpointInvalid) {
		t.Fatalf("duplicate key error = %v", err)
	}
	if _, err := UpsertEndpoint(context.Background(), app, EndpointUpsertInput{Key: "cf2", BaseURL: "https://cf.example", Enabled: true, IsDefault: false}); !errors.Is(err, ErrEndpointInvalid) {
		t.Fatalf("duplicate url error = %v", err)
	}
}

func TestUpsertEndpointDisablingDefaultPromotesAnother(t *testing.T) {
	app := seedEndpointTestApp(t)
	if _, err := UpsertEndpoint(context.Background(), app, EndpointUpsertInput{Key: "cf", BaseURL: "https://cf.example", Enabled: true, IsDefault: false}); err != nil {
		t.Fatal(err)
	}
	primary := endpointByKey(t, app, "primary")
	got, err := UpsertEndpoint(context.Background(), app, EndpointUpsertInput{ID: primary.ID, Key: "primary", BaseURL: primary.BaseURL, Enabled: false, IsDefault: true})
	if err != nil {
		t.Fatalf("disable primary: %v", err)
	}
	if got.Enabled || got.IsDefault || got != endpointByKey(t, app, primary.Key) {
		t.Fatalf("disable returned %+v, want the persisted disabled endpoint", got)
	}
	if got := endpointByKey(t, app, "cf"); !got.IsDefault || !got.Enabled {
		t.Fatalf("cf was not promoted: %#v", got)
	}
	if err := validateEndpointTopologyAfterMutation(app); err != nil {
		t.Fatalf("topology invalid: %v", err)
	}
}

func TestUpsertEndpointRollsBackRenameWhenRuleUpdateFails(t *testing.T) {
	t.Parallel()
	app := seedEndpointTestApp(t)
	primary := endpointByKey(t, app, "primary")
	rule, err := UpsertRouteRule(t.Context(), app, routepolicy.Rule{Path: "/Items/*", Target: primary.Key, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	writeErr := errors.New("synthetic route write failure")
	app.OnRecordUpdate("route_rules").BindFunc(func(e *core.RecordEvent) error { return writeErr })

	_, err = UpsertEndpoint(t.Context(), app, EndpointUpsertInput{
		ID: primary.ID, Key: "renamed", BaseURL: primary.BaseURL, Enabled: true, IsDefault: true,
	})
	if !errors.Is(err, writeErr) {
		t.Fatalf("rename = %v, want %v", err, writeErr)
	}
	if got := endpointByKey(t, app, primary.Key); got != primary {
		t.Errorf("rollback left endpoint %+v, want %+v", got, primary)
	}
	stored, err := app.FindRecordById("route_rules", rule.ID)
	if err != nil || stored.GetString("target") != primary.Key || !stored.GetBool("enabled") {
		t.Fatalf("rollback left rule %+v, %v, want the original enabled rule", stored, err)
	}
}

func TestUpsertEndpointReturnsAutomaticallyPromotedRecord(t *testing.T) {
	t.Parallel()
	app := seedEndpointTestApp(t)
	primary := endpointByKey(t, app, "primary")
	got, err := UpsertEndpoint(t.Context(), app, EndpointUpsertInput{
		ID: primary.ID, Key: primary.Key, BaseURL: primary.BaseURL, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !got.IsDefault || got != endpointByKey(t, app, primary.Key) {
		t.Fatalf("upsert returned %+v, want the persisted default endpoint", got)
	}
}

func TestUpsertEndpointRenamesRuleTargetsAndGuardsDisable(t *testing.T) {
	t.Parallel()
	app := seedEndpointTestApp(t)
	ctx := t.Context()
	ep, err := UpsertEndpoint(ctx, app, EndpointUpsertInput{Key: "cdn", BaseURL: "https://cdn.example", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{true, false} {
		if _, err := UpsertRouteRule(ctx, app, routepolicy.Rule{Path: "/Items/*", Target: ep.Key, Enabled: enabled}); err != nil {
			t.Fatal(err)
		}
	}
	input := EndpointUpsertInput{ID: ep.ID, Key: "edge", BaseURL: ep.BaseURL, Updated: ep.Updated}
	if _, err := UpsertEndpoint(ctx, app, input); !errors.Is(err, ErrEndpointInvalid) {
		t.Errorf("rename and disable: got %v, want ErrEndpointInvalid", err)
	}
	if got := endpointByKey(t, app, ep.Key); !got.Enabled {
		t.Fatalf("rejected edit changed the original endpoint: %+v", got)
	}
	input.Enabled = true
	if _, err := UpsertEndpoint(ctx, app, input); err != nil {
		t.Fatal(err)
	}
	rules, err := ListRouteRules(ctx, app)
	if err != nil || len(rules) != 2 {
		t.Fatalf("rules = %+v, %v, want two rules", rules, err)
	}
	for _, rule := range rules {
		if rule.Target != input.Key {
			t.Errorf("rule %s target = %q, want %q", rule.ID, rule.Target, input.Key)
		}
	}
	if rules[0].Enabled == rules[1].Enabled {
		t.Errorf("rename changed rule activation: %+v", rules)
	}
	if err := DeleteEndpoint(ctx, app, ep.ID); !errors.Is(err, ErrEndpointInvalid) {
		t.Errorf("delete renamed endpoint: got %v, want ErrEndpointInvalid", err)
	}
}

func TestDeleteEndpointProtectsDefaultAndOnlyEndpoint(t *testing.T) {
	app := seedEndpointTestApp(t)
	cf, err := UpsertEndpoint(context.Background(), app, EndpointUpsertInput{Key: "cf", BaseURL: "https://cf.example", Enabled: true, IsDefault: false})
	if err != nil {
		t.Fatal(err)
	}
	primary := endpointByKey(t, app, "primary")
	if err := DeleteEndpoint(context.Background(), app, primary.ID); !errors.Is(err, ErrEndpointInvalid) {
		t.Fatalf("delete default with others error = %v", err)
	}
	if err := DeleteEndpoint(context.Background(), app, cf.ID); err != nil {
		t.Fatalf("delete non-default: %v", err)
	}
	if err := DeleteEndpoint(context.Background(), app, primary.ID); !errors.Is(err, ErrEndpointInvalid) {
		t.Fatalf("delete only endpoint error = %v", err)
	}
}

func TestProbeEndpointWebSocket(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "websocket" {
			// Tokenless probes may still be answered 101 by permissive
			// ingress; require a token here to model credential-gated CDNs.
			if r.URL.RawQuery != "" {
				t.Error("probe sent a query string")
			}
			if r.Header.Get("X-Emby-Token") == "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Connection", "Upgrade")
			w.Header().Set("Upgrade", "websocket")
			w.WriteHeader(http.StatusSwitchingProtocols)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	// Anonymous probe fails against a credential-gated endpoint.
	if err := ProbeEndpointWebSocket(context.Background(), server.URL, "agent", ""); err == nil {
		t.Fatalf("anonymous probe unexpectedly succeeded")
	}
	// Token probe succeeds.
	if err := ProbeEndpointWebSocket(context.Background(), server.URL, "agent", "backend-token"); err != nil {
		t.Fatalf("token websocket probe failed: %v", err)
	}

	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer plain.Close()
	if err := ProbeEndpointWebSocket(context.Background(), plain.URL, "agent", "token"); err == nil || !strings.Contains(err.Error(), "101") {
		t.Fatalf("expected non-websocket probe to fail with 101 hint, got %v", err)
	}
}

func TestDeleteEndpointRejectsWhenTargetedByEnabledRule(t *testing.T) {
	app := seedEndpointTestApp(t)
	cf, err := UpsertEndpoint(context.Background(), app, EndpointUpsertInput{Key: "cf", BaseURL: "https://cf.example", Enabled: true, IsDefault: false})
	if err != nil {
		t.Fatal(err)
	}
	// Add an enabled rule targeting cf.
	if _, err := UpsertRouteRule(context.Background(), app, routepolicy.Rule{
		Method: "", Path: "/embywebsocket", Transport: routepolicy.TransportWebSocket, Target: "cf", Priority: 10, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := DeleteEndpoint(context.Background(), app, cf.ID); !errors.Is(err, ErrEndpointInvalid) || !strings.Contains(err.Error(), "route rule") {
		t.Fatalf("delete rule-targeted endpoint error = %v", err)
	}
	// Disabling the rule allows deletion.
	rules, err := ListRouteRules(context.Background(), app)
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 1 {
		t.Fatalf("rules = %d", len(rules))
	}
	if _, err := UpsertRouteRule(context.Background(), app, routepolicy.Rule{
		ID: rules[0].ID, Method: "", Path: "/embywebsocket", Transport: routepolicy.TransportWebSocket, Target: "cf", Priority: 10, Enabled: false,
	}); err != nil {
		t.Fatal(err)
	}
	if err := DeleteEndpoint(context.Background(), app, cf.ID); err != nil {
		t.Fatalf("delete after disabling rule: %v", err)
	}
}

func TestUpsertEndpointDisableRejectsWhenTargetedByEnabledRule(t *testing.T) {
	app := seedEndpointTestApp(t)
	cf, err := UpsertEndpoint(context.Background(), app, EndpointUpsertInput{Key: "cf", BaseURL: "https://cf.example", Enabled: true, IsDefault: false})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UpsertRouteRule(context.Background(), app, routepolicy.Rule{
		Method: "", Path: "/embywebsocket", Transport: routepolicy.TransportWebSocket, Target: "cf", Priority: 10, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	// Disabling cf while an enabled rule targets it must be refused.
	if _, err := UpsertEndpoint(context.Background(), app, EndpointUpsertInput{ID: cf.ID, Key: "cf", BaseURL: "https://cf.example", Enabled: false, IsDefault: false}); !errors.Is(err, ErrEndpointInvalid) || !strings.Contains(err.Error(), "route rule") {
		t.Fatalf("disable rule-targeted endpoint error = %v", err)
	}
	// After the rule is disabled, disabling the endpoint is allowed.
	rules, err := ListRouteRules(context.Background(), app)
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 1 {
		t.Fatalf("rules = %d", len(rules))
	}
	if _, err := UpsertRouteRule(context.Background(), app, routepolicy.Rule{
		ID: rules[0].ID, Method: "", Path: "/embywebsocket", Transport: routepolicy.TransportWebSocket, Target: "cf", Priority: 10, Enabled: false,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := UpsertEndpoint(context.Background(), app, EndpointUpsertInput{ID: cf.ID, Key: "cf", BaseURL: "https://cf.example", Enabled: false, IsDefault: false}); err != nil {
		t.Fatalf("disable after disabling rule: %v", err)
	}
}

func TestRecordWebSocketProbeResult(t *testing.T) {
	app := seedEndpointTestApp(t)
	primary := endpointByKey(t, app, "primary")
	if err := RecordWebSocketProbeResult(context.Background(), app, primary.ID, true, nil); err != nil {
		t.Fatalf("record probe: %v", err)
	}
	updated := endpointByKey(t, app, "primary")
	if !updated.WebSocketCapable || updated.WebSocketProbedAt == nil || updated.WebSocketProbeError != "" {
		t.Fatalf("probe not persisted: %#v", updated)
	}
	if err := RecordWebSocketProbeResult(context.Background(), app, primary.ID, false, errors.New("boom")); err != nil {
		t.Fatal(err)
	}
	updated = endpointByKey(t, app, "primary")
	if updated.WebSocketCapable || updated.WebSocketProbeError != "boom" {
		t.Fatalf("failed probe not persisted: %#v", updated)
	}
	transportErr := &url.Error{Op: "Get", URL: "https://fixture.test/diagnostic?marker=sample", Err: context.DeadlineExceeded}
	if err := RecordWebSocketProbeResult(t.Context(), app, primary.ID, false, transportErr); err != nil {
		t.Fatal(err)
	}
	updated = endpointByKey(t, app, "primary")
	if got := updated.WebSocketProbeError; strings.Contains(got, "marker") || !strings.Contains(got, context.DeadlineExceeded.Error()) {
		t.Fatalf("expected a query-free timeout diagnostic, got %q", got)
	}
	record, err := app.FindRecordById(UpstreamEndpoints, primary.ID)
	if err != nil {
		t.Fatal(err)
	}
	record.Set("websocket_probe_error", "websocket probe request failed: fixture diagnostic?marker=sample")
	if err := app.Save(record); err != nil {
		t.Fatal(err)
	}
	if got := endpointByKey(t, app, "primary").WebSocketProbeError; got != "websocket probe transport failed" {
		t.Fatalf("previously stored transport diagnostic = %q", got)
	}
}
