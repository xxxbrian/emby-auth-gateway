package gateway

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

func (s *Server) rewriteProxyJSON(ctx context.Context, ex *proxyExchange, v any) any {
	rewritten, _ := s.rewriteAndOverlayJSON(ctx, ex, v)
	return rewritten
}

func (s *Server) rewriteAndOverlayJSON(ctx context.Context, ex *proxyExchange, v any) (any, error) {
	r, session := ex.r, ex.session
	if session == nil {
		return ex.responseRewriter().rewriteJSONValue(v), nil
	}
	if !ex.subtitlesFiltered && s.isSubtitleWebRequest(r, session) {
		s.filterWebSubtitles(ctx, ex, v, false)
	}
	items := selectResponseBaseItems(v, ex.route)
	if len(items) == 0 {
		return ex.responseRewriter().rewriteJSONValue(v), nil
	}
	entries, overlayErr := s.reconcilePageItems(ctx, ex, items, map[string]*domain.PlaybackState{})
	if overlayErr != nil {
		s.noteOverlayFailure(ctx, ex)
	}
	counts := newPageChildCounts()
	aggregates, err := s.personalPageAggregates(ctx, ex, entries, counts, false)
	if err != nil {
		overlayErr = err
		s.noteOverlayFailure(ctx, ex)
	}
	counts.save(ctx, s.personal)
	v = ex.responseRewriter().rewriteJSONValue(v)
	for _, entry := range entries {
		overlayItemUserData(entry.item, entry.state, aggregates)
	}
	return v, overlayErr
}

func (s *Server) reconcilePageItems(ctx context.Context, ex *proxyExchange, items []map[string]any, states map[string]*domain.PlaybackState) ([]resolvedItem, error) {
	missing := slices.DeleteFunc(itemIDsFromBaseItems(items), func(id string) bool {
		_, loaded := states[id]
		return loaded
	})
	var readErr error
	if len(missing) != 0 {
		var loaded map[string]*domain.PlaybackState
		loaded, readErr = s.personal.ListPlaybackStatesByItemIDs(ctx, ex.session.GatewayUserID, missing)
		if readErr == nil {
			for _, id := range missing {
				states[id] = loaded[id]
			}
		}
	}
	entries := make([]resolvedItem, 0, len(items))
	for _, item := range items {
		id, _ := stringField(item, "Id")
		entries = append(entries, resolvedItem{item: item, state: states[id], upstream: ex.upstream})
	}
	readErr = cmp.Or(s.reconcileReadStates(ctx, ex.session, entries, time.Now().UTC(), domain.PlaybackState.ItemResolutionChangedFrom), readErr)
	for index := range entries {
		if entries[index].outcome != resolutionKeep {
			entries[index].state = nil
		}
	}
	return entries, readErr
}

func resolvedItemMaps(entries []resolvedItem) []map[string]any {
	items := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		items = append(items, entry.item)
	}
	return items
}

func (s *Server) personalPageAggregates(ctx context.Context, ex *proxyExchange, entries []resolvedItem, counts *pageChildCounts, learnExplicit bool) (domain.PlaybackAggregates, error) {
	items := resolvedItemMaps(entries)
	aggregates, err := s.aggregatesForItems(ctx, ex, items)
	counts.apply(ctx, ex, items, &aggregates, learnExplicit)
	return aggregates, err
}

func (s *Server) aggregatesForItems(ctx context.Context, ex *proxyExchange, items []map[string]any) (domain.PlaybackAggregates, error) {
	seriesIDs, seasonIDs := aggregateItemIDs(items)
	if len(seriesIDs)+len(seasonIDs) == 0 {
		return domain.PlaybackAggregates{}, nil
	}
	aggregates, err := s.personal.ListPlaybackAggregates(ctx, ex.session.GatewayUserID, seriesIDs, seasonIDs)
	if err != nil {
		return domain.PlaybackAggregates{}, fmt.Errorf("%w: load playback aggregates: %w", domain.ErrStoreUnavailable, err)
	}
	return aggregates, nil
}

const episodeFallbackRequestLimit = personalScanItemLimit / personalScanBatchLimit

