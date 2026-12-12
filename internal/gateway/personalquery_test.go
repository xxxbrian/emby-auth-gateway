package gateway

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

func TestPersonalFiltersUseLocalRatingsAndCaseFoldedQuery(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name  string
		query string
		want  []string
	}{
		{name: "favorite key", query: "isfavorite=true", want: []string{"favorite"}},
		{name: "favorite token", query: "filters=ISfAvOrItE", want: []string{"favorite"}},
		{name: "liked", query: "FiLtErS=lIkEs", want: []string{"liked"}},
		{name: "disliked", query: "Filters=dIsLiKeS", want: []string{"disliked"}},
		{name: "favorite or liked", query: "Filters=isFavoriteOrLikes", want: []string{"favorite", "liked"}},
		{name: "canonical key wins", query: "ISFAVORITE=false&IsFavorite=true&isfavorite=false", want: []string{"favorite"}},
		{name: "case variants have stable order", query: "isfavorite=true&ISFAVORITE=false", want: []string{"disliked", "liked", "no-state", "unrated"}},
		{name: "local item type constraint", query: "IsFavorite=true&includeitemtypes=Episode"},
		{name: "mixed filters", query: "filters=Dislikes&Filters=IsNotFolder&Tag=one&Tag=two", want: []string{"disliked"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var sawOrdinaryFilters atomic.Bool
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				for key, values := range query {
					switch strings.ToLower(key) {
					case "isfavorite":
						t.Errorf("upstream received personal key %q", key)
					case "filters":
						if !slices.Equal(values, []string{"IsNotFolder"}) {
							t.Errorf("upstream filters = %v, want [IsNotFolder]", values)
						}
						if !slices.Equal(query["Tag"], []string{"one", "two"}) {
							t.Errorf("upstream tags = %v, want [one two]", query["Tag"])
						}
						sawOrdinaryFilters.Store(true)
					}
				}
				ids := []string{"favorite", "liked", "disliked", "unrated", "no-state"}
				if requested := query.Get("Ids"); requested != "" {
					ids = strings.Split(requested, ",")
				}
				items := make([]map[string]any, 0, len(ids))
				for _, id := range ids {
					items = append(items, map[string]any{
						"Id": id, "Type": "Movie",
						"UserData": map[string]any{"IsFavorite": id != "favorite", "Likes": id != "liked"},
					})
				}
				writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": len(items)})
			}))
			defer upstream.Close()

			store := testStore(upstream.URL + "/emby")
			session := testSession()
			store.Sessions[session.GatewayTokenHash] = session
			liked, disliked := true, false
			for _, state := range []domain.PlaybackState{
				{ItemID: "favorite", IsFavorite: true},
				{ItemID: "liked", Likes: &liked},
				{ItemID: "disliked", Likes: &disliked},
				{ItemID: "unrated"},
			} {
				state.GatewayUserID = session.GatewayUserID
				state.SyntheticUserID = session.SyntheticUserID
				if err := store.SavePlaybackState(t.Context(), state); err != nil {
					t.Fatal(err)
				}
			}

			server := NewServer(Config{GatewayBasePath: "/emby"}, store)
			response := httptest.NewRecorder()
			server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/emby/Users/gateway-user/Items?api_key=gateway-token&"+test.query, nil))
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", response.Code, response.Body)
			}
			var page struct{ Items []any }
			decodeJSON(t, response.Body, &page)
			ids := itemIDsFromResponse(page.Items)
			slices.Sort(ids)
			if !slices.Equal(ids, test.want) {
				t.Errorf("item IDs = %v, want %v", ids, test.want)
			}
			if test.name == "mixed filters" && !sawOrdinaryFilters.Load() {
				t.Error("upstream did not receive the ordinary filters")
			}
		})
	}
}

func TestPositivePersonalFilterIntersectsExplicitIDs(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if ids := query["Ids"]; !slices.Equal(ids, []string{"requested"}) || query.Has("iDs") {
			t.Errorf("upstream Ids = %v, want only [requested]", ids)
		}
		items := make([]map[string]any, 0)
		for _, id := range strings.Split(query.Get("Ids"), ",") {
			items = append(items, map[string]any{"Id": id, "Type": "Movie"})
		}
		writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": len(items)})
	}))
	defer upstream.Close()

	store := testStore(upstream.URL + "/emby")
	session := testSession()
	store.Sessions[session.GatewayTokenHash] = session
	liked := true
	for _, id := range []string{"requested", "other"} {
		if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{
			GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID,
			ItemID: id, ItemType: "Movie", Likes: &liked,
		}); err != nil {
			t.Fatal(err)
		}
	}
	server := NewServer(Config{GatewayBasePath: "/emby"}, store)
	for _, query := range []string{"Ids=requested", "iDs=requested&Tag=local", "Ids=requested&iDs=other&Tag=local"} {
		t.Run(query, func(t *testing.T) {
			response := httptest.NewRecorder()
			server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/emby/Users/gateway-user/Items?api_key=gateway-token&Filters=Likes&"+query, nil))
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", response.Code, response.Body)
			}
			var page struct {
				Items            []any
				TotalRecordCount int
			}
			decodeJSON(t, response.Body, &page)
			if ids := itemIDsFromResponse(page.Items); !slices.Equal(ids, []string{"requested"}) || page.TotalRecordCount != 1 {
				t.Errorf("item IDs/count = %v/%d, want [requested]/1", ids, page.TotalRecordCount)
			}
		})
	}
}

