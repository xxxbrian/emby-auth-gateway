package gateway

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// handlePersonalDataRequest serves resume/favorites/latest/next-up style
// local fusion requests before rule-based endpoint selection. These handlers
// merge gateway-local user data with upstream metadata, so they deliberately
// always fetch from the DEFAULT endpoint: under the multi-endpoint model
// endpoints are CDN/ingress aliases of one Emby server, and any endpoint
// would return the same library. Fetching from a rule-selected endpoint here
// could mix libraries if that assumption is ever violated.
func (s *Server) handlePersonalDataRequest(w http.ResponseWriter, r *http.Request, rel string, session *Session, gatewayToken string) bool {
	if s.handleLocalSessionStateRequest(w, r, rel, session, gatewayToken) {
		return true
	}
	if s.handleDisplayPreferences(w, r, rel, session) {
		return true
	}
	if s.handlePersonalStateWrite(w, r, rel, session, gatewayToken) {
		return true
	}
	if r.Method != http.MethodGet {
		return false
	}
	switch {
	case (isResumePath(rel) || isNextUpPath(rel)) && queryHasPersonalFilter(r.URL.Query(), "Likes", "Dislikes", "IsFavoriteOrLikes"):
		http.Error(w, "unsupported personal filter path", http.StatusBadRequest)
		return true
	case isResumePath(rel):
		s.writeResumeItems(w, r, session, gatewayToken)
		return true
	case isNextUpPath(rel):
		s.writeNextUpItems(w, r, session, gatewayToken)
		return true
	case isLatestItemsPath(rel):
		s.writeLatestItems(w, r, rel, session, gatewayToken)
		return true
	case isSessionsPath(rel):
		s.writeFilteredSessions(w, r, session, gatewayToken)
		return true
	case queryHasPersonalFilter(r.URL.Query()) && !isAllowedPersonalItemListPath(rel) && !isClearlyNonItemEndpoint(rel):
		http.Error(w, "unsupported personal filter path", http.StatusBadRequest)
		return true
	case isAllowedPersonalItemListPath(rel) && queryHasPersonalFilter(r.URL.Query()):
		s.writePersonalFilteredItems(w, r, rel, session, gatewayToken)
		return true
	default:
		return false
	}
}

func (s *Server) handleLocalSessionStateRequest(w http.ResponseWriter, r *http.Request, rel string, session *Session, gatewayToken string) bool {
	switch {
	case isPlaybackReportRequest(r.Method, rel):
		if err := s.recordPlaybackRequest(r, rel, session, gatewayToken); err != nil {
			if errors.Is(err, ErrBadRequest) {
				http.Error(w, "bad request body", http.StatusBadRequest)
				return true
			}
			s.noteUserDataWriteFailure(r, rel, session, err)
			http.Error(w, "playback state unavailable", http.StatusInternalServerError)
			return true
		}
		w.WriteHeader(http.StatusNoContent)
		return true
	case isPlaybackKeepaliveRequest(r.Method, rel), isSessionCapabilitiesRequest(r.Method, rel):
		w.WriteHeader(http.StatusNoContent)
		return true
	default:
		return false
	}
}

func (s *Server) handlePersonalStateWrite(w http.ResponseWriter, r *http.Request, rel string, session *Session, gatewayToken string) bool {
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	if len(parts) < 4 || !strings.EqualFold(parts[0], "Users") {
		return false
	}
	if parts[1] != session.SyntheticUserID {
		http.Error(w, "forbidden", http.StatusForbidden)
		return true
	}
	now := time.Now().UTC()
	updatesPlayed := false
	writeState := func(itemID string, update func(*PlaybackState)) {
		state, err := s.stateForItem(r.Context(), session, itemID)
		if err != nil {
			s.noteUserDataWriteFailure(r, rel, session, err)
			http.Error(w, "user data unavailable", http.StatusInternalServerError)
			return
		}
		metadata := s.fetchPlaybackStateMetadata(r, session, gatewayToken, itemID)
		apply := func(state *PlaybackState) bool {
			wasContainer := isPlaybackContainer(state.ItemType)
			itemType, confirmed := applyPlaybackStateEnrichment(state, metadata)
			if updatesPlayed && (wasContainer || isPlaybackContainer(itemType)) && (!confirmed || !isPlaybackContainer(itemType)) {
				return false
			}
			if state.LastPlayedDate == nil {
				if legacyRecency := stateRecency(*state); !legacyRecency.IsZero() {
					state.LastPlayedDate = &legacyRecency
				}
			}
			update(state)
			state.SyntheticUserID = session.SyntheticUserID
			state.UpdatedAt = time.Now().UTC()
			return true
		}
		valid := !updatesPlayed || apply(state)
		if valid && updatesPlayed && isPlaybackContainer(state.ItemType) {
			if err := s.setContainerPlayed(r, session, gatewayToken, *state); err != nil {
				s.noteUserDataWriteFailure(r, rel, session, err)
				http.Error(w, "episode state unavailable", http.StatusBadGateway)
				return
			}
		}
		if valid {
			state, err = s.store.UpdatePlaybackState(r.Context(), session.GatewayUserID, itemID, func(current *PlaybackState) {
				next := *current
				if valid = apply(&next); valid {
					*current = next
				}
			})
		}
		if err != nil {
			s.noteUserDataWriteFailure(r, rel, session, err)
			http.Error(w, "user data unavailable", http.StatusInternalServerError)
			return
		}
		if !valid {
			http.Error(w, "container identity unavailable", http.StatusBadGateway)
			return
		}
		writeJSON(w, http.StatusOK, userDataDTO(state))
	}

	if len(parts) == 4 && strings.EqualFold(parts[2], "PlayedItems") {
		if r.Method != http.MethodPost && r.Method != http.MethodDelete {
			return false
		}
		updatesPlayed = true
		writeState(parts[3], func(state *PlaybackState) {
			state.Played = r.Method == http.MethodPost
			if state.Played {
				state.PlayCount++
				state.PlaybackPositionTicks = 0
				state.PlayedPercentage = floatPtr(100)
				state.LastPlayedDate = &now
			} else {
				state.PlaybackPositionTicks = 0
				state.PlayedPercentage = nil
			}
		})
		return true
	}

	if len(parts) == 4 && strings.EqualFold(parts[2], "FavoriteItems") {
		if r.Method != http.MethodPost && r.Method != http.MethodDelete {
			return false
		}
		writeState(parts[3], func(state *PlaybackState) {
			state.IsFavorite = r.Method == http.MethodPost
		})
		return true
	}

	if len(parts) == 5 && strings.EqualFold(parts[2], "Items") && strings.EqualFold(parts[4], "Rating") {
		if r.Method != http.MethodPost && r.Method != http.MethodDelete {
			return false
		}
		likes, hasLikes := requestLikes(r)
		writeState(parts[3], func(state *PlaybackState) {
			if r.Method == http.MethodDelete || !hasLikes {
				state.Likes = nil
			} else {
				state.Likes = &likes
			}
		})
		return true
	}

	if len(parts) == 5 && strings.EqualFold(parts[2], "Items") && strings.EqualFold(parts[4], "UserData") && r.Method == http.MethodPost {
		body, err := readJSONBody(r, 2<<20)
		if err != nil {
			http.Error(w, "bad request body", http.StatusBadRequest)
			return true
		}
		_, updatesPlayed = boolField(body, "Played")
		writeState(parts[3], func(state *PlaybackState) {
			applyUserDataBodyToState(body, state, now)
		})
		return true
	}

	if len(parts) == 5 && strings.EqualFold(parts[2], "Items") && strings.EqualFold(parts[4], "HideFromResume") {
		if r.Method != http.MethodPost {
			return false
		}
		hide, ok := requestHide(r)
		if !ok {
			http.Error(w, "bad request", http.StatusBadRequest)
			return true
		}
		writeState(parts[3], func(state *PlaybackState) {
			state.HideFromResume = hide
		})
		return true
	}

	return false
}

