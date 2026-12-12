package pbsetup

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSingletonSetupCommandSuccessOutput(t *testing.T) {
	app := newTestApp(t)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/System/Info/Public":
			_, _ = w.Write([]byte(`{"Id":"server"}`))
		case "/Users/AuthenticateByName":
			_, _ = w.Write([]byte(`{"AccessToken":"fixture-token","ServerId":"server","User":{"Id":"user"}}`))
		default:
			t.Errorf("unexpected upstream request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()

	upstream := NewCommand(app)
	var upstreamOutput bytes.Buffer
	upstream.SetOut(&upstreamOutput)
	upstream.SetArgs([]string{"upstream", "create", "--emby-url", backend.URL, "--backend-username", "backend", "--backend-password", "password"})
	if err := upstream.Execute(); err != nil {
		t.Fatalf("upstream create: %v", err)
	}
	if got := upstreamOutput.String(); got != "configured singleton upstream\n" {
		t.Fatalf("upstream output = %q", got)
	}

	user := NewCommand(app)
	var userOutput bytes.Buffer
	user.SetOut(&userOutput)
	user.SetArgs([]string{"user", "--gateway-username", "alice", "--gateway-password", "password", "--synthetic-user-id", "0123456789abcdef0123456789abcdef"})
	if err := user.Execute(); err != nil {
		t.Fatalf("setup user: %v", err)
	}
	if got := userOutput.String(); got != "configured gateway user \"alice\"\n" {
		t.Fatalf("user output = %q", got)
	}
}

func TestSetupCommandContainsOnlyCurrentSingletonChildren(t *testing.T) {
	app := newTestApp(t)
	setup := NewCommand(app)
	if setup.RunE == nil || setup.Args == nil {
		t.Fatal("legacy setup command must reject positional arguments")
	}
	upstreamGroup, _, err := setup.Find([]string{"upstream"})
	if err != nil || upstreamGroup.Name() != "upstream" || upstreamGroup.RunE == nil || upstreamGroup.Args == nil {
		t.Fatalf("missing safe upstream command group: %v", err)
	}
	upstream, _, err := setup.Find([]string{"upstream", "create"})
	if err != nil || upstream.Name() != "create" || upstream.Args == nil {
		t.Fatalf("missing upstream create cobra.NoArgs command: %v", err)
	}
	if children := upstreamGroup.Commands(); len(children) != 1 || children[0].Name() != "create" {
		t.Fatalf("upstream commands = %#v, want only create", children)
	}
	user, _, err := setup.Find([]string{"user"})
	if err != nil || user.Args == nil {
		t.Fatalf("missing user cobra.NoArgs command: %v", err)
	}
}