func TestPersonalItemsApplyLocalUnplayedFilter(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for key := range r.URL.Query() {
			if strings.EqualFold(key, "Filters") || strings.EqualFold(key, "IsPlayed") {
				t.Errorf("upstream received personal key %q", key)
			}
		}
		writeTestJSON(w, map[string]any{
			"Items": []map[string]any{
				{"Id": "played", "Type": "Movie", "UserData": map[string]any{"Played": false}},
				{"Id": "unplayed", "Type": "Movie", "UserData": map[string]any{"Played": true}},
				{"Id": "unseen", "Type": "Movie", "UserData": map[string]any{"Played": true}},
			},
			"TotalRecordCount": 3,
		})
	}))
	defer upstream.Close()

	store := testStore(upstream.URL + "/emby")
	session := testSession()
	store.Sessions[session.GatewayTokenHash] = session
	for _, state := range []domain.PlaybackState{
		{ItemID: "played", ItemType: "Movie", Played: true},
		{ItemID: "unplayed", ItemType: "Movie", Played: false},
	} {
		state.GatewayUserID = session.GatewayUserID
		state.SyntheticUserID = session.SyntheticUserID
		if err := store.SavePlaybackState(t.Context(), state); err != nil {
			t.Fatal(err)
		}
	}
	server := NewServer(Config{GatewayBasePath: "/emby"}, store)

	for _, filter := range []string{"Filters=IsUnplayed", "filters=iSuNpLaYeD", "IsPlayed=false"} {
		t.Run(filter, func(t *testing.T) {
			response := httptest.NewRecorder()
			server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/emby/Users/gateway-user/Items?api_key=gateway-token&"+filter, nil))
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", response.Code, response.Body)
			}
			var page struct {
				Items            []any
				TotalRecordCount int
			}
			decodeJSON(t, response.Body, &page)
			if ids := itemIDsFromResponse(page.Items); !slices.Equal(ids, []string{"unplayed", "unseen"}) || page.TotalRecordCount != 2 {
				t.Fatalf("item IDs/count = %v/%d, want [unplayed unseen]/2", ids, page.TotalRecordCount)
			}
		})
	}
}