func (s *Server) setContainerPlayed(r *http.Request, session *Session, gatewayToken string, container PlaybackState) error {
	ctx := r.Context()
	query := url.Values{"ParentId": {container.ItemID}, "Recursive": {"true"}, "IncludeItemTypes": {"Episode"}}
	episodes, complete, _, _ := s.fetchCompleteEpisodes(ctx, r, userItemsPath(session.SyntheticUserID), query, session, gatewayToken)
	if !complete {
		return errors.New("incomplete container episode list")
	}
	seriesID, seasonID := container.SeriesID, ""
	if strings.EqualFold(container.ItemType, "Series") {
		seriesID = container.ItemID
	} else {
		seasonID = container.ItemID
	}
	byID := resolvedItemsByID(episodes)
	ids := itemIDsFromBaseItems(episodes)
	resolve := func(state *PlaybackState) error {
		if state.ItemID == container.ItemID ||
			reconcileResolvedItem(state, byID[state.ItemID], true, container.UpdatedAt) != resolutionKeep ||
			(state.ItemType != "" && !strings.EqualFold(state.ItemType, "Episode")) {
			return fmt.Errorf("unexpected episode %q in container", state.ItemID)
		}
		if (seriesID != "" && state.SeriesID != "" && state.SeriesID != seriesID) ||
			(seasonID != "" && state.SeasonID != "" && state.SeasonID != seasonID) {
			return fmt.Errorf("episode %q is outside the container", state.ItemID)
		}
		state.SeriesID = cmp.Or(state.SeriesID, seriesID)
		state.SeasonID = cmp.Or(state.SeasonID, seasonID)
		state.ItemType = "Episode"
		state.SyntheticUserID = session.SyntheticUserID
		return nil
	}
	states, err := s.store.ListPlaybackStatesByItemIDs(ctx, session.GatewayUserID, ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		candidate := PlaybackState{ItemID: id}
		if state := states[id]; state != nil {
			candidate = *state
		}
		if err := resolve(&candidate); err != nil {
			return err
		}
	}
	return s.store.SetEpisodesPlayed(ctx, session.GatewayUserID, ids, container.Played, resolve)
}

func (s *Server) handleDisplayPreferences(w http.ResponseWriter, r *http.Request, rel string, session *Session) bool {
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	if len(parts) != 2 || !strings.EqualFold(parts[0], "DisplayPreferences") {
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		return false
	}
	client := r.URL.Query().Get("Client")
	if client == "" {
		client = session.Client
	}
	if r.Method == http.MethodGet {
		preference, err := s.store.FindDisplayPreference(r.Context(), session.GatewayUserID, parts[1], client)
		if err != nil || preference == nil || strings.TrimSpace(preference.PayloadJSON) == "" {
			writeJSON(w, http.StatusOK, map[string]any{})
			return true
		}
		writeRawJSON(w, http.StatusOK, []byte(preference.PayloadJSON))
		return true
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			http.Error(w, "display preferences too large", http.StatusRequestEntityTooLarge)
			return true
		}
		http.Error(w, "bad request body", http.StatusBadRequest)
		return true
	}
	if len(bytes.TrimSpace(data)) == 0 {
		data = []byte(`{}`)
	}
	if !json.Valid(data) {
		http.Error(w, "bad request body", http.StatusBadRequest)
		return true
	}
	if err := s.store.SaveDisplayPreference(r.Context(), DisplayPreference{GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID, PreferenceID: parts[1], Client: client, PayloadJSON: string(data), UpdatedAt: time.Now().UTC()}); err != nil {
		s.noteUserDataWriteFailure(r, rel, session, err)
		http.Error(w, "display preferences unavailable", http.StatusInternalServerError)
		return true
	}
	writeRawJSON(w, http.StatusOK, data)
	return true
}

