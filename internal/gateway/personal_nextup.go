package gateway

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

func (s *Server) writeNextUpItems(ex *proxyExchange) {
	w, r, session := ex.w, ex.r, ex.session
	ctx, query := r.Context(), r.URL.Query()
	if queryHasPersonalFilter(query, "Likes", "Dislikes", "IsFavoriteOrLikes") {
		http.Error(w, "unsupported personal filter path", http.StatusBadRequest)
		return
	}
	states, err := s.store.ListPlaybackStates(ctx, session.GatewayUserID, PlaybackStateFilter{IncludeOrphaned: true})
	if err != nil {
		http.Error(w, "next up unavailable", http.StatusInternalServerError)
		return
	}
	seriesID := strings.TrimSpace(query.Get("SeriesId"))
	if seriesID == "" {
		s.repairIncompleteNextUpStates(ctx, ex, states)
	}
	series := recentlyActiveSeries(states)
	if seriesID != "" {
		series = []string{seriesID}
	}
	maxSeries := intQuery(query, "Limit", 20) + 20
	if maxSeries > 0 && len(series) > maxSeries {
		series = series[:maxSeries]
	}
	items := make([]resolvedItem, 0, len(series))
	var countItems []map[string]any
	byID := playbackStatesByID(states)
	episodeQuery := queryForIDResolution(query, false)
	now := time.Now().UTC()
	explicitSeries := seriesID != ""
	for _, id := range series {
		episodes, complete, upstream, ok := s.fetchCompleteEpisodes(ctx, ex, "/Shows/"+url.PathEscape(id)+"/Episodes", episodeQuery)
		if !ok {
			continue
		}
		if complete && len(episodes) > 0 {
			countItems = append(countItems, map[string]any{"Id": id, "Type": "Series", "RecursiveItemCount": len(episodes)})
		}
		sort.SliceStable(episodes, func(i, j int) bool {
			return episodeOrderLess(episodes[i], episodes[j])
		})
		s.reconcileNextUpEpisodes(ctx, session, byID, episodes, now)
		if !complete {
			continue
		}
		if !explicitSeries && !seriesHasEligibleNextUpActivity(states, id) {
			continue
		}
		last := lastWatchedEpisodeIndexFromItems(episodes, states)
		playedByID := nextUpPlayedItemIDs(states)
		for _, episode := range episodes {
			episodeID, _ := stringField(episode, "Id")
			if episodeID == "" || playedByID[episodeID] || !episodeAfter(episode, last) {
				continue
			}
			items = append(items, resolvedItem{item: episode, state: byID[episodeID], upstream: upstream})
			break
		}
	}
	learnChildCountsFromItems(ctx, s.store, session, countItems)
	page := localPageFromQuery(query)
	paged, total := pageSlice(items, page)
	writeJSON(w, http.StatusOK, map[string]any{
		"Items": s.rewritePersonalPage(ctx, ex, paged, PlaybackAggregates{}), "TotalRecordCount": total, "StartIndex": page.start,
	})
}

func (s *Server) repairIncompleteNextUpStates(ctx context.Context, ex *proxyExchange, states []PlaybackState) {
	ids := newestIncompleteActiveItemIDs(states, personalIDBatchLimit)
	if len(ids) == 0 {
		return
	}
	_, _ = s.resolveItemsByID(ctx, ex, itemResolutionRequest{
		ids:           ids,
		query:         ex.r.URL.Query(),
		preloaded:     playbackStatesByID(states),
		failSoftStore: true,
	})
}

func (s *Server) reconcileNextUpEpisodes(ctx context.Context, session *Session, states map[string]*PlaybackState, episodes []map[string]any, now time.Time) {
	var entries []resolvedItem
	for _, item := range episodes {
		id, _ := stringField(item, "Id")
		if state := states[id]; state != nil {
			entries = append(entries, resolvedItem{item: item, state: state})
		}
	}
	if err := s.reconcileReadStates(ctx, session, entries, now, PlaybackState.ItemResolutionChangedFrom); err != nil {
		previewUncommittedResolutions(entries, now)
	}
}

