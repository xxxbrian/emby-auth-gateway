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

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

const (
	nextUpDefaultLimit = 20
	nextUpMaxLimit     = 100
	nextUpScanAttempts = 3
)

type nextUpResult struct {
	item     map[string]any
	seriesID string
	recency  time.Time
}

type nextUpScan struct {
	now     time.Time
	states  map[string]*domain.PlaybackState
	changes map[string][]map[string]any
	counts  []domain.ItemChildCount
}

func (s *Server) writeNextUpItems(ex *proxyExchange) {
	w, r, session := ex.w, ex.r, ex.session
	ctx, query := r.Context(), resolutionQueryKeys(r.URL.Query())
	if queryHasPersonalFilter(query, "Likes", "Dislikes", "IsFavoriteOrLikes") {
		http.Error(w, "unsupported personal filter path", http.StatusBadRequest)
		return
	}
	states, err := s.personal.ListPlaybackStates(ctx, session.GatewayUserID, domain.PlaybackStateFilter{IncludeOrphaned: true})
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		http.Error(w, "next up unavailable", http.StatusInternalServerError)
		return
	}
	page := localPageFromQuery(query)
	page.limit = min(max(intQueryFold(query, "Limit", nextUpDefaultLimit), 1), nextUpMaxLimit)
	entries, _, total := s.nextUpPage(ctx, ex, query, states, page, nil)
	if ctx.Err() == nil {
		items := s.rewritePersonalPage(ctx, ex, entries, domain.PlaybackAggregates{})
		writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": page.start})
	}
}

// nextUpPage selects one page across recommendations and any in-progress
// items. Only the latter still need the Resume pager's projection and refresh.
func (s *Server) nextUpPage(ctx context.Context, ex *proxyExchange, query url.Values, states []domain.PlaybackState, page localPage, progress []resolvedItem) ([]resolvedItem, []resolvedItem, int) {
	fallback, count := pageSlice(progress, page)
	seriesID := strings.TrimSpace(query.Get("SeriesId"))
	resume := ex.route.kind == routeResumeItems
	if ctx.Err() != nil {
		return nil, fallback, count
	}
	if !resume && seriesID == "" && !slices.ContainsFunc(states, func(state domain.PlaybackState) bool { return nextUpActive(&state) }) {
		return nil, fallback, count
	}
	upstream, err := s.personalUpstreamSnapshot(ctx, ex.session)
	if err != nil {
		return nil, fallback, count
	}
	for range nextUpScanAttempts {
		if ctx.Err() != nil {
			break
		}
		ex = ex.forUpstream(upstream)
		working := slices.Clone(states)
		scan := nextUpScan{
			now: time.Now().UTC(), states: playbackStatesByID(working), changes: map[string][]map[string]any{},
		}
		series := []string{seriesID}
		if seriesID == "" || resume {
			if snapshot := s.repairNextUpStates(ctx, ex, nextUpEpisodeQuery(query), &scan); snapshot != upstream {
				upstream = snapshot
				continue
			}
			series = activeNextUpSeries(working)
			if resume {
				series = resumeNextUpSeries(series, progress, seriesID, scan.states)
			}
		}
		results, snapshot := s.nextUpResults(ctx, ex, query, series, &scan)
		if snapshot != upstream {
			upstream = snapshot
			continue
		}
		if resume {
			results, snapshot = s.resumeRecommendations(ctx, ex, query, results, scan.states)
			if snapshot != upstream {
				upstream = snapshot
				continue
			}
		}
		paged, resumed, total := splitResumePage(progress, results, page)
		items, snapshot := s.hydrateNextUpPage(ctx, ex, query, paged, &scan)
		if ctx.Err() != nil {
			return nil, fallback, count
		}
		if snapshot != upstream {
			upstream = snapshot
			continue
		}
		var persisted map[string]*domain.PlaybackState
		if len(scan.changes) != 0 {
			ids := slices.Sorted(maps.Keys(scan.changes))
			persisted = make(map[string]*domain.PlaybackState, len(ids))
			if err := s.personal.UpdatePlaybackResolutions(ctx, ex.session.GatewayUserID, ids, func(current *domain.PlaybackState) {
				for _, item := range scan.changes[current.ItemID] {
					applyReadResolution(current, item, scan.now, ex.session.SyntheticUserID, domain.PlaybackState.ItemResolutionChangedFrom)
				}
				persisted[current.ItemID] = current
			}); err != nil {
				persisted = nil
			}
		}
		for id := range scan.changes {
			if ctx.Err() != nil {
				return nil, fallback, count
			}
			if persisted == nil {
				s.noteOverlayFailure(ctx, ex)
				delete(scan.states, id)
			} else {
				scan.states[id] = persisted[id]
			}
		}
		if len(scan.counts) != 0 && ctx.Err() == nil {
			_ = s.personal.SaveItemChildCounts(ctx, scan.counts)
		}
		entries := make([]resolvedItem, len(items))
		for index, item := range items {
			id, _ := stringField(item, "Id")
			entries[index] = resolvedItem{item: item, state: scan.states[id], upstream: upstream, outcome: resolutionKeep, recency: paged[index].recency}
		}
		return entries, resumed, total
	}
	return nil, fallback, count
}

