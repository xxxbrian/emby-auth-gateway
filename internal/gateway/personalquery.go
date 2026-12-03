package gateway

import (
	"context"
	"errors"
	"fmt"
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
	start        int
	limit        int
	sortBy       []string
	sortOrder    []string
}

type personalFilter struct {
	name  string
	match bool
}

type resolvedPersonalItem struct {
	item  map[string]any
	state PlaybackState
}

func parsePersonalQuery(rel string, q url.Values) (personalQuery, error) {
	q = resolutionQueryKeys(q)
	pq := personalQuery{
		rel:       rel,
		raw:       q,
		backend:   cloneQuery(q),
		start:     intQuery(q, "StartIndex", 0),
		limit:     intQuery(q, "Limit", 0),
		sortBy:    splitFilterValues(q["SortBy"]),
		sortOrder: splitFilterValues(q["SortOrder"]),
	}
	filters := splitFilterValues(queryValuesFold(q, "Filters"))
	remaining := make([]string, 0, len(filters))
	for _, filter := range filters {
		if name := canonicalPersonalFilter(filter); name != "" {
			pq.addFilter(name, true)
		} else {
			remaining = append(remaining, filter)
		}
	}
	hasPersonalTokens := len(pq.filters) > 0
	boolFilters := map[string]struct{}{}
	for key := range q {
		if name := canonicalPersonalFilter(key); name != "" {
			boolFilters[name] = struct{}{}
			pq.backend.Del(key)
		} else if hasPersonalTokens && strings.EqualFold(key, "Filters") {
			pq.backend.Del(key)
		}
	}
	if hasPersonalTokens && len(remaining) > 0 {
		pq.backend.Set("Filters", strings.Join(remaining, ","))
	}
	for name := range boolFilters {
		raw := queryValueFold(q, name)
		if raw == "" {
			continue
		}
		value, err := strconv.ParseBool(raw)
		if err != nil {
			return personalQuery{}, err
		}
		pq.addFilter(name, value)
	}
	pq.applyPathConstraints(rel)
	return pq, nil
}

func canonicalPersonalFilter(name string) string {
	for _, canonical := range [...]string{"IsPlayed", "IsUnplayed", "IsFavorite", "IsResumable", "Likes", "Dislikes", "IsFavoriteOrLikes"} {
		if strings.EqualFold(name, canonical) {
			return canonical
		}
	}
	return ""
}

func queryValuesFold(q url.Values, name string) []string {
	values := q[name]
	var variants []string
	for key := range q {
		if key != name && strings.EqualFold(key, name) {
			variants = append(variants, key)
		}
	}
	if len(variants) == 0 {
		return values
	}
	sort.Strings(variants)
	values = append([]string(nil), values...)
	for _, key := range variants {
		values = append(values, q[key]...)
	}
	return values
}

func queryValueFold(q url.Values, name string) string {
	if values := queryValuesFold(q, name); len(values) > 0 {
		return values[0]
	}
	return ""
}

func resolutionQueryKeys(q url.Values) url.Values {
	local := cloneQuery(q)
	for _, name := range [...]string{"MediaTypes", "IncludeItemTypes", "ExcludeItemTypes", "ParentId", "Recursive", "SeriesId"} {
		if values := queryValuesFold(q, name); len(values) > 0 {
			if isLibraryScopeParam(name) || name == "SeriesId" {
				values = values[:1]
			}
			local[name] = values
		}
		for key := range local {
			if key != name && strings.EqualFold(key, name) {
				local.Del(key)
			}
		}
	}
	return local
}

func (pq *personalQuery) addFilter(name string, match bool) {
	if name == "IsUnplayed" {
		name, match = "IsPlayed", !match
	}
	pq.filters = append(pq.filters, personalFilter{name: name, match: match})
}

