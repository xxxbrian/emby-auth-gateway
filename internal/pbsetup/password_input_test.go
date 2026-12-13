package pbsetup

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/controlplane"
)

// Both account types must preserve spaces after removing one line ending.
const testPasswordInput = "  pa55 word!  "
const testMaxPasswordInputBytes = 64 << 10

type bootstrapSpyApp struct {
	core.App
	calls int
}

func (a *bootstrapSpyApp) Bootstrap() error {
	a.calls++
	return a.App.Bootstrap()
}

func runPasswordSetup(t *testing.T, app core.App, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := NewCommand(app)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func passwordFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type passwordSourceCase struct {
	name  string
	flags []string
	stdin string
}

func passwordSources(t *testing.T, flag string) []passwordSourceCase {
	return []passwordSourceCase{
		{"direct", []string{flag, testPasswordInput}, ""},
		{"file LF", []string{flag + "-file", passwordFile(t, testPasswordInput+"\n")}, ""},
		{"file CRLF", []string{flag + "-file", passwordFile(t, testPasswordInput+"\r\n")}, ""},
		{"file EOF", []string{flag + "-file", passwordFile(t, testPasswordInput)}, ""},
		{"stdin LF", []string{flag + "-stdin"}, testPasswordInput + "\n"},
		{"stdin CRLF", []string{flag + "-stdin"}, testPasswordInput + "\r\n"},
	}
}

func TestSetupUserPasswordInputSourcesStoreExactPassword(t *testing.T) {
	for _, tc := range passwordSources(t, "--gateway-password") {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp(t)
			args := append([]string{"user", "--gateway-username", "alice"}, tc.flags...)
			out, err := runPasswordSetup(t, app, tc.stdin, args...)
			if err != nil {
				t.Fatalf("setup user: %v", err)
			}
			if strings.Contains(out, strings.TrimSpace(testPasswordInput)) {
				t.Fatal("password in setup output")
			}
			record, err := app.FindFirstRecordByData("users", "username", "alice")
			if err != nil {
				t.Fatalf("find gateway user: %v", err)
			}
			if !record.ValidatePassword(testPasswordInput) {
				t.Fatal("stored gateway password is not the exact supplied value")
			}
		})
	}
}

func TestSetupUpstreamCreatePasswordInputSourcesSendExactPassword(t *testing.T) {
	for _, tc := range passwordSources(t, "--backend-password") {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp(t)
			var authenticated atomic.Bool
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/System/Info/Public":
					_, _ = w.Write([]byte(`{"Id":"server","ServerName":"Test Emby","Version":"4.8.0"}`))
				case "/Users/AuthenticateByName":
					var payload struct {
						Username string
						Pw       string
					}
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
						t.Errorf("decode authentication request: %v", err)
					}
					if payload.Username != "backend" || payload.Pw != testPasswordInput {
						w.WriteHeader(http.StatusUnauthorized)
						_, _ = w.Write([]byte(`{"message":"Invalid user or password"}`))
						return
					}
					authenticated.Store(true)
					_, _ = w.Write([]byte(`{"AccessToken":"probe-token","ServerId":"server","ServerName":"Test Emby","Version":"4.8.0","User":{"Id":"backend-user"}}`))
				case "/Sessions/Logout":
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected upstream request %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer backend.Close()

			args := append([]string{"upstream", "create", "--emby-url", backend.URL, "--backend-username", "backend"}, tc.flags...)
			out, err := runPasswordSetup(t, app, tc.stdin, args...)
			if err != nil {
				t.Fatalf("upstream create: %v", err)
			}
			if strings.Contains(out, strings.TrimSpace(testPasswordInput)) {
				t.Fatal("password in setup output")
			}

			if !authenticated.Load() {
				t.Fatal("expected the upstream to authenticate the supplied password")
			}
			state, err := controlplane.LoadUpstreamState(app)
			if err != nil {
				t.Fatalf("load upstream state: %v", err)
			}
			if state.Source == nil {
				t.Fatal("upstream source was not stored")
			}
			if stored := state.Source.GetString("backend_password"); stored != testPasswordInput {
				t.Fatal("stored upstream password differs from input")
			}
		})
	}
}

func TestSetupRejectsInvalidPasswordBeforeBootstrap(t *testing.T) {
	app := newTestApp(t)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("invalid password input reached the upstream")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer backend.Close()
	for _, cmd := range []struct {
		name string
		args []string
	}{
		{"gateway", []string{"user", "--gateway-username", "alice"}},
		{"backend", []string{"upstream", "create", "--emby-url", backend.URL, "--backend-username", "backend"}},
	} {
		flag := "--" + cmd.name + "-password"
		file, stdin := flag+"-file", flag+"-stdin"
		valid := passwordFile(t, testPasswordInput)
		many := testPasswordInput + "\nsecond line\n"
		large := testPasswordInput + strings.Repeat("x", testMaxPasswordInputBytes)
		for _, tc := range []struct {
			name  string
			flags []string
			input string
		}{
			{"missing", nil, ""},
			{"empty direct", []string{flag, ""}, ""},
			{"direct and file", []string{flag, testPasswordInput, file, valid}, ""},
			{"direct and stdin", []string{flag, testPasswordInput, stdin}, testPasswordInput},
			{"file and stdin", []string{file, valid, stdin}, testPasswordInput},
			{"missing file", []string{file, valid + "-missing"}, ""},
			{"empty file", []string{file, passwordFile(t, "")}, ""},
			{"newline only", []string{file, passwordFile(t, "\n")}, ""},
			{"multiline file", []string{file, passwordFile(t, many)}, ""},
			{"oversized file", []string{file, passwordFile(t, large)}, ""},
			{"empty stdin", []string{stdin}, ""},
			{"multiline stdin", []string{stdin}, many},
			{"oversized stdin", []string{stdin}, large},
		} {
			t.Run(cmd.name+"/"+tc.name, func(t *testing.T) {
				spy := &bootstrapSpyApp{App: app}
				out, err := runPasswordSetup(t, spy, tc.input, append(cmd.args, tc.flags...)...)
				if err == nil || spy.calls != 0 {
					t.Fatal("expected rejection before bootstrap")
				}
				if strings.Contains(out+err.Error(), strings.TrimSpace(testPasswordInput)) {
					t.Fatal("password in error output")
				}
			})
		}
	}
	for _, collection := range []string{"users", controlplane.UpstreamSources, controlplane.UpstreamEndpoints} {
		if n, err := app.CountRecords(collection); err != nil || n != 0 {
			t.Fatalf("%s after rejected input: rows=%d err=%v", collection, n, err)
		}
	}
}

func TestPasswordLineSizeBoundary(t *testing.T) {
	value := strings.Repeat("x", testMaxPasswordInputBytes)
	for _, suffix := range []string{"", "\n", "\r\n"} {
		got, err := readPasswordLine(strings.NewReader(value + suffix))
		if err != nil || got != value {
			t.Errorf("failed at input limit with ending %q: %v", suffix, err)
		}
		if _, err := readPasswordLine(strings.NewReader(value + "x" + suffix)); err == nil {
			t.Errorf("accepted oversized input with ending %q", suffix)
		}
	}
}