func (s *Server) repairNextUpStates(ctx context.Context, ex *proxyExchange, query url.Values, scan *nextUpScan) upstreamRequestSnapshot {
	var enrich, orphans []*domain.PlaybackState
	for _, state := range scan.states {
		if !nextUpActive(state) || (ex.route.kind == routeResumeItems && state.IsResumable()) {
			continue
		}
		if state.OrphanedAt != nil {
			orphans = append(orphans, state)
		} else if playbackStateNeedsMetadata(state) {
			enrich = append(enrich, state)
		}
	}
	for group, pending := range [][]*domain.PlaybackState{enrich, orphans} {
		if len(pending) == 0 || ctx.Err() != nil {
			continue
		}
		slices.SortFunc(pending, func(left, right *domain.PlaybackState) int {
			if group == 0 && (left.SeriesID == "") != (right.SeriesID == "") {
				return cmp.Compare(len(left.SeriesID), len(right.SeriesID))
			}
			return cmp.Or(stateRecency(*right).Compare(stateRecency(*left)), cmp.Compare(left.ItemID, right.ItemID))
		})
		pending = pending[:min(len(pending), personalIDBatchLimit)]
		ids := make([]string, 0, len(pending))
		for _, state := range pending {
			ids = append(ids, state.ItemID)
		}
		batch, err := s.fetchIDResolutionBatch(ctx, ex, ex.upstream, query, ids)
		if batch.upstream != ex.upstream {
			return batch.upstream
		}
		if err != nil {
			continue
		}
		items := resolvedItemsByID(batch.items)
		for _, state := range pending {
			if item := items[state.ItemID]; item != nil || batch.orphanMissing {
				state.SyntheticUserID = ex.session.SyntheticUserID
				scan.observe(state, item)
			}
		}
	}
	return ex.upstream
}

func (scan *nextUpScan) observe(state *domain.PlaybackState, item map[string]any) {
	before := *state
	reconcileResolvedItem(state, item, item != nil, scan.now)
	if state.ItemResolutionChangedFrom(before) {
		scan.changes[state.ItemID] = append(scan.changes[state.ItemID], item)
	}
}

func activeNextUpSeries(states []domain.PlaybackState) []string {
	series := make(map[string]time.Time)
	for index := range states {
		state := &states[index]
		if state.SeriesID != "" && state.OrphanedAt == nil && nextUpActive(state) {
			stamp := stateRecency(*state)
			if latest, ok := series[state.SeriesID]; !ok || stamp.After(latest) {
				series[state.SeriesID] = stamp
			}
		}
	}
	// Resolve recent series first so a slow catalog still yields useful results.
	return slices.SortedFunc(maps.Keys(series), func(a, b string) int {
		return cmp.Or(series[b].Compare(series[a]), cmp.Compare(a, b))
	})
}

func nextUpActive(state *domain.PlaybackState) bool {
	kind := strings.TrimSpace(state.ItemType)
	return state.ItemID != "" && (kind == "" || strings.EqualFold(kind, "Episode")) &&
		(state.Played || state.IsResumable())
}

