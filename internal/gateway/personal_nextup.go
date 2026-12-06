package gateway

import (
	"cmp"
	"context"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	nextUpDefaultLimit = 20
	nextUpMaxLimit     = 100
)

type nextUpResult struct {
	item     map[string]any
	seriesID string
	upstream upstreamRequestSnapshot
	recency  time.Time
}

func (s *Server) writeNextUpItems(ex *proxyExchange) {
	w, r, session := ex.w, ex.r, ex.session
	ctx, query := r.Context(), resolutionQueryKeys(r.URL.Query())
	if queryHasPersonalFilter(query, "Likes", "Dislikes", "IsFavoriteOrLikes") {
		http.Error(w, "unsupported personal filter path", http.StatusBadRequest)
		return
	}
	states, err := s.store.ListPlaybackStates(ctx, session.GatewayUserID, PlaybackStateFilter{IncludeOrphaned: true})
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		http.Error(w, "next up unavailable", http.StatusInternalServerError)
		return
	}
	byID := make(map[string]*PlaybackState, len(states))
	for index := range states {
		byID[states[index].ItemID] = &states[index]
	}
	seriesID := strings.TrimSpace(query.Get("SeriesId"))
	var series []string
	if seriesID != "" {
		series = []string{seriesID}
	} else {
		s.repairNextUpStates(ctx, ex, query, states, byID)
		series = activeNextUpSeries(states)
	}

	var results []nextUpResult
	if len(series) != 0 && ctx.Err() == nil {
		if upstream, err := s.personalUpstreamSnapshot(ctx, session); err == nil {
			ex = ex.forUpstream(upstream)
			results = s.nextUpResults(ctx, ex, query, series, byID)
		}
	}
	if ctx.Err() != nil {
		return
	}
	page := localPageFromQuery(query)
	page.limit = min(max(intQueryFold(query, "Limit", nextUpDefaultLimit), 1), nextUpMaxLimit)
	paged, total := pageSlice(results, page)
	items := s.hydrateNextUpPage(ctx, ex, query, paged)
	if ctx.Err() == nil {
		writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": page.start})
	}
}

func (s *Server) repairNextUpStates(ctx context.Context, ex *proxyExchange, query url.Values, states []PlaybackState, byID map[string]*PlaybackState) {
	var pending []*PlaybackState
	for index := range states {
		state := &states[index]
		if nextUpActive(state) && (state.OrphanedAt != nil || playbackStateNeedsMetadata(state)) {
			pending = append(pending, state)
		}
	}
	slices.SortFunc(pending, func(left, right *PlaybackState) int {
		return cmp.Or(stateRecency(*right).Compare(stateRecency(*left)), cmp.Compare(left.ItemID, right.ItemID))
	})
	pending = pending[:min(len(pending), personalIDBatchLimit)]
	ids := make([]string, 0, len(pending))
	for _, state := range pending {
		ids = append(ids, state.ItemID)
	}
	_, _ = s.resolveItemsByID(ctx, ex, itemResolutionRequest{
		ids:           ids,
		query:         nextUpEpisodeQuery(query),
		preloaded:     byID,
		failSoftStore: true,
	})
}

