package gateway

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type personalQuery struct {
	rel          string
	raw          url.Values
	backend      url.Values
	filters      []personalFilter
	pathSeriesID string
	pathItemType string
	routeScoped  bool
	page         localPage
	sortBy       []string
	sortOrder    []string
}

type personalFilter struct {
	name string
	want bool
}

var personalFilterNames = [...]string{"IsPlayed", "IsUnplayed", "IsFavorite", "IsResumable", "Likes", "Dislikes", "IsFavoriteOrLikes"}

type resolvedPersonalItem struct {
	item  map[string]any
	state PlaybackState
}

func parsePersonalQuery(route proxyRoute, q url.Values) (personalQuery, error) {
	q = resolutionQueryKeys(q)
	pq := personalQuery{
		rel:       route.rel,
		raw:       q,
		backend:   cloneQuery(q),
		page:      localPageFromQuery(q),
		sortBy:    splitFilterValues(queryValuesFold(q, "SortBy")),
		sortOrder: splitFilterValues(queryValuesFold(q, "SortOrder")),
	}
	filterValues := takeQueryValuesFold(pq.backend, "Filters")
	filters := splitFilterValues(filterValues)
	remaining := make([]string, 0, len(filters))
	for _, filter := range filters {
		if name := canonicalPersonalFilter(filter); name != "" {
			pq.addFilter(name, true)
		} else {
			remaining = append(remaining, filter)
		}
	}
	if len(pq.filters) == 0 && len(filterValues) > 0 {
		pq.backend = cloneQuery(q)
	} else if len(remaining) > 0 {
		pq.backend.Set("Filters", strings.Join(remaining, ","))
	}
	for _, name := range personalFilterNames {
		if raw := takeQueryValueFold(pq.backend, name); raw != "" {
			value, err := strconv.ParseBool(raw)
			if err != nil {
				return personalQuery{}, err
			}
			pq.addFilter(name, value)
		}
	}
	pq.applyPathConstraints(route.segments)
	return pq, nil
}

func canonicalPersonalFilter(name string) string {
	for _, canonical := range personalFilterNames {
		if strings.EqualFold(name, canonical) {
			return canonical
		}
	}
	return ""
}

func takeQueryValuesFold(q url.Values, name string) []string {
	values := slices.Clip(q[name])
	q.Del(name)
	var variants []string
	for key := range q {
		if strings.EqualFold(key, name) {
			variants = append(variants, key)
		}
	}
	slices.Sort(variants)
	for _, key := range variants {
		values = append(values, q[key]...)
		q.Del(key)
	}
	return values
}

func takeQueryValueFold(q url.Values, name string) string {
	if values := takeQueryValuesFold(q, name); len(values) > 0 {
		return values[0]
	}
	return ""
}

func resolutionQueryKeys(q url.Values) url.Values {
	local := cloneQuery(q)
	for _, name := range [...]string{"MediaTypes", "IncludeItemTypes", "ExcludeItemTypes", "ParentId", "Recursive", "SeriesId"} {
		if values := takeQueryValuesFold(local, name); len(values) > 0 {
			if isLibraryScopeParam(name) || name == "SeriesId" {
				values = values[:1]
			}
			local[name] = values
		}
	}
	return local
}

func (pq *personalQuery) addFilter(name string, want bool) {
	if name == "IsUnplayed" {
		name, want = "IsPlayed", !want
	}
	pq.filters = append(pq.filters, personalFilter{name: name, want: want})
}

func (pq *personalQuery) applyPathConstraints(parts []string) {
	if len(parts) == 3 && strings.EqualFold(parts[0], "Shows") && strings.EqualFold(parts[2], "Episodes") {
		pq.pathSeriesID = parts[1]
		pq.pathItemType = "Episode"
		pq.routeScoped = true
	}
	if len(parts) == 3 && strings.EqualFold(parts[0], "Shows") && strings.EqualFold(parts[2], "Seasons") {
		pq.pathSeriesID = parts[1]
		pq.pathItemType = "Season"
		pq.routeScoped = true
	}
	if pq.pathSeriesID == "" {
		pq.pathSeriesID = strings.TrimSpace(pq.raw.Get("SeriesId"))
	}
}

func (pq personalQuery) matchesState(state PlaybackState) bool {
	liked := state.Likes != nil && *state.Likes
	for _, filter := range pq.filters {
		var matches bool
		switch filter.name {
		case "IsPlayed":
			matches = state.Played
		case "IsFavorite":
			matches = state.IsFavorite
		case "IsResumable":
			matches = state.IsResumable()
		case "Likes":
			matches = liked
		case "Dislikes":
			matches = state.Likes != nil && !*state.Likes
		case "IsFavoriteOrLikes":
			matches = state.IsFavorite || liked
		}
		if matches != filter.want {
			return false
		}
	}
	return true
}