func (s *Server) nextUpResults(ctx context.Context, ex *proxyExchange, query url.Values, series []string, scan *nextUpScan) ([]nextUpResult, upstreamRequestSnapshot) {
	if deadline, ok := ctx.Deadline(); ok && ex.route.kind == routeResumeItems {
		// Leave room to commit verified metadata even if the scan times out.
		// Otherwise the next request must re-fetch the same unverified IDs.
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-250*time.Millisecond))
		defer cancel()
	}
	episodeQuery := nextUpEpisodeQuery(query)
	episodeQuery.Set("UserId", ex.session.SyntheticUserID)
	explicit := ex.route.kind == routeNextUp && strings.TrimSpace(query.Get("SeriesId")) != ""
	unscoped := !hasRestrictiveScope(episodeQuery)
	retained := s.nextUpEpisodes.snapshot(scan.now)
	results := make([]nextUpResult, 0, len(series))
	selectEpisode := func(id string, list nextUpEpisodeList) {
		if item, recency := scan.chooseEpisode(id, list, explicit); item != nil {
			results = append(results, nextUpResult{item: item, seriesID: id, recency: recency})
		}
	}
	// Cache hits do not occupy fetch slots in a partially warm catalog.
	missing := make([]string, 0, len(series))
	for _, id := range series {
		key := nextUpListKey(ex.upstream, id, episodeQuery)
		if items, ok := retained[key]; ok && scan.canReuseEpisodes(id, items) {
			selectEpisode(id, nextUpEpisodeList{items: items, complete: true, cached: true})
		} else {
			missing = append(missing, id)
		}
	}
	for batch := range slices.Chunk(missing, nextUpFetchConcurrency) {
		if ctx.Err() != nil {
			return nil, ex.upstream
		}
		var workers sync.WaitGroup
		var lists [nextUpFetchConcurrency]nextUpEpisodeList
		for index, id := range batch {
			workers.Go(func() {
				lists[index] = s.loadNextUpEpisodes(ctx, ex, id, episodeQuery)
			})
		}
		workers.Wait()
		for index, seriesID := range batch {
			list := lists[index]
			if ctx.Err() != nil && !list.complete {
				continue
			}
			if list.upstream != ex.upstream {
				return nil, list.upstream
			}
			if unscoped && list.learnChildCount && len(list.items) > 0 {
				scan.counts = append(scan.counts, domain.ItemChildCount{ItemID: episodeCountKey("Series", seriesID), ChildCount: len(list.items)})
			}
			selectEpisode(seriesID, list)
		}
		if ctx.Err() != nil {
			// Keep verified metadata from this batch, but never page a prefix.
			return nil, ex.upstream
		}
	}
	slices.SortFunc(results, func(left, right nextUpResult) int {
		return cmp.Or(right.recency.Compare(left.recency), cmp.Compare(left.seriesID, right.seriesID))
	})
	return results, ex.upstream
}

func (scan *nextUpScan) episodeState(seriesID string, episode map[string]any) *domain.PlaybackState {
	id, _ := stringField(episode, "Id")
	if state := scan.states[id]; state != nil && (state.SeriesID == "" || state.SeriesID == seriesID) {
		return state
	}
	return nil
}

func (scan *nextUpScan) canReuseEpisodes(seriesID string, items []map[string]any) bool {
	for _, episode := range items {
		if state := scan.episodeState(seriesID, episode); state != nil {
			preview := *state
			reconcileResolvedItem(&preview, episode, true, scan.now)
			if preview.ItemResolutionChangedFrom(*state) {
				return false
			}
		}
	}
	return true
}