func activeNextUpSeries(states []PlaybackState) []string {
	series := make(map[string]struct{})
	for index := range states {
		state := &states[index]
		if state.SeriesID != "" && state.OrphanedAt == nil && nextUpActive(state) {
			series[state.SeriesID] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(series))
}

func nextUpActive(state *PlaybackState) bool {
	kind := strings.TrimSpace(state.ItemType)
	return state.ItemID != "" && (kind == "" || strings.EqualFold(kind, "Episode")) &&
		(state.Played || state.IsResumable())
}

func (s *Server) nextUpResults(ctx context.Context, ex *proxyExchange, query url.Values, series []string, states map[string]*PlaybackState) []nextUpResult {
	episodeQuery := nextUpEpisodeQuery(query)
	episodeQuery.Set("UserId", ex.session.SyntheticUserID)
	explicit := strings.TrimSpace(query.Get("SeriesId")) != ""
	unscoped := !hasRestrictiveScope(episodeQuery)
	results := make([]nextUpResult, 0, len(series))
	var counts []ItemChildCount
	for batch := range slices.Chunk(series, nextUpFetchConcurrency) {
		var workers sync.WaitGroup
		var lists [nextUpFetchConcurrency]nextUpEpisodeList
		for index, id := range batch {
			workers.Go(func() {
				lists[index] = s.loadNextUpEpisodes(ctx, ex, id, episodeQuery)
			})
		}
		workers.Wait()
		if ctx.Err() != nil {
			return nil
		}
		for index, seriesID := range batch {
			list := lists[index]
			if unscoped && list.learnChildCount && len(list.items) > 0 {
				counts = append(counts, ItemChildCount{ItemID: episodeCountKey("Series", seriesID), ChildCount: len(list.items)})
			}
			if item, recency := s.chooseNextUpEpisode(ctx, seriesID, list, states, explicit); item != nil {
				results = append(results, nextUpResult{item: item, seriesID: seriesID, upstream: list.upstream, recency: recency})
			}
		}
	}
	if len(counts) > 0 && ctx.Err() == nil {
		_ = s.store.SaveItemChildCounts(ctx, counts)
	}
	slices.SortFunc(results, func(left, right nextUpResult) int {
		return cmp.Or(right.recency.Compare(left.recency), cmp.Compare(left.seriesID, right.seriesID))
	})
	return results
}

func (s *Server) chooseNextUpEpisode(ctx context.Context, seriesID string, list nextUpEpisodeList, states map[string]*PlaybackState, explicit bool) (map[string]any, time.Time) {
	now, recency := time.Now().UTC(), time.Time{}
	last := episodeIndex{}
	active, includeSpecials := false, false
	for _, episode := range list.items {
		id, _ := stringField(episode, "Id")
		state := states[id]
		if state == nil || (state.SeriesID != "" && state.SeriesID != seriesID) {
			continue
		}
		outcome, _ := s.reconcileReadState(ctx, state, episode, true, now)
		if outcome != resolutionKeep || !nextUpActive(state) || !nextUpEpisodeInSeries(episode, seriesID) {
			continue
		}
		active = true
		if stamp := stateRecency(*state); stamp.After(recency) {
			recency = stamp
		}
		index := fetchedEpisodeIndex(episode)
		if index.valid && (!last.valid || indexAfter(index, last)) {
			last = index
		}
		season, hasSeason := int64Field(episode, "ParentIndexNumber")
		includeSpecials = includeSpecials || (hasSeason && season == 0)
	}
	if !list.complete || (!explicit && !active) {
		return nil, time.Time{}
	}
	var next map[string]any
	for _, episode := range list.items {
		id, _ := stringField(episode, "Id")
		state := states[id]
		if !nextUpEpisodeInSeries(episode, seriesID) || (state != nil && state.OrphanedAt == nil && state.Played) {
			continue
		}
		season, hasSeason := int64Field(episode, "ParentIndexNumber")
		index := fetchedEpisodeIndex(episode)
		if (!includeSpecials && hasSeason && season == 0) || (last.valid && (!index.valid || !indexAfter(index, last))) {
			continue
		}
		if next == nil || episodeOrderLess(episode, next) {
			next = episode
		}
	}
	return next, recency
}

func nextUpEpisodeInSeries(episode map[string]any, seriesID string) bool {
	kind, _ := stringField(episode, "Type")
	series, _ := stringField(episode, "SeriesId")
	return (kind == "" || strings.EqualFold(kind, "Episode")) && (series == "" || series == seriesID)
}

func (s *Server) hydrateNextUpPage(ctx context.Context, ex *proxyExchange, query url.Values, page []nextUpResult) []map[string]any {
	items := make([]map[string]any, 0, len(page))
	if len(page) == 0 {
		return items
	}
	projection := queryForIDResolution(query, true)
	for _, name := range []string{"Fields", "EnableImages", "EnableImageTypes", "ImageTypeLimit"} {
		if values := takeQueryValuesFold(projection, name); len(values) > 0 {
			projection[name] = values
		}
	}
	includePath := slices.ContainsFunc(splitFilterValues(projection["Fields"]), func(name string) bool {
		return strings.EqualFold(name, "Path")
	})
	takeQueryValuesFold(projection, "EnableUserData")
	takeQueryValuesFold(projection, "EnableUserDatas")
	projection.Set("EnableUserData", "false")
	ids := make([]string, 0, len(page))
	for _, result := range page {
		id, _ := stringField(result.item, "Id")
		ids = append(ids, id)
	}
	setIDResolutionBatch(projection, ids)
	value, status, upstream, err := s.fetchBackendJSONFrom(ctx, ex, ex.upstream, userItemsPath(ex.session.SyntheticUserID), projection.Encode())
	var hydrated map[string]map[string]any
	if err == nil && status >= 200 && status < 300 {
		hydrated = resolvedItemsByID(extractItems(value))
	}
	for _, result := range page {
		item := maps.Clone(result.item)
		delete(item, "Path")
		delete(item, "ProviderIds")
		id, _ := stringField(item, "Id")
		if projected := hydrated[id]; projected != nil && upstream == result.upstream &&
			nextUpEpisodeInSeries(projected, result.seriesID) && fingerprintsCompatible(itemFingerprint(result.item), itemFingerprint(projected)) {
			for name, value := range projected {
				if strings.EqualFold(name, "UserData") || (!includePath && strings.EqualFold(name, "Path")) {
					continue
				}
				item[name] = value
			}
		}
		if rewritten, ok := s.rewriteProxyJSON(ctx, ex.forUpstream(result.upstream), item).(map[string]any); ok {
			items = append(items, rewritten)
		}
	}
	return items
}

type episodeIndex struct {
	season  int
	episode int
	valid   bool
}

func episodeOrderLess(left, right map[string]any) bool {
	leftIndex, rightIndex := fetchedEpisodeIndex(left), fetchedEpisodeIndex(right)
	if leftIndex.valid != rightIndex.valid {
		return leftIndex.valid
	}
	if leftIndex != rightIndex {
		return indexAfter(rightIndex, leftIndex)
	}
	leftID, _ := stringField(left, "Id")
	rightID, _ := stringField(right, "Id")
	return leftID < rightID
}

func fetchedEpisodeIndex(item map[string]any) episodeIndex {
	episode, epOK := int64Field(item, "IndexNumber")
	season, seasonOK := int64Field(item, "ParentIndexNumber")
	if !epOK || !seasonOK {
		return episodeIndex{}
	}
	return episodeIndex{season: int(season), episode: int(episode), valid: true}
}

func indexAfter(left, right episodeIndex) bool {
	if left.season != right.season {
		return left.season > right.season
	}
	return left.episode > right.episode
}