func (s *Server) writeResumeItems(w http.ResponseWriter, r *http.Request, session *Session, gatewayToken string) {
	if !pathUserMatches(r.URL.Path, s.cfg.GatewayBasePath, session.SyntheticUserID) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	resumable := true
	states, err := s.store.ListPlaybackStates(r.Context(), session.GatewayUserID, PlaybackStateFilter{Resumable: &resumable, IncludeOrphaned: true})
	if err != nil {
		http.Error(w, "resume unavailable", http.StatusInternalServerError)
		return
	}
	sort.SliceStable(states, func(i, j int) bool {
		return stateRecency(states[i]).After(stateRecency(states[j]))
	})
	ids := playbackStateIDs(states)
	items, err := s.resolveResumeItems(r.Context(), r, session, gatewayToken, ids)
	if err != nil {
		http.Error(w, "resume unavailable", http.StatusInternalServerError)
		return
	}
	items = groupResumeItems(items)
	total := len(items)
	items = pageItems(items, r.URL.Query())
	writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": intQuery(r.URL.Query(), "StartIndex", 0)})
}

func (s *Server) writePersonalFilteredItems(w http.ResponseWriter, r *http.Request, rel string, session *Session, gatewayToken string) {
	if !relUserMatches(rel, session.SyntheticUserID) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	pq, err := parsePersonalQuery(rel, r.URL.Query())
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if !pq.matchesState(PlaybackState{}) {
		s.writePositivePersonalItems(w, r, rel, session, gatewayToken, pq)
		return
	}
	escapedRel := s.escapedRelativePath(r.URL)
	if len(pq.filters) > 0 {
		s.writeNegativePersonalItems(w, r, escapedRel, session, gatewayToken, pq)
		return
	}
	value, status, upstream, err := s.fetchBackendJSON(r.Context(), r, escapedRel, pq.backend.Encode(), session, gatewayToken)
	if err != nil {
		http.Error(w, "backend unavailable", http.StatusBadGateway)
		return
	}
	writeJSON(w, status, s.rewriteProxyJSONValueForRequestWithSnapshot(r.Context(), r, value, session, upstream, gatewayToken, s.gatewayBaseForRequest(r)))
}

func (s *Server) writeLatestItems(w http.ResponseWriter, r *http.Request, rel string, session *Session, gatewayToken string) {
	if !relUserMatches(rel, session.SyntheticUserID) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	pq, err := parsePersonalQuery(rel, r.URL.Query())
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if slices.ContainsFunc(pq.filters, func(filter personalFilter) bool { return filter.name != "IsPlayed" }) {
		http.Error(w, "unsupported personal filter path", http.StatusBadRequest)
		return
	}
	q := pq.backend
	limit := intQuery(q, "Limit", 0)
	if limit <= 0 {
		limit = 20
	}
	if limit > latestBackfillLimit {
		limit = latestBackfillLimit
	}
	played := true
	var states []PlaybackState
	if len(pq.filters) == 0 {
		states, _ = s.store.ListPlaybackStates(r.Context(), session.GatewayUserID, PlaybackStateFilter{Played: &played})
	}
	playedSet := playbackStateSet(states)
	requestLimit := limit
	status := http.StatusOK
	items := []any{}
	escapedRel := s.escapedRelativePath(r.URL)
	for requestLimit <= latestBackfillLimit {
		q.Set("Limit", strconv.Itoa(requestLimit))
		value, backendStatus, upstream, err := s.fetchBackendJSON(r.Context(), r, escapedRel, q.Encode(), session, gatewayToken)
		if err != nil {
			http.Error(w, "backend unavailable", http.StatusBadGateway)
			return
		}
		status = backendStatus
		extracted := extractItems(value)
		learnChildCountsFromItems(r.Context(), s.store, session, extracted)
		kept := make([]any, 0, limit)
		for _, item := range extracted {
			id, _ := stringField(item, "Id")
			if id != "" && playedSet[id] {
				continue
			}
			rewritten := s.rewriteProxyJSONValueForRequestWithSnapshot(r.Context(), r, item, session, upstream, gatewayToken, s.gatewayBaseForRequest(r)).(map[string]any)
			if len(pq.filters) > 0 {
				data, _ := mapField(rewritten, "UserData")
				played, _ := boolField(data, "Played")
				if id == "" || !pq.matchesState(PlaybackState{Played: played}) {
					continue
				}
			}
			kept = append(kept, rewritten)
			if len(kept) >= limit {
				break
			}
		}
		items = kept
		if len(items) >= limit || len(extracted) < requestLimit {
			break
		}
		requestLimit *= 3
	}
	writeJSON(w, status, items)
}

func (s *Server) writeFilteredSessions(w http.ResponseWriter, r *http.Request, session *Session, gatewayToken string) {
	value, status, upstream, err := s.fetchBackendJSON(r.Context(), r, s.escapedRelativePath(r.URL), r.URL.RawQuery, session, gatewayToken)
	if err != nil {
		http.Error(w, "backend unavailable", http.StatusBadGateway)
		return
	}
	deviceID := upstream.identity.WithDefaults().DeviceID
	if deviceID == "" {
		writeJSON(w, status, []any{})
		return
	}
	value = filterItemsValue(value, func(item map[string]any) bool {
		id, _ := stringField(item, "DeviceId")
		return id == deviceID
	})
	writeJSON(w, status, s.rewriteProxyJSONValueForRequestWithSnapshot(r.Context(), r, value, session, upstream, gatewayToken, s.gatewayBaseForRequest(r)))
}

