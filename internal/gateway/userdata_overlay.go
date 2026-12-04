package gateway

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func (s *Server) rewriteProxyJSONValueForRequestWithSnapshot(ctx context.Context, r *http.Request, v any, session *Session, upstream upstreamRequestSnapshot, gatewayToken, publicGatewayBase string) any {
	rewritten := rewriteJSONValueWithSnapshot(v, session, upstream, gatewayToken, publicGatewayBase, s.cfg.GatewayServerID)
	if session == nil {
		return rewritten
	}
	if filtered, _ := ctx.Value(subtitlesFilteredKey{}).(bool); !filtered && s.isSubtitleWebRequest(r, session) {
		s.filterWebSubtitles(ctx, r, rewritten, session, upstream, gatewayToken, false)
	}
	rel := ""
	if r != nil {
		rel, _ = s.relativePath(r.URL.Path)
	}
	rawItems := selectResponseBaseItems(v, rel)
	states, err := s.store.ListPlaybackStatesByItemIDs(ctx, session.GatewayUserID, itemIDsFromBaseItems(rawItems))
	if err != nil {
		s.noteOverlayFailure(ctx, r, session, err)
		states = nil
	}
	now := time.Now().UTC()
	for _, item := range rawItems {
		id, _ := stringField(item, "Id")
		if state := states[id]; state != nil {
			if _, err := s.reconcileReadState(ctx, state, item, true, now); err != nil {
				s.noteOverlayFailure(ctx, r, session, err)
				delete(states, id)
			}
		}
	}
	items := selectResponseBaseItems(rewritten, rel)
	seriesIDs, seasonIDs := aggregateItemIDs(items)
	var aggregates PlaybackAggregates
	if len(seriesIDs)+len(seasonIDs) != 0 {
		aggregates, err = s.store.ListPlaybackAggregates(ctx, session.GatewayUserID, seriesIDs, seasonIDs)
		if err != nil {
			s.noteOverlayFailure(ctx, r, session, err)
			aggregates = PlaybackAggregates{Series: map[string]PlaybackAggregate{}, Seasons: map[string]PlaybackAggregate{}}
		}
		s.applyChildCountsToAggregates(ctx, r, session, gatewayToken, items, &aggregates)
	}
	s.overlayUserData(items, session, states, aggregates)
	return rewritten
}

func (s *Server) applyChildCountsToAggregates(ctx context.Context, r *http.Request, session *Session, gatewayToken string, items []map[string]any, aggregates *PlaybackAggregates) {
	seriesIDs, seasonIDs := aggregateItemIDs(items)
	var ids, cacheIDs []string
	keys, explicit := map[string]string{}, map[string]bool{}
	for _, item := range items {
		if id, ok := stringField(item, "Id"); ok && itemChildCount(item) > 0 {
			explicit[id] = true
		}
	}
	for _, group := range []struct {
		itemType string
		ids      []string
		byID     map[string]PlaybackAggregate
	}{{"Series", seriesIDs, aggregates.Series}, {"Season", seasonIDs, aggregates.Seasons}} {
		for _, id := range group.ids {
			aggregate := group.byID[id]
			group.byID[id] = aggregate
			if !explicit[id] && (r != nil || aggregate.PlayedCount > 0) {
				keys[id] = episodeCountKey(group.itemType, id)
				cacheIDs = append(cacheIDs, keys[id])
				ids = append(ids, id)
			}
		}
	}
	if len(cacheIDs) == 0 {
		return
	}
	counts, err := s.store.ListItemChildCounts(ctx, cacheIDs)
	if err != nil {
		counts = map[string]ItemChildCount{}
	}
	missing := []string{}
	for _, id := range ids {
		if count, ok := counts[keys[id]]; ok && count.ChildCount > 0 {
			applyAggregateTotal(aggregates, id, count.ChildCount)
			continue
		}
		if r != nil && len(missing) < aggregateChildCountLookups {
			missing = append(missing, id)
		}
	}
	toSave := make([]ItemChildCount, 0, len(missing))
	for _, id := range missing {
		count := s.fetchItemChildCount(ctx, r, session, gatewayToken, id)
		if count <= 0 {
			continue
		}
		applyAggregateTotal(aggregates, id, count)
		toSave = append(toSave, ItemChildCount{ItemID: keys[id], ChildCount: count})
	}
	if len(toSave) > 0 {
		_ = s.store.SaveItemChildCounts(ctx, toSave)
	}
}

func (s *Server) fetchItemChildCount(ctx context.Context, r *http.Request, session *Session, gatewayToken, itemID string) int {
	q := url.Values{}
	q.Set("ParentId", itemID)
	q.Set("Recursive", "true")
	q.Set("IncludeItemTypes", "Episode")
	q.Set("Limit", "0")
	value, status, _, err := s.fetchBackendJSON(ctx, r, userItemsPath(session.SyntheticUserID), q.Encode(), session, gatewayToken)
	if err != nil || status < 200 || status >= 300 {
		return 0
	}
	// Limit=0 responses must expose TotalRecordCount; never trust len(Items)
	// because a partial page would poison the child-count cache.
	if total, ok := totalRecordCount(value); ok && total > 0 {
		return total
	}
	return 0
}

func applyAggregateTotal(aggregates *PlaybackAggregates, itemID string, count int) {
	if aggregate, ok := aggregates.Series[itemID]; ok {
		aggregate.TotalItemCount = count
		aggregates.Series[itemID] = aggregate
	}
	if aggregate, ok := aggregates.Seasons[itemID]; ok {
		aggregate.TotalItemCount = count
		aggregates.Seasons[itemID] = aggregate
	}
}

func selectResponseBaseItems(v any, rel string) []map[string]any {
	var items []map[string]any
	switch {
	case isSessionsPath(rel):
		for _, session := range extractItems(v) {
			if item, ok := mapField(session, "NowPlayingItem"); ok && isBaseItemJSON(item) {
				items = append(items, item)
			}
		}
	case equalPath(rel, "/Movies/Recommendations"):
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

func (s *Server) overlayUserData(items []map[string]any, session *Session, states map[string]*PlaybackState, aggregates PlaybackAggregates) {
	for _, item := range items {
		itemID, _ := stringField(item, "Id")
		userData, ok := mapField(item, "UserData")
		if !ok {
			userData = map[string]any{}
			item["UserData"] = userData
		}
		state := states[itemID]
		if state == nil || state.OrphanedAt != nil {
			state = &PlaybackState{GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID, ItemID: itemID}
		}
		applyPlaybackStateToUserData(userData, state, item, aggregateForItem(item, itemID, aggregates))
	}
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

func applyPlaybackStateToUserData(userData map[string]any, state *PlaybackState, item map[string]any, aggregate *PlaybackAggregate) {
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

func aggregateForItem(item map[string]any, itemID string, aggregates PlaybackAggregates) *PlaybackAggregate {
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

func applyAggregateUserData(userData map[string]any, item map[string]any, aggregate *PlaybackAggregate) {
	if aggregate == nil || (aggregate.KnownItemCount == 0 && userData["Played"] == true) {
		return
	}
	total := aggregateEpisodeTotal(item, aggregate)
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

func aggregateEpisodeTotal(item map[string]any, aggregate *PlaybackAggregate) int {
	if total := itemChildCount(item); total > 0 {
		return total
	}
	return aggregate.TotalItemCount
}

func playedPercentageForItem(state *PlaybackState, item map[string]any) (float64, bool) {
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
	return episodeCountField(itemType) != ""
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