func (pq personalQuery) matchesKnownStateStructure(state PlaybackState) bool {
	if pq.pathSeriesID != "" && state.SeriesID != "" && state.SeriesID != pq.pathSeriesID {
		return false
	}
	if pq.pathItemType != "" && state.ItemType != "" && !strings.EqualFold(state.ItemType, pq.pathItemType) {
		return false
	}
	if includeTypes := lowerSet(splitFilterValues(pq.raw["IncludeItemTypes"])); len(includeTypes) > 0 && state.ItemType != "" && !includeTypes[strings.ToLower(state.ItemType)] {
		return false
	}
	if excludeTypes := lowerSet(splitFilterValues(pq.raw["ExcludeItemTypes"])); len(excludeTypes) > 0 && excludeTypes[strings.ToLower(state.ItemType)] {
		return false
	}
	return true
}

func isClearlyNonItemEndpoint(parts []string) bool {
	if len(parts) == 0 || parts[0] == "" {
		return true
	}
	if strings.EqualFold(parts[0], "Users") {
		return len(parts) <= 2
	}
	switch strings.ToLower(parts[0]) {
	case "system", "sessions", "displaypreferences", "devices", "plugins", "scheduledtasks", "startup", "auth", "web", "swagger":
		return true
	default:
		return false
	}
}