func (s *Server) writeNextUpItems(w http.ResponseWriter, r *http.Request, session *Session, gatewayToken string) {
	states, err := s.store.ListPlaybackStates(r.Context(), session.GatewayUserID, PlaybackStateFilter{IncludeOrphaned: true})
	if err != nil {
		http.Error(w, "next up unavailable", http.StatusInternalServerError)
		return
	}
	seriesID := strings.TrimSpace(r.URL.Query().Get("SeriesId"))
	if seriesID == "" {
		states = s.repairIncompleteNextUpStates(r.Context(), r, session, gatewayToken, states)
	}
	series := recentlyActiveSeries(states)
	if seriesID != "" {
		series = []string{seriesID}
	}
	maxSeries := intQuery(r.URL.Query(), "Limit", 20) + 20
	if maxSeries > 0 && len(series) > maxSeries {
		series = series[:maxSeries]
	}
	items := make([]any, 0, len(series))
	episodeQuery := queryForIDResolution(r.URL.Query(), false)
	now := time.Now().UTC()
	explicitSeries := seriesID != ""
	for _, id := range series {
		episodes, complete, upstream, ok := s.fetchCompleteEpisodes(r.Context(), r, "/Shows/"+url.PathEscape(id)+"/Episodes", episodeQuery, session, gatewayToken)
		if !ok {
			continue
		}
		if complete && len(episodes) > 0 {
			_ = s.store.SaveItemChildCount(r.Context(), ItemChildCount{ItemID: episodeCountKey("Series", id), ChildCount: len(episodes)})
		}
		sort.SliceStable(episodes, func(i, j int) bool {
			return episodeOrderLess(episodes[i], episodes[j])
		})
		states = s.applyResolvedItemsToStates(r.Context(), states, episodes, nil, false, now)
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
			rewritten := s.rewriteProxyJSONValueForRequestWithSnapshot(r.Context(), r, episode, session, upstream, gatewayToken, s.gatewayBaseForRequest(r))
			if item, ok := rewritten.(map[string]any); ok {
				items = append(items, item)
			}
			break
		}
	}
	total := len(items)
	items = pageItems(items, r.URL.Query())
	writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": intQuery(r.URL.Query(), "StartIndex", 0)})
}

func (s *Server) repairIncompleteNextUpStates(ctx context.Context, r *http.Request, session *Session, gatewayToken string, states []PlaybackState) []PlaybackState {
	ids := newestIncompleteActiveItemIDs(states, personalIDBatchLimit)
	if len(ids) == 0 {
		return states
	}
	q := queryForIDResolution(r.URL.Query(), false)
	q.Set("Ids", strings.Join(ids, ","))
	q.Set("Limit", strconv.Itoa(len(ids)))
	q.Set("EnableTotalRecordCount", "true")
	value, status, _, err := s.fetchBackendJSON(ctx, r, userItemsPath(session.SyntheticUserID), q.Encode(), session, gatewayToken)
	if err != nil || status < 200 || status >= 300 {
		return states
	}
	items := extractItems(value)
	requested := make(map[string]bool, len(ids))
	for _, id := range ids {
		requested[id] = true
	}
	return s.applyResolvedItemsToStates(ctx, states, items, requested, idResolutionResponseComplete(value, requested, items), time.Now().UTC())
}

func (s *Server) fetchCompleteEpisodes(ctx context.Context, r *http.Request, path string, baseQuery url.Values, session *Session, gatewayToken string) ([]map[string]any, bool, upstreamRequestSnapshot, bool) {
	var (
		all      []map[string]any
		seen     = map[string]bool{}
		upstream upstreamRequestSnapshot
		total    = -1
		start    = 0
	)
	for start < personalScanItemLimit {
		q := cloneQuery(baseQuery)
		q.Set("StartIndex", strconv.Itoa(start))
		q.Set("Limit", strconv.Itoa(personalScanBatchLimit))
		q.Set("EnableTotalRecordCount", "true")
		value, status, snap, err := s.fetchBackendJSON(ctx, r, path, q.Encode(), session, gatewayToken)
		if err != nil || status < 200 || status >= 300 {
			if start == 0 {
				return nil, false, snap, false
			}
			return all, false, upstream, true
		}
		if start == 0 {
			upstream = snap
		}
		if n, ok := totalRecordCount(value); ok {
			if n < 0 || n > personalScanItemLimit || (total >= 0 && n != total) {
				break
			}
			total = n
		}
		if obj, ok := value.(map[string]any); ok {
			value = obj["Items"]
		}
		batch, ok := value.([]any)
		if !ok || len(batch) > personalScanItemLimit-start || (total >= 0 && start+len(batch) > total) {
			break
		}
		for _, row := range batch {
			item, _ := row.(map[string]any)
			id, _ := stringField(item, "Id")
			if id == "" || seen[id] {
				return all, false, upstream, true
			}
			seen[id] = true
			all = append(all, item)
		}
		if total >= 0 && len(all) == total {
			return all, true, upstream, true
		}
		if len(batch) == 0 || (total < 0 && len(batch) < personalScanBatchLimit) {
			break
		}
		start += len(batch)
	}
	return all, false, upstream, true
}

func uniqueRequestedItemIDs(items []map[string]any, requested map[string]bool) map[string]bool {
	seen := map[string]bool{}
	for _, item := range items {
		id, _ := stringField(item, "Id")
		if id == "" || (requested != nil && !requested[id]) {
			continue
		}
		seen[id] = true
	}
	return seen
}

func idResolutionResponseComplete(value any, requested map[string]bool, items []map[string]any) bool {
	if requested == nil {
		return false
	}
	total, ok := totalRecordCount(value)
	if !ok {
		return false
	}
	obj, _ := value.(map[string]any)
	rows, ok := obj["Items"].([]any)
	if !ok || len(rows) != total {
		return false
	}
	found := uniqueRequestedItemIDs(items, requested)
	if len(found) != total || total > len(requested) {
		return false
	}
	return true
}

