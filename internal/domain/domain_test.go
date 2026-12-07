package domain

import (
	"errors"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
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

func TestPlaybackSemanticsAndUpstreamValidation(t *testing.T) {
	t.Parallel()
	early, late := time.Date(2026, 7, 17, 10, 0, 0, 0, time.UTC), time.Date(2026, 7, 17, 11, 0, 0, 0, time.UTC)
	yes, no := true, false
	states := []PlaybackState{
		{ID: "1", ItemID: "legacy", SeriesID: "s1", SeasonID: "se1", Played: true, IsFavorite: true, PlaybackPositionTicks: 10, LastPlayedDate: &early, UpdatedAt: early},
		{ID: "2", ItemID: "hidden", ItemType: "EPISODE", SeriesID: "s1", SeasonID: "se1", PlaybackPositionTicks: 20, HideFromResume: true, UpdatedAt: late},
		{ID: "3", ItemID: "orphan", ItemType: "Episode", SeriesID: "s1", SeasonID: "se1", Played: true, IsFavorite: true, PlaybackPositionTicks: 30, OrphanedAt: &early, LastPlayedDate: &late, UpdatedAt: early},
		{ID: "4", ItemID: "container", ItemType: "sErIeS", SeriesID: "s1", SeasonID: "se1", Played: true, IsFavorite: true, PlaybackPositionTicks: 40, LastPlayedDate: &late, UpdatedAt: late},
		{ID: "5", ItemID: "unscoped", ItemType: "Episode", Played: true, UpdatedAt: early},
	}
	for _, tc := range []struct {
		name   string
		filter PlaybackStateFilter
		want   []string
	}{
		{"resumable", PlaybackStateFilter{Resumable: &yes, Played: &yes, Favorite: &yes, SeriesID: "s1", SeasonID: "se1"}, []string{"legacy"}},
		{"orphans", PlaybackStateFilter{Resumable: &yes, IncludeOrphaned: true}, []string{"legacy", "orphan"}},
		{"non_resumable", PlaybackStateFilter{Resumable: &no, SeriesID: "s1", SeasonID: "se1"}, []string{"container", "hidden"}},
		{"containers", PlaybackStateFilter{Played: &no, IncludeContainerCandidates: true, SeriesID: "s1"}, []string{"container", "hidden", "legacy"}},
		{"unscoped", PlaybackStateFilter{Played: &yes, SeriesID: "s1", IncludeUnscoped: true}, []string{"container", "legacy", "unscoped"}},
	} {
		var got []string
		for _, s := range states {
			if tc.filter.Matches(s) {
				got = append(got, s.ItemID)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s = %v, want %v", tc.name, got, tc.want)
		}
	}
	ordered := slices.Clone(states)
	slices.SortFunc(ordered, ComparePlaybackStatesDesc)
	if got := []string{ordered[0].ItemID, ordered[1].ItemID, ordered[2].ItemID, ordered[3].ItemID, ordered[4].ItemID}; !slices.Equal(got, []string{"container", "hidden", "unscoped", "orphan", "legacy"}) {
		t.Fatalf("order = %v", got)
	}
	var agg PlaybackAggregate
	for _, s := range states {
		if s.OrphanedAt == nil && s.SeriesID == "s1" {
			agg = AddPlaybackAggregate(agg, s)
		}
	}
	if agg.KnownItemCount != 2 || agg.PlayedCount != 1 || agg.LastPlayedDate == nil || !agg.LastPlayedDate.Equal(early) || agg.LastActivityDate == nil || !agg.LastActivityDate.Equal(late) {
		t.Fatalf("aggregate = %+v", agg)
	}
	valid := UpstreamServerInfoUpdate{
		SourceID: strings.Repeat("界", upstreamSourceIDMaxLength), ServerID: strings.Repeat("界", UpstreamServerIDMaxLength),
		ServerName: strings.Repeat("界", UpstreamServerNameMaxLength), ServerVersion: strings.Repeat("界", UpstreamServerVersionMaxLength), CheckedAt: early,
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
	if (*UpstreamRuntime)(nil).MatchesAuthConfiguration(&UpstreamRuntime{}) || (&UpstreamRuntime{}).MatchesAuthConfiguration(nil) {
		t.Fatal("MatchesAuthConfiguration accepted nil")
	}
	parsed := ParseEmbyAuthHeader(AuthHeader{Scheme: "Emby", Client: "SenPlayer", Device: "Mac", DeviceID: "dev-1", Version: "6.1.3", UserID: "u1", Token: "tok"}.String())
	if parsed.Scheme != "Emby" || parsed.Client != "SenPlayer" || parsed.DeviceID != "dev-1" || parsed.UserID != "u1" || parsed.Token != "tok" {
		t.Fatalf("AuthHeader round-trip = %+v", parsed)
	}
}