func (s *Server) writePositivePersonalItems(ex *proxyExchange, pq personalQuery) {
	w, r, session := ex.w, ex.r, ex.session
	ctx := r.Context()
	states, err := s.store.ListPlaybackStates(ctx, session.GatewayUserID, PlaybackStateFilter{IncludeOrphaned: true})
	if err != nil {
		http.Error(w, "items unavailable", http.StatusInternalServerError)
		return
	}
	wantPlayed := slices.Contains(pq.filters, personalFilter{"IsPlayed", true})
	filterPlayed := wantPlayed || slices.Contains(pq.filters, personalFilter{"IsPlayed", false})
	if wantPlayed {
		states = addPlayedContainerCandidates(states)
	}
	requested := map[string]bool{}
	for _, id := range splitFilterValues([]string{takeQueryValueFold(pq.backend, "Ids")}) {
		requested[id] = true
	}
	candidates := make([]PlaybackState, 0, len(states))
	for _, state := range states {
		if filterPlayed && (state.ItemType == "" || isPlaybackContainer(state.ItemType)) {
			state.Played = wantPlayed
		}
		if (len(requested) == 0 || requested[state.ItemID]) && pq.matchesState(state) && pq.matchesKnownStateStructure(state) {
			candidates = append(candidates, state)
		}
	}
	if len(candidates) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": pq.page.start})
		return
	}
	sortStatesForPersonalQuery(candidates, pq)
	resolvedRaw, err := s.resolveItemsByID(ctx, ex, itemResolutionRequest{
		ids:              playbackStateIDs(candidates),
		query:            pq.raw,
		includeScope:     true,
		sortBy:           pq.sortBy,
		learnChildCounts: true,
		match: func(item map[string]any) bool {
			return itemMatchesResolutionQuery(item, pq.raw) && pq.matchesResolvedPath(item)
		},
	})
	if err != nil {
		writePersonalError(w, "items unavailable", err)
		return
	}
	// Overlay and evaluate container played status only after all batches have
	// finished reconciling episodes so series-first orders stay accurate.
	resolved := make([]resolvedPersonalItem, 0, len(resolvedRaw))
	for _, entry := range resolvedRaw {
		item, state := entry.item, entry.state
		itemType, _ := stringField(item, "Type")
		rewritten, overlayErr := s.rewriteAndOverlayJSON(ctx, ex.forUpstream(entry.upstream), item)
		item = rewritten.(map[string]any)
		if isPlaybackContainer(itemType) {
			if overlayErr != nil {
				state.Played = false
				matchesUnplayed := pq.matchesState(state)
				state.Played = true
				if pq.matchesState(state) != matchesUnplayed {
					http.Error(w, "items unavailable", http.StatusInternalServerError)
					return
				}
			}
			userData, _ := mapField(item, "UserData")
			state.Played, _ = boolField(userData, "Played")
		}
		if pq.matchesState(state) {
			resolved = append(resolved, resolvedPersonalItem{item: item, state: state})
		}
	}
	resolved, err = s.filterResolvedPersonalItemsWithBackend(ctx, ex, resolved, pq)
	if err != nil {
		writePersonalError(w, "items unavailable", err)
		return
	}
	sortResolvedPersonalItems(resolved, pq)
	paged, total := pageSlice(resolved, pq.page)
	items := make([]any, 0, len(paged))
	for _, item := range paged {
		items = append(items, item.item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": pq.page.start})
}

func addPlayedContainerCandidates(states []PlaybackState) []PlaybackState {
	seen := playbackStateSet(states)
	for _, state := range states {
		if !state.Played || isPlaybackContainer(state.ItemType) {
			continue
		}
		for _, container := range [...]PlaybackState{
			{ItemID: state.SeriesID, ItemType: "Series", UpdatedAt: stateRecency(state)},
			{ItemID: state.SeasonID, ItemType: "Season", SeriesID: state.SeriesID, UpdatedAt: stateRecency(state)},
		} {
			if container.ItemID != "" && !seen[container.ItemID] {
				seen[container.ItemID] = true
				states = append(states, container)
			}
		}
	}
	return states
}

func (s *Server) writeNegativePersonalItems(ex *proxyExchange, pq personalQuery) {
	w, r, escapedRel, session := ex.w, ex.r, ex.route.escapedRel, ex.session
	ctx := r.Context()
	states, err := s.store.ListPlaybackStates(ctx, session.GatewayUserID, PlaybackStateFilter{IncludeOrphaned: true})
	if err != nil {
		http.Error(w, "items unavailable", http.StatusInternalServerError)
		return
	}
	byID := make(map[string]*PlaybackState, len(states))
	for index := range states {
		byID[states[index].ItemID] = &states[index]
	}
	limit := pq.page.limit
	noLimit := limit <= 0
	if noLimit {
		limit = personalScanItemLimit
	}
	filterPlayed := slices.Contains(pq.filters, personalFilter{"IsPlayed", false})
	filterResumable := slices.Contains(pq.filters, personalFilter{"IsResumable", false})

	now := time.Now().UTC()
	lookupKey := negativeScanCursorKey(session.GatewayUserID, escapedRel, pq, states)
	items := []any{}
	skipped, excluded, backendStart, upstreamTotal := 0, 0, 0, -1
	estimateFromStates := pq.canEstimateNegativeTotal()
	var usedCursor, leadingRecorded, directSkip bool
	cursorUpstreamKey, cursorUpstreamTotal, lastUpstreamKey := "", -1, ""
	knownExcluded := 0
	var points []negativeScanCheckpoint
	if pq.page.start > 0 {
		if cp, upKey, upTotal, ok := s.negativeCursors.lookup(lookupKey, pq.page.start, now); ok {
			backendStart, skipped, excluded = cp.backendStart, cp.kept, cp.prefixExcluded
			usedCursor, cursorUpstreamKey, cursorUpstreamTotal = true, upKey, upTotal
			knownExcluded, estimateFromStates = cp.knownExcluded, cp.estimateFromStates
		} else if !canExcludeAnyNegativeItem(states, pq, filterPlayed, filterResumable) {
			backendStart, skipped, directSkip = pq.page.start, pq.page.start, true
		}
	}

	for fetches := 0; fetches < personalNegativeMaxFetches && len(items) < limit; fetches++ {
		if ctx.Err() != nil {
			http.Error(w, "backend unavailable", http.StatusBadGateway)
			return
		}
		batchLimit := personalScanBatchLimit
		if remainingSkip := max(pq.page.start-skipped, 0); remainingSkip > 0 {
			batchLimit = min(max(remainingSkip+(limit-len(items)), personalScanBatchLimit), personalNegativeMaxBatchLimit)
		} else if !noLimit {
			batchLimit = min(max((limit-len(items))*3, personalScanBatchLimit), personalNegativeMaxBatchLimit)
		}

		q := cloneQuery(pq.backend)
		q.Set("StartIndex", strconv.Itoa(backendStart))
		q.Set("Limit", strconv.Itoa(batchLimit))
		value, backendStatus, upstream, err := s.fetchBackendJSON(ctx, ex, escapedRel, q.Encode())
		batch := extractItems(value)
		if err != nil || backendStatus < 200 || backendStatus >= 300 || batch == nil {
			http.Error(w, "backend unavailable", http.StatusBadGateway)
			return
		}
		upKey := upstream.baseURL + "|" + upstream.userID
		gotTotal, hasTotal := totalRecordCount(value)
		if usedCursor {
			usedCursor = false
			if !hasTotal || gotTotal != cursorUpstreamTotal || upKey != cursorUpstreamKey {
				s.negativeCursors.delete(lookupKey)
				backendStart, skipped, excluded, upstreamTotal = 0, 0, 0, -1
				knownExcluded, estimateFromStates = 0, pq.canEstimateNegativeTotal()
				points, leadingRecorded = points[:0], false
				continue
			}
		}
		lastUpstreamKey = upKey
		if hasTotal && upstreamTotal < 0 {
			upstreamTotal = gotTotal
		}
		if len(batch) == 0 {
			if directSkip && upstreamTotal >= 0 {
				skipped = min(skipped, upstreamTotal)
			}
			break
		}

		batchStart := backendStart
		nb := &negativeScanBatch{
			ctx: ctx, server: s, ex: ex, userID: session.GatewayUserID, upstream: upstream,
			pq: pq, batch: batch, byID: byID, filterPlayed: filterPlayed, filterResumable: filterResumable, now: now,
		}
		if filterPlayed || filterResumable {
			nb.seriesIDs, nb.seasonIDs = aggregateItemIDs(batch)
		}

		for idx, item := range batch {
			if !pq.matchesPath(item, false) {
				estimateFromStates = false
				excluded++
				continue
			}
			id, _ := stringField(item, "Id")
			var state PlaybackState
			if stored := byID[id]; stored != nil {
				outcome, err := nb.reconcile(item, stored, PlaybackState.ItemResolutionChangedFrom)
				if err != nil {
					http.Error(w, "items unavailable", http.StatusInternalServerError)
					return
				}
				if outcome == resolutionKeep {
					state = *stored
				}
			}
			var rewritten map[string]any
			itemType, _ := stringField(item, "Type")
			if isPlaybackContainer(itemType) && (filterPlayed || (filterResumable && state.PlaybackPositionTicks > 0 && !state.HideFromResume)) {
				estimateFromStates = false
				aggregate, err := nb.containerAggregate(item, id, itemType, true)
				if err != nil {
					http.Error(w, "items unavailable", http.StatusInternalServerError)
					return
				}
				if aggregate != nil && aggregate.KnownItemCount > 0 {
					total := aggregateEpisodeTotal(item, aggregate)
					state.Played = total > 0 && aggregate.PlayedCount >= total
					if total <= 0 && aggregate.PlayedCount > 0 {
						if skipped >= pq.page.start {
							rewritten, err = nb.rewrite(item)
							if err != nil {
								http.Error(w, "items unavailable", http.StatusInternalServerError)
								return
							}
							userData, _ := mapField(rewritten, "UserData")
							state.Played, _ = boolField(userData, "Played")
						} else if count := s.fetchItemChildCount(ctx, ex, id); count > 0 {
							applyAggregateTotal(&nb.aggregates, id, count)
							_ = s.store.SaveItemChildCount(ctx, ItemChildCount{ItemID: episodeCountKey(itemType, id), ChildCount: count})
							state.Played = aggregate.PlayedCount >= count
						}
					}
				}
			}
			if !pq.matchesState(state) {
				excluded++
				continue
			}
			if !leadingRecorded && skipped == 0 && len(items) == 0 && batchStart+idx > 0 {
				points = append(points, negativeScanCheckpoint{backendStart: batchStart + idx, prefixExcluded: excluded})
				leadingRecorded = true
			}
			if skipped < pq.page.start {
				skipped++
				continue
			}
			if rewritten == nil {
				rewritten, _ = nb.rewrite(item)
			}
			items = append(items, rewritten)
			if len(items) == limit {
				points = append(points, negativeScanCheckpoint{kept: skipped + len(items), backendStart: batchStart + idx + 1, prefixExcluded: excluded})
				remaining := batch[idx+1:]
				hasContainer := slices.ContainsFunc(remaining, func(it map[string]any) bool {
					t, _ := stringField(it, "Type")
					return isPlaybackContainer(t)
				})
				if len(remaining) > 0 && (!estimateFromStates || ((filterPlayed || filterResumable) && hasContainer)) {
					offPageExcluded, sawContainerOrMismatch, err := nb.countPostPageExclusions(remaining)
					if err != nil {
						http.Error(w, "items unavailable", http.StatusInternalServerError)
						return
					}
					excluded += offPageExcluded
					if sawContainerOrMismatch {
						estimateFromStates = false
					}
				}
				break
			}
		}

		backendStart += len(batch)
		if len(items) >= limit {
			break
		}
		points = append(points, negativeScanCheckpoint{kept: skipped + len(items), backendStart: backendStart, prefixExcluded: excluded})
		if (upstreamTotal >= 0 && backendStart >= upstreamTotal) || (upstreamTotal < 0 && len(batch) < batchLimit) {
			break
		}
	}

	total := len(items)
	if upstreamTotal >= 0 {
		knownExcluded = max(knownExcluded, excluded)
		total = upstreamTotal - knownExcluded
		if estimateFromStates {
			total = min(total, estimateNegativeTotal(upstreamTotal, states, pq, filterPlayed || filterResumable))
		}
		total = max(total, skipped+len(items))
	}
	if upstreamTotal >= 0 && len(points) > 0 && lastUpstreamKey != "" {
		for index := range points {
			points[index].knownExcluded, points[index].estimateFromStates = knownExcluded, estimateFromStates
		}
		recordKey := negativeScanCursorKey(session.GatewayUserID, escapedRel, pq, states)
		s.negativeCursors.record(recordKey, lastUpstreamKey, upstreamTotal, points, time.Now().UTC())
	}
	writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": pq.page.start})
}

func canExcludeAnyNegativeItem(states []PlaybackState, pq personalQuery, filterPlayed, filterResumable bool) bool {
	if pq.pathSeriesID != "" || pq.pathItemType != "" {
		return true
	}
	return slices.ContainsFunc(states, func(st PlaybackState) bool {
		return !pq.matchesState(st) || (filterPlayed && st.Played) || (filterResumable && st.PlaybackPositionTicks > 0 && !st.HideFromResume)
	})
}

func episodeContainerMembership(state PlaybackState, seriesIDs, seasonIDs []string) [2]string {
	var ids [2]string
	if state.OrphanedAt != nil || (state.ItemType != "" && !strings.EqualFold(state.ItemType, "Episode")) {
		return ids
	}
	if slices.Contains(seriesIDs, state.SeriesID) {
		ids[0] = state.SeriesID
	}
	if slices.Contains(seasonIDs, state.SeasonID) {
		ids[1] = state.SeasonID
	}
	return ids
}

func applyContainerAggregateDelta(byID map[string]PlaybackAggregate, beforeID, afterID string, beforePlayed, afterPlayed bool) {
	if beforeID == afterID && beforePlayed == afterPlayed {
		return
	}
	if beforeID != "" {
		agg := byID[beforeID]
		agg.KnownItemCount = max(0, agg.KnownItemCount-1)
		if beforePlayed {
			agg.PlayedCount = max(0, agg.PlayedCount-1)
		}
		byID[beforeID] = agg
	}
	if afterID != "" {
		agg := byID[afterID]
		agg.KnownItemCount++
		if afterPlayed {
			agg.PlayedCount++
		}
		byID[afterID] = agg
	}
}

type negativeScanBatch struct {
	ctx                           context.Context
	server                        *Server
	ex                            *proxyExchange
	userID                        string
	upstream                      upstreamRequestSnapshot
	pq                            personalQuery
	batch                         []map[string]any
	byID                          map[string]*PlaybackState
	seriesIDs, seasonIDs          []string
	aggregates                    PlaybackAggregates
	aggregatesLoaded              bool
	reconciledFor                 map[string]bool
	filterPlayed, filterResumable bool
	now                           time.Time
}

func (b *negativeScanBatch) rewrite(item map[string]any) (map[string]any, error) {
	scoped, inferred := b.pq.scopedSeasonItem(item)
	ex := b.ex.forUpstream(b.upstream)
	value, err := b.server.rewriteAndOverlayJSON(b.ctx, ex, scoped)
	rewritten := value.(map[string]any)
	if inferred {
		if original, ok := item["SeriesId"]; ok {
			rewritten["SeriesId"] = ex.responseRewriter().rewriteJSONValue(original)
		} else {
			delete(rewritten, "SeriesId")
		}
	}
	return rewritten, err
}

func (b *negativeScanBatch) reconcile(item map[string]any, stored *PlaybackState, changed func(PlaybackState, PlaybackState) bool) (resolutionOutcome, error) {
	before := *stored
	scoped, _ := b.pq.scopedSeasonItem(item)
	outcome, err := b.server.reconcileReadStateIf(b.ctx, stored, scoped, true, b.now, changed)
	if err == nil && b.aggregatesLoaded {
		beforeMem := episodeContainerMembership(before, b.seriesIDs, b.seasonIDs)
		afterMem := episodeContainerMembership(*stored, b.seriesIDs, b.seasonIDs)
		applyContainerAggregateDelta(b.aggregates.Series, beforeMem[0], afterMem[0], before.Played, stored.Played)
		applyContainerAggregateDelta(b.aggregates.Seasons, beforeMem[1], afterMem[1], before.Played, stored.Played)
	}
	return outcome, err
}

func (b *negativeScanBatch) loadAggregates() error {
	if b.aggregatesLoaded {
		return nil
	}
	loaded, err := b.server.store.ListPlaybackAggregates(b.ctx, b.userID, b.seriesIDs, b.seasonIDs)
	if err != nil {
		return err
	}
	b.server.applyChildCountsToAggregates(b.ctx, nil, b.batch, b.seriesIDs, b.seasonIDs, &loaded)
	b.aggregates, b.aggregatesLoaded = loaded, true
	return nil
}

// containerAggregate resolves the container's episode aggregate. Before the
// page fills (persist=true), membership-changing episodes in batch are
// persisted first; post-page (persist=false) updates only the ephemeral batch
// aggregate in memory with zero store writes.
func (b *negativeScanBatch) containerAggregate(item map[string]any, containerID, containerType string, persist bool) (*PlaybackAggregate, error) {
	if persist {
		if err := b.syncBatchEpisodes(containerType, containerID, true); err != nil {
			return nil, err
		}
	}
	if err := b.loadAggregates(); err != nil {
		return nil, err
	}
	if !persist {
		_ = b.syncBatchEpisodes(containerType, containerID, false)
	}
	return aggregateForItem(item, containerID, b.aggregates), nil
}

func (b *negativeScanBatch) syncBatchEpisodes(containerType, containerID string, persist bool) error {
	key := strings.ToLower(containerType) + ":" + containerID
	if b.reconciledFor[key] {
		return nil
	}
	if b.reconciledFor == nil {
		b.reconciledFor = map[string]bool{}
	}
	b.reconciledFor[key] = true
	isSeries := strings.EqualFold(containerType, "Series")
	for _, item := range b.batch {
		id, _ := stringField(item, "Id")
		stored := b.byID[id]
		if stored == nil || !b.pq.matchesPath(item, false) {
			continue
		}
		itemType, _ := stringField(item, "Type")
		if stored.ItemType != "" && !strings.EqualFold(stored.ItemType, "Episode") && !strings.EqualFold(itemType, "Episode") {
			continue
		}
		seriesID, _ := stringField(item, "SeriesId")
		seasonID, _ := stringField(item, "SeasonId")
		if (isSeries && stored.SeriesID != containerID && seriesID != containerID) ||
			(!isSeries && stored.SeasonID != containerID && seasonID != containerID) {
			continue
		}
		if persist {
			if _, err := b.reconcile(item, stored, func(next, prev PlaybackState) bool {
				return episodeContainerMembership(next, b.seriesIDs, b.seasonIDs) != episodeContainerMembership(prev, b.seriesIDs, b.seasonIDs)
			}); err != nil {
				return err
			}
			continue
		}
		before, after := *stored, *stored
		scoped, _ := b.pq.scopedSeasonItem(item)
		reconcileResolvedItem(&after, scoped, true, b.now)
		byID, index := b.aggregates.Seasons, 1
		if isSeries {
			byID, index = b.aggregates.Series, 0
		}
		beforeID := episodeContainerMembership(before, b.seriesIDs, b.seasonIDs)[index]
		afterID := episodeContainerMembership(after, b.seriesIDs, b.seasonIDs)[index]
		if beforeID != containerID {
			beforeID = ""
		}
		if afterID != containerID {
			afterID = ""
		}
		applyContainerAggregateDelta(byID, beforeID, afterID, before.Played, after.Played)
	}
	return nil
}

// countPostPageExclusions evaluates remaining items in the already-fetched
// batch after the page fills without store writes, rewrites, or upstream
// child-count lookups.
func (b *negativeScanBatch) countPostPageExclusions(remaining []map[string]any) (int, bool, error) {
	excluded, sawContainerOrMismatch := 0, false
	for _, item := range remaining {
		if !b.pq.matchesPath(item, false) {
			sawContainerOrMismatch = true
			excluded++
			continue
		}
		id, _ := stringField(item, "Id")
		var state PlaybackState
		if stored := b.byID[id]; stored != nil {
			candidate := *stored
			scoped, _ := b.pq.scopedSeasonItem(item)
			if reconcileResolvedItem(&candidate, scoped, true, b.now) == resolutionKeep {
				state = candidate
			}
		}
		itemType, _ := stringField(item, "Type")
		if isPlaybackContainer(itemType) && (b.filterPlayed || (b.filterResumable && state.PlaybackPositionTicks > 0 && !state.HideFromResume)) {
			sawContainerOrMismatch = true
			aggregate, err := b.containerAggregate(item, id, itemType, false)
			if err != nil {
				return 0, false, err
			}
			if aggregate != nil && aggregate.KnownItemCount > 0 {
				total := aggregateEpisodeTotal(item, aggregate)
				state.Played = total > 0 && aggregate.PlayedCount >= total
			}
		}
		if !b.pq.matchesState(state) {
			excluded++
		}
	}
	return excluded, sawContainerOrMismatch, nil
}

// filterResolvedPersonalItemsWithBackend filters resolved items against
// backend-only query parameters using a minimal ID-membership query so the
// original projection and appended sort fields from Pass 1 are preserved
// without fetching or rewriting the projection twice.
func (s *Server) filterResolvedPersonalItemsWithBackend(ctx context.Context, ex *proxyExchange, items []resolvedPersonalItem, pq personalQuery) ([]resolvedPersonalItem, error) {
	session := ex.session
	if len(items) == 0 || !pq.hasBackendOnlyFilters() {
		return items, nil
	}
	allowed := make(map[string]bool, len(items))
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item.state.ItemID != "" {
			ids = append(ids, item.state.ItemID)
		}
	}
	baseQuery := queryForBackendMembership(pq.backend)
	for batchIDs := range slices.Chunk(ids, personalIDBatchLimit) {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%w: %w", errPersonalUpstream, err)
		}
		q := cloneQuery(baseQuery)
		q.Set("Ids", strings.Join(batchIDs, ","))
		q.Set("Limit", strconv.Itoa(len(batchIDs)))
		value, status, _, err := s.fetchBackendJSON(ctx, ex, userItemsPath(session.SyntheticUserID), q.Encode())
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errPersonalUpstream, err)
		}
		if status < 200 || status >= 300 {
			return nil, fmt.Errorf("%w: backend status %d", errPersonalUpstream, status)
		}
		items := extractItems(value)
		if items == nil {
			return nil, fmt.Errorf("%w: invalid item list", errPersonalUpstream)
		}
		for _, item := range items {
			if id, _ := stringField(item, "Id"); id != "" {
				allowed[id] = true
			}
		}
	}
	filtered := make([]resolvedPersonalItem, 0, len(items))
	for _, item := range items {
		if allowed[item.state.ItemID] {
			filtered = append(filtered, item)
		}
	}
	return filtered, nil
}