func (pq *personalQuery) applyPathConstraints(rel string) {
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	if len(parts) == 3 && strings.EqualFold(parts[0], "Shows") && strings.EqualFold(parts[2], "Episodes") {
		pq.pathSeriesID = parts[1]
		pq.pathItemType = "Episode"
	}
	if len(parts) == 3 && strings.EqualFold(parts[0], "Shows") && strings.EqualFold(parts[2], "Seasons") {
		pq.pathSeriesID = parts[1]
		pq.pathItemType = "Season"
	}
	if pq.pathSeriesID == "" {
		pq.pathSeriesID = strings.TrimSpace(pq.raw.Get("SeriesId"))
	}
}

func (pq personalQuery) hasPositive() bool {
	for _, filter := range pq.filters {
		if filter.match {
			return true
		}
	}
	return false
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
		if matches != filter.match {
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

func isAllowedPersonalItemListPath(rel string) bool {
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return false
	}
	if len(parts) == 3 && strings.EqualFold(parts[0], "Users") && strings.EqualFold(parts[2], "Items") {
		return true
	}
	if len(parts) == 1 && strings.EqualFold(parts[0], "Items") {
		return true
	}
	if len(parts) == 3 && strings.EqualFold(parts[0], "Shows") && (strings.EqualFold(parts[2], "Episodes") || strings.EqualFold(parts[2], "Seasons")) {
		return true
	}
	return false
}

func isClearlyNonItemEndpoint(rel string) bool {
	parts := strings.Split(strings.Trim(rel, "/"), "/")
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

func (s *Server) writePositivePersonalItems(w http.ResponseWriter, r *http.Request, rel string, session *Session, gatewayToken string, pq personalQuery) {
	states, err := s.store.ListPlaybackStates(r.Context(), session.GatewayUserID, PlaybackStateFilter{IncludeOrphaned: true})
	if err != nil {
		http.Error(w, "items unavailable", http.StatusInternalServerError)
		return
	}
	wantPlayed := slices.Contains(pq.filters, personalFilter{"IsPlayed", true})
	filterPlayed := wantPlayed || slices.Contains(pq.filters, personalFilter{"IsPlayed", false})
	if wantPlayed {
		states = addPlayedContainerCandidates(states)
	}
	candidates := make([]PlaybackState, 0, len(states))
	for _, state := range states {
		if filterPlayed && (state.ItemType == "" || isPlaybackContainer(state.ItemType)) {
			state.Played = wantPlayed
		}
		if pq.matchesState(state) && pq.matchesKnownStateStructure(state) {
			candidates = append(candidates, state)
		}
	}
	if len(candidates) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": pq.start})
		return
	}
	sortStatesForPersonalQuery(candidates, pq)
	ids := playbackStateIDs(candidates)
	resolved, err := s.resolvePersonalItemsByID(r.Context(), r, session, gatewayToken, ids, pq)
	if err != nil {
		if errors.Is(err, ErrStoreUnavailable) {
			http.Error(w, "items unavailable", http.StatusInternalServerError)
			return
		}
		http.Error(w, "backend unavailable", http.StatusBadGateway)
		return
	}
	resolved, err = s.filterResolvedPersonalItemsWithBackend(r.Context(), r, session, gatewayToken, resolved, pq)
	if err != nil {
		http.Error(w, "backend unavailable", http.StatusBadGateway)
		return
	}
	sortResolvedPersonalItems(resolved, pq)
	total := len(resolved)
	paged := pageResolvedPersonalItems(resolved, pq)
	items := make([]any, 0, len(paged))
	for _, item := range paged {
		items = append(items, item.item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": pq.start})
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

func (s *Server) writeNegativePersonalItems(w http.ResponseWriter, r *http.Request, escapedRel string, session *Session, gatewayToken string, pq personalQuery) {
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
	limit := pq.limit
	noLimit := limit <= 0
	batchLimit := limit * 3
	if noLimit {
		limit = personalScanItemLimit
		batchLimit = personalScanBatchLimit
	}
	if batchLimit < personalScanBatchLimit {
		batchLimit = personalScanBatchLimit
	}
	items := []any{}
	skipped := 0
	scanned := 0
	excluded := 0
	estimateFromStates := pq.canEstimateNegativeTotal()
	backendStart := 0
	status := http.StatusOK
	upstreamTotal := -1
	now := time.Now().UTC()
	filterPlayed := slices.Contains(pq.filters, personalFilter{"IsPlayed", false})
	filterResumable := slices.Contains(pq.filters, personalFilter{"IsResumable", false})
	for scanned < personalScanItemLimit && len(items) < limit {
		q := cloneQuery(pq.backend)
		q.Set("StartIndex", strconv.Itoa(backendStart))
		q.Set("Limit", strconv.Itoa(batchLimit))
		value, backendStatus, upstream, err := s.fetchBackendJSON(ctx, r, escapedRel, q.Encode(), session, gatewayToken)
		if err != nil {
			http.Error(w, "backend unavailable", http.StatusBadGateway)
			return
		}
		status = backendStatus
		if total, ok := totalRecordCount(value); ok && upstreamTotal < 0 {
			upstreamTotal = total
		}
		batch := extractItems(value)
		batch = batch[:min(len(batch), personalScanItemLimit-scanned)]
		if len(batch) == 0 {
			break
		}
		var seriesIDs, seasonIDs []string
		if filterPlayed || filterResumable {
			seriesIDs, seasonIDs = aggregateItemIDs(batch)
		}
		if len(seriesIDs)+len(seasonIDs) > 0 {
			containerMembership := func(state PlaybackState) [2]string {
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
			for _, item := range batch {
				id, _ := stringField(item, "Id")
				stored := byID[id]
				if stored == nil || !pq.matchesResolvedPath(item) {
					continue
				}
				itemType, _ := stringField(item, "Type")
				if stored.ItemType != "" && !strings.EqualFold(stored.ItemType, "Episode") && !strings.EqualFold(itemType, "Episode") {
					continue
				}
				seriesID, _ := stringField(item, "SeriesId")
				seasonID, _ := stringField(item, "SeasonId")
				if slices.Contains(seriesIDs, stored.SeriesID) || slices.Contains(seriesIDs, seriesID) ||
					slices.Contains(seasonIDs, stored.SeasonID) || slices.Contains(seasonIDs, seasonID) {
					resolved := *stored
					reconcileResolvedItem(&resolved, item, true, now)
					if containerMembership(resolved) == containerMembership(*stored) {
						continue
					}
					if err := s.store.SavePlaybackResolution(ctx, resolved); err != nil {
						http.Error(w, "items unavailable", http.StatusInternalServerError)
						return
					}
					*stored = resolved
				}
			}
		}
		var aggregates PlaybackAggregates
		rewrite := func(item map[string]any) any {
			return s.rewriteProxyJSONValueForRequestWithSnapshot(ctx, r, item, session, upstream, gatewayToken, s.gatewayBaseForRequest(r))
		}
		for _, item := range batch {
			scanned++
			if !pq.matchesResolvedPath(item) {
				excluded++
				continue
			}
			id, _ := stringField(item, "Id")
			inPage := len(items) < limit
			var state PlaybackState
			if stored := byID[id]; stored != nil {
				before := *stored
				outcome := reconcileResolvedItem(stored, item, true, now)
				if inPage && stored.ItemResolutionChangedFrom(before) {
					if err := s.store.SavePlaybackResolution(ctx, *stored); err != nil {
						http.Error(w, "items unavailable", http.StatusInternalServerError)
						return
					}
				}
				if outcome == resolutionKeep {
					state = *stored
				}
			}
			var rewritten map[string]any
			itemType, _ := stringField(item, "Type")
			if isPlaybackContainer(itemType) && (filterPlayed || (filterResumable && state.PlaybackPositionTicks > 0 && !state.HideFromResume)) {
				estimateFromStates = false
				if aggregates.Series == nil {
					aggregates, err = s.store.ListPlaybackAggregates(ctx, session.GatewayUserID, seriesIDs, seasonIDs)
					if err != nil {
						http.Error(w, "items unavailable", http.StatusInternalServerError)
						return
					}
					s.applyChildCountsToAggregates(ctx, nil, session, gatewayToken, batch, &aggregates)
				}
				if aggregate := aggregateForItem(item, id, aggregates); aggregate != nil && aggregate.KnownItemCount > 0 {
					total := aggregateEpisodeTotal(item, aggregate)
					state.Played = total > 0 && aggregate.PlayedCount >= total
					if total <= 0 && aggregate.PlayedCount > 0 && inPage {
						rewritten = rewrite(item).(map[string]any)
						userData, _ := mapField(rewritten, "UserData")
						state.Played, _ = boolField(userData, "Played")
					}
				}
			}
			if !pq.matchesState(state) {
				excluded++
				continue
			}
			if skipped < pq.start {
				skipped++
				continue
			}
			if inPage {
				if rewritten == nil {
					rewritten = rewrite(item).(map[string]any)
				}
				items = append(items, rewritten)
			}
		}
		backendStart += len(batch)
		if len(batch) < batchLimit {
			break
		}
	}
	total := len(items)
	if upstreamTotal >= 0 && estimateFromStates {
		total = estimateNegativeTotal(upstreamTotal, states, pq, filterPlayed || filterResumable)
		if total < len(items)+pq.start {
			total = len(items) + pq.start
		}
	} else if upstreamTotal >= 0 {
		total = max(upstreamTotal-excluded, len(items)+skipped)
	}
	writeJSON(w, status, map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": pq.start})
}

func (s *Server) resolvePersonalItemsByID(ctx context.Context, r *http.Request, session *Session, gatewayToken string, ids []string, pq personalQuery) ([]resolvedPersonalItem, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	q := queryForIDResolution(pq.raw, true)
	appendResolutionFields(q, pq.sortBy)
	type reconciledBatch struct {
		items    []resolvedPersonalItem
		upstream upstreamRequestSnapshot
	}
	var batches []reconciledBatch
	now := time.Now().UTC()
	for start := 0; start < len(ids); start += personalIDBatchLimit {
		end := start + personalIDBatchLimit
		if end > len(ids) {
			end = len(ids)
		}
		batchIDs := ids[start:end]
		requested := setIDResolutionBatch(q, batchIDs)
		value, status, upstream, err := s.fetchBackendJSON(ctx, r, userItemsPath(session.SyntheticUserID), q.Encode(), session, gatewayToken)
		if err != nil || status < 200 || status >= 300 {
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("backend status %d", status)
		}
		items := extractItems(value)
		learnChildCountsFromItems(ctx, s.store, session, items)
		byID := resolvedItemsByID(items)
		orphanMissing := !hasLibraryScope(q) && idResolutionResponseComplete(value, requested, items)
		batch := reconciledBatch{upstream: upstream}
		for _, id := range batchIDs {
			item, ok := byID[id]
			if !ok && !orphanMissing {
				continue
			}
			state, err := s.store.FindPlaybackState(ctx, session.GatewayUserID, id)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return nil, fmt.Errorf("%w: load playback state: %w", ErrStoreUnavailable, err)
			}
			if ok && (!itemMatchesResolutionQuery(item, pq.raw) || !pq.matchesResolvedPath(item)) {
				continue
			}
			if state != nil {
				state.SyntheticUserID = session.SyntheticUserID
				outcome, err := s.reconcileReadState(ctx, state, item, ok, now)
				if err != nil {
					return nil, fmt.Errorf("%w: save playback resolution: %w", ErrStoreUnavailable, err)
				}
				if outcome != resolutionKeep {
					continue
				}
			} else {
				state = &PlaybackState{ItemID: id}
			}
			if !ok {
				continue
			}
			batch.items = append(batch.items, resolvedPersonalItem{item: item, state: *state})
		}
		batches = append(batches, batch)
	}
	out := make([]resolvedPersonalItem, 0, len(ids))
	for _, batch := range batches {
		for _, resolved := range batch.items {
			item, state := resolved.item, resolved.state
			rewritten := s.rewriteProxyJSONValueForRequestWithSnapshot(ctx, r, item, session, batch.upstream, gatewayToken, s.gatewayBaseForRequest(r))
			if m, ok := rewritten.(map[string]any); ok {
				if itemType, _ := stringField(item, "Type"); isPlaybackContainer(itemType) {
					userData, _ := mapField(m, "UserData")
					state.Played, _ = boolField(userData, "Played")
				}
				if pq.matchesState(state) {
					out = append(out, resolvedPersonalItem{item: m, state: state})
				}
			}
		}
	}
	return out, nil
}

func (s *Server) filterResolvedPersonalItemsWithBackend(ctx context.Context, r *http.Request, session *Session, gatewayToken string, items []resolvedPersonalItem, pq personalQuery) ([]resolvedPersonalItem, error) {
	if len(items) == 0 || !pq.hasBackendOnlyFilters() {
		return items, nil
	}
	allowed := map[string]bool{}
	ids := make([]string, 0, len(items))
	byID := map[string]resolvedPersonalItem{}
	for _, item := range items {
		if item.state.ItemID == "" {
			continue
		}
		ids = append(ids, item.state.ItemID)
		byID[item.state.ItemID] = item
	}
	for start := 0; start < len(ids); start += personalIDBatchLimit {
		end := start + personalIDBatchLimit
		if end > len(ids) {
			end = len(ids)
		}
		q := queryForBackendIDFilter(pq.backend)
		q.Set("Ids", strings.Join(ids[start:end], ","))
		value, status, upstream, err := s.fetchBackendJSON(ctx, r, userItemsPath(session.SyntheticUserID), q.Encode(), session, gatewayToken)
		if err != nil || status < 200 || status >= 300 {
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("backend status %d", status)
		}
		for _, item := range extractItems(value) {
			if id, _ := stringField(item, "Id"); id != "" {
				allowed[id] = true
				if existing, ok := byID[id]; ok {
					rewritten := s.rewriteProxyJSONValueForRequestWithSnapshot(ctx, r, item, session, upstream, gatewayToken, s.gatewayBaseForRequest(r))
					if m, ok := rewritten.(map[string]any); ok {
						existing.item = m
						byID[id] = existing
					}
				}
			}
		}
	}
	filtered := make([]resolvedPersonalItem, 0, len(items))
	for _, item := range items {
		if allowed[item.state.ItemID] {
			filtered = append(filtered, byID[item.state.ItemID])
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
	return !hasLibraryScope(pq.raw) && !pq.hasBackendOnlyFilters()
}

func isBackendOnlyPersonalQueryParam(name string) bool {
	switch strings.ToLower(name) {
	case "api_key", "userid", "ids", "startindex", "limit", "sortby", "sortorder", "fields", "enableimagetypes", "imagetypelimit", "enableimages", "enableuserdata", "enableuserdatas", "enabletotalrecordcount", "mediatypes", "includeitemtypes", "excludeitemtypes", "parentid", "recursive", "seriesid":
		return false
	default:
		return true
	}
}

func queryForBackendIDFilter(q url.Values) url.Values {
	copy := cloneQuery(q)
	copy.Del("StartIndex")
	copy.Del("Limit")
	return copy
}

func (pq personalQuery) matchesResolvedPath(item map[string]any) bool {
	if pq.pathSeriesID != "" {
		seriesID, _ := stringField(item, "SeriesId")
		if seriesID != pq.pathSeriesID {
			return false
		}
	}
	if pq.pathItemType != "" {
		itemType, _ := stringField(item, "Type")
		if !strings.EqualFold(itemType, pq.pathItemType) {
			return false
		}
	}
	return true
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

func pageResolvedPersonalItems(items []resolvedPersonalItem, pq personalQuery) []resolvedPersonalItem {
	start := pq.start
	if start < 0 {
		start = 0
	}
	if start >= len(items) {
		return nil
	}
	limit := pq.limit
	if limit <= 0 || start+limit > len(items) {
		return items[start:]
	}
	return items[start : start+limit]
}

func appendResolutionFields(q url.Values, sortBy []string) {
	fields := splitFilterValues(q["Fields"])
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