type pageChildCounts struct {
	remaining          int
	fallbackRequests   int
	cached             map[string]int
	observed           map[string]int
	inventory          map[string]int
	inventoryAttempted bool
}

func newPageChildCounts() *pageChildCounts {
	return &pageChildCounts{
		remaining: aggregateChildCountLookups, fallbackRequests: episodeFallbackRequestLimit,
		cached: map[string]int{}, observed: map[string]int{},
	}
}

func (c *pageChildCounts) load(ctx context.Context, store childCountStore, items []map[string]any, learnExplicit bool) {
	var countsToLoad []string
	for _, item := range items {
		id, _ := stringField(item, "Id")
		kind, _ := stringField(item, "Type")
		if id == "" || !isPlaybackContainer(kind) {
			continue
		}
		if itemChildCount(item) > 0 && !learnExplicit {
			continue
		}
		key := episodeCountKey(kind, id)
		if _, loaded := c.cached[key]; !loaded {
			c.cached[key] = 0
			countsToLoad = append(countsToLoad, key)
		}
	}
	if len(countsToLoad) != 0 {
		counts, _ := store.ListItemChildCounts(ctx, countsToLoad)
		for key, count := range counts {
			c.cached[key] = count.ChildCount
		}
	}
}

func (c *pageChildCounts) apply(ctx context.Context, ex *proxyExchange, items []map[string]any, aggregates *domain.PlaybackAggregates, learnExplicit bool) {
	c.load(ctx, ex.server.personal, items, learnExplicit)
	for _, item := range items {
		id, _ := stringField(item, "Id")
		kind, _ := stringField(item, "Type")
		if id == "" || !isPlaybackContainer(kind) {
			continue
		}
		byID := &aggregates.Series
		if strings.EqualFold(kind, "Season") {
			byID = &aggregates.Seasons
		}
		aggregate := (*byID)[id]
		key := episodeCountKey(kind, id)
		if explicit := itemChildCount(item); explicit > 0 {
			aggregate.TotalItemCount = explicit
			if learnExplicit {
				c.observed[key] = explicit
			}
		} else if aggregate.KnownItemCount > 0 {
			aggregate.TotalItemCount = c.lookup(ctx, ex, kind, id)
		} else {
			aggregate.TotalItemCount = c.known(key)
		}
		if aggregate.TotalItemCount > 0 || aggregate.KnownItemCount > 0 {
			if *byID == nil {
				*byID = map[string]domain.PlaybackAggregate{}
			}
			(*byID)[id] = aggregate
		}
	}
}

func (c *pageChildCounts) lookup(ctx context.Context, ex *proxyExchange, kind, id string) int {
	key := episodeCountKey(kind, id)
	count := c.known(key)
	if _, tried := c.observed[key]; count <= 0 && c.inventory == nil && ex.r != nil && c.remaining > 0 && !tried {
		c.remaining--
		count = ex.server.fetchItemChildCount(ctx, ex, id, upstreamRequestSnapshot{})
		c.observed[key] = count
	}
	return max(count, 0)
}

