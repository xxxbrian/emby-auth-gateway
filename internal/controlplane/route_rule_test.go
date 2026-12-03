package controlplane

import (
	"context"
	"errors"
	"testing"

	"github.com/xxxbrian/emby-auth-gateway/internal/routepolicy"
)

func TestUpsertRouteRuleKeepsHTTPTransport(t *testing.T) {
	app := seedEndpointTestApp(t)
	ctx := context.Background()
	for _, in := range []struct{ path, transport, want string }{
		{"/Items/*", " HTTP ", routepolicy.TransportHTTP},
		{"/socket", "WebSocket", routepolicy.TransportWebSocket},
		{"/any", "", routepolicy.TransportAny},
	} {
		got, err := UpsertRouteRule(ctx, app, routepolicy.Rule{Path: in.path, Transport: in.transport, Target: "primary", Priority: 10, Enabled: true})
		if err != nil {
			t.Fatalf("upsert %s: %v", in.path, err)
		}
		if got.Transport != in.want {
			t.Fatalf("upsert %s transport = %q, want %q", in.path, got.Transport, in.want)
		}
	}

	stored, err := ListRouteRules(ctx, app)
	if err != nil {
		t.Fatal(err)
	}
	rules := make([]routepolicy.Rule, 0, len(stored))
	for _, dto := range stored {
		rules = append(rules, routepolicy.Rule{ID: dto.ID, Method: dto.Method, Path: dto.Path, Transport: dto.Transport, Target: dto.Target, Priority: dto.Priority, Enabled: dto.Enabled})
	}
	if got := routepolicy.Select(rules, routepolicy.Request{Method: "GET", Path: "/Items/1", Transport: routepolicy.TransportWebSocket}); got != "" {
		t.Fatalf("HTTP-only rule matched a WebSocket upgrade: target %q", got)
	}
	if got := routepolicy.Select(rules, routepolicy.Request{Method: "GET", Path: "/Items/1", Transport: routepolicy.TransportHTTP}); got != "primary" {
		t.Fatalf("HTTP-only rule did not match an HTTP request: target %q", got)
	}
}

func TestUpsertRouteRuleRequiresEnabledTarget(t *testing.T) {
	t.Parallel()
	app := seedEndpointTestApp(t)
	ctx := t.Context()
	if _, err := UpsertEndpoint(ctx, app, EndpointUpsertInput{Key: "inactive", BaseURL: "https://inactive.example"}); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"missing", "inactive"} {
		t.Run(target, func(t *testing.T) {
			rule := routepolicy.Rule{Path: "/Items/{id}", Target: target, Enabled: true}
			if _, err := UpsertRouteRule(ctx, app, rule); !errors.Is(err, ErrInvalidInput) {
				t.Errorf("create enabled rule = %v, want ErrInvalidInput", err)
			}
			rule.Enabled = false
			staged, err := UpsertRouteRule(ctx, app, rule)
			if err != nil {
				t.Fatal(err)
			}
			rule.ID, rule.Enabled = staged.ID, true
			if _, err := UpsertRouteRule(ctx, app, rule); !errors.Is(err, ErrInvalidInput) {
				t.Errorf("enable staged rule = %v, want ErrInvalidInput", err)
			}
			saved, err := app.FindRecordById("route_rules", staged.ID)
			if err != nil || saved.GetBool("enabled") || saved.GetString("target") != target {
				t.Fatalf("staged rule changed after a rejected enable: %v, %v", saved, err)
			}
		})
	}
}