func (pq personalQuery) hasBackendOnlyFilters() bool {
	for name := range pq.backend {
		if isBackendOnlyPersonalQueryParam(name) {
			return true
		}
	}
	return false
}

func (pq personalQuery) canEstimateNegativeTotal() bool {
	return !hasRestrictiveScope(pq.raw) && !pq.hasBackendOnlyFilters()
}

func isBackendOnlyPersonalQueryParam(name string) bool {
	switch strings.ToLower(name) {
	case "api_key", "userid", "ids", "startindex", "limit", "sortby", "sortorder", "fields", "enableimagetypes", "imagetypelimit", "enableimages", "enableuserdata", "enableuserdatas", "enabletotalrecordcount", "mediatypes", "includeitemtypes", "excludeitemtypes", "parentid", "recursive", "seriesid":
		return false
	default:
		return true
	}
}

func queryForBackendMembership(q url.Values) url.Values {
	cloned := cloneQuery(q)
	for name := range cloned {
		if isIDResolutionProjectionParam(name) {
			cloned.Del(name)
			continue
		}
		switch strings.ToLower(name) {
		case "startindex", "limit", "sortby", "sortorder", "enabletotalrecordcount":
			cloned.Del(name)
		}
	}
	cloned.Set("EnableImages", "false")
	cloned.Set("EnableUserData", "false")
	cloned.Set("EnableTotalRecordCount", "false")
	return cloned
}