func (scan *nextUpScan) chooseEpisode(seriesID string, list nextUpEpisodeList, explicit bool) (map[string]any, time.Time) {
	var recency time.Time
	last := episodeIndex{}
	active, includeSpecials := false, false
	for _, episode := range list.items {
		state := scan.episodeState(seriesID, episode)
		if state == nil {
			continue
		}
		if !list.cached {
			scan.observe(state, episode)
		}
		if state.OrphanedAt != nil || !nextUpActive(state) || !nextUpEpisodeInSeries(episode, seriesID) {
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
		state := scan.states[id]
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

func (result nextUpResult) matchesProjection(id string, projected map[string]any) bool {
	projectedID, ok := stringField(projected, "Id")
	return ok && projectedID == id && nextUpEpisodeInSeries(projected, result.seriesID) &&
		fingerprintsCompatible(itemFingerprint(result.item), itemFingerprint(projected))
}

func (s *Server) hydrateNextUpPage(ctx context.Context, ex *proxyExchange, query url.Values, page []nextUpResult, scan *nextUpScan) ([]map[string]any, upstreamRequestSnapshot) {
	items := make([]map[string]any, 0, len(page))
	for batch := range slices.Chunk(page, personalIDBatchLimit) {
		hydrated, snapshot := s.hydrateNextUpBatch(ctx, ex, query, batch, scan)
		if snapshot != ex.upstream {
			return nil, snapshot
		}
		items = append(items, hydrated...)
	}
	return items, ex.upstream
}

func (s *Server) hydrateNextUpBatch(ctx context.Context, ex *proxyExchange, query url.Values, page []nextUpResult, scan *nextUpScan) ([]map[string]any, upstreamRequestSnapshot) {
	items := make([]map[string]any, 0, len(page))
	projection := queryForIDResolution(query, true)
	for _, name := range []string{"Fields", "EnableImages", "EnableImageTypes", "ImageTypeLimit"} {
		if values := takeQueryValuesFold(projection, name); len(values) > 0 {
			projection[name] = values
		}
	}
	fields := splitFilterValues(projection["Fields"])
	requested := lowerSet(fields)
	takeQueryValuesFold(projection, "EnableUserData")
	takeQueryValuesFold(projection, "EnableUserDatas")
	projection.Set("EnableUserData", "false")
	ids := make([]string, 0, len(page))
	for _, result := range page {
		id, _ := stringField(result.item, "Id")
		ids = append(ids, id)
	}
	setIDResolutionBatch(projection, ids)
	value, status, upstream, err := s.fetchBackendJSONFrom(ctx, ex, ex.upstream, userItemsPath(ex.session.SyntheticUserID), encodeIDQuery(projection))
	if upstream != ex.upstream {
		return nil, upstream
	}
	var hydrated map[string]map[string]any
	if err == nil && status >= 200 && status < 300 {
		hydrated = resolvedItemsByID(extractItems(value))
	}
	if len(fields) == 0 {
		fields = []string{"Path", "ProviderIds", "ParentId"}
	} else if !requested["path"] {
		fields = append(fields, "Path")
	}
	projection.Set("Fields", strings.Join(fields, ","))
	projection.Del("Ids")
	projection.Set("UserId", ex.session.SyntheticUserID)
	projection.Set("Limit", "1")
	projection.Set("EnableTotalRecordCount", "false")
	for index, result := range page {
		item := maps.Clone(result.item)
		if !requested["path"] {
			delete(item, "Path")
		}
		delete(item, "ProviderIds")
		id := ids[index]
		projected := hydrated[id]
		matched := result.matchesProjection(id, projected)
		if !matched {
			projection.Set("StartItemId", id)
			projected, upstream = s.fetchNextUpEpisodeProjection(ctx, ex, result.seriesID, projection)
			if upstream != ex.upstream {
				return nil, upstream
			}
			matched = result.matchesProjection(id, projected)
		}
		if matched {
			if state := scan.states[id]; state != nil {
				scan.observe(state, projected)
			}
			for name, value := range projected {
				if strings.EqualFold(name, "UserData") || (!requested["path"] && strings.EqualFold(name, "Path")) {
					continue
				}
				item[name] = value
			}
		}
		if _, present := field(item, "ProviderIds"); !present && (len(requested) == 0 || requested["providerids"]) {
			if providers, ok := mapField(result.item, "ProviderIds"); ok {
				item["ProviderIds"] = maps.Clone(providers)
			}
		}
		items = append(items, item)
	}
	return items, upstream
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
