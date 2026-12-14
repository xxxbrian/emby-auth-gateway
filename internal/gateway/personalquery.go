package gateway

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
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

func (pq personalQuery) matchesState(state domain.PlaybackState) bool {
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

func (pq personalQuery) matchesKnownStateStructure(state domain.PlaybackState) bool {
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
	wantPlayed := slices.Contains(pq.filters, personalFilter{"IsPlayed", true})
	filterPlayed := wantPlayed || slices.Contains(pq.filters, personalFilter{"IsPlayed", false})
	filter := pq.candidateFilter(wantPlayed, filterPlayed)
	states, err := s.personal.ListPlaybackStates(ctx, session.GatewayUserID, filter)
	if err != nil {
		http.Error(w, "items unavailable", http.StatusInternalServerError)
		return
	}
	byID := playbackStatesByID(states)
	if wantPlayed {
		states = addPlayedContainerCandidates(states)
	}
	requested := map[string]bool{}
	for _, id := range splitFilterValues([]string{takeQueryValueFold(pq.backend, "Ids")}) {
		requested[id] = true
	}
	candidates := make([]domain.PlaybackState, 0, len(states))
	orderTime := make(map[string]time.Time)
	for _, state := range states {
		if filterPlayed && (state.ItemType == "" || isPlaybackContainer(state.ItemType)) {
			state.Played = wantPlayed
		}
		if (len(requested) == 0 || requested[state.ItemID]) && pq.matchesState(state) && pq.matchesKnownStateStructure(state) {
			candidates = append(candidates, state)
			orderTime[state.ItemID] = stateRecency(state)
		}
	}
	if len(pq.sortBy) == 0 {
		sort.SliceStable(candidates, func(i, j int) bool { return orderTime[candidates[i].ItemID].After(orderTime[candidates[j].ItemID]) })
	}
	counts := newPageChildCounts()
	aggregateMembership := filterPlayed || slices.ContainsFunc(pq.filters, func(filter personalFilter) bool { return filter.name == "IsResumable" })
	sortByPlayedDate := slices.ContainsFunc(pq.sortBy, isPlayedDateSort)
	var containers []map[string]any
	var membership domain.PlaybackAggregates
	paged, total, err := s.resolveCandidatePage(ex, pq.page, itemResolutionRequest{
		ids:                     playbackStateIDs(candidates),
		query:                   pq.raw,
		sortBy:                  pq.sortBy,
		preloaded:               byID,
		stateFilter:             filter,
		orderTime:               orderTime,
		repairEpisodeMembership: aggregateMembership,
		match: func(item map[string]any) bool {
			return itemMatchesResolutionQuery(item, pq.raw) && pq.matchesResolvedPath(item)
		},
		refreshMembership: func(entries []resolvedItem) (bool, error) {
			fresh, err := s.candidateMembershipAggregates(ex, containers, entries, byID)
			return !reflect.DeepEqual(membership, fresh), err
		},
	}, func(entries []resolvedItem) ([]resolvedItem, int, error) {
		eligible := slices.DeleteFunc(slices.Clone(entries), func(entry resolvedItem) bool { return entry.outcome != resolutionKeep })
		eligible, err := s.filterResolvedPersonalItemsWithBackend(ctx, ex, eligible, pq)
		if err != nil {
			return nil, 0, err
		}
		containers = containers[:0]
		var countCandidates []map[string]any
		for _, entry := range eligible {
			itemType, _ := stringField(entry.item, "Type")
			if !(aggregateMembership || sortByPlayedDate) || !isPlaybackContainer(itemType) {
				continue
			}
			containers = append(containers, entry.item)
			state := *entry.state
			state.Played = !state.Played
			if pq.matchesState(state) != pq.matchesState(*entry.state) {
				countCandidates = append(countCandidates, entry.item)
			}
		}
		membership, err = s.candidateMembershipAggregates(ex, containers, entries, byID)
		if err != nil {
			return nil, 0, err
		}
		err = counts.resolveMembership(ctx, ex, countCandidates, membership, false)
		if err != nil {
			return nil, 0, err
		}
		resolved := slices.DeleteFunc(eligible, func(entry resolvedItem) bool {
			item, state := entry.item, *entry.state
			if aggregate := aggregateForItem(item, state.ItemID, membership); aggregate != nil && aggregate.KnownItemCount > 0 {
				total := counts.episodeTotal(item)
				state.Played = total > 0 && aggregate.PlayedCount >= total
			}
			return !pq.matchesState(state)
		})
		if sortByPlayedDate {
			// Sort before paging using the same episode dates shown in UserData.
			for i := range resolved {
				entry := &resolved[i]
				entry.recency = stateRecency(*entry.state)
				aggregate := aggregateForItem(entry.item, entry.state.ItemID, membership)
				if aggregate != nil && aggregate.LastPlayedDate != nil {
					entry.recency = *aggregate.LastPlayedDate
				}
			}
		}
		sortResolvedPersonalItems(resolved, pq)
		paged, total := pageSlice(resolved, pq.page)
		return paged, total, nil
	})
	if err != nil {
		writePersonalError(w, "items unavailable", err)
		return
	}
	s.writeCandidatePage(ex, pq.page, paged, total, counts, membership)
}

func (s *Server) candidateMembershipAggregates(ex *proxyExchange, containers []map[string]any, entries []resolvedItem, originals map[string]*domain.PlaybackState) (domain.PlaybackAggregates, error) {
	seriesIDs, seasonIDs := aggregateItemIDs(containers)
	if len(seriesIDs)+len(seasonIDs) == 0 {
		return domain.PlaybackAggregates{}, nil
	}
	ctx := ex.r.Context()
	aggregates, err := s.personal.ListPlaybackAggregates(ctx, ex.session.GatewayUserID, seriesIDs, seasonIDs)
	if err != nil {
		return aggregates, fmt.Errorf("%w: load playback aggregates: %w", domain.ErrStoreUnavailable, err)
	}
	for _, entry := range entries {
		before, after := originals[entry.state.ItemID], entry.state
		if before != nil && before != after {
			updateEpisodeMembership(aggregates, *before, *after, seriesIDs, seasonIDs)
		}
	}
	return aggregates, nil
}

func (pq personalQuery) candidateFilter(wantPlayed, filterPlayed bool) domain.PlaybackStateFilter {
	filter := domain.PlaybackStateFilter{
		IncludeOrphaned: true, SeriesID: pq.pathSeriesID, IncludeUnscoped: true, IncludeContainerCandidates: filterPlayed,
	}
	for _, clause := range pq.filters {
		switch clause.name {
		case "IsPlayed":
			filter.Played = &clause.want
		case "IsFavorite":
			if !wantPlayed {
				filter.Favorite = &clause.want
			}
		case "IsResumable":
			if !filterPlayed {
				filter.Resumable = &clause.want
			}
		}
	}
	return filter
}

func addPlayedContainerCandidates(states []domain.PlaybackState) []domain.PlaybackState {
	seen := playbackStateSet(states)
	for _, state := range states {
		if !state.Played || isPlaybackContainer(state.ItemType) {
			continue
		}
		for _, container := range [...]domain.PlaybackState{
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
	states, err := s.personal.ListPlaybackStates(ctx, session.GatewayUserID, domain.PlaybackStateFilter{IncludeOrphaned: true})
	if err != nil {
		http.Error(w, "items unavailable", http.StatusInternalServerError)
		return
	}
	byID := playbackStatesByID(states)
	limit := pq.page.limit
	noLimit := limit <= 0
	if noLimit {
		limit = personalScanItemLimit
	}
	filterPlayed := slices.Contains(pq.filters, personalFilter{"IsPlayed", false})
	filterResumable := slices.Contains(pq.filters, personalFilter{"IsResumable", false})

	now := time.Now().UTC()
	lookupKey := negativeScanCursorKey(session.GatewayUserID, escapedRel, pq, states)
	var items []resolvedItem
	counts := newPageChildCounts()
	skipped, excluded, backendStart, upstreamTotal := 0, 0, 0, -1
	estimateFromStates := pq.canEstimateNegativeTotal()
	var usedCursor, leadingRecorded, directSkip bool
	cursorUpstreamKey, cursorUpstreamTotal, lastUpstreamKey := "", -1, ""
	var pageUpstream upstreamRequestSnapshot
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

	remainingFetches := personalNegativeMaxFetches
	for remainingFetches > 0 && len(items) < limit {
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
		remainingFetches--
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
		pageUpstream = upstream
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
		attempt := 1
		priorSkipped, priorExcluded, priorEstimate, priorLeading := skipped, excluded, estimateFromStates, leadingRecorded
		priorItems, priorPoints := len(items), len(points)
	scanBatch:
		nb := &negativeScanBatch{
			ctx: ctx, ex: ex.forUpstream(upstream), counts: counts, pq: pq, batch: batch, byID: byID,
			filterPlayed: filterPlayed, filterResumable: filterResumable, now: now,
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
			var state domain.PlaybackState
			var visibleState *domain.PlaybackState
			if stored := byID[id]; stored != nil {
				outcome := nb.reconcile(item, stored, false)
				if outcome == resolutionKeep {
					state = *stored
					visibleState = stored
				}
			}
			itemType, _ := stringField(item, "Type")
			if isPlaybackContainer(itemType) && (filterPlayed || (filterResumable && state.PlaybackPositionTicks > 0 && !state.HideFromResume)) {
				estimateFromStates = false
				aggregate, err := nb.containerAggregate(item, id, itemType, true)
				if err != nil {
					writePersonalError(w, "items unavailable", err)
					return
				}
				if aggregate != nil && aggregate.KnownItemCount > 0 {
					total := aggregateEpisodeTotal(item, aggregate)
					state.Played = total > 0 && aggregate.PlayedCount >= total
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
			items = append(items, resolvedItem{item: item, state: visibleState, upstream: upstream})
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
						writePersonalError(w, "items unavailable", err)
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
		stale, err := nb.flushResolutions()
		if err != nil {
			writePersonalError(w, "items unavailable", err)
			return
		}
		if stale {
			if attempt == personalPageAttempts {
				writePersonalError(w, "items unavailable", errPersonalUpstream)
				return
			}
			attempt++
			skipped, excluded, estimateFromStates, leadingRecorded = priorSkipped, priorExcluded, priorEstimate, priorLeading
			items, points, knownExcluded = items[:priorItems], points[:priorPoints], 0
			goto scanBatch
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
		// Confirmation can overlap the scanned prefix. Keep the larger
		// exclusion count so that shared entries are only subtracted once.
		if remainingFetches > 0 && len(items) == limit && backendStart < upstreamTotal && pq.canCountContainerExclusions() {
			if confirmed, ok := s.confirmPlayedExclusions(ctx, ex.forUpstream(pageUpstream), states, pq, counts, remainingFetches); ok {
				knownExcluded = max(knownExcluded, confirmed)
				estimateFromStates = false
			}
		}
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
	aggregates, err := s.personalPageAggregates(ctx, ex, items, counts, false)
	if err != nil {
		s.noteOverlayFailure(ctx, ex)
	}
	counts.save(ctx, s.personal)
	writeJSON(w, http.StatusOK, map[string]any{"Items": s.rewritePersonalPage(ctx, ex, items, aggregates), "TotalRecordCount": total, "StartIndex": pq.page.start})
}

func canExcludeAnyNegativeItem(states []domain.PlaybackState, pq personalQuery, filterPlayed, filterResumable bool) bool {
	if pq.pathSeriesID != "" || pq.pathItemType != "" {
		return true
	}
	return slices.ContainsFunc(states, func(st domain.PlaybackState) bool {
		return !pq.matchesState(st) || (filterPlayed && st.Played) || (filterResumable && st.PlaybackPositionTicks > 0 && !st.HideFromResume)
	})
}

func episodeContainerMembership(state domain.PlaybackState, seriesIDs, seasonIDs []string) [2]string {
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

func applyContainerAggregateDelta(byID map[string]domain.PlaybackAggregate, beforeID, afterID string, beforePlayed, afterPlayed bool) {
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
	ex                            *proxyExchange
	counts                        *pageChildCounts
	pq                            personalQuery
	batch                         []map[string]any
	byID                          map[string]*domain.PlaybackState
	seriesIDs, seasonIDs          []string
	aggregates                    domain.PlaybackAggregates
	aggregatesLoaded              bool
	reconciledFor                 map[string]bool
	filterPlayed, filterResumable bool
	now                           time.Time
	originals                     map[string]domain.PlaybackState
	membershipOnly                map[string]bool
	pending                       []resolvedItem
}

func (b *negativeScanBatch) reconcile(item map[string]any, stored *domain.PlaybackState, membershipOnly bool) resolutionOutcome {
	before := *stored
	scoped := b.pq.scopedSeasonItem(item)
	preview := before
	outcome := reconcileResolvedItem(&preview, scoped, true, b.now)
	if !membershipOnly && b.membershipOnly[before.ItemID] {
		b.membershipOnly[before.ItemID] = false
	}
	if (membershipOnly && !b.episodeMembershipChanged(preview, before)) || !preview.ItemResolutionChangedFrom(before) {
		return outcome
	}
	if b.originals == nil {
		b.originals = map[string]domain.PlaybackState{}
		b.membershipOnly = map[string]bool{}
	}
	if _, pending := b.originals[before.ItemID]; !pending {
		b.originals[before.ItemID] = before
		b.membershipOnly[before.ItemID] = membershipOnly
		b.pending = append(b.pending, resolvedItem{item: scoped, state: stored})
	}
	if b.aggregatesLoaded {
		updateEpisodeMembership(b.aggregates, before, preview, b.seriesIDs, b.seasonIDs)
	}
	*stored = preview
	return outcome
}

func (b *negativeScanBatch) episodeMembershipChanged(next, previous domain.PlaybackState) bool {
	return episodeContainerMembership(next, b.seriesIDs, b.seasonIDs) != episodeContainerMembership(previous, b.seriesIDs, b.seasonIDs)
}

func (b *negativeScanBatch) flushResolutions() (bool, error) {
	for _, entry := range b.pending {
		id := entry.state.ItemID
		*entry.state, b.originals[id] = b.originals[id], *entry.state
	}
	err := b.ex.server.reconcileReadStates(b.ctx, b.ex.session, b.pending, b.now, func(next, previous domain.PlaybackState) bool {
		if b.membershipOnly[previous.ItemID] {
			return b.episodeMembershipChanged(next, previous)
		}
		return next.ItemResolutionChangedFrom(previous)
	})
	stale := false
	for _, entry := range b.pending {
		if entry.outcome == resolutionMissing {
			delete(b.byID, entry.state.ItemID)
		}
		before, after := b.originals[entry.state.ItemID], *entry.state
		before.LastSeenAt, after.LastSeenAt = nil, nil
		stale = stale || !reflect.DeepEqual(before, after)
	}
	return stale, err
}

func updateEpisodeMembership(a domain.PlaybackAggregates, before, after domain.PlaybackState, seriesIDs, seasonIDs []string) {
	beforeMem := episodeContainerMembership(before, seriesIDs, seasonIDs)
	afterMem := episodeContainerMembership(after, seriesIDs, seasonIDs)
	applyContainerAggregateDelta(a.Series, beforeMem[0], afterMem[0], before.Played, after.Played)
	applyContainerAggregateDelta(a.Seasons, beforeMem[1], afterMem[1], before.Played, after.Played)
}

func (b *negativeScanBatch) loadAggregates() error {
	if b.aggregatesLoaded {
		return nil
	}
	loaded, err := b.ex.server.personal.ListPlaybackAggregates(b.ctx, b.ex.session.GatewayUserID, b.seriesIDs, b.seasonIDs)
	if err != nil {
		return fmt.Errorf("%w: load playback aggregates: %w", domain.ErrStoreUnavailable, err)
	}
	b.aggregates, b.aggregatesLoaded = loaded, true
	for id, before := range b.originals {
		updateEpisodeMembership(b.aggregates, before, *b.byID[id], b.seriesIDs, b.seasonIDs)
	}
	projected := domain.PlaybackAggregates{Series: maps.Clone(b.aggregates.Series), Seasons: maps.Clone(b.aggregates.Seasons)}
	var containers []map[string]any
	for _, item := range b.batch {
		if !b.pq.matchesPath(item, false) {
			continue
		}
		id, _ := stringField(item, "Id")
		kind, _ := stringField(item, "Type")
		stored := b.byID[id]
		if isPlaybackContainer(kind) {
			if b.filterPlayed || (stored != nil && stored.PlaybackPositionTicks > 0 && !stored.HideFromResume) {
				containers = append(containers, item)
			}
		} else if stored != nil && stored.Played {
			preview := *stored
			reconcileResolvedItem(&preview, item, true, b.now)
			updateEpisodeMembership(projected, *stored, preview, b.seriesIDs, b.seasonIDs)
		}
	}
	return b.counts.resolveMembership(b.ctx, b.ex, containers, projected, false)
}

// containerAggregate applies in-batch episode repairs to the membership view.
// Only repairs used before the page fills are queued for persistence.
func (b *negativeScanBatch) containerAggregate(item map[string]any, containerID, containerType string, persist bool) (*domain.PlaybackAggregate, error) {
	if persist {
		b.syncBatchEpisodes(containerType, containerID, true)
	}
	if err := b.loadAggregates(); err != nil {
		return nil, err
	}
	if !persist {
		b.syncBatchEpisodes(containerType, containerID, false)
	}
	aggregate := aggregateForItem(item, containerID, b.aggregates)
	if aggregate != nil && aggregate.PlayedCount > 0 {
		aggregate.TotalItemCount = b.counts.episodeTotal(item)
	}
	return aggregate, nil
}

func (b *negativeScanBatch) syncBatchEpisodes(containerType, containerID string, persist bool) {
	key := strings.ToLower(containerType) + ":" + containerID
	if b.reconciledFor[key] {
		return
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
			b.reconcile(item, stored, true)
			continue
		}
		before, after := *stored, *stored
		scoped := b.pq.scopedSeasonItem(item)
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
}

// countPostPageExclusions evaluates remaining items in the already-fetched
// batch after the page fills without store writes or item rewrites.
func (b *negativeScanBatch) countPostPageExclusions(remaining []map[string]any) (int, bool, error) {
	excluded, sawContainerOrMismatch := 0, false
	for _, item := range remaining {
		if !b.pq.matchesPath(item, false) {
			sawContainerOrMismatch = true
			excluded++
			continue
		}
		id, _ := stringField(item, "Id")
		var state domain.PlaybackState
		if stored := b.byID[id]; stored != nil {
			candidate := *stored
			if reconcileResolvedItem(&candidate, b.pq.scopedSeasonItem(item), true, b.now) == resolutionKeep {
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
func (s *Server) filterResolvedPersonalItemsWithBackend(ctx context.Context, ex *proxyExchange, items []resolvedItem, pq personalQuery) ([]resolvedItem, error) {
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
		value, status, _, err := s.fetchBackendJSON(ctx, ex, userItemsPath(session.SyntheticUserID), encodeIDQuery(q))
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
	filtered := items[:0]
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

func (pq personalQuery) scopedSeasonItem(item map[string]any) map[string]any {
	if !pq.routeScoped || pq.pathItemType != "Season" {
		return item
	}
	if _, ok := stringField(item, "SeriesId"); ok {
		return item
	}
	scoped := maps.Clone(item)
	scoped["SeriesId"] = pq.pathSeriesID
	return scoped
}

func estimateNegativeTotal(upstreamTotal int, states []domain.PlaybackState, pq personalQuery, aggregateFilter bool) int {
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

func (pq personalQuery) canCountContainerExclusions() bool {
	// Some origins resolve Ids without applying search or genre filters.
	if len(pq.filters) == 0 || pq.hasBackendOnlyFilters() || strings.TrimSpace(firstQueryValueFold(pq.backend, "Ids")) != "" {
		return false
	}
	for _, filter := range pq.filters {
		if filter.name != "IsPlayed" || filter.want {
			return false
		}
	}
	return true
}

type playedCandidate struct {
	kind     string
	row      *domain.PlaybackState
	episodes domain.PlaybackAggregate
}

// Episodes decide container membership when present, even if the container
// itself has an older played flag. Fold the states already read for this page.
func (pq personalQuery) playedCandidates(states []domain.PlaybackState, maxCandidates int) map[string]playedCandidate {
	candidates := make(map[string]playedCandidate)
	for i := range states {
		state := &states[i]
		if state.Played && state.OrphanedAt == nil && state.ItemID != "" && pq.matchesCompleteKnownStateStructure(*state) {
			candidates[state.ItemID] = playedCandidate{kind: state.ItemType, row: state}
		}
	}
	// An unplayed episode only matters if it overrides a played container
	// row. Seed those rows first so the result is independent of read order.
	for i := range states {
		state := &states[i]
		if state.OrphanedAt != nil || state.ItemID == "" {
			continue
		}
		if state.ItemType != "" && !strings.EqualFold(state.ItemType, "Episode") {
			continue
		}
		for _, container := range [...]struct{ kind, id string }{{"Series", state.SeriesID}, {"Season", state.SeasonID}} {
			if container.id == "" || (!state.Played && candidates[container.id].row == nil) {
				continue
			}
			if !pq.matchesCompleteKnownStateStructure(domain.PlaybackState{ItemID: container.id, ItemType: container.kind, SeriesID: state.SeriesID}) {
				continue
			}
			candidate := candidates[container.id]
			candidate.kind = container.kind
			candidate.episodes = domain.AddPlaybackAggregate(candidate.episodes, *state)
			candidates[container.id] = candidate
		}
	}
	hasContainer := false
	for id, candidate := range candidates {
		if candidate.episodes.KnownItemCount > 0 && candidate.episodes.PlayedCount == 0 {
			delete(candidates, id)
			continue
		}
		hasContainer = hasContainer || isPlaybackContainer(candidate.kind)
	}
	if !hasContainer || len(candidates) > maxCandidates {
		return nil
	}
	return candidates
}

// Resolve only possible exclusions. Never persist repairs or fetch individual
// episode counts for this optional pass. A failed lookup leaves the page usable.
func (s *Server) confirmPlayedExclusions(ctx context.Context, ex *proxyExchange, states []domain.PlaybackState, pq personalQuery, counts *pageChildCounts, remainingFetches int) (int, bool) {
	candidates := pq.playedCandidates(states, remainingFetches*personalIDBatchLimit)
	if len(candidates) == 0 {
		return 0, false
	}
	// Bound the entire optional pass, including origins that stall partway
	// through. Only completed batches contribute to the exclusion count.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	query := queryForBackendMembership(pq.backend)
	query.Set("Fields", itemResolutionEvidence)
	upstream := ex.upstream
	now := time.Now().UTC()
	excluded := 0
	for ids := range slices.Chunk(slices.Sorted(maps.Keys(candidates)), personalIDBatchLimit) {
		if ctx.Err() != nil {
			break
		}
		requested := make(map[string]bool, len(ids))
		for _, id := range ids {
			requested[id] = true
		}
		batch, err := s.fetchIDResolutionBatch(ctx, ex, upstream, query, ids)
		if err != nil || batch.upstream.baseURL != upstream.baseURL || batch.upstream.userID != upstream.userID {
			break
		}
		upstream = batch.upstream
		batchExcluded := 0
		for _, item := range batch.items {
			id, _ := stringField(item, "Id")
			if !requested[id] {
				// An origin that ignores Ids cannot confirm query scope.
				return excluded, true
			}
			delete(requested, id)
			candidate := candidates[id]
			if !pq.matchesResolvedPath(item) || !itemMatchesResolutionQuery(item, pq.raw) {
				continue
			}
			if kind, _ := stringField(item, "Type"); candidate.kind != "" && !strings.EqualFold(kind, candidate.kind) {
				continue
			}
			if candidate.episodes.KnownItemCount > 0 {
				total := counts.episodeTotal(item)
				if total > 0 && candidate.episodes.PlayedCount >= total {
					batchExcluded++
				}
			} else if candidate.row != nil {
				row := *candidate.row
				if reconcileResolvedItem(&row, item, true, now) == resolutionKeep {
					batchExcluded++
				}
			}
		}
		excluded += batchExcluded
	}
	return excluded, true
}

func (pq personalQuery) matchesCompleteKnownStateStructure(state domain.PlaybackState) bool {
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

func sortResolvedPersonalItems(items []resolvedItem, pq personalQuery) {
	sort.SliceStable(items, func(i, j int) bool {
		if len(pq.sortBy) == 0 {
			return items[i].recency.After(items[j].recency)
		}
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
		return stateRecency(*items[i].state).After(stateRecency(*items[j].state))
	})
}

func isPlayedDateSort(sortName string) bool {
	switch strings.ToLower(sortName) {
	case "dateplayed", "lastplayeddate", "seriesdateplayed":
		return true
	}
	return false
}

func compareResolvedPersonalItem(a, b resolvedItem, sortName string) int {
	if isPlayedDateSort(sortName) {
		return compareTime(a.recency, b.recency)
	}
	if strings.EqualFold(sortName, "PlayCount") {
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