// matchesPath checks route-level series and type constraints. When strict is
// true (generic Ids resolution), rows must supply independent scope evidence.
// When strict is false on an explicitly scoped /Shows/{id}/Seasons or
// /Shows/{id}/Episodes route, omitted fields are accepted while supplied
// contradictions still exclude the row.
func (pq personalQuery) matchesPath(item map[string]any, strict bool) bool {
	allowOmitted := !strict && pq.routeScoped
	if pq.pathSeriesID != "" {
		seriesID, _ := stringField(item, "SeriesId")
		if seriesID != pq.pathSeriesID && !(allowOmitted && seriesID == "") {
			return false
		}
	}
	if pq.pathItemType != "" {
		itemType, _ := stringField(item, "Type")
		if !strings.EqualFold(itemType, pq.pathItemType) && !(allowOmitted && itemType == "") {
			return false
		}
	}
	return true
}

func (pq personalQuery) matchesResolvedPath(item map[string]any) bool {
	return pq.matchesPath(item, true)
}

func (pq personalQuery) scopedSeasonItem(item map[string]any) (map[string]any, bool) {
	if !pq.routeScoped || pq.pathItemType != "Season" {
		return item, false
	}
	if _, ok := stringField(item, "SeriesId"); ok {
		return item, false
	}
	scoped := maps.Clone(item)
	scoped["SeriesId"] = pq.pathSeriesID
	return scoped, true
}