func (s *Server) applyResolvedItemsToStates(ctx context.Context, states []PlaybackState, items []map[string]any, requested map[string]bool, orphanMissing bool, now time.Time) []PlaybackState {
	byID := resolvedItemsByID(items)
	for i := range states {
		id := states[i].ItemID
		if id == "" || (requested != nil && !requested[id]) {
			continue
		}
		item, ok := byID[id]
		if ok || orphanMissing {
			_, _ = s.reconcileReadState(ctx, &states[i], item, ok, now)
		}
	}
	return states
}

func (after PlaybackState) ItemResolutionChangedFrom(before PlaybackState) bool {
	if before.OrphanedAt != after.OrphanedAt || before.SyntheticUserID != after.SyntheticUserID {
		return true
	}
	after.BoundDisplayNames(before)
	return before.ItemName != after.ItemName ||
		before.ItemType != after.ItemType ||
		before.SeriesID != after.SeriesID ||
		before.SeriesName != after.SeriesName ||
		before.SeasonID != after.SeasonID ||
		before.IndexNumber != after.IndexNumber ||
		before.ParentIndexNumber != after.ParentIndexNumber ||
		before.RunTimeTicks != after.RunTimeTicks ||
		before.Fingerprint != after.Fingerprint
}

// BoundDisplayNames limits changed names to the stored display length without rewriting existing values.
func (state *PlaybackState) BoundDisplayNames(before PlaybackState) {
	bound := func(name, previous string) string {
		if len(name) > 255 && name != previous {
			runes := []rune(name)
			return string(runes[:min(255, len(runes))])
		}
		return name
	}
	state.ItemName = bound(state.ItemName, before.ItemName)
	state.SeriesName = bound(state.SeriesName, before.SeriesName)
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
	for i := range states {
		state := &states[i]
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
	return playbackStateSet(filterStates(states, func(state PlaybackState) bool {
		return state.Played && state.OrphanedAt == nil
	}))
}

func (s *Server) resolveResumeItems(ctx context.Context, r *http.Request, session *Session, gatewayToken string, ids []string) ([]any, error) {
	if len(ids) == 0 {
		return []any{}, nil
	}
	requestQuery := resolutionQueryKeys(r.URL.Query())
	q := queryForIDResolution(requestQuery, true)
	out := make([]any, 0, len(ids))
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
			continue
		}
		items := extractItems(value)
		orphanMissing := !hasLibraryScope(q) && idResolutionResponseComplete(value, requested, items)
		byID := resolvedItemsByID(items)
		for _, id := range batchIDs {
			item, ok := byID[id]
			if (!ok && !orphanMissing) || (ok && !itemMatchesResolutionQuery(item, requestQuery)) {
				continue
			}
			state, err := s.stateForItem(ctx, session, id)
			if err != nil {
				return nil, err
			}
			outcome, err := s.reconcileReadState(ctx, state, item, ok, now)
			if err != nil {
				return nil, fmt.Errorf("%w: save playback resolution: %w", ErrStoreUnavailable, err)
			}
			if outcome != resolutionKeep || !state.IsResumable() {
				continue
			}
			rewritten := s.rewriteProxyJSONValueForRequestWithSnapshot(ctx, r, item, session, upstream, gatewayToken, s.gatewayBaseForRequest(r))
			if m, ok := rewritten.(map[string]any); ok {
				out = append(out, m)
			}
		}
	}
	return out, nil
}

func resolvedItemsByID(items []map[string]any) map[string]map[string]any {
	byID := make(map[string]map[string]any, len(items))
	for _, item := range items {
		if id, ok := stringField(item, "Id"); ok {
			byID[id] = item
		}
	}
	return byID
}

func queryForIDResolution(q url.Values, membership bool) url.Values {
	copy := cloneQuery(q)
	for name := range copy {
		if !isIDResolutionProjectionParam(name) && !(membership && isLibraryScopeParam(name)) {
			copy.Del(name)
		}
	}
	return copy
}

func isIDResolutionProjectionParam(name string) bool {
	switch strings.ToLower(name) {
	case "fields", "enableimagetypes", "imagetypelimit", "enableimages", "enableuserdata", "enableuserdatas":
		return true
	default:
		return false
	}
}

func setIDResolutionBatch(q url.Values, ids []string) map[string]bool {
	q.Set("Ids", strings.Join(ids, ","))
	q.Set("Limit", strconv.Itoa(len(ids)))
	q.Set("EnableTotalRecordCount", "true")
	requested := make(map[string]bool, len(ids))
	for _, id := range ids {
		requested[id] = true
	}
	return requested
}

func isLibraryScopeParam(name string) bool {
	return strings.EqualFold(name, "ParentId") || strings.EqualFold(name, "Recursive")
}

func hasLibraryScope(q url.Values) bool {
	for name := range q {
		if isLibraryScopeParam(name) {
			return true
		}
	}
	return false
}

func itemMatchesResolutionQuery(item map[string]any, q url.Values) bool {
	if mediaTypes := lowerSet(splitFilterValues(q["MediaTypes"])); len(mediaTypes) > 0 {
		mediaType, _ := stringField(item, "MediaType")
		if !mediaTypes[strings.ToLower(mediaType)] {
			return false
		}
	}
	if includeTypes := lowerSet(splitFilterValues(q["IncludeItemTypes"])); len(includeTypes) > 0 {
		itemType, _ := stringField(item, "Type")
		if !includeTypes[strings.ToLower(itemType)] {
			return false
		}
	}
	if excludeTypes := lowerSet(splitFilterValues(q["ExcludeItemTypes"])); len(excludeTypes) > 0 {
		itemType, _ := stringField(item, "Type")
		if excludeTypes[strings.ToLower(itemType)] {
			return false
		}
	}
	if seriesID := strings.TrimSpace(q.Get("SeriesId")); seriesID != "" {
		itemSeriesID, _ := stringField(item, "SeriesId")
		if itemSeriesID != seriesID {
			return false
		}
	}
	return true
}