func seriesHasEligibleNextUpActivity(states []PlaybackState, seriesID string) bool {
	if seriesID == "" {
		return false
	}
	for _, state := range states {
		if state.OrphanedAt != nil || state.SeriesID != seriesID {
			continue
		}
		if state.Played || state.PlaybackPositionTicks > 0 {
			return true
		}
	}
	return false
}

func newestIncompleteActiveItemIDs(states []PlaybackState, limit int) []string {
	if limit <= 0 {
		return nil
	}
	type pair struct {
		id string
		t  time.Time
	}
	pairs := make([]pair, 0, len(states))
	for index := range states {
		state := &states[index]
		if state.ItemID == "" {
			continue
		}
		if !state.Played && state.PlaybackPositionTicks == 0 {
			continue
		}
		if !playbackStateNeedsMetadata(state) {
			continue
		}
		pairs = append(pairs, pair{id: state.ItemID, t: stateRecency(*state)})
	}
	sort.SliceStable(pairs, func(i, j int) bool { return pairs[i].t.After(pairs[j].t) })
	if len(pairs) > limit {
		pairs = pairs[:limit]
	}
	ids := make([]string, 0, len(pairs))
	for _, p := range pairs {
		ids = append(ids, p.id)
	}
	return ids
}

func nextUpPlayedItemIDs(states []PlaybackState) map[string]bool {
	played := map[string]bool{}
	for _, state := range states {
		if state.Played && state.OrphanedAt == nil && state.ItemID != "" {
			played[state.ItemID] = true
		}
	}
	return played
}

func recentlyActiveSeries(states []PlaybackState) []string {
	latest := map[string]time.Time{}
	for _, state := range states {
		if state.SeriesID == "" {
			continue
		}
		recency := stateRecency(state)
		if recency.After(latest[state.SeriesID]) {
			latest[state.SeriesID] = recency
		}
	}
	type pair struct {
		seriesID string
		time     time.Time
	}
	pairs := make([]pair, 0, len(latest))
	for seriesID, t := range latest {
		pairs = append(pairs, pair{seriesID: seriesID, time: t})
	}
	sort.SliceStable(pairs, func(i, j int) bool { return pairs[i].time.After(pairs[j].time) })
	ids := make([]string, 0, len(pairs))
	for _, p := range pairs {
		ids = append(ids, p.seriesID)
	}
	return ids
}

type episodeIndex struct {
	season  int
	episode int
	valid   bool
}

func lastWatchedEpisodeIndexFromItems(episodes []map[string]any, states []PlaybackState) episodeIndex {
	active := make(map[string]bool, len(states))
	for _, state := range states {
		if state.ItemID == "" || state.OrphanedAt != nil {
			continue
		}
		if !state.Played && state.PlaybackPositionTicks == 0 {
			continue
		}
		active[state.ItemID] = true
	}
	last := episodeIndex{}
	for _, episode := range episodes {
		id, _ := stringField(episode, "Id")
		if id == "" || !active[id] {
			continue
		}
		idx := fetchedEpisodeIndex(episode)
		if !idx.valid {
			continue
		}
		if !last.valid || indexAfter(idx, last) {
			last = idx
		}
	}
	return last
}

func episodeAfter(item map[string]any, last episodeIndex) bool {
	if !last.valid {
		return true
	}
	idx := fetchedEpisodeIndex(item)
	return idx.valid && indexAfter(idx, last)
}

func episodeOrderLess(a, b map[string]any) bool {
	ai := fetchedEpisodeIndex(a)
	bi := fetchedEpisodeIndex(b)
	if ai.valid != bi.valid {
		return ai.valid && !bi.valid
	}
	if !ai.valid {
		return false
	}
	return indexAfter(bi, ai)
}

func fetchedEpisodeIndex(item map[string]any) episodeIndex {
	episode, epOK := int64Field(item, "IndexNumber")
	season, seasonOK := int64Field(item, "ParentIndexNumber")
	if !epOK || !seasonOK {
		return episodeIndex{}
	}
	return episodeIndex{season: int(season), episode: int(episode), valid: true}
}

func indexAfter(a, b episodeIndex) bool {
	if a.season != b.season {
		return a.season > b.season
	}
	return a.episode > b.episode
}