func estimateNegativeTotal(upstreamTotal int, states []PlaybackState, pq personalQuery, aggregateFilter bool) int {
	excluded := 0
	for _, state := range states {
		if state.OrphanedAt != nil || (aggregateFilter && isPlaybackContainer(state.ItemType)) || !pq.matchesCompleteKnownStateStructure(state) {
			continue
		}
		if !pq.matchesState(state) {
			excluded++
		}
	}
	total := upstreamTotal - excluded
	if total < 0 {
		return 0
	}
	return total
}

func (pq personalQuery) matchesCompleteKnownStateStructure(state PlaybackState) bool {
	if pq.pathSeriesID != "" && state.SeriesID != pq.pathSeriesID {
		return false
	}
	if pq.pathItemType != "" && !strings.EqualFold(state.ItemType, pq.pathItemType) {
		return false
	}
	if includeTypes := lowerSet(splitFilterValues(pq.raw["IncludeItemTypes"])); len(includeTypes) > 0 && !includeTypes[strings.ToLower(state.ItemType)] {
		return false
	}
	if excludeTypes := lowerSet(splitFilterValues(pq.raw["ExcludeItemTypes"])); len(excludeTypes) > 0 && excludeTypes[strings.ToLower(state.ItemType)] {
		return false
	}
	return true
}