func lowerSet(values []string) map[string]bool {
	set := map[string]bool{}
	for _, value := range values {
		if value != "" {
			set[strings.ToLower(value)] = true
		}
	}
	return set
}

func userItemsPath(syntheticID string) string {
	return "/Users/" + url.PathEscape(syntheticID) + "/Items"
}

func (s *Server) fetchBackendJSON(ctx context.Context, r *http.Request, escapedRel, rawQuery string, session *Session, gatewayToken string) (any, int, upstreamRequestSnapshot, error) {
	runtime, err := s.upstreamAuth.Ensure(ctx)
	if err != nil {
		// Confirmed Ensure failure only; cancellation/deadline must not flip auth state.
		if ctx.Err() == nil {
			s.emitAuthUnavailable(session)
		}
		return nil, 0, upstreamRequestSnapshot{}, err
	}
	upstream, err := upstreamRequestSnapshotFromRuntime(runtime)
	if err != nil {
		return nil, 0, upstreamRequestSnapshot{}, err
	}
	result, err := s.doUpstreamWithRefresh(ctx, upstream, upstreamCall{
		build: func(up upstreamRequestSnapshot, _ bool) (*http.Request, error) {
			u, err := s.proxyURL(up, session, escapedRel, rawQuery, gatewayToken)
			if err != nil {
				return nil, err
			}
			// The whole body is parsed and merged locally, so client Range and
			// conditional validator headers must not reach upstream.
			return s.newUpstreamRequest(ctx, http.MethodGet, u, nil, withoutConditionalHeaders(withoutRangeHeaders(r.Header)), nil, up)
		},
		audit: &refreshAudit{r: r, rel: escapedRel, session: session, when: "after unauthorized response"},
	})
	if err != nil {
		return nil, 0, upstreamRequestSnapshot{}, err
	}
	resp, upstream := result.resp, result.upstream
	defer resp.Body.Close()
	data, err := decodeRewritableBody(resp, proxyJSONLimit)
	if err != nil {
		return nil, resp.StatusCode, upstream, err
	}
	var value any
	if err := decodeEmbyJSON(data, &value); err != nil {
		return nil, resp.StatusCode, upstream, err
	}
	return value, resp.StatusCode, upstream, nil
}

func (s *Server) stateForItem(ctx context.Context, session *Session, itemID string) (*PlaybackState, error) {
	state, err := s.store.FindPlaybackState(ctx, session.GatewayUserID, itemID)
	if err == nil && state != nil {
		state.SyntheticUserID = session.SyntheticUserID
		return state, nil
	}
	if errors.Is(err, ErrNotFound) {
		return &PlaybackState{GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID, ItemID: itemID}, nil
	}
	if err == nil {
		return nil, fmt.Errorf("%w: find playback state returned nil", ErrStoreUnavailable)
	}
	return nil, err
}

func (s *Server) fetchPlaybackStateMetadata(r *http.Request, session *Session, gatewayToken, itemID string) map[string]any {
	value, status, _, err := s.fetchBackendJSON(r.Context(), r, userItemsPath(session.SyntheticUserID)+"/"+url.PathEscape(itemID), "", session, gatewayToken)
	if err != nil || status < 200 || status >= 300 {
		return nil
	}
	item, _ := value.(map[string]any)
	return item
}

func applyPlaybackStateEnrichment(state *PlaybackState, item map[string]any) (string, bool) {
	if item == nil {
		return "", false
	}
	id, _ := stringField(item, "Id")
	itemType, _ := stringField(item, "Type")
	if id != "" && id != state.ItemID {
		return itemType, false
	}
	outcome := reconcileResolvedItem(state, item, true, time.Now().UTC())
	return itemType, id == state.ItemID && outcome == resolutionKeep
}

func applyUserDataBodyToState(body map[string]any, state *PlaybackState, now time.Time) {
	if played, ok := boolField(body, "Played"); ok {
		if played && !state.Played {
			state.PlayCount++
			state.LastPlayedDate = &now
		}
		state.Played = played
	}
	ticks, hasPosition := int64Field(body, "PositionTicks")
	if !hasPosition {
		ticks, hasPosition = int64Field(body, "PlaybackPositionTicks")
	}
	if hasPosition {
		state.PlaybackPositionTicks = max(0, ticks)
		state.recomputePlayedPercentage()
	} else if percentage, ok := float64Field(body, "PlayedPercentage"); ok {
		state.PlayedPercentage = &percentage
	}
	if count, ok := int64Field(body, "PlayCount"); ok {
		state.PlayCount = int(count)
	}
	if favorite, ok := boolField(body, "IsFavorite"); ok {
		state.IsFavorite = favorite
	}
	if favorite, ok := boolField(body, "Favorite"); ok {
		state.IsFavorite = favorite
	}
	if likes, ok := boolField(body, "Likes"); ok {
		state.Likes = &likes
	}
}

func readJSONBody(r *http.Request, limit int64) (map[string]any, error) {
	data, err := io.ReadAll(http.MaxBytesReader(nilResponseWriter{}, r.Body, limit))
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{}, nil
	}
	var body map[string]any
	if err := decodeEmbyJSON(data, &body); err != nil {
		return nil, err
	}
	return body, nil
}

func userDataDTO(state *PlaybackState) map[string]any {
	data := map[string]any{}
	applyPlaybackStateToUserData(data, state, nil, nil)
	return data
}

func requestLikes(r *http.Request) (bool, bool) {
	if raw := takeQueryValueFold(r.URL.Query(), "Likes"); raw != "" {
		v, err := strconv.ParseBool(raw)
		return v, err == nil
	}
	body, err := readJSONBody(r, 2<<20)
	if err != nil {
		return false, false
	}
	return boolField(body, "Likes")
}

