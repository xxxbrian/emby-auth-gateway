package domain

import (
	"errors"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPackageBoundaries(t *testing.T) {
	t.Parallel()
	const mod = "github.com/xxxbrian/emby-auth-gateway/"
	fset := token.NewFileSet()
	checkDir := func(dir string, forbidden func(string) bool) {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			parsed, err := parser.ParseFile(fset, file, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("parse %s: %v", file, err)
			}
			for _, imp := range parsed.Imports {
				if p := strings.Trim(imp.Path.Value, `"`); forbidden(p) {
					t.Errorf("%s imports forbidden %q", filepath.ToSlash(file), p)
				}
			}
		}
	}
	checkDir(".", func(p string) bool {
		return strings.HasPrefix(p, mod) || strings.Contains(p, "pocketbase") || p == "net/http"
	})
	for _, pkg := range []string{"pbstore", "controlplane", "pbsetup"} {
		checkDir(filepath.Join("..", pkg), func(p string) bool { return p == mod+"internal/gateway" })
	}
}

func TestUpstreamServerInfoUpdateValidationCountsRunes(t *testing.T) {
	t.Parallel()
	valid := UpstreamServerInfoUpdate{
		SourceID: strings.Repeat("界", upstreamSourceIDMaxLength), ServerID: strings.Repeat("界", UpstreamServerIDMaxLength),
		ServerName: strings.Repeat("界", UpstreamServerNameMaxLength), ServerVersion: strings.Repeat("界", UpstreamServerVersionMaxLength), CheckedAt: time.Now(),
	}
	if err := ValidateUpstreamServerInfoUpdate(valid); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*UpstreamServerInfoUpdate){
		func(u *UpstreamServerInfoUpdate) { u.SourceID += "界" }, func(u *UpstreamServerInfoUpdate) { u.ServerID += "界" },
		func(u *UpstreamServerInfoUpdate) { u.ServerName += "界" }, func(u *UpstreamServerInfoUpdate) { u.ServerVersion += "界" },
	} {
		u := valid
		mutate(&u)
		if err := ValidateUpstreamServerInfoUpdate(u); !errors.Is(err, ErrBadRequest) {
			t.Fatalf("unicode max+1 err = %v", err)
		}
	}
}

func TestUpstreamAuthValues(t *testing.T) {
	t.Parallel()
	if (*UpstreamRuntime)(nil).MatchesAuthConfiguration(&UpstreamRuntime{}) || (&UpstreamRuntime{}).MatchesAuthConfiguration(nil) {
		t.Fatal("MatchesAuthConfiguration accepted nil")
	}
	parsed := ParseEmbyAuthHeader(AuthHeader{Scheme: "Emby", Client: "SenPlayer", Device: "Mac", DeviceID: "dev-1", Version: "6.1.3", UserID: "u1", Token: "tok"}.String())
	if parsed.Scheme != "Emby" || parsed.Client != "SenPlayer" || parsed.DeviceID != "dev-1" || parsed.UserID != "u1" || parsed.Token != "tok" {
		t.Fatalf("AuthHeader round-trip = %+v", parsed)
	}
}