func (c *pageChildCounts) resolveMembership(ctx context.Context, ex *proxyExchange, items []map[string]any, aggregates domain.PlaybackAggregates, learnExplicit bool) error {
	c.load(ctx, ex.server.personal, items, learnExplicit)
	missing := map[string]string{}
	for _, item := range items {
		id, _ := stringField(item, "Id")
		kind, _ := stringField(item, "Type")
		aggregate := aggregateForItem(item, id, aggregates)
		if id == "" || aggregate == nil || aggregate.PlayedCount == 0 {
			continue
		}
		key := episodeCountKey(kind, id)
		observed, resolved := c.observed[key]
		if itemChildCount(item) == 0 && (!resolved || observed < 0) && c.cached[key] == 0 {
			missing[id] = kind
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if c.inventory == nil {
		upstream := ex.upstream
		query := url.Values{"Fields": {"RecursiveItemCount,ChildCount"}, "EnableImages": {"false"}, "EnableUserData": {"true"}}
		for ids := range slices.Chunk(slices.Sorted(maps.Keys(missing)), personalIDBatchLimit) {
			batch, err := ex.server.fetchIDResolutionBatch(ctx, ex, upstream, query, ids)
			if err != nil {
				return err
			}
			upstream = batch.upstream
			for _, item := range batch.items {
				id, _ := stringField(item, "Id")
				kind, _ := stringField(item, "Type")
				if count := itemChildCount(item); count > 0 && strings.EqualFold(kind, missing[id]) {
					c.observed[episodeCountKey(kind, id)] = count
					delete(missing, id)
				}
			}
		}
		ex = ex.forUpstream(upstream)
		if len(missing) == 0 || (len(missing) == 1 && c.loadScopedEpisodeCounts(ctx, ex, missing) == nil) {
			return nil
		}
		if err := c.loadEpisodeInventory(ctx, ex); err != nil {
			if len(missing) == 1 {
				return err
			}
			return c.loadScopedEpisodeCounts(ctx, ex, missing)
		}
	}
	for id, kind := range missing {
		key := episodeCountKey(kind, id)
		c.observed[key] = c.inventory[key]
	}
	return nil
}

func (c *pageChildCounts) loadScopedEpisodeCounts(ctx context.Context, ex *proxyExchange, missing map[string]string) error {
	if len(missing) > c.fallbackRequests {
		return errPersonalUpstream
	}
	for _, id := range slices.Sorted(maps.Keys(missing)) {
		c.fallbackRequests--
		count := ex.server.fetchItemChildCount(ctx, ex, id, ex.upstream)
		if count < 0 {
			return errPersonalUpstream
		}
		c.observed[episodeCountKey(missing[id], id)] = count
	}
	return nil
}

func (c *pageChildCounts) loadEpisodeInventory(ctx context.Context, ex *proxyExchange) error {
	if c.inventoryAttempted {
		return errPersonalUpstream
	}
	c.inventoryAttempted = true
	query := url.Values{"Recursive": {"true"}, "IncludeItemTypes": {"Episode"}, "Fields": {"SeriesId,SeasonId"},
		"EnableImages": {"false"}, "EnableUserData": {"false"}, "SortBy": {"Id"}}
	totals, seen := map[string]int{}, map[string]bool{}
	total, upstream := -1, ex.upstream
	path := userItemsPath(ex.session.SyntheticUserID)
	for start := 0; c.fallbackRequests > 0; {
		c.fallbackRequests--
		value, status, snapshot, err := ex.server.fetchEpisodePage(ctx, ex, path, query, upstream, start)
		result, _ := value.(map[string]any)
		rows, listed := result["Items"].([]any)
		count, known := totalRecordCount(value)
		if err != nil || status < 200 || status >= 300 || !listed || !known || len(rows) > personalScanBatchLimit ||
			count > personalScanItemLimit || count < start+len(rows) ||
			(start > 0 && (count != total || upstream != snapshot)) || (len(rows) == 0 && start < count) {
			return errPersonalUpstream
		}
		total, upstream = count, snapshot
		for _, row := range rows {
			item, _ := row.(map[string]any)
			id, _ := stringField(item, "Id")
			kind, _ := stringField(item, "Type")
			series, _ := stringField(item, "SeriesId")
			season, _ := stringField(item, "SeasonId")
			if id == "" || seen[id] || !strings.EqualFold(kind, "Episode") || series == "" || season == "" {
				return errPersonalUpstream
			}
			seen[id] = true
			totals[episodeCountKey("Series", series)]++
			totals[episodeCountKey("Season", season)]++
		}
		start += len(rows)
		if start == total {
			c.inventory = totals
			return nil
		}
	}
	return errPersonalUpstream
}

func (c *pageChildCounts) episodeTotal(item map[string]any) int {
	id, _ := stringField(item, "Id")
	kind, _ := stringField(item, "Type")
	return cmp.Or(itemChildCount(item), c.known(episodeCountKey(kind, id)))
}

func (c *pageChildCounts) known(key string) int {
	return cmp.Or(max(c.observed[key], 0), c.cached[key], c.inventory[key])
}

func (c *pageChildCounts) save(ctx context.Context, store childCountStore) {
	var counts []domain.ItemChildCount
	for key, count := range c.observed {
		if count > 0 && count != c.cached[key] {
			counts = append(counts, domain.ItemChildCount{ItemID: key, ChildCount: count})
		}
	}
	if len(counts) != 0 {
		_ = store.SaveItemChildCounts(ctx, counts)
	}
}

func (s *Server) fetchItemChildCount(ctx context.Context, ex *proxyExchange, itemID string, upstream upstreamRequestSnapshot) int {
	q := url.Values{}
	q.Set("ParentId", itemID)
	q.Set("Recursive", "true")
	q.Set("IncludeItemTypes", "Episode")
	q.Set("Limit", "0")
	q.Set("EnableTotalRecordCount", "true")
	pinned := upstream.baseURL != ""
	if !pinned {
		var err error
		upstream, err = s.personalUpstreamSnapshot(ctx, ex.session)
		if err != nil {
			return -1
		}
	}
	value, status, snapshot, err := s.fetchBackendJSONFrom(ctx, ex, upstream, userItemsPath(ex.session.SyntheticUserID), q.Encode())
	if err != nil || status < 200 || status >= 300 || (pinned && snapshot != upstream) {
		return -1
	}
	// Limit=0 responses must expose TotalRecordCount; never trust len(Items)
	// because a partial page would poison the child-count cache.
	if total, ok := totalRecordCount(value); ok && total >= 0 {
		return total
	}
	return -1
}

func (s *Server) writeCandidatePage(ex *proxyExchange, page localPage, entries []resolvedItem, total int, counts *pageChildCounts, aggregates domain.PlaybackAggregates) {
	ctx := ex.r.Context()
	items := resolvedItemMaps(entries)
	if aggregates.Series == nil && aggregates.Seasons == nil {
		var err error
		aggregates, err = s.aggregatesForItems(ctx, ex, items)
		if err != nil {
			s.noteOverlayFailure(ctx, ex)
		}
	}
	counts.apply(ctx, ex, items, &aggregates, true)
	counts.save(ctx, s.personal)
	writeJSON(ex.w, http.StatusOK, map[string]any{"Items": s.rewritePersonalPage(ctx, ex, entries, aggregates), "TotalRecordCount": total, "StartIndex": page.start})
}

func (s *Server) rewritePersonalPage(ctx context.Context, ex *proxyExchange, entries []resolvedItem, aggregates domain.PlaybackAggregates) []any {
	items := make([]any, 0, len(entries))
	for _, entry := range entries {
		item := entry.projection
		if item == nil {
			item = entry.item
		}
		if !ex.subtitlesFiltered && s.isSubtitleWebRequest(ex.r, ex.session) {
			s.filterWebSubtitles(ctx, ex.forUpstream(entry.upstream), item, false)
		}
		ex.responseRewriterFor(entry.upstream).rewriteJSONValue(item)
		if isBaseItemJSON(item) || isBaseItemJSON(entry.item) {
			overlayItemUserDataFrom(item, entry.item, entry.state, aggregates)
		}
		items = append(items, item)
	}
	return items
}

func selectResponseBaseItems(v any, route proxyRoute) []map[string]any {
	var items []map[string]any
	switch {
	case equalPath(route.rel, "/Sessions"):
		for _, session := range extractItems(v) {
			if item, ok := mapField(session, "NowPlayingItem"); ok && isBaseItemJSON(item) {
				items = append(items, item)
			}
		}
	case equalPath(route.rel, "/Movies/Recommendations"):
		for _, group := range extractItems(v) {
			if value, ok := field(group, "Items"); ok {
				children, _ := value.([]any)
				items = append(items, selectBaseItems(children)...)
			} else if isBaseItemJSON(group) {
				items = append(items, group)
			}
		}
	default:
		return selectBaseItems(v)
	}
	return items
}

func selectBaseItems(v any) []map[string]any {
	if item, ok := v.(map[string]any); ok {
		if isBaseItemJSON(item) {
			return []map[string]any{item}
		}
		items := make([]map[string]any, 0)
		if wrapped, ok := mapField(item, "Item"); ok && isBaseItemJSON(wrapped) {
			items = append(items, wrapped)
		}
		if values, ok := field(item, "Items"); ok {
			if array, ok := values.([]any); ok {
				for _, value := range array {
					if item, ok := value.(map[string]any); ok && isBaseItemJSON(item) {
						items = append(items, item)
					}
				}
			}
		}
		return items
	}
	array, ok := v.([]any)
	if !ok {
		return nil
	}
	items := make([]map[string]any, 0, len(array))
	for _, value := range array {
		if item, ok := value.(map[string]any); ok && isBaseItemJSON(item) {
			items = append(items, item)
		}
	}
	return items
}

func itemIDsFromBaseItems(items []map[string]any) []string {
	seen := map[string]struct{}{}
	itemIDs := make([]string, 0, len(items))
	for _, item := range items {
		itemID, _ := stringField(item, "Id")
		if itemID == "" {
			continue
		}
		if _, exists := seen[itemID]; !exists {
			seen[itemID] = struct{}{}
			itemIDs = append(itemIDs, itemID)
		}
	}
	return itemIDs
}

func aggregateItemIDs(items []map[string]any) ([]string, []string) {
	seriesSeen := map[string]struct{}{}
	seasonSeen := map[string]struct{}{}
	var seriesIDs []string
	var seasonIDs []string
	for _, item := range items {
		itemID, _ := stringField(item, "Id")
		itemType, _ := stringField(item, "Type")
		if strings.EqualFold(itemType, "Series") {
			if _, exists := seriesSeen[itemID]; !exists {
				seriesSeen[itemID] = struct{}{}
				seriesIDs = append(seriesIDs, itemID)
			}
		}
		if strings.EqualFold(itemType, "Season") {
			if _, exists := seasonSeen[itemID]; !exists {
				seasonSeen[itemID] = struct{}{}
				seasonIDs = append(seasonIDs, itemID)
			}
		}
	}
	return seriesIDs, seasonIDs
}

func overlayItemUserData(item map[string]any, state *domain.PlaybackState, aggregates domain.PlaybackAggregates) {
	overlayItemUserDataFrom(item, item, state, aggregates)
}

func overlayItemUserDataFrom(item, evidence map[string]any, state *domain.PlaybackState, aggregates domain.PlaybackAggregates) {
	itemID, _ := stringField(item, "Id")
	userData, ok := mapField(item, "UserData")
	if !ok {
		userData = map[string]any{}
		item["UserData"] = userData
	}
	if state == nil || state.OrphanedAt != nil {
		state = &domain.PlaybackState{ItemID: itemID}
	}
	applyPlaybackStateToUserData(userData, state, item, aggregateForItem(evidence, itemID, aggregates))
}

func isBaseItemJSON(obj map[string]any) bool {
	if itemID, ok := stringField(obj, "Id"); !ok || itemID == "" {
		return false
	}
	if _, ok := field(obj, "UserData"); ok {
		return true
	}
	if itemType, ok := stringField(obj, "Type"); ok && isBaseItemType(itemType) {
		return true
	}
	for _, name := range []string{"MediaType", "RunTimeTicks", "SeriesId", "SeasonId", "ProviderIds", "MediaSources"} {
		if _, ok := field(obj, name); ok {
			return true
		}
	}
	return false
}

func isBaseItemType(itemType string) bool {
	switch strings.ToLower(itemType) {
	case "adultvideo", "aggregatefolder", "audio", "audiobook", "basepluginfolder", "book", "boxset", "channel", "channelfolderitem", "collectionfolder", "episode", "folder", "game", "gamesystem", "genre", "livetvchannel", "livetvprogram", "manualplaylistsfolder", "movie", "musicalbum", "musicartist", "musicgenre", "musicvideo", "person", "photo", "photoalbum", "playlist", "program", "recording", "season", "series", "studio", "trailer", "tvchannel", "tvprogram", "userrootfolder", "userview", "video", "year":
		return true
	default:
		return false
	}
}

func applyPlaybackStateToUserData(userData map[string]any, state *domain.PlaybackState, item map[string]any, aggregate *domain.PlaybackAggregate) {
	userData["Played"] = state.Played
	userData["PlaybackPositionTicks"] = state.PlaybackPositionTicks
	if state.Played && (state.PlaybackPositionTicks <= 0 || isPlaybackContainer(state.ItemType)) {
		userData["PlayedPercentage"] = 100.0
	} else if percentage, ok := playedPercentageForItem(state, item); ok {
		userData["PlayedPercentage"] = percentage
	} else if !state.Played && state.PlayedPercentage != nil {
		userData["PlayedPercentage"] = *state.PlayedPercentage
	} else {
		delete(userData, "PlayedPercentage")
	}
	if state.LastPlayedDate != nil {
		userData["LastPlayedDate"] = state.LastPlayedDate.UTC().Format(time.RFC3339)
	} else {
		delete(userData, "LastPlayedDate")
	}
	userData["PlayCount"] = state.PlayCount
	userData["IsFavorite"] = state.IsFavorite
	userData["ItemId"] = state.ItemID
	userData["Key"] = state.ItemID
	delete(userData, "Rating")
	if state.Played {
		userData["UnplayedItemCount"] = 0
	} else {
		delete(userData, "UnplayedItemCount")
	}
	applyAggregateUserData(userData, item, aggregate)
	if state.Likes != nil {
		userData["Likes"] = *state.Likes
	} else {
		delete(userData, "Likes")
	}
}

func aggregateForItem(item map[string]any, itemID string, aggregates domain.PlaybackAggregates) *domain.PlaybackAggregate {
	itemType, _ := stringField(item, "Type")
	if strings.EqualFold(itemType, "Series") {
		if aggregate, ok := aggregates.Series[itemID]; ok {
			return &aggregate
		}
	}
	if strings.EqualFold(itemType, "Season") {
		if aggregate, ok := aggregates.Seasons[itemID]; ok {
			return &aggregate
		}
	}
	return nil
}

func applyAggregateUserData(userData map[string]any, item map[string]any, aggregate *domain.PlaybackAggregate) {
	if aggregate == nil || (aggregate.KnownItemCount == 0 && userData["Played"] == true) {
		return
	}
	total := cmp.Or(aggregate.TotalItemCount, itemChildCount(item))
	if total <= 0 {
		userData["Played"] = false
		delete(userData, "PlayedPercentage")
		delete(userData, "UnplayedItemCount")
		return
	}
	played := aggregate.PlayedCount
	if played > total {
		played = total
	}
	unplayed := total - played
	userData["UnplayedItemCount"] = unplayed
	userData["Played"] = played >= total
	if played > 0 {
		userData["PlayedPercentage"] = (float64(played) / float64(total)) * 100
	} else {
		delete(userData, "PlayedPercentage")
	}
	if aggregate.LastPlayedDate != nil {
		userData["LastPlayedDate"] = aggregate.LastPlayedDate.UTC().Format(time.RFC3339)
	}
}

func aggregateEpisodeTotal(item map[string]any, aggregate *domain.PlaybackAggregate) int {
	return cmp.Or(itemChildCount(item), aggregate.TotalItemCount)
}

func playedPercentageForItem(state *domain.PlaybackState, item map[string]any) (float64, bool) {
	runtime := state.RunTimeTicks
	if ticks, ok := int64Field(item, "RunTimeTicks"); ok && ticks > 0 {
		runtime = ticks
	}
	if runtime <= 0 || state.PlaybackPositionTicks <= 0 {
		return 0, false
	}
	percentage := (float64(state.PlaybackPositionTicks) / float64(runtime)) * 100
	if percentage < 0 {
		percentage = 0
	}
	if percentage > 100 {
		percentage = 100
	}
	return percentage, true
}

func itemChildCount(item map[string]any) int {
	itemType, _ := stringField(item, "Type")
	if value, ok := int64Field(item, episodeCountField(itemType)); ok && value > 0 {
		return int(value)
	}
	return 0
}

func isPlaybackContainer(itemType string) bool {
	return domain.IsPlaybackContainer(itemType)
}

func episodeCountField(itemType string) string {
	switch strings.ToLower(itemType) {
	case "series":
		return "RecursiveItemCount"
	case "season":
		return "ChildCount"
	default:
		return ""
	}
}

func episodeCountKey(itemType, itemID string) string {
	return "episodes:" + strings.ToLower(itemType) + ":" + identityDigest(itemID)
}