func requestHide(r *http.Request) (bool, bool) {
	raw := strings.TrimSpace(takeQueryValueFold(r.URL.Query(), "Hide"))
	if raw == "" {
		return false, false
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, false
	}
	return v, true
}

func extractItems(value any) []map[string]any {
	if list, ok := value.([]any); ok {
		return mapsFromAnyList(list)
	}
	if obj, ok := value.(map[string]any); ok {
		if items, ok := obj["Items"].([]any); ok {
			return mapsFromAnyList(items)
		}
	}
	return nil
}

func mapsFromAnyList(list []any) []map[string]any {
	items := make([]map[string]any, 0, len(list))
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			items = append(items, m)
		}
	}
	return items
}

func filterItemsValue(value any, keep func(map[string]any) bool) any {
	if list, ok := value.([]any); ok {
		filtered := make([]any, 0, len(list))
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok || keep(m) {
				filtered = append(filtered, item)
			}
		}
		return filtered
	}
	if obj, ok := value.(map[string]any); ok {
		items, ok := obj["Items"].([]any)
		if !ok {
			return value
		}
		filtered := make([]any, 0, len(items))
		for _, item := range items {
			m, ok := item.(map[string]any)
			if !ok || keep(m) {
				filtered = append(filtered, item)
			}
		}
		obj["Items"] = filtered
		obj["TotalRecordCount"] = len(filtered)
	}
	return value
}

func mergeItemMetadata(state *PlaybackState, item map[string]any) {
	if v, ok := stringField(item, "Name"); ok {
		state.ItemName = v
	}
	if v, ok := stringField(item, "Type"); ok {
		state.ItemType = v
	}
	if v, ok := stringField(item, "SeriesId"); ok {
		state.SeriesID = v
	}
	if v, ok := stringField(item, "SeriesName"); ok {
		state.SeriesName = v
	}
	if v, ok := stringField(item, "SeasonId"); ok {
		state.SeasonID = v
	}
	if v, ok := int64Field(item, "IndexNumber"); ok {
		state.IndexNumber = int(v)
	}
	if v, ok := int64Field(item, "ParentIndexNumber"); ok {
		state.ParentIndexNumber = int(v)
	}
	if ticks, ok := int64Field(item, "RunTimeTicks"); ok && ticks > 0 {
		state.RunTimeTicks = ticks
	}
}

const fingerprintVersion = "v1:"
const fingerprintMaxLength = 255

func reconcileFingerprint(state *PlaybackState, fingerprint string) (compatible, confirmed bool) {
	stored, incoming := storedFingerprintParts(state), fingerprintParts(fingerprint)
	compatible, confirmed = compareFingerprintParts(stored, incoming)
	if !compatible {
		return false, false
	}
	if state.OrphanedAt != nil && !confirmed {
		incoming = nil
	}
	confirmed = confirmed || (len(stored) == 0 && len(incoming) > 0)
	keys := append([]string{"type", "seriesid", "path"}, slices.Sorted(maps.Keys(incoming))...)
	for _, key := range keys {
		value, previous := incoming.Get(key), stored.Get(key)
		if value == "" || value == previous {
			continue
		}
		stored.Set(key, value)
		if len(fingerprintVersion)+len(stored.Encode()) <= fingerprintMaxLength {
			continue
		}
		if previous != "" {
			stored.Set(key, previous)
		} else {
			stored.Del(key)
		}
	}
	if encoded := fingerprintVersion + stored.Encode(); len(stored) > 0 && len(encoded) <= fingerprintMaxLength {
		state.Fingerprint = encoded
	}
	return compatible, confirmed
}

func itemFingerprint(item map[string]any) string {
	parts := url.Values{}
	if kind, ok := stringField(item, "Type"); ok {
		parts.Set("type", strings.ToLower(kind))
	}
	if seriesID, ok := stringField(item, "SeriesId"); ok {
		parts.Set("seriesid", seriesID)
	}
	if path, ok := stringField(item, "Path"); ok {
		parts.Set("path", identityDigest(path))
	}
	providers, _ := mapField(item, "ProviderIds")
	for _, name := range slices.Sorted(maps.Keys(providers)) {
		if id, ok := providers[name].(string); ok && id != "" && name != "" {
			parts.Set("provider."+strings.ToLower(name), identityDigest(id))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return fingerprintVersion + parts.Encode()
}

func identityDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return base64.RawURLEncoding.EncodeToString(sum[:16])
}

func fingerprintsCompatible(a, b string) bool {
	compatible, _ := compareFingerprintParts(fingerprintParts(a), fingerprintParts(b))
	return compatible
}

func compareFingerprintParts(stored, incoming url.Values) (compatible, confirmed bool) {
	var pathMatch, pathConflict, providerMatch, providerConflict bool
	complete := len(stored) > 0
	for key := range stored {
		current := incoming.Get(key)
		if current == "" {
			complete = false
			continue
		}
		match := current == stored.Get(key)
		switch {
		case key == "path":
			pathMatch, pathConflict = match, !match
		case strings.HasPrefix(key, "provider."):
			providerMatch = providerMatch || match
			providerConflict = providerConflict || !match
		case !match:
			return false, false
		}
	}
	if (pathConflict && !providerMatch) || (providerConflict && !pathMatch) {
		return false, false
	}
	return true, pathMatch || providerMatch || complete
}

func storedFingerprintParts(state *PlaybackState) url.Values {
	parts := fingerprintParts(state.Fingerprint)
	legacy := !strings.HasPrefix(state.Fingerprint, fingerprintVersion)
	if legacy {
		if _, title, ok := strings.Cut("|"+state.Fingerprint, "|name="); ok && title == state.ItemName {
			parts.Del("seriesid")
		}
	}
	if state.SeriesID != "" && (legacy || !parts.Has("seriesid")) {
		parts.Set("seriesid", state.SeriesID)
	}
	if state.ItemType != "" && !parts.Has("type") {
		parts.Set("type", strings.ToLower(state.ItemType))
	}
	return parts
}

func fingerprintParts(fingerprint string) url.Values {
	if encoded, ok := strings.CutPrefix(fingerprint, fingerprintVersion); ok {
		parts, _ := url.ParseQuery(encoded)
		return parts
	}
	parts := url.Values{}
	first, _, _ := strings.Cut(fingerprint, "|")
	if kind, ok := strings.CutPrefix(first, "type="); ok && kind != "" {
		parts.Set("type", strings.ToLower(kind))
	}
	last := fingerprint[strings.LastIndex(fingerprint, "|")+1:]
	if seriesID, ok := strings.CutPrefix(last, "seriesid="); ok && seriesID != "" {
		parts.Set("seriesid", seriesID)
	}
	return parts
}

func splitFilterValues(values []string) []string {
	filters := []string{}
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				filters = append(filters, part)
			}
		}
	}
	return filters
}