func sortStatesForPersonalQuery(states []PlaybackState, pq personalQuery) {
	if len(pq.sortBy) == 0 {
		sort.SliceStable(states, func(i, j int) bool { return stateRecency(states[i]).After(stateRecency(states[j])) })
	}
}

func sortResolvedPersonalItems(items []resolvedPersonalItem, pq personalQuery) {
	if len(pq.sortBy) == 0 {
		return
	}
	sort.SliceStable(items, func(i, j int) bool {
		for idx, sortName := range pq.sortBy {
			desc := sortOrderDesc(pq.sortOrder, idx)
			cmp := compareResolvedPersonalItem(items[i], items[j], sortName)
			if cmp == 0 {
				continue
			}
			if desc {
				return cmp > 0
			}
			return cmp < 0
		}
		return stateRecency(items[i].state).After(stateRecency(items[j].state))
	})
}

func compareResolvedPersonalItem(a, b resolvedPersonalItem, sortName string) int {
	switch strings.ToLower(sortName) {
	case "dateplayed", "lastplayeddate":
		return compareTime(stateRecency(a.state), stateRecency(b.state))
	case "playcount":
		return compareInt(a.state.PlayCount, b.state.PlayCount)
	}
	if av, ok := float64Field(a.item, sortName); ok {
		if bv, ok := float64Field(b.item, sortName); ok {
			return compareFloat(av, bv)
		}
	}
	av := sortStringValue(a.item, sortName)
	bv := sortStringValue(b.item, sortName)
	if av == bv {
		return 0
	}
	if av < bv {
		return -1
	}
	return 1
}