func TestPersonalContainerFiltersUseCaseFoldedLibraryScope(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if !slices.Equal(query["ParentId"], []string{"library"}) || !slices.Equal(query["Recursive"], []string{"true"}) ||
			query.Has("parentid") || query.Has("recursive") {
			t.Errorf("upstream scope = %v, want ParentId=library and Recursive=true", query)
		}
		for key := range query {
			if strings.EqualFold(key, "Filters") || strings.EqualFold(key, "Likes") {
				t.Errorf("upstream received personal key %q", key)
			}
		}
		var items []any
		ids := strings.Split(query.Get("Ids"), ",")
		for _, item := range []map[string]any{
			{"Id": "watched", "Type": "Series", "RecursiveItemCount": 1, "UserData": map[string]any{"Played": false}},
			{"Id": "unfinished", "Type": "Season", "ChildCount": 1, "UserData": map[string]any{"Played": true}},
		} {
			if query.Get("Ids") == "" || slices.Contains(ids, item["Id"].(string)) {
				items = append(items, item)
			}
		}
		writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": len(items)})
	}))
	defer upstream.Close()

	store := testStore(upstream.URL + "/emby")
	session := testSession()
	store.Sessions[session.GatewayTokenHash] = session
	disliked := false
	for _, state := range []domain.PlaybackState{
		{ItemID: "watched", ItemType: "Series", Likes: &disliked},
		{ItemID: "watched-episode", ItemType: "Episode", SeriesID: "watched", Played: true},
		{ItemID: "unfinished", ItemType: "Season", Played: true},
		{ItemID: "unfinished-episode", ItemType: "Episode", SeasonID: "unfinished"},
		{ItemID: "outside", ItemType: "Movie", Played: true, Likes: &disliked},
	} {
		state.GatewayUserID = session.GatewayUserID
		state.SyntheticUserID = session.SyntheticUserID
		if err := store.SavePlaybackState(t.Context(), state); err != nil {
			t.Fatal(err)
		}
	}
	server := NewServer(Config{GatewayBasePath: "/emby"}, store)
	for _, test := range []struct {
		filter string
		id     string
		played bool
	}{
		{filter: "filters=IsPLAYED,dIsLiKeS", id: "watched", played: true},
		{filter: "filters=iSuNpLaYeD&lIKes=false", id: "unfinished", played: false},
	} {
		t.Run(test.filter, func(t *testing.T) {
			response := httptest.NewRecorder()
			server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/emby/Users/gateway-user/Items?api_key=gateway-token&parentid=outside&ParentId=library&recursive=true&"+test.filter, nil))
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", response.Code, response.Body)
			}
			var page map[string]any
			decodeJSON(t, response.Body, &page)
			items := extractItems(page)
			if len(items) != 1 || items[0]["Id"] != test.id || page["TotalRecordCount"] != float64(1) {
				t.Fatalf("result = %v, want [%s] with total 1", page, test.id)
			}
			userData, _ := mapField(items[0], "UserData")
			if userData["Played"] != test.played {
				t.Errorf("Played = %v, want %t", userData["Played"], test.played)
			}
		})
	}
	outside, err := store.FindPlaybackState(t.Context(), session.GatewayUserID, "outside")
	if err != nil || outside == nil || outside.OrphanedAt != nil {
		t.Errorf("scoped ID resolution marked the outside item missing: %#v, %v", outside, err)
	}
}

func TestPlayedCandidatesOnlyBudgetPossibleExclusions(t *testing.T) {
	t.Parallel()
	pq := personalQuery{raw: url.Values{"IncludeItemTypes": {"Series"}}}
	states := []domain.PlaybackState{
		{ItemID: "stale", ItemType: "Series", Played: true},
		{ItemID: "unplayed", ItemType: "Episode", SeriesID: "stale"},
	}
	for i := range personalNegativeMaxFetches*personalIDBatchLimit + 1 {
		id := strconv.Itoa(i)
		states = append(states, domain.PlaybackState{ItemID: "episode-" + id, ItemType: "Episode", SeriesID: "series-" + id})
	}
	states = append(states, domain.PlaybackState{ItemID: "played", ItemType: "Episode", SeriesID: "complete", Played: true})
	for range 2 {
		candidates := pq.playedCandidates(states, 1)
		if len(candidates) != 1 || candidates["complete"].episodes.PlayedCount != 1 {
			t.Fatalf("expected only the completed series, got %d candidates", len(candidates))
		}
		slices.Reverse(states)
	}
	states = append(states, domain.PlaybackState{ItemID: "other", ItemType: "Series", Played: true})
	if pq.playedCandidates(states, 1) != nil {
		t.Error("confirmation exceeded the remaining ID budget")
	}
}

func TestPersonalPlayedTotalDoesNotUseUnscannedContainerState(t *testing.T) {
	t.Parallel()

	items := make([]map[string]any, 0, personalScanBatchLimit)
	for index := range personalScanBatchLimit {
		items = append(items, map[string]any{"Id": strconv.Itoa(index), "Type": "Movie"})
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("StartIndex") != "0" {
			t.Errorf("upstream received unexpected page query: %s", r.URL.RawQuery)
		}
		writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": len(items) + 1})
	}))
	defer upstream.Close()

	store := testStore(upstream.URL + "/emby")
	session := testSession()
	store.Sessions[session.GatewayTokenHash] = session
	for _, state := range []domain.PlaybackState{
		{ItemID: "off-page", ItemType: "Series", Played: true},
		{ItemID: "unplayed-episode", ItemType: "Episode", SeriesID: "off-page"},
	} {
		state.GatewayUserID = session.GatewayUserID
		state.SyntheticUserID = session.SyntheticUserID
		if err := store.SavePlaybackState(t.Context(), state); err != nil {
			t.Fatal(err)
		}
	}

	server := NewServer(Config{GatewayBasePath: "/emby"}, store)
	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/emby/Users/gateway-user/Items?api_key=gateway-token&IsPlayed=false&Limit=1", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body)
	}
	var page map[string]any
	decodeJSON(t, response.Body, &page)
	got := extractItems(page)
	if len(got) != 1 || got[0]["Id"] != "0" || page["TotalRecordCount"] != float64(len(items)+1) {
		t.Fatalf("result = %v, want [0] with total %d", page, len(items)+1)
	}
}