func queryHasPersonalFilter(q url.Values, names ...string) bool {
	matches := func(key string) bool {
		name := canonicalPersonalFilter(key)
		return name != "" && (len(names) == 0 || slices.Contains(names, name))
	}
	for key, values := range q {
		if matches(key) || (strings.EqualFold(key, "Filters") && slices.ContainsFunc(splitFilterValues(values), matches)) {
			return true
		}
	}
	return false
}

func isResumePath(rel string) bool {
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	return len(parts) == 4 && strings.EqualFold(parts[0], "Users") && strings.EqualFold(parts[2], "Items") && strings.EqualFold(parts[3], "Resume")
}

func isLatestItemsPath(rel string) bool {
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	return len(parts) == 4 && strings.EqualFold(parts[0], "Users") && strings.EqualFold(parts[2], "Items") && strings.EqualFold(parts[3], "Latest")
}

func isNextUpPath(rel string) bool {
	return equalPath(rel, "/Shows/NextUp")
}

func isSessionsPath(rel string) bool {
	return equalPath(rel, "/Sessions")
}

func relUserMatches(rel, syntheticUserID string) bool {
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	if len(parts) < 2 || !strings.EqualFold(parts[0], "Users") {
		return true
	}
	return parts[1] == syntheticUserID
}

func pathUserMatches(requestPath, gatewayBasePath, syntheticUserID string) bool {
	base := strings.TrimRight(gatewayBasePath, "/")
	rel := strings.TrimPrefix(requestPath, base)
	return relUserMatches(rel, syntheticUserID)
}

func groupResumeItems(items []any) []any {
	grouped := make([]any, 0, len(items))
	seenSeries := map[string]bool{}
	for _, item := range items {
		m, ok := item.(map[string]any)
		if ok {
			if seriesID, _ := stringField(m, "SeriesId"); seriesID != "" {
				if seenSeries[seriesID] {
					continue
				}
				seenSeries[seriesID] = true
			} else if seriesID, _ := stringField(m, "SeriesID"); seriesID != "" {
				if seenSeries[seriesID] {
					continue
				}
				seenSeries[seriesID] = true
			}
		} else if state, ok := item.(PlaybackState); ok && state.SeriesID != "" {
			if seenSeries[state.SeriesID] {
				continue
			}
			seenSeries[state.SeriesID] = true
		}
		grouped = append(grouped, item)
	}
	return grouped
}

func playbackStateIDs(states []PlaybackState) []string {
	ids := make([]string, 0, len(states))
	for _, state := range states {
		if state.ItemID != "" {
			ids = append(ids, state.ItemID)
		}
	}
	return ids
}

func playbackStateSet(states []PlaybackState) map[string]bool {
	set := map[string]bool{}
	for _, state := range states {
		if state.ItemID != "" {
			set[state.ItemID] = true
		}
	}
	return set
}

func filterStates(states []PlaybackState, keep func(PlaybackState) bool) []PlaybackState {
	filtered := make([]PlaybackState, 0, len(states))
	for _, state := range states {
		if keep(state) {
			filtered = append(filtered, state)
		}
	}
	return filtered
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

func stateRecency(state PlaybackState) time.Time {
	if state.LastPlayedDate != nil {
		return *state.LastPlayedDate
	}
	if state.Played || state.PlaybackPositionTicks > 0 {
		return state.UpdatedAt
	}
	return time.Time{}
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

func fetchedEpisodeIndex(item map[string]any) episodeIndex {
	return itemEpisodeIndex(item)
}

func episodeAfter(item map[string]any, last episodeIndex) bool {
	if !last.valid {
		return true
	}
	idx := itemEpisodeIndex(item)
	return idx.valid && indexAfter(idx, last)
}

func episodeOrderLess(a, b map[string]any) bool {
	ai := itemEpisodeIndex(a)
	bi := itemEpisodeIndex(b)
	if ai.valid != bi.valid {
		return ai.valid && !bi.valid
	}
	if !ai.valid {
		return false
	}
	return indexAfter(bi, ai)
}

func itemEpisodeIndex(item map[string]any) episodeIndex {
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

func pageItems(items []any, q url.Values) []any {
	start := intQuery(q, "StartIndex", 0)
	if start < 0 {
		start = 0
	}
	if start >= len(items) {
		return []any{}
	}
	limit := intQuery(q, "Limit", 0)
	if limit <= 0 || start+limit > len(items) {
		return items[start:]
	}
	return items[start : start+limit]
}

func intQuery(q url.Values, name string, fallback int) int {
	v, err := strconv.Atoi(q.Get(name))
	if err != nil {
		return fallback
	}
	return v
}

func cloneQuery(q url.Values) url.Values {
	copy := url.Values{}
	for k, vals := range q {
		copy[k] = append([]string(nil), vals...)
	}
	return copy
}

func floatPtr(v float64) *float64 {
	return &v
}

func writeRawJSON(w http.ResponseWriter, status int, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