func sortStringValue(item map[string]any, sortName string) string {
	for _, name := range []string{sortName, "SortName", "Name"} {
		if v, ok := stringField(item, name); ok {
			return strings.ToLower(v)
		}
	}
	if v, ok := float64Field(item, sortName); ok {
		return strconv.FormatFloat(v, 'f', 8, 64)
	}
	return ""
}

func compareTime(a, b time.Time) int {
	if a.Equal(b) {
		return 0
	}
	if a.Before(b) {
		return -1
	}
	return 1
}

func compareInt(a, b int) int {
	if a == b {
		return 0
	}
	if a < b {
		return -1
	}
	return 1
}

func compareFloat(a, b float64) int {
	if a == b {
		return 0
	}
	if a < b {
		return -1
	}
	return 1
}

func sortOrderDesc(orders []string, idx int) bool {
	if idx < len(orders) {
		return strings.EqualFold(orders[idx], "Descending") || strings.EqualFold(orders[idx], "Desc")
	}
	if len(orders) > 0 {
		last := orders[len(orders)-1]
		return strings.EqualFold(last, "Descending") || strings.EqualFold(last, "Desc")
	}
	return false
}

func appendResolutionFields(q url.Values, sortBy []string) {
	fields := splitFilterValues(takeQueryValuesFold(q, "Fields"))
	seen := lowerSet(fields)
	for _, sortName := range sortBy {
		for _, field := range resolutionFieldsForSort(sortName) {
			if !seen[strings.ToLower(field)] {
				fields = append(fields, field)
				seen[strings.ToLower(field)] = true
			}
		}
	}
	if len(fields) > 0 {
		q.Set("Fields", strings.Join(fields, ","))
	}
}

func resolutionFieldsForSort(sortName string) []string {
	switch strings.ToLower(sortName) {
	case "datecreated":
		return []string{"DateCreated"}
	case "premieredate":
		return []string{"PremiereDate"}
	case "communityrating", "criticrating", "officialrating", "productionyear":
		return []string{sortName}
	default:
		return nil
	}
}

func totalRecordCount(value any) (int, bool) {
	obj, ok := value.(map[string]any)
	if !ok {
		return 0, false
	}
	if v, ok := int64Field(obj, "TotalRecordCount"); ok {
		return int(v), true
	}
	return 0, false
}

func learnChildCountsFromItems(ctx context.Context, store Store, session *Session, items []map[string]any) {
	if session == nil {
		return
	}
	// Dedupe by ItemID; last non-zero explicit count wins.
	byID := map[string]int{}
	order := make([]string, 0, len(items))
	for _, item := range items {
		itemID, _ := stringField(item, "Id")
		itemType, _ := stringField(item, "Type")
		count := itemChildCount(item)
		if itemID == "" || count <= 0 {
			continue
		}
		itemID = episodeCountKey(itemType, itemID)
		if _, seen := byID[itemID]; !seen {
			order = append(order, itemID)
		}
		byID[itemID] = count
	}
	if len(byID) == 0 {
		return
	}
	counts := make([]ItemChildCount, 0, len(order))
	for _, itemID := range order {
		counts = append(counts, ItemChildCount{ItemID: itemID, ChildCount: byID[itemID]})
	}
	_ = store.SaveItemChildCounts(ctx, counts)
}