func TestPersonalFilterQueryErrors(t *testing.T) {
	t.Parallel()

	store := NewMemoryStore()
	session := testSession()
	store.Sessions[session.GatewayTokenHash] = session
	server := NewServer(Config{GatewayBasePath: "/emby"}, store)

	for _, test := range []struct {
		path string
		body string
	}{
		{path: "Artists?filters=dIsLiKeS", body: "unsupported personal filter path\n"},
		{path: "Users/gateway-user/Items/Latest?Filters=Likes", body: "unsupported personal filter path\n"},
		{path: "Users/gateway-user/Items?isplayed=maybe", body: "bad request\n"},
	} {
		t.Run(test.path, func(t *testing.T) {
			response := httptest.NewRecorder()
			server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/emby/"+test.path+"&api_key=gateway-token", nil))
			if response.Code != http.StatusBadRequest || response.Body.String() != test.body {
				t.Fatalf("response = %d %q, want 400 %q", response.Code, response.Body, test.body)
			}
		})
	}
}

func TestResumeAndNextUpRejectUnsupportedRatings(t *testing.T) {
	t.Parallel()

	store := NewMemoryStore()
	session := testSession()
	store.Sessions[session.GatewayTokenHash] = session
	server := NewServer(Config{GatewayBasePath: "/emby"}, store)
	for _, path := range []string{"/Users/gateway-user/Items/Resume", "/Shows/NextUp"} {
		for _, query := range []string{"filters=dIsLiKeS", "lIkEs=true", "isFavoriteOrLikes=false"} {
			t.Run(path+"?"+query, func(t *testing.T) {
				response := httptest.NewRecorder()
				server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/emby"+path+"?api_key=gateway-token&"+query, nil))
				const want = "unsupported personal filter path\n"
				if response.Code != http.StatusBadRequest || response.Body.String() != want {
					t.Errorf("response = %d %q, want 400 %q", response.Code, response.Body, want)
				}
			})
		}
	}
}

func TestPersonalStateWriteQueryKeysAreCaseInsensitive(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		query string
		parse func(*http.Request) (bool, bool)
		want  bool
	}{
		{query: "lIkEs=false", parse: requestLikes, want: false},
		{query: "hIDE=true", parse: requestHide, want: true},
		{query: "HIDE=false&Hide=true&hide=false", parse: requestHide, want: true},
	} {
		t.Run(test.query, func(t *testing.T) {
			value, ok := test.parse(httptest.NewRequest(http.MethodPost, "/?"+test.query, nil))
			if !ok || value != test.want {
				t.Fatalf("parsed value = %v, %v, want %v, true", value, ok, test.want)
			}
		})
	}
}

func TestLatestItemsApplyLocalPlayedQueries(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name  string
		query string
		want  string
	}{
		{name: "default", want: "unplayed"},
		{name: "played key", query: "&iSpLaYeD=true", want: "played"},
		{name: "unplayed key", query: "&isplayed=false", want: "unplayed"},
		{name: "played token", query: "&filters=isPLAYED", want: "played"},
		{name: "unplayed token", query: "&FiLtErS=IsUnplayed", want: "unplayed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				for key := range query {
					if strings.EqualFold(key, "IsPlayed") || strings.EqualFold(key, "Filters") {
						t.Errorf("upstream received personal key %q", key)
					}
				}
				if query.Get("ParentId") != "library" {
					t.Errorf("upstream ParentId = %q, want library", query.Get("ParentId"))
				}
				items := []map[string]any{
					{"Id": "unplayed", "Type": "Movie", "UserData": map[string]any{"Played": true}},
					{"Id": "played", "Type": "Movie", "UserData": map[string]any{"Played": false}},
				}
				writeTestJSON(w, items[:min(len(items), intQuery(query, "Limit", len(items)))])
			}))
			defer upstream.Close()

			store := testStore(upstream.URL + "/emby")
			session := testSession()
			store.Sessions[session.GatewayTokenHash] = session
			if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{
				GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID, ItemID: "played", Played: true,
			}); err != nil {
				t.Fatal(err)
			}

			server := NewServer(Config{GatewayBasePath: "/emby"}, store)
			response := httptest.NewRecorder()
			server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/emby/Users/gateway-user/Items/Latest?api_key=gateway-token&Limit=1&ParentId=library"+test.query, nil))
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", response.Code, response.Body)
			}
			var items []any
			decodeJSON(t, response.Body, &items)
			if ids := itemIDsFromResponse(items); !slices.Equal(ids, []string{test.want}) {
				t.Fatalf("latest item IDs = %v, want [%s]", ids, test.want)
			}
		})
	}
}
